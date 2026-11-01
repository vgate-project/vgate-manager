package service

import (
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/vgate-project/vgate-manager/internal/model"
)

// cst is Asia/Shanghai as a fixed offset; quotaResetLocation resolves the real
// zone through the embedded tzdata database, but the date arithmetic here only
// needs a deterministic +08:00.
var cst = time.FixedZone("CST", 8*3600)

func mustShanghai(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	return loc
}

func seedWatermark(t *testing.T, svc *SystemConfigService, tm time.Time) {
	t.Helper()
	seedReminder(t, svc, map[string]string{CfgKeyQuotaLastResetAt: tm.Format(time.RFC3339)})
}

func getWatermark(t *testing.T, svc *SystemConfigService) time.Time {
	t.Helper()
	v, err := svc.Get(CfgKeyQuotaLastResetAt)
	if err != nil {
		t.Fatalf("read watermark: %v", err)
	}
	tm, err := time.Parse(time.RFC3339, v)
	if err != nil {
		t.Fatalf("parse watermark %q: %v", v, err)
	}
	return tm
}

// resetFixture returns an in-memory DB, its config service, and one user
// eligible for the monthly reset with non-zero usage. The reset schedule is
// seeded explicitly (day 1, Asia/Shanghai) so the tests do not depend on the
// defaultConfigRows values.
func resetFixture(t *testing.T) (*gorm.DB, *SystemConfigService, *model.User) {
	t.Helper()
	db, cfgSvc := reminderDB(t)
	seedReminder(t, cfgSvc, map[string]string{
		CfgKeyQuotaResetDay:      "1",
		CfgKeyQuotaResetTimezone: "Asia/Shanghai",
	})
	u := &model.User{ID: "u1", Credential: "c1", Email: "reset@example.com", SubToken: "s1",
		QuotaBytes: 100, QuotaResetEnabled: true, UpTotal: 30, DownTotal: 40}
	mustCreateUser(t, db, u)
	return db, cfgSvc, u
}

func reloadUser(t *testing.T, db *gorm.DB, id string) model.User {
	t.Helper()
	var u model.User
	if err := db.Where("id = ?", id).First(&u).Error; err != nil {
		t.Fatalf("reload user: %v", err)
	}
	return u
}

func TestQuotaResetConfigHelpers(t *testing.T) {
	_, cfgSvc := reminderDB(t)
	shanghai := mustShanghai(t)

	// Missing keys fall back to the documented defaults (day 1, and the
	// timezone default from defaultConfigRows), matching a not-yet-seeded
	// database. No panic.
	if got := quotaResetDay(cfgSvc); got != 1 {
		t.Errorf("quotaResetDay(missing) = %d, want 1", got)
	}
	if got := quotaResetLocation(cfgSvc); got.String() != shanghai.String() {
		t.Errorf("quotaResetLocation(missing) = %v, want %v (documented default)", got, shanghai)
	}

	// Valid values round-trip.
	seedReminder(t, cfgSvc, map[string]string{
		CfgKeyQuotaResetDay:      "15",
		CfgKeyQuotaResetTimezone: "UTC",
	})
	if got := quotaResetDay(cfgSvc); got != 15 {
		t.Errorf("quotaResetDay = %d, want 15", got)
	}
	if got := quotaResetLocation(cfgSvc); got != time.UTC {
		t.Errorf("quotaResetLocation = %v, want UTC", got)
	}

	// Invalid values fall back to the same defaults.
	seedReminder(t, cfgSvc, map[string]string{
		CfgKeyQuotaResetDay:      "0",
		CfgKeyQuotaResetTimezone: "Bogus/Zone",
	})
	if got := quotaResetDay(cfgSvc); got != 1 {
		t.Errorf("quotaResetDay(invalid) = %d, want 1", got)
	}
	if got := quotaResetLocation(cfgSvc); got.String() != shanghai.String() {
		t.Errorf("quotaResetLocation(invalid) = %v, want %v (documented default)", got, shanghai)
	}

	// nil config service (UserService built without one) → defaults, no panic.
	if got := quotaResetDay(nil); got != 1 {
		t.Errorf("quotaResetDay(nil) = %d, want 1", got)
	}
	if got := quotaResetLocation(nil); got.String() != shanghai.String() {
		t.Errorf("quotaResetLocation(nil) = %v, want %v", got, shanghai)
	}
}

func TestNextResetMoment(t *testing.T) {
	// Mid-month → first of next month.
	got := nextResetMoment(time.Date(2026, 10, 15, 12, 0, 0, 0, cst), 1, cst)
	if want := time.Date(2026, 11, 1, 0, 0, 0, 0, cst); !got.Equal(want) {
		t.Errorf("nextResetMoment(Oct15, 1) = %v, want %v", got, want)
	}
	// Exactly on the moment → strictly later means next month.
	got = nextResetMoment(time.Date(2026, 11, 1, 0, 0, 0, 0, cst), 1, cst)
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, cst); !got.Equal(want) {
		t.Errorf("nextResetMoment(Nov1 00:00, 1) = %v, want %v", got, want)
	}
	// Just after the moment → next month.
	got = nextResetMoment(time.Date(2026, 11, 1, 0, 0, 1, 0, cst), 1, cst)
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, cst); !got.Equal(want) {
		t.Errorf("nextResetMoment(Nov1 00:00:01, 1) = %v, want %v", got, want)
	}
	// Day 28 later this month.
	got = nextResetMoment(time.Date(2026, 10, 15, 12, 0, 0, 0, cst), 28, cst)
	if want := time.Date(2026, 10, 28, 0, 0, 0, 0, cst); !got.Equal(want) {
		t.Errorf("nextResetMoment(Oct15, 28) = %v, want %v", got, want)
	}
	// Year rollover.
	got = nextResetMoment(time.Date(2026, 12, 20, 12, 0, 0, 0, cst), 1, cst)
	if want := time.Date(2027, 1, 1, 0, 0, 0, 0, cst); !got.Equal(want) {
		t.Errorf("nextResetMoment(Dec20, 1) = %v, want %v", got, want)
	}
	// An instant one second past midnight CST is already Nov 1 there, so the
	// day-1 CST moment has just passed and the next one is Dec 1 — even though
	// the UTC calendar still says October 31.
	got = nextResetMoment(time.Date(2026, 10, 31, 16, 0, 1, 0, time.UTC), 1, cst)
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, cst); !got.Equal(want) {
		t.Errorf("nextResetMoment(Oct31 16:00:01Z, 1, CST) = %v, want %v", got, want)
	}
}

func TestResetMonthlyQuotasIfDueSeedsWatermarkWithoutResetting(t *testing.T) {
	db, cfgSvc, u := resetFixture(t)
	svc := NewUserService(db, cfgSvc)

	// No watermark yet and the first scheduled moment has already passed:
	// the first call must seed now and NOT reset (upgrade safety).
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	if n, ran, err := svc.ResetMonthlyQuotasIfDue(now); err != nil {
		t.Fatal(err)
	} else if n != 0 || ran {
		t.Fatalf("first call = (%d, %v), want (0, false): must seed without resetting", n, ran)
	}
	if got := getWatermark(t, cfgSvc); !got.Equal(now) {
		t.Errorf("watermark = %v, want %v", got, now)
	}
	after := reloadUser(t, db, u.ID)
	if after.UpTotal != 30 || after.DownTotal != 40 {
		t.Errorf("usage = %d/%d, want untouched 30/40", after.UpTotal, after.DownTotal)
	}

	// A later call stays a no-op until the next scheduled moment after the
	// seeded baseline (Dec 1 00:00 CST).
	n, ran, err := svc.ResetMonthlyQuotasIfDue(time.Date(2026, 11, 30, 23, 0, 0, 0, cst))
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 || ran {
		t.Errorf("call after seeding = (%d, %v), want (0, false)", n, ran)
	}
}

func TestResetMonthlyQuotasIfDueNotYetDue(t *testing.T) {
	db, cfgSvc, u := resetFixture(t)
	svc := NewUserService(db, cfgSvc)
	seedWatermark(t, cfgSvc, time.Date(2026, 10, 1, 0, 0, 0, 0, cst))

	n, ran, err := svc.ResetMonthlyQuotasIfDue(time.Date(2026, 10, 15, 12, 0, 0, 0, cst))
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 || ran {
		t.Fatalf("= (%d, %v), want (0, false): mid-period must not reset", n, ran)
	}
	after := reloadUser(t, db, u.ID)
	if after.UpTotal != 30 || after.DownTotal != 40 {
		t.Errorf("usage = %d/%d, want untouched 30/40", after.UpTotal, after.DownTotal)
	}
}

func TestResetMonthlyQuotasIfDueResetsAndIsIdempotent(t *testing.T) {
	db, cfgSvc, _ := resetFixture(t)
	svc := NewUserService(db, cfgSvc)
	seedWatermark(t, cfgSvc, time.Date(2026, 10, 1, 0, 0, 0, 0, cst))

	// Half an hour past the Nov 1 moment (poll granularity is one hour).
	n, ran, err := svc.ResetMonthlyQuotasIfDue(time.Date(2026, 11, 1, 0, 30, 0, 0, cst))
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || !ran {
		t.Fatalf("= (%d, %v), want (1, true)", n, ran)
	}
	after := reloadUser(t, db, "u1")
	if after.UpTotal != 0 || after.DownTotal != 0 {
		t.Errorf("usage after reset = %d/%d, want 0/0", after.UpTotal, after.DownTotal)
	}
	// The watermark records the scheduled moment, not the late fire time.
	if got, want := getWatermark(t, cfgSvc), time.Date(2026, 11, 1, 0, 0, 0, 0, cst); !got.Equal(want) {
		t.Errorf("watermark = %v, want %v", got, want)
	}

	// Calling again with an unchanged clock must not reset a second time.
	if n, ran, err := svc.ResetMonthlyQuotasIfDue(time.Date(2026, 11, 1, 1, 30, 0, 0, cst)); err != nil {
		t.Fatal(err)
	} else if n != 0 || ran {
		t.Errorf("second call = (%d, %v), want (0, false)", n, ran)
	}

	// The next month fires again.
	if n, ran, err := svc.ResetMonthlyQuotasIfDue(time.Date(2026, 12, 1, 0, 5, 0, 0, cst)); err != nil {
		t.Fatal(err)
	} else if n != 1 || !ran {
		t.Errorf("next-month call = (%d, %v), want (1, true)", n, ran)
	}
	if got, want := getWatermark(t, cfgSvc), time.Date(2026, 12, 1, 0, 0, 0, 0, cst); !got.Equal(want) {
		t.Errorf("watermark = %v, want %v", got, want)
	}
}

func TestResetMonthlyQuotasIfDueCatchUpAfterDowntime(t *testing.T) {
	db, cfgSvc, _ := resetFixture(t)
	svc := NewUserService(db, cfgSvc)
	// The process was down across BOTH the Oct 1 and Nov 1 moments.
	seedWatermark(t, cfgSvc, time.Date(2026, 9, 1, 0, 0, 0, 0, cst))

	n, ran, err := svc.ResetMonthlyQuotasIfDue(time.Date(2026, 11, 3, 10, 0, 0, 0, cst))
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || !ran {
		t.Fatalf("= (%d, %v), want exactly one reset (1, true)", n, ran)
	}
	// Fast-forwarded to the latest elapsed moment, so the catch-up does not
	// repeat an hour later.
	if got, want := getWatermark(t, cfgSvc), time.Date(2026, 11, 1, 0, 0, 0, 0, cst); !got.Equal(want) {
		t.Errorf("watermark = %v, want %v (latest elapsed moment, not Oct 1)", got, want)
	}
	if n, ran, err := svc.ResetMonthlyQuotasIfDue(time.Date(2026, 11, 3, 11, 0, 0, 0, cst)); err != nil {
		t.Fatal(err)
	} else if n != 0 || ran {
		t.Errorf("follow-up call = (%d, %v), want (0, false)", n, ran)
	}
}

func TestResetMonthlyQuotasIfDueRespectsDayChange(t *testing.T) {
	db, cfgSvc, _ := resetFixture(t)
	svc := NewUserService(db, cfgSvc)
	// Last reset ran Nov 1; the admin then moved the day to the 15th.
	seedWatermark(t, cfgSvc, time.Date(2026, 11, 1, 0, 0, 0, 0, cst))
	seedReminder(t, cfgSvc, map[string]string{CfgKeyQuotaResetDay: "15"})

	// No retroactive trigger before the new moment.
	if n, ran, _ := svc.ResetMonthlyQuotasIfDue(time.Date(2026, 11, 10, 12, 0, 0, 0, cst)); n != 0 || ran {
		t.Fatalf("= (%d, %v), want (0, false): must not fire before the new day", n, ran)
	}
	// Fires on the first 15th after the watermark.
	if n, ran, err := svc.ResetMonthlyQuotasIfDue(time.Date(2026, 11, 16, 0, 10, 0, 0, cst)); err != nil || n != 1 || !ran {
		t.Fatalf("= (%d, %v, %v), want (1, true, nil)", n, ran, err)
	}
	if got, want := getWatermark(t, cfgSvc), time.Date(2026, 11, 15, 0, 0, 0, 0, cst); !got.Equal(want) {
		t.Errorf("watermark = %v, want %v", got, want)
	}
}

func TestResetMonthlyQuotasIfDueNilSysCfg(t *testing.T) {
	db, _ := reminderDB(t)
	// A UserService without a config service (as built in older tests) must
	// skip gracefully rather than panic.
	n, ran, err := NewUserService(db, nil).ResetMonthlyQuotasIfDue(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 || ran {
		t.Errorf("= (%d, %v), want (0, false)", n, ran)
	}
}
