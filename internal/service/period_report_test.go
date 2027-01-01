package service

import (
	"errors"
	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/wire"
	"testing"
	"time"
)

func TestPeriodReportRollbackLateRetryAndConcurrentReset(t *testing.T) {
	db := pkgTestDB(t)
	conn, _ := db.DB()
	conn.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&model.SystemConfig{}); err != nil {
		t.Fatal(err)
	}
	boundary := time.Date(2027, 1, 1, 0, 0, 0, 0, cst)
	now := boundary.Add(45 * time.Minute)
	db.NowFunc = func() time.Time { return now }
	cfg := NewSystemConfigService(db)
	prev := boundary.AddDate(0, -1, 0)
	seedWatermark(t, cfg, prev)
	mustCreateUser(t, db, &model.User{ID: "u", Credential: "c", Email: "a", SubToken: "s", QuotaBytes: 1000, QuotaResetEnabled: true, UpTotal: 300, PackageUsedBytes: 20})
	if err := db.Create(&model.TrafficGrant{ID: "p", UserID: "u", QuotaBytes: 30, UsedBytes: 20, GrantedAt: prev}).Error; err != nil {
		t.Fatal(err)
	}
	svc := NewServerService(db)
	svc.configureBilling(cfg, nil)
	if err := svc.ReportBatch("n", "bad", []wire.UserTraffic{{Email: "a", Up: -1}}); err == nil {
		t.Fatal("invalid delta accepted")
	}
	if !getWatermark(t, NewSystemConfigService(db)).Equal(prev) || !getWatermark(t, cfg).Equal(prev) || reloadUser(t, db, "u").UpTotal != 300 {
		t.Fatal("failed report committed a reset")
	}
	rows := []wire.UserTraffic{{Email: "a", Up: 17, Minute: boundary.Unix() / 60}, {Email: "a", Up: 80, Minute: boundary.Unix()/60 - 1}}
	done := make(chan error, 12)
	for i := 0; i < 6; i++ {
		go func() { done <- svc.ReportBatch("n", "same", rows) }()
		go func() { _, _, err := NewUserService(db, cfg).ResetMonthlyQuotasIfDue(now); done <- err }()
	}
	for i := 0; i < 12; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if !getWatermark(t, cfg).Equal(boundary) {
		t.Fatal("bad watermark")
	}
	assertUserCols(t, db, "u", map[string]int64{"up_total": 47, "package_used_bytes": 30})
	assertGrantUsed(t, db, "p", 30)
	if err := svc.ReportTraffic("n", []wire.UserTraffic{{Email: "a", Down: 3}}); err != nil {
		t.Fatal(err)
	}
	assertUserCols(t, db, "u", map[string]int64{"up_total": 47, "down_total": 3})
	var stats []model.TrafficHourlyStat
	if err := db.Order("hour").Find(&stats).Error; err != nil || len(stats) != 2 || stats[0].UpTotal != 80 || stats[1].UpTotal != 17 {
		t.Fatal(stats, err)
	}
}

type unavailableTG struct{ failed bool }

func (f unavailableTG) NotifyUser(string, string) (bool, error) {
	if f.failed {
		return false, errors.New("offline")
	}
	return false, nil
}
func TestReminderOnlyStampsDelivery(t *testing.T) {
	db, cfg, u := resetFixture(t)
	seedReminder(t, cfg, map[string]string{CfgKeyReminderEnabled: "true", CfgKeyReminderPct: "10"})
	if err := db.Model(u).Updates(map[string]any{"telegram_id": 12, "reminder_channel": "telegram"}).Error; err != nil {
		t.Fatal(err)
	}
	r := NewReminderService(db, cfg)
	for _, failed := range []bool{false, true} {
		r.SetTelegramService(unavailableTG{failed})
		if err := r.CheckAndSend(time.Now()); (err != nil) != failed {
			t.Fatal(err)
		}
		if reloadUser(t, db, u.ID).LastTrafficReminderAt != nil {
			t.Fatal("cooldown without delivery")
		}
	}
}

func TestCleanupMultipleBatches(t *testing.T) {
	db := pkgTestDB(t)
	var reports []model.TrafficReport
	var stats []model.TrafficHourlyStat
	for i := 0; i < 505; i++ {
		at := time.Now().UTC().Add(-hourlyStatRetention - time.Duration(i+2)*time.Hour).Truncate(time.Hour)
		if i == 504 {
			at = time.Now().UTC().Truncate(time.Hour)
		}
		reports = append(reports, model.TrafficReport{NodeID: "n", ReportID: at.String(), CreatedAt: at})
		stats = append(stats, model.TrafficHourlyStat{UserID: "u", NodeID: "n", Hour: at})
	}
	if err := db.CreateInBatches(reports, 50).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.CreateInBatches(stats, 50).Error; err != nil {
		t.Fatal(err)
	}
	if err := NewStatsService(db).DeleteOldHourlyStats(); err != nil {
		t.Fatal(err)
	}
	for _, table := range []any{&model.TrafficReport{}, &model.TrafficHourlyStat{}} {
		var n int64
		if err := db.Model(table).Count(&n).Error; err != nil || n != 1 {
			t.Fatal(table, n, err)
		}
	}
}
