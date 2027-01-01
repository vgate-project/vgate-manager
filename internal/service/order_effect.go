package service

import (
	"time"

	"gorm.io/gorm"

	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/util"
)

// defaultBase returns the time a new plan period should start from for a
// normal purchase/renewal: the later of now and the existing expiry (so the
// new period stacks onto the old one).
func defaultBase(user *model.User) time.Time {
	now := time.Now()
	if user.ExpireAt != nil && user.ExpireAt.After(now) {
		return *user.ExpireAt
	}
	return now
}

// applyOrderEffect loads the purchased product for the order and applies its
// entitlement effect. It is the single source of truth shared by markPaid,
// AdminUpdateStatus, and the wallet-paid path in createFor.
func applyOrderEffect(tx *gorm.DB, order *model.Order) error {
	var user model.User
	if err := tx.Where("id = ?", order.UserID).First(&user).Error; err != nil {
		return err
	}
	switch order.Kind {
	case model.OrderKindTraffic:
		var pkg model.TrafficPackage
		if err := tx.Where("id = ?", order.TrafficPackageID).First(&pkg).Error; err != nil {
			return err
		}
		return applyTrafficEffect(tx, &user, &pkg)
	default: // plan
		var plan model.Plan
		if err := tx.Where("id = ?", order.PlanID).First(&plan).Error; err != nil {
			return err
		}
		paidCents := order.PlanPriceCents
		if paidCents <= 0 {
			// Legacy order created before PlanPriceCents was snapshotted:
			// fall back to looking up the PlanPrice row.
			var price model.PlanPrice
			if err := tx.Where("id = ?", order.PlanPriceID).First(&price).Error; err != nil {
				return err
			}
			paidCents = price.Price
		}
		base := defaultBase(&user)
		if !order.ExtendFromOldExpiry {
			base = time.Now()
		}
		return applyPlanEffect(tx, &user, &plan, order.DurationDays, paidCents, base)
	}
}

// applyPlanEffect applies a plan to the user. paidCents is the gross price of
// the entitlement (used for later proration); base is the start of the new
// period (now for an upgrade that bought out the old period, otherwise the
// existing expiry). It is called inside a transaction.
//
// It uses a targeted column update (not Save) so it never clobbers columns the
// caller may have just mutated in the same transaction — notably balance_cents,
// which a wallet debit has already written.
func applyPlanEffect(tx *gorm.DB, user *model.User, plan *model.Plan, durationDays int, paidCents int64, base time.Time) error {
	// A plan purchase / renewal starts a new base-plan window: zero only the
	// base usage and keep any traffic already charged to packages / redemption
	// grants (package_used_bytes). A first-time purchase has package_used_bytes
	// = 0, so this is a no-op and behaves as before.
	newUp, newDown := packagePreservingReset(user.UpTotal, user.DownTotal, user.PackageUsedBytes)
	return tx.Model(user).Updates(map[string]any{
		"expire_at":                  new(base.AddDate(0, 0, durationDays)),
		"quota_bytes":                plan.QuotaBytes,
		"up_total":                   newUp,
		"down_total":                 newDown,
		"level":                      plan.Level,
		"speed_limit_up_bps":         plan.SpeedLimitUpBps,
		"speed_limit_down_bps":       plan.SpeedLimitDownBps,
		"current_product_id":         plan.ID,
		"current_plan_paid_cents":    paidCents,
		"current_plan_duration_days": durationDays,
	}).Error
}

// applyTrafficEffect adds the package's quota as a permanent tracked bonus on
// top of the user's current plan. It deliberately does NOT touch
// CurrentProductID or QuotaResetEnabled: a traffic package is an add-on,
// not a standalone product, so the plan remains the current product and
// change-plan keeps working. The bonus grant is permanent — it lives on the
// user's traffic_quota_bytes until the user is deleted — and package_used_bytes
// tracks the portion of traffic charged to it.
func applyTrafficEffect(tx *gorm.DB, user *model.User, pkg *model.TrafficPackage) error {
	user.TrafficQuotaBytes += pkg.QuotaBytes
	if err := tx.Save(user).Error; err != nil {
		return err
	}
	grant := &model.TrafficGrant{
		ID:         util.NewNodeID(),
		UserID:     user.ID,
		Source:     model.GrantSourceTrafficPackage,
		SourceID:   pkg.ID,
		Name:       pkg.Name,
		QuotaBytes: pkg.QuotaBytes,
		GrantedAt:  time.Now(),
	}
	return tx.Create(grant).Error
}
