package service

import (
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/payment"
)

const (
	// orderTimeout is how long an order stays payable before the cron closes it.
	orderTimeout = 30 * time.Minute
)

var (
	// ErrPendingOrderExists is returned when Create would leave a user with
	// more than one open (pending) order.
	ErrPendingOrderExists = errors.New("a pending order already exists")
	// ErrOrderNotPending is returned when CloseMine/PayMine is called on an
	// order that is not in the pending state.
	ErrOrderNotPending = errors.New("order is not pending")
	// ErrInvalidOrderKind is returned when Create is given an unknown kind.
	ErrInvalidOrderKind = errors.New("unknown order kind")
	// ErrEmailNotVerified is returned when a self-service purchase is attempted
	// by an account that has not yet verified its email. Admins placing orders
	// on a user's behalf are exempt.
	ErrEmailNotVerified = errors.New("email not verified")
	// ErrNoActivePlan is returned when a traffic-package purchase is attempted
	// by a user with no active plan. Traffic packages are add-ons that require
	// a current plan; they cannot be bought standalone.
	ErrNoActivePlan = errors.New("a traffic package requires an active plan")
)

// CreateOrderParams describes what a user wants to buy.
type CreateOrderParams struct {
	Kind             string // model.OrderKindPlan | model.OrderKindTraffic
	PlanID           string // required when Kind=plan
	PlanPriceID      string // required when Kind=plan
	TrafficPackageID string // required when Kind=traffic
	Platform         string // optional: payment gateway; defaults to alipay
}

// ChangePlanResult is returned by ChangePlan and describes what happened:
// whether the switch is immediate, how much of the old plan was credited to
// the wallet, and the net charge. For an immediate switch an Order (and
// possibly a PayURL) is returned just like Create.
type ChangePlanResult struct {
	Order          *model.Order `json:"order,omitempty"`
	PayURL         string       `json:"pay_url"`
	PayMode        string       `json:"pay_mode"` // "redirect" | "qr" | "" when already paid
	Paid           bool         `json:"paid"`     // true when fully covered by wallet
	CreditCents    int64        `json:"credit_cents"`
	NetChargeCents int64        `json:"net_charge_cents"` // plan price (difference for upgrades)
	Immediate      bool         `json:"immediate"`
	// Wallet fields: amount of the net charge covered by the wallet and the
	// balance remaining after the debit. Populated whenever the wallet is used
	// (0 for a pure gateway payment).
	WalletUsedCents      int64 `json:"wallet_used_cents"`
	WalletRemainingCents int64 `json:"wallet_remaining_cents"`
}

// OrderService handles plan/traffic purchases, payment-url generation,
// async notify reconciliation, plan changes with proration, and expired-order
// cleanup.
type OrderService struct {
	db          *gorm.DB
	sys         *SystemConfigService
	planSvc     *PlanService
	trafficSvc  *TrafficPackageService
	payments    *payment.Registry
	balanceSvc  *BalanceService
	telegramSvc *TelegramService
}

func NewOrderService(db *gorm.DB, sys *SystemConfigService, payments *payment.Registry, balanceSvc *BalanceService) *OrderService {
	return &OrderService{
		db:         db,
		sys:        sys,
		planSvc:    NewPlanService(db),
		trafficSvc: NewTrafficPackageService(db),
		payments:   payments,
		balanceSvc: balanceSvc,
	}
}

// DB exposes the underlying handle so handlers can perform ownership checks
// before delegating to service methods.
func (s *OrderService) DB() *gorm.DB { return s.db }

// Payments exposes the provider registry so handlers can reach a provider for
// channel-specific verification (e.g. Apple IAP transaction validation).
func (s *OrderService) Payments() *payment.Registry { return s.payments }

// SetTelegramService wires the Telegram bot service so a paid order can emit
// an admin alert (when the admin enabled the order_paid alert).
func (s *OrderService) SetTelegramService(svc *TelegramService) {
	s.telegramSvc = svc
}
