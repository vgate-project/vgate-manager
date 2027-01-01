package service

import (
	"fmt"
	"strings"

	"github.com/vgate-project/vgate-manager/internal/model"
)

// alertOrderPaid emits the admin "order paid" alert outside the transaction.
func (s *OrderService) alertOrderPaid(order *model.Order) {
	if s.telegramSvc == nil {
		return
	}
	s.telegramSvc.NotifyAdminEvent(CfgKeyAlertOrderPaid, s.formatOrderPaidAlert(order))
}

// formatOrderPaidAlert renders the admin order-paid card. Amount is stored in
// cents (like everywhere else in the payment stack) and rendered as yuan so an
// admin never misreads "1500" as ¥1500. Product lookups are best-effort: a
// deleted plan/package degrades to the raw kind instead of blocking the alert.
func (s *OrderService) formatOrderPaidAlert(order *model.Order) string {
	userLabel := order.UserID
	var u model.User
	if err := s.db.First(&u, "id = ?", order.UserID).Error; err == nil && u.Email != "" {
		userLabel = u.Email
	}
	var b strings.Builder
	b.WriteString("💰 Order Paid\n")
	fmt.Fprintf(&b, "User: %s\n", userLabel)
	fmt.Fprintf(&b, "Item: %s\n", s.orderItemLabel(order))
	fmt.Fprintf(&b, "Amount: ¥%.2f\n", float64(order.Amount)/100.0)
	fmt.Fprintf(&b, "Gateway: %s", order.Platform)
	if order.TradeNo != "" {
		fmt.Fprintf(&b, "\nTrade No: %s", order.TradeNo)
	}
	return b.String()
}

// orderItemLabel names what was purchased: a plan with its billing period and
// duration, or a traffic add-on package. Falls back to the raw kind when the
// product row cannot be resolved.
func (s *OrderService) orderItemLabel(order *model.Order) string {
	switch order.Kind {
	case model.OrderKindPlan:
		var p model.Plan
		if err := s.db.First(&p, "id = ?", order.PlanID).Error; err == nil && p.Name != "" {
			if label := periodLabel(order.Period); label != "" && order.DurationDays > 0 {
				return fmt.Sprintf("%s %s (%d days)", p.Name, label, order.DurationDays)
			}
			return p.Name
		}
	case model.OrderKindTraffic:
		var tp model.TrafficPackage
		if err := s.db.First(&tp, "id = ?", order.TrafficPackageID).Error; err == nil && tp.Name != "" {
			return fmt.Sprintf("%s (traffic add-on)", tp.Name)
		}
	}
	return order.Kind
}

// periodLabel renders a billing-period code in human form; "" when unknown.
func periodLabel(period string) string {
	switch period {
	case model.PlanPeriodMonth:
		return "Monthly"
	case model.PlanPeriodQuarter:
		return "Quarterly"
	case model.PlanPeriodHalfYear:
		return "Semi-Annual"
	case model.PlanPeriodYear:
		return "Yearly"
	default:
		return ""
	}
}
