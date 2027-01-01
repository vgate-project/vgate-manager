package service

import (
	"errors"
	"strconv"
	"sync"
	"time"

	// Embed the timezone database so time.LoadLocation works in any
	// environment (the alpine release image ships no system tzdata).
	_ "time/tzdata"

	log "github.com/sirupsen/logrus"
	"github.com/vgate-project/vgate-manager/internal/model"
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

var quotaZones sync.Map

func loadQuotaZone(name string) (*time.Location, error) {
	if loc, ok := quotaZones.Load(name); ok {
		return loc.(*time.Location), nil
	}
	loc, err := time.LoadLocation(name)
	if err == nil {
		quotaZones.Store(name, loc)
	}
	return loc, err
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
	fallback, err := loadQuotaZone(defaultQuotaResetTimezone)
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
	loc, err := loadQuotaZone(v)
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

// NextQuotaReset uses the configured civil time, including timezone changes.
func (s *SystemConfigService) NextQuotaReset(now time.Time) time.Time {
	return nextResetMoment(now, quotaResetDay(s), quotaResetLocation(s))
}
func (s *SystemConfigService) Location() *time.Location { return quotaResetLocation(s) }

// withPeriod lets ordinary reports proceed concurrently. At a boundary the
// first writer renews all participating accounts, advances the watermark and
// bills the triggering report in one transaction. A failed commit changes none
// of them. All Manager entry points share the same config instance.
func (s *SystemConfigService) withPeriod(db *gorm.DB, clock func() time.Time, apply func(*gorm.DB, time.Time, time.Time) error) (int64, bool, error) {
	s.periodMu.RLock()
	exclusive := false
	defer func() {
		if exclusive {
			s.periodMu.Unlock()
		} else {
			s.periodMu.RUnlock()
		}
	}()
	for {
		now := clock().UTC()
		day, loc := quotaResetDay(s), quotaResetLocation(s)
		period := nextResetMoment(now, day, loc).AddDate(0, -1, 0)
		raw, getErr := s.Get(CfgKeyQuotaLastResetAt)
		if getErr != nil && !errors.Is(getErr, gorm.ErrRecordNotFound) {
			return 0, false, getErr
		}
		wm, err := time.Parse(time.RFC3339, raw)
		due := err == nil && wm.Before(period)
		if !due && err == nil {
			if apply == nil {
				return 0, false, nil
			}
			return 0, false, db.Transaction(func(tx *gorm.DB) error { return apply(tx, now, period) })
		}
		if !exclusive {
			s.periodMu.RUnlock()
			s.periodMu.Lock()
			exclusive = true
			continue
		}
		target := period
		if !due {
			target = now
		} // Upgrade safety: seed without discarding current usage.
		row := model.SystemConfig{Key: CfgKeyQuotaLastResetAt, Value: target.Format(time.RFC3339)}
		var count int64
		err = db.Transaction(func(tx *gorm.DB) error {
			if due {
				n, e := NewUserService(tx, s).ResetDueQuotas()
				if e != nil {
					return e
				}
				count = n
			}
			if e := tx.Save(&row).Error; e != nil {
				return e
			}
			if apply != nil {
				return apply(tx, now, period)
			}
			return nil
		})
		if err != nil {
			return 0, false, err
		}
		s.mu.Lock()
		if s.cache == nil {
			s.cache = map[string]string{}
		}
		s.cache[row.Key] = row.Value
		s.mu.Unlock()
		if due {
			log.Infof("reset monthly quota for %d users at %s", count, row.Value)
		}
		return count, due, nil
	}
}
func (s *UserService) ResetMonthlyQuotasIfDue(now time.Time) (int64, bool, error) {
	if s.sysCfg == nil {
		return 0, false, nil
	}
	return s.sysCfg.withPeriod(s.db, func() time.Time { return now }, nil)
}
