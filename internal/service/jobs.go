package service

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/vgate-project/vgate-manager/internal/scheduler"
	"github.com/vgate-project/vgate-manager/internal/wire"
	"gorm.io/gorm"
)

func RegisterJobs(j *scheduler.Scheduler, db *gorm.DB, cfg *SystemConfigService, server *ServerService, tg *TelegramService, reminders *ReminderService) {
	daily := func(now time.Time) time.Time {
		t := now.In(cfg.Location())
		at := time.Date(t.Year(), t.Month(), t.Day(), 3, 0, 0, 0, t.Location())
		if !at.After(t) {
			return at.AddDate(0, 0, 1)
		}
		return at
	}

	j.Register(scheduler.Job{
		Name: "order.close_expired", Schedule: "Every minute",
		Immediate: true,
		Next:      scheduler.Every(time.Minute), Timeout: 30 * time.Second,
		Run: func(ctx context.Context) error {
			_, err := (&OrderService{db: db.WithContext(ctx)}).CloseExpired()
			return err
		},
	})

	j.Register(scheduler.Job{
		Name: "stats.cleanup", Schedule: "03:00 in quota timezone",
		Immediate: true, Persistent: true, Calendar: true,
		Next: daily, Timeout: 10 * time.Minute,
		Run: func(ctx context.Context) error {
			if scheduler.IsEvent(ctx) {
				return nil
			}
			tx := db.WithContext(ctx)
			if err := NewStatsService(tx).DeleteOldHourlyStats(); err != nil {
				return err
			}
			return tx.Where("started < ?", time.Now().AddDate(0, 0, -30)).Delete(&scheduler.Run{}).Error
		},
	})

	j.Register(scheduler.Job{
		Name: "quota.reset", Schedule: "Monthly in quota timezone",
		Immediate: true, Persistent: true, Calendar: true,
		Next: cfg.NextQuotaReset, Timeout: 5 * time.Minute,
		Run: func(ctx context.Context) error {
			_, _, err := NewUserService(db.WithContext(ctx), cfg).ResetMonthlyQuotasIfDue(time.Now())
			return err
		},
	})

	j.Register(scheduler.Job{
		Name: "telegram.reconcile", Schedule: "On change + every 5 min",
		Immediate: true,
		Next:      scheduler.Every(5 * time.Minute), Timeout: time.Minute,
		Run: func(ctx context.Context) error { return tg.reconcile() },
	})

	j.Register(scheduler.Job{
		Name: "node.monitor", Schedule: "Every minute",
		Immediate: true,
		Next:      scheduler.Every(time.Minute), Timeout: time.Minute,
		Run: tg.monitorNodes,
	})

	j.Register(scheduler.Job{
		Name: "traffic.reminder", Schedule: "Hourly", Persistent: true,
		Next: scheduler.Every(time.Hour), Timeout: 30 * time.Minute,
		Run: func(ctx context.Context) error { return reminders.check(ctx, time.Now()) },
	})
	var mu sync.Mutex
	pending := map[string]bool{}
	server.configureBilling(cfg, func(rows []wire.UserTraffic) {
		if v, _ := cfg.Get(CfgKeyTelegramEnabled); v != "true" {
			return
		}
		if v, _ := cfg.Get(CfgKeyAlertTrafficExceeded); v != "true" {
			return
		}
		mu.Lock()
		for _, r := range rows {
			pending[strings.ToLower(strings.TrimSpace(r.Email))] = true
		}
		mu.Unlock()
		j.Notify("traffic.alert")
	})

	j.Register(scheduler.Job{
		Name: "traffic.alert", Schedule: "On report + every 15 min",
		Next: scheduler.Every(15 * time.Minute), KeepEventSchedule: true, Timeout: 10 * time.Minute,
		Run: func(ctx context.Context) error {
			mu.Lock()
			batch := pending
			pending = map[string]bool{}
			mu.Unlock()
			if !scheduler.IsEvent(ctx) {
				return tg.monitorTraffic(ctx, nil)
			}
			emails := make([]string, 0, len(batch))
			for email := range batch {
				emails = append(emails, email)
			}
			for len(emails) > 0 {
				n := min(500, len(emails))
				if err := tg.monitorTraffic(ctx, emails[:n]); err != nil {
					return err
				}
				emails = emails[n:]
			}
			return nil
		},
	})
	cfg.OnChange(func(values map[string]string) {
		var telegram, quota, zone bool
		for key := range values {
			telegram = telegram || strings.HasPrefix(key, "telegram.")
			quota = quota || key == CfgKeyQuotaResetDay
			zone = zone || key == CfgKeyQuotaResetTimezone
		}
		if telegram {
			j.Notify("telegram.reconcile")
		}
		if quota || zone {
			j.Notify("quota.reset")
		}
		if zone {
			j.Notify("stats.cleanup")
		}
	})
}
