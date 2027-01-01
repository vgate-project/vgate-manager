package service

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/payment"
	"github.com/vgate-project/vgate-manager/internal/util"
)

// resolvePaymentSubject picks the product name shown on the payment gateway.
func (s *OrderService) resolvePaymentSubject(kind, productName, period string, amountCents int64, displayName string) (string, error) {
	if displayName != "" {
		return displayName, nil
	}
	if s.sys != nil {
		if tmpl, err := s.sys.Get(CfgKeyPaymentProductName); err == nil && tmpl != "" {
			return renderProductTemplate(tmpl, productName, period, amountCents), nil
		}
	}
	switch kind {
	case model.OrderKindTraffic:
		return productName, nil
	default: // plan
		return period + " plan", nil
	}
}

// renderProductTemplate substitutes the supported placeholders in the global
// product-name template.
func renderProductTemplate(tmpl, productName, period string, amountCents int64) string {
	amount := strconv.FormatFloat(float64(amountCents)/100.0, 'f', 2, 64)
	return strings.NewReplacer(
		"{plan}", productName,
		"{period}", period,
		"{amount}", amount,
	).Replace(tmpl)
}

// Create builds an order for the given user and returns a PayDirective telling
// the frontend how to collect payment. The amount is taken from the
// authoritative source (plan price or traffic package); any client-supplied
// amount is ignored. Any spendable wallet balance is applied first.
func (s *OrderService) Create(userID string, p CreateOrderParams) (*model.Order, *payment.PayDirective, error) {
	return s.createFor(userID, p, false)
}

// AdminCreate is like Create but lets an admin place an order on behalf of any
// user. adminID is kept for audit only; isAdmin=true relaxes the reset
// ownership check (an admin intentionally acts for the user).
func (s *OrderService) AdminCreate(adminID, targetUserID string, p CreateOrderParams) (*model.Order, *payment.PayDirective, error) {
	return s.createFor(targetUserID, p, true)
}

func (s *OrderService) createFor(userID string, p CreateOrderParams, isAdmin bool) (*model.Order, *payment.PayDirective, error) {
	// Disallow a second open order: a user may only have one pending order.
	var pending int64
	s.db.Model(&model.Order{}).
		Where("user_id = ? AND status = ?", userID, model.OrderStatusPending).
		Count(&pending)
	if pending > 0 {
		return nil, nil, ErrPendingOrderExists
	}

	var user model.User
	if err := s.db.First(&user, "id = ?", userID).Error; err != nil {
		return nil, nil, err
	}
	if !isAdmin && !user.EmailVerified {
		return nil, nil, ErrEmailNotVerified
	}

	platform := p.Platform
	if platform == "" {
		// No explicit choice: pick the first admin-enabled, configured
		// channel (falls back to alipay for backward compatibility).
		platform = s.payments.DefaultPlatform()
	} else {
		available, err := s.payments.IsAvailable(platform)
		if err != nil {
			return nil, nil, err
		}
		if !available {
			return nil, nil, fmt.Errorf("payment platform %q is not available", platform)
		}
	}

	// Build the order with its gross amount before any wallet deduction.
	now := time.Now()
	order := &model.Order{
		ID:                  util.NewOrderID(),
		UserID:              userID,
		Kind:                p.Kind,
		Status:              model.OrderStatusPending,
		Platform:            platform,
		OutTradeNo:          util.RandomToken(16),
		ExpiredAt:           new(now.Add(orderTimeout)),
		ExtendFromOldExpiry: true,
	}

	var subject string

	switch p.Kind {
	case model.OrderKindPlan:
		plan, err := s.planSvc.Get(p.PlanID)
		if err != nil {
			return nil, nil, err
		}
		allowDisabled := isAdmin || (plan.AllowRenewOffShelf &&
			user.CurrentProductID == p.PlanID)
		price, err := s.planSvc.loadPlanPrice(p.PlanID, p.PlanPriceID, allowDisabled)
		if err != nil {
			return nil, nil, err
		}
		order.PlanID = p.PlanID
		order.PlanPriceID = "" // plan_prices table removed; period is the new identifier
		order.Period = price.Period
		order.DurationDays = price.DurationDays
		order.Amount = price.Price
		order.PlanPriceCents = price.Price // snapshot gross price for proration
		subject, err = s.resolvePaymentSubject(model.OrderKindPlan, plan.Name, price.Period, order.Amount, plan.DisplayName)
		if err != nil {
			return nil, nil, err
		}
	case model.OrderKindTraffic:
		// Traffic packages are add-ons: they can only be bought on top of an
		// active plan, so reset/change-plan keep working and the package stays
		// a bonus rather than replacing the plan as the current product.
		if user.CurrentProductID == "" ||
			user.ExpireAt == nil || !user.ExpireAt.After(time.Now()) {
			return nil, nil, ErrNoActivePlan
		}
		pkg, err := s.trafficSvc.loadEnabled(p.TrafficPackageID)
		if err != nil {
			return nil, nil, err
		}
		order.TrafficPackageID = pkg.ID
		order.Amount = pkg.Price
		subject, err = s.resolvePaymentSubject(model.OrderKindTraffic, pkg.Name, "", order.Amount, pkg.DisplayName)
		if err != nil {
			return nil, nil, err
		}
	default:
		return nil, nil, ErrInvalidOrderKind
	}

	// Apply the wallet: deduct whatever balance covers from the gross amount.
	gross := order.Amount
	var created *model.Order
	var walletUsed, walletRemaining int64
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var u model.User
		if err := tx.First(&u, "id = ?", userID).Error; err != nil {
			return err
		}
		used := int64(0)
		if u.BalanceCents > 0 {
			used = min(u.BalanceCents, gross)
		}
		if used > 0 {
			newBal, err := s.balanceSvc.Debit(tx, userID, used, model.BalanceReasonPurchase, order.ID, "wallet payment")
			if err != nil {
				return err
			}
			walletUsed = used
			walletRemaining = newBal
		}
		if used == gross {
			order.Status = model.OrderStatusPaid
			order.Platform = model.OrderPlatformBalance
			paidAt := time.Now()
			order.PaidAt = &paidAt
		} else {
			order.Amount = gross - used
		}
		if err := tx.Create(order).Error; err != nil {
			return err
		}
		if used == gross {
			// Fully paid from wallet: grant the entitlement immediately.
			if err := applyOrderEffect(tx, order); err != nil {
				return err
			}
		}
		created = order
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	if created.Status == model.OrderStatusPaid {
		// No gateway step required.
		return created, &payment.PayDirective{
			WalletUsedCents:      walletUsed,
			WalletRemainingCents: walletRemaining,
		}, nil
	}
	prov, err := s.payments.Get(created.Platform)
	if err != nil {
		return nil, nil, err
	}
	directive, err := prov.PayURL(created, subject)
	if err != nil {
		return nil, nil, err
	}
	directive.WalletUsedCents = walletUsed
	directive.WalletRemainingCents = walletRemaining
	return created, directive, nil
}

// ownsPlan reports whether the user's currently active product is the given
// plan.
func (s *OrderService) ownsPlan(userID, planID string) (bool, error) {
	var u model.User
	if err := s.db.First(&u, "id = ?", userID).Error; err != nil {
		return false, err
	}
	return u.CurrentProductID == planID, nil
}
