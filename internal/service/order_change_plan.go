package service

import (
	"math"
	"time"

	"gorm.io/gorm"

	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/util"
)

// daily returns the per-day price (cents/day) for a paid entitlement, guarding
// against a zero duration.
func daily(paidCents int64, durationDays int) float64 {
	if durationDays <= 0 {
		return 0
	}
	return float64(paidCents) / float64(durationDays)
}

// computeRemainingValue returns the unamortized (remaining) value of the
// user's current plan entitlement in cents, using time-based proration. It is
// 0 unless the current product is an active plan with recorded paid/duration.
func computeRemainingValue(user *model.User) int64 {
	if user.CurrentProductID == "" ||
		user.ExpireAt == nil || !user.ExpireAt.After(time.Now()) ||
		user.CurrentPlanDurationDays <= 0 || user.CurrentPlanPaidCents <= 0 {
		return 0
	}
	total := float64(user.CurrentPlanDurationDays) * 86400
	rem := user.ExpireAt.Sub(time.Now()).Seconds() / total
	if rem < 0 {
		rem = 0
	}
	if rem > 1 {
		rem = 1
	}
	return int64(math.Floor(float64(user.CurrentPlanPaidCents) * rem))
}

// ChangePlan switches the user to a different plan, handling the price
// difference (差价) per the product rules:
//   - Same-plan period change (e.g. month→year) or a fresh purchase: immediate,
//     behaves like a normal renewal (no credit, period stacks on old expiry).
//   - Cross-plan change (upgrade or downgrade): immediate. The old plan's
//     remaining value is credited back to the wallet and the new plan's full
//     price is then charged from the wallet (so a downgrade leaves the surplus
//     as wallet balance, an upgrade charges the difference); the new period
//     starts now.
func (s *OrderService) ChangePlan(userID, planID, planPriceID, platform string) (*ChangePlanResult, error) {
	var user model.User
	if err := s.db.First(&user, "id = ?", userID).Error; err != nil {
		return nil, err
	}
	if !user.EmailVerified {
		return nil, ErrEmailNotVerified
	}
	// A user may only have one pending order; resolve it before changing plans.
	var pending int64
	s.db.Model(&model.Order{}).
		Where("user_id = ? AND status = ?", userID, model.OrderStatusPending).
		Count(&pending)
	if pending > 0 {
		return nil, ErrPendingOrderExists
	}

	plan, err := s.planSvc.Get(planID)
	if err != nil {
		return nil, err
	}
	allowDisabled := user.CurrentProductID == planID
	price, err := s.planSvc.loadPlanPrice(planID, planPriceID, allowDisabled)
	if err != nil {
		return nil, err
	}
	newPrice := price.Price
	newDuration := price.DurationDays

	active := user.CurrentProductID != "" &&
		user.ExpireAt != nil && user.ExpireAt.After(time.Now())
	crossPlan := active && user.CurrentProductID != planID

	if crossPlan {
		// Cross-plan change (upgrade OR downgrade): credit the old plan's
		// remaining value back to the wallet, then charge the new plan's full
		// price from the wallet, applying the new plan immediately (period
		// starts now). A downgrade leaves the surplus as wallet balance.
		return s.applyPlanSwitch(userID, plan, price, newPrice, newDuration, platform)
	}

	// Immediate, no credit: same-plan period change, fresh purchase, or a
	// traffic-package current product. Delegate to the normal purchase flow.
	order, directive, err := s.Create(userID, CreateOrderParams{
		Kind:        model.OrderKindPlan,
		PlanID:      planID,
		PlanPriceID: price.Period,
		Platform:    platform,
	})
	if err != nil {
		return nil, err
	}
	return &ChangePlanResult{
		Order:                order,
		PayURL:               directive.URL,
		PayMode:              directive.Kind,
		Paid:                 order.Status == model.OrderStatusPaid,
		CreditCents:          0,
		NetChargeCents:       newPrice,
		Immediate:            true,
		WalletUsedCents:      directive.WalletUsedCents,
		WalletRemainingCents: directive.WalletRemainingCents,
	}, nil
}

// applyPlanSwitch handles a cross-plan change (upgrade OR downgrade): credits
// the old plan's remaining value back to the wallet, then charges the new
// plan's full price from the wallet, applying the new plan immediately (period
// starts now). Because the refund is credited first and the full new price is
// charged from the boosted wallet, the wallet delta is exactly
// (remainingValue - newPrice): a surplus (refund) on downgrade, a charge on
// upgrade. NetChargeCents returned to the client is the informational
// newPrice - remainingValue (negative on downgrade).
func (s *OrderService) applyPlanSwitch(userID string, plan *model.Plan, entry *model.PlanPriceEntry, newPrice int64, newDuration int, platform string) (*ChangePlanResult, error) {
	if platform == "" {
		platform = s.payments.DefaultPlatform()
	}
	remainingValue := computeRemainingValue(loadUserForProration(s.db, userID))
	// Net is the economic difference of the switch (new price minus the value
	// credited back). It may be negative for a downgrade — that means the user
	// is refunded the difference into their wallet. Net is informational only
	// (shown to the user, consistent with PreviewChangePlan) and is independent
	// of any pre-existing wallet balance they also pay with.
	net := newPrice - remainingValue

	var result *ChangePlanResult
	err := s.db.Transaction(func(tx *gorm.DB) error {
		// 1. Credit the old plan's remaining value back to the wallet. This is
		// the user's own money being returned, not new balance.
		if remainingValue > 0 {
			if _, err := s.balanceSvc.Credit(tx, userID, remainingValue,
				model.BalanceReasonPlanChangeRefund, "", "plan change refund"); err != nil {
				return err
			}
		}

		// 2. Pay the NEW plan's full price from the (now boosted) wallet. We
		// debit newPrice — not the net difference — so the refund above is not
		// double-counted: the wallet delta is exactly remainingValue - newPrice
		// (a refund on downgrade, a charge on upgrade).
		var u model.User
		if err := tx.First(&u, "id = ?", userID).Error; err != nil {
			return err
		}
		used := int64(0)
		var walletRemaining int64
		if u.BalanceCents > 0 {
			used = min(u.BalanceCents, newPrice)
		}
		if used > 0 {
			newBal, err := s.balanceSvc.Debit(tx, userID, used,
				model.BalanceReasonPurchase, "", "plan change")
			if err != nil {
				return err
			}
			walletRemaining = newBal
		}

		order := &model.Order{
			ID:                  util.NewOrderID(),
			UserID:              userID,
			Kind:                model.OrderKindPlan,
			PlanID:              plan.ID,
			PlanPriceID:         "",
			Period:              entry.Period,
			DurationDays:        newDuration,
			Amount:              newPrice,
			PlanPriceCents:      newPrice,
			Status:              model.OrderStatusPending,
			Platform:            platform,
			OutTradeNo:          util.RandomToken(16),
			ExpiredAt:           new(time.Now().Add(orderTimeout)),
			ExtendFromOldExpiry: false,
		}
		fullyPaid := used == newPrice
		if fullyPaid {
			order.Status = model.OrderStatusPaid
			order.Platform = model.OrderPlatformBalance
			paidAt := time.Now()
			order.PaidAt = &paidAt
		} else {
			order.Amount = newPrice - used
		}
		if err := tx.Create(order).Error; err != nil {
			return err
		}
		if fullyPaid {
			if err := applyPlanEffect(tx, &u, plan, newDuration, newPrice, time.Now()); err != nil {
				return err
			}
		}
		result = &ChangePlanResult{
			Order:                order,
			Paid:                 fullyPaid,
			CreditCents:          remainingValue,
			NetChargeCents:       net,
			Immediate:            true,
			WalletUsedCents:      used,
			WalletRemainingCents: walletRemaining,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if !result.Paid {
		prov, err := s.payments.Get(result.Order.Platform)
		if err != nil {
			return nil, err
		}
		subject, err := s.resolvePaymentSubject(model.OrderKindPlan, plan.Name, entry.Period, result.Order.Amount, plan.DisplayName)
		if err != nil {
			return nil, err
		}
		directive, err := prov.PayURL(result.Order, subject)
		if err != nil {
			return nil, err
		}
		result.PayURL = directive.URL
		result.PayMode = directive.Kind
	}
	return result, nil
}

// loadUserForProration reads the user inside a transaction-free query for
// proration math (the caller re-reads inside the tx for mutations).
func loadUserForProration(db *gorm.DB, userID string) *model.User {
	var u model.User
	if err := db.First(&u, "id = ?", userID).Error; err != nil {
		return &model.User{}
	}
	return &u
}

// PreviewChangePlan computes — without writing anything to the database — the
// proration numbers the client needs to show the user before they confirm a
// cross-plan change: the remaining (unamortized) value of the current plan
// (credited back to the wallet) and the net charge (new price minus that
// credit). The net may be negative for a downgrade, in which case it means the
// user will be refunded the difference into their wallet. Immediate is always
// true because all plan changes now take effect at once.
func (s *OrderService) PreviewChangePlan(userID, planID, planPriceID string) (*ChangePlanResult, error) {
	var user model.User
	if err := s.db.First(&user, "id = ?", userID).Error; err != nil {
		return nil, err
	}
	if !user.EmailVerified {
		return nil, ErrEmailNotVerified
	}
	allowDisabled := user.CurrentProductID == planID
	price, err := s.planSvc.loadPlanPrice(planID, planPriceID, allowDisabled)
	if err != nil {
		return nil, err
	}
	remaining := computeRemainingValue(&user)
	net := price.Price - remaining
	return &ChangePlanResult{
		CreditCents:    remaining,
		NetChargeCents: net,
		Immediate:      true,
	}, nil
}
