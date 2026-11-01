package service

import (
	"errors"
	"strconv"
	"time"

	// Embed the timezone database so time.LoadLocation works in any
	// environment (the alpine release image ships no system tzdata).
	_ "time/tzdata"

	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// quotaResetDay reads quota.reset_day, clamped to 1-28 (every month contains
// such a day). A missing, invalid, or out-of-range value falls back to 1 with
// a warning so a bad edit can never silently disable the monthly reset.
func quotaResetDay(sysCfg *SystemConfigService) int {
	const fallback = 1
	if sysCfg == nil {
		return fallback
	}
	v, err := sysCfg.Get(CfgKeyQuotaResetDay)
	if err != nil {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 28 {
		log.Warnf("invalid %s=%q, falling back to %d", CfgKeyQuotaResetDay, v, fallback)
		return fallback
	}
	return n
}

// defaultQuotaResetTimezone is the fallback quotaResetLocation uses; it must
// stay in sync with the quota.reset_timezone entry in defaultConfigRows.
const defaultQuotaResetTimezone = "Asia/Shanghai"

// quotaResetLocation loads quota.reset_timezone. A missing or empty value
// falls back to the documented default (defaultQuotaResetTimezone, the same
// value defaultConfigRows seeds: a not-yet-seeded database must already
// behave like the seeded one); an unloadable name falls back to that same
// default with a warning.
func quotaResetLocation(sysCfg *SystemConfigService) *time.Location {
	fallback, err := time.LoadLocation(defaultQuotaResetTimezone)
	if err != nil {
		fallback = time.UTC
	}
	if sysCfg == nil {
		return fallback
	}
	v, err := sysCfg.Get(CfgKeyQuotaResetTimezone)
	if err != nil || v == "" {
		return fallback
	}
	loc, err := time.LoadLocation(v)
	if err != nil {
		log.Warnf("invalid %s=%q, falling back to %s", CfgKeyQuotaResetTimezone, v, fallback)
		return fallback
	}
	return loc
}

// nextResetMoment returns the first reset moment strictly after `after`: the
// reset day at 00:00 in loc. The day is always 1-28, so every month contains
// the moment and time.Date never normalizes across a month boundary.
func nextResetMoment(after time.Time, day int, loc *time.Location) time.Time {
	local := after.In(loc)
	candidate := time.Date(local.Year(), local.Month(), day, 0, 0, 0, 0, loc)
	if candidate.After(after) {
		return candidate
	}
	return time.Date(local.Year(), local.Month()+1, day, 0, 0, 0, 0, loc)
}

// ResetMonthlyQuotasIfDue renews the monthly quota window when now has passed
// the next scheduled reset moment (reset_day at 00:00 in quota.reset_timezone).
// Scheduling is anchored to the persisted high-water mark quota.last_reset_at
// rather than to process start time, so the reset lands on the configured
// moment regardless of restarts, restarts never double-reset, and a process
// that was down at the scheduled moment catches up on the next call. Callers
// poll hourly; only this single-instance loop advances the watermark.
func (s *UserService) ResetMonthlyQuotasIfDue(now time.Time) (n int64, ran bool, err error) {
	if s.sysCfg == nil {
		log.Warn("quota reset: system config unavailable, skipping")
		return 0, false, nil
	}
	day := quotaResetDay(s.sysCfg)
	loc := quotaResetLocation(s.sysCfg)

	wmStr, getErr := s.sysCfg.Get(CfgKeyQuotaLastResetAt)
	if getErr != nil && !errors.Is(getErr, gorm.ErrRecordNotFound) {
		return 0, false, getErr
	}
	watermark, parseErr := time.Parse(time.RFC3339, wmStr)
	if getErr != nil || parseErr != nil {
		// No usable watermark (first ever run, or a corrupted value): seed it
		// with now WITHOUT resetting, so an upgrade mid-period never wipes
		// current-window usage. The first reset then happens at the first
		// scheduled moment after this point.
		if err := s.sysCfg.SetAll(map[string]string{
			CfgKeyQuotaLastResetAt: now.Format(time.RFC3339),
		}); err != nil {
			return 0, false, err
		}
		if parseErr != nil && getErr == nil {
			log.Warnf("quota reset: unparseable %s=%q, reseeded watermark at %s",
				CfgKeyQuotaLastResetAt, wmStr, now.Format(time.RFC3339))
		} else {
			log.Infof("quota reset: watermark initialized at %s", now.Format(time.RFC3339))
		}
		return 0, false, nil
	}

	next := nextResetMoment(watermark, day, loc)
	if now.Before(next) {
		return 0, false, nil
	}
	// Catch-up: if several scheduled moments elapsed while the process was
	// down, the current period still needs exactly one reset, so fast-forward
	// the watermark target to the latest moment that has already passed.
	for {
		following := nextResetMoment(next, day, loc)
		if following.After(now) {
			break
		}
		next = following
	}

	n, err = s.ResetDueQuotas()
	if err != nil {
		// Watermark untouched: the next poll retries the same moment.
		return 0, false, err
	}
	// Record the scheduled moment (not now) so the cadence stays aligned to
	// wall-clock even after a late catch-up run.
	if err := s.sysCfg.SetAll(map[string]string{
		CfgKeyQuotaLastResetAt: next.Format(time.RFC3339),
	}); err != nil {
		log.Errorf("quota reset: advancing watermark: %v", err)
	}
	log.Infof("reset monthly quota for %d users (scheduled %s, day %d, %s)",
		n, next.Format(time.RFC3339), day, loc)
	return n, true, nil
}
