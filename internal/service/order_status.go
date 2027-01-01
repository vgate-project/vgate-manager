package service

import (
	"time"

	"gorm.io/gorm"

	"github.com/vgate-project/vgate-manager/internal/model"
)

// CloseMine lets the owner close their own pending order.
func (s *OrderService) CloseMine(id, userID string) error {
	order, err := s.Get(id, userID)
	if err != nil {
		return err
	}
	if order.Status != model.OrderStatusPending {
		return ErrOrderNotPending
	}
	return s.db.Model(&model.Order{}).
		Where("id = ?", id).
		Update("status", model.OrderStatusClosed).Error
}

// AdminUpdateStatus lets an admin manually set an order's status. Only a
// pending order can be changed:
//   - to "paid":   applies the purchase effect (as a gateway notify would) and
//     stamps paid_at + a manual trade_no for audit.
//   - to "closed": cancels the order with no entitlement effect.
func (s *OrderService) AdminUpdateStatus(id, status, adminID string) (*model.Order, error) {
	now := time.Now()
	var updated model.Order
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&updated, "id = ?", id).Error; err != nil {
			return err
		}
		if updated.Status != model.OrderStatusPending {
			return ErrOrderNotPending
		}
		if status == model.OrderStatusClosed {
			if err := tx.Model(&updated).
				Where("id = ?", id).
				Update("status", model.OrderStatusClosed).Error; err != nil {
				return err
			}
			updated.Status = model.OrderStatusClosed
			return nil
		}

		res := tx.Model(&model.Order{}).
			Where("id = ? AND status = ?", id, model.OrderStatusPending).
			Updates(map[string]any{
				"status":   model.OrderStatusPaid,
				"trade_no": "manual:" + adminID,
				"platform": model.OrderPlatformManual,
				"paid_at":  &now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrOrderNotPending
		}

		var order model.Order
		if err := tx.Where("id = ?", id).First(&order).Error; err != nil {
			return err
		}
		if err := applyOrderEffect(tx, &order); err != nil {
			return err
		}
		updated.Status = model.OrderStatusPaid
		updated.TradeNo = "manual:" + adminID
		updated.Platform = model.OrderPlatformManual
		updated.PaidAt = &now
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.alertOrderPaid(&updated)
	return &updated, nil
}

// CloseExpired flips timed-out pending orders to closed. It never applies the
// plan effect, so re-running is safe.
func (s *OrderService) CloseExpired() (int64, error) {
	res := s.db.Model(&model.Order{}).
		Where("status = ? AND expired_at IS NOT NULL AND expired_at < ?", model.OrderStatusPending, time.Now()).
		Update("status", model.OrderStatusClosed)
	return res.RowsAffected, res.Error
}
