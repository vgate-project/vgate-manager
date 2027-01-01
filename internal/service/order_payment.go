package service

import (
	"context"
	"net/http"
	"time"

	"gorm.io/gorm"

	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/payment"
)

// MarkApplePaid marks an Apple IAP order paid, recording the App Store
// original transaction id as the gateway trade number.
func (s *OrderService) MarkApplePaid(outTradeNo, tradeNo string) error {
	return s.markPaid(outTradeNo, tradeNo, model.OrderPlatformApple)
}

// Reconcile handles an async payment-gateway notification for platform. It
// verifies the signature via the platform's Provider and, for a successful
// payment, marks the matching order paid and applies its effect. Returning a
// non-nil error tells the caller to respond "failure" so the gateway retries.
func (s *OrderService) Reconcile(ctx context.Context, platform string, r *http.Request) error {
	prov, err := s.payments.Get(platform)
	if err != nil {
		return err
	}
	outTradeNo, tradeNo, paid, err := prov.VerifyNotify(ctx, r)
	if err != nil {
		return err
	}
	if !paid {
		return nil
	}
	if err := s.markPaid(outTradeNo, tradeNo, platform); err != nil {
		return err
	}
	var o model.Order
	if err := s.db.Where("out_trade_no = ?", outTradeNo).First(&o).Error; err == nil {
		s.alertOrderPaid(&o)
	}
	return nil
}

// ListPaymentMethods returns every registered payment platform with its
// availability, for the user-facing payment-method picker.
func (s *OrderService) ListPaymentMethods() []payment.ChannelInfo {
	return s.payments.List()
}

// markPaid flips the pending order identified by outTradeNo to paid
// (idempotently) and applies its purchase effect inside a single transaction.
func (s *OrderService) markPaid(outTradeNo, tradeNo, platform string) error {
	now := time.Now()
	return s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&model.Order{}).
			Where("out_trade_no = ? AND status = ?", outTradeNo, model.OrderStatusPending).
			Updates(map[string]any{
				"status":   model.OrderStatusPaid,
				"trade_no": tradeNo,
				"platform": platform,
				"paid_at":  &now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}

		var order model.Order
		if err := tx.Where("out_trade_no = ?", outTradeNo).First(&order).Error; err != nil {
			return err
		}
		return applyOrderEffect(tx, &order)
	})
}

// PayMine regenerates a payment URL for the owner's pending order.
func (s *OrderService) PayMine(id, userID string) (*model.Order, *payment.PayDirective, error) {
	order, err := s.Get(id, userID)
	if err != nil {
		return nil, nil, err
	}
	if order.Status != model.OrderStatusPending {
		return nil, nil, ErrOrderNotPending
	}
	var subject string
	switch order.Kind {
	case model.OrderKindTraffic:
		pkg, err := s.trafficSvc.Get(order.TrafficPackageID)
		if err != nil {
			return nil, nil, err
		}
		subject, err = s.resolvePaymentSubject(model.OrderKindTraffic, pkg.Name, "", order.Amount, pkg.DisplayName)
		if err != nil {
			return nil, nil, err
		}
	default:
		plan, perr := s.planSvc.Get(order.PlanID)
		if perr != nil {
			return nil, nil, perr
		}
		plan, err := s.planSvc.Get(order.PlanID)
		if err != nil {
			return nil, nil, err
		}
		subject, err = s.resolvePaymentSubject(model.OrderKindPlan, plan.Name, order.Period, order.Amount, plan.DisplayName)
		if err != nil {
			return nil, nil, err
		}
	}
	prov, err := s.payments.Get(order.Platform)
	if err != nil {
		return nil, nil, err
	}
	directive, err := prov.PayURL(order, subject)
	if err != nil {
		return nil, nil, err
	}
	return order, directive, nil
}
