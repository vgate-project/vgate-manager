package service

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/wire"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const reportChunk = 100

// Legacy nodes send only the array of deltas.
func (s *ServerService) ReportTraffic(node string, ds []wire.UserTraffic) error {
	return s.ReportBatch(node, "", ds)
}

type charge struct{ up, down, pkg int64 }
type entry struct{ user, node string }

func (s *ServerService) ReportBatch(node, id string, ds []wire.UserTraffic) error {
	apply := func(tx *gorm.DB, now, period time.Time) error {
		if id != "" {
			r := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.TrafficReport{NodeID: node, ReportID: id})
			if r.Error != nil || r.RowsAffected == 0 {
				return r.Error
			}
		}
		var nodes []model.Node
		if err := tx.Select("id", "traffic_multiplier").Where("id = ? OR parent_id = ?", node, node).Find(&nodes).Error; err != nil {
			return err
		}
		rates := map[string]float64{node: 1}
		for _, n := range nodes {
			rates[n.ID] = n.TrafficMultiplier
			if rates[n.ID] <= 0 {
				rates[n.ID] = 1
			}
		}
		byEmail := map[string][]wire.UserTraffic{}
		var emails []string
		for _, d := range ds {
			if d.Up < 0 || d.Down < 0 {
				return fmt.Errorf("negative traffic delta")
			}
			if d.Up == 0 && d.Down == 0 {
				continue
			}
			email := strings.ToLower(strings.TrimSpace(d.Email))
			if _, ok := byEmail[email]; !ok {
				emails = append(emails, email)
			}
			byEmail[email] = append(byEmail[email], d)
		}
		// All transactions lock users in the same order, even across chunk boundaries.
		sort.Strings(emails)

		for len(emails) > 0 {
			n := min(len(emails), reportChunk)
			var users []model.User
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "email", "quota_reset_enabled", "quota_bytes").Where("enabled = ? AND email IN ?", true, emails[:n]).Order("email").Find(&users).Error; err != nil {
				return err
			}
			if len(users) < n {
				log.Warnf("skipped %d unknown or disabled users on %s", n-len(users), node)
			}
			if len(users) > 0 {
				// Lock users once, then bill observed minutes chronologically so
				// delayed reports consume applicable packages before current traffic.
				buckets := map[int64]map[string][]wire.UserTraffic{}
				var minutes []int64
				for _, u := range users {
					for _, d := range byEmail[u.Email] {
						m := d.Minute
						if m <= 0 || m > now.Unix()/60 {
							m = 0
						}
						if buckets[m] == nil {
							buckets[m] = map[string][]wire.UserTraffic{}
							minutes = append(minutes, m)
						}
						buckets[m][u.Email] = append(buckets[m][u.Email], d)
					}
				}
				sort.Slice(minutes, func(i, j int) bool { return minutes[i] != 0 && (minutes[j] == 0 || minutes[i] < minutes[j]) })
				for _, m := range minutes {
					at := now
					if m != 0 {
						at = time.Unix(m*60, 0).UTC()
					}
					var active []model.User
					for _, u := range users {
						if len(buckets[m][u.Email]) > 0 {
							active = append(active, u)
						}
					}
					if err := chargeUsers(tx, active, buckets[m], node, rates, at, period); err != nil {
						return err
					}
				}
			}
			emails = emails[n:]
		}
		return nil
	}
	if s.periods == nil {
		return s.db.Transaction(func(tx *gorm.DB) error { return apply(tx, tx.NowFunc().UTC(), time.Time{}) })
	}
	_, _, err := s.periods.withPeriod(s.db, s.db.NowFunc, apply)
	if err == nil && len(ds) > 0 && s.onTraffic != nil {
		s.onTraffic(ds)
	}
	return err
}

func chargeUsers(tx *gorm.DB, users []model.User, byEmail map[string][]wire.UserTraffic, node string, rates map[string]float64, now, period time.Time) error {
	ids := make([]string, 0, len(users))
	totals := map[string]*charge{}
	stats := map[entry]*model.TrafficHourlyStat{}
	for _, u := range users {
		ids = append(ids, u.ID)
		c := &charge{}
		totals[u.ID] = c
		for _, d := range byEmail[u.Email] {
			target := strings.TrimSpace(d.NodeID)
			if _, ok := rates[target]; !ok {
				target = node
			}
			rate := rates[target]
			up, down := int64(math.Round(float64(d.Up)*rate)), int64(math.Round(float64(d.Down)*rate))
			if up < 0 || down < 0 || up > math.MaxInt64-c.up-c.down-down {
				return fmt.Errorf("traffic overflow")
			}
			c.up += up
			c.down += down
			key := entry{u.ID, target}
			h := stats[key]
			if h == nil {
				h = &model.TrafficHourlyStat{UserID: u.ID, NodeID: target, Hour: now.Truncate(time.Hour), Multiplier: rate, UpBilled: new(int64), DownBilled: new(int64)}
				stats[key] = h
			}
			h.UpTotal += d.Up
			h.DownTotal += d.Down
			*h.UpBilled += up
			*h.DownBilled += down
		}
	}
	var grants []model.TrafficGrant
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id IN ? AND used_bytes < quota_bytes", ids).Order("user_id, granted_at, id").Find(&grants).Error; err != nil {
		return err
	}
	var deductions []deduction
	for _, g := range grants {
		if !g.GrantedAt.Before(now.Truncate(time.Minute).Add(time.Minute)) {
			continue
		}
		c := totals[g.UserID]
		take := min(g.RemainingBytes(), c.up+c.down-c.pkg)
		if take == 0 {
			continue
		}
		deductions = append(deductions, deduction{g.ID, take})
		c.pkg += take
	}
	for len(deductions) > 0 {
		n := min(reportChunk, len(deductions))
		if err := deductGrants(tx, deductions[:n]); err != nil {
			return err
		}
		deductions = deductions[n:]
	}
	if now.Before(period) {
		for _, u := range users {
			if u.QuotaResetEnabled && u.QuotaBytes > 0 {
				c := totals[u.ID]
				c.up, c.down = packagePreservingReset(c.up, c.down, c.pkg)
			}
		}
	}
	updates := map[string]any{"last_traffic_at": gorm.Expr("CASE WHEN last_traffic_at IS NULL OR last_traffic_at < ? THEN ? ELSE last_traffic_at END", now, now)}
	for _, col := range []string{"up_total", "down_total", "package_used_bytes"} {
		var args []any
		for _, id := range ids {
			c := totals[id]
			value := c.up
			switch col {
			case "down_total":
				value = c.down
			case "package_used_bytes":
				value = c.pkg
			}
			args = append(args, id, value)
		}
		updates[col] = gorm.Expr(col+" + CASE id"+strings.Repeat(" WHEN ? THEN CAST(? AS BIGINT)", len(ids))+" ELSE 0 END", args...)
	}
	if err := tx.Model(&model.User{}).Where("id IN ?", ids).Updates(updates).Error; err != nil {
		return err
	}
	var hourly []model.TrafficHourlyStat
	var entries []model.UserNodeTraffic
	for _, h := range stats {
		hourly = append(hourly, *h)
		entries = append(entries, model.UserNodeTraffic{UserID: h.UserID, NodeID: h.NodeID, UpTotal: *h.UpBilled, DownTotal: *h.DownBilled})
	}
	keys := []clause.Column{{Name: "user_id"}, {Name: "node_id"}}
	if err := tx.Clauses(clause.OnConflict{Columns: keys, DoUpdates: clause.Assignments(map[string]any{
		"up_total":   gorm.Expr("user_node_traffic.up_total + excluded.up_total"),
		"down_total": gorm.Expr("user_node_traffic.down_total + excluded.down_total"),
	})}).CreateInBatches(entries, reportChunk).Error; err != nil {
		return err
	}
	return tx.Clauses(clause.OnConflict{Columns: append(keys, clause.Column{Name: "hour"}), DoUpdates: clause.Assignments(map[string]any{
		"up_total":    gorm.Expr("traffic_hourly_stats.up_total + excluded.up_total"),
		"down_total":  gorm.Expr("traffic_hourly_stats.down_total + excluded.down_total"),
		"up_billed":   gorm.Expr(billedUp + " + excluded.up_billed"),
		"down_billed": gorm.Expr(billedDown + " + excluded.down_billed"),
		"multiplier":  gorm.Expr("excluded.multiplier"),
	})}).CreateInBatches(hourly, reportChunk).Error
}

type deduction struct {
	id     string
	amount int64
}

// Check capacity again at write time. Any stale grant rolls back the batch.
func deductGrants(tx *gorm.DB, items []deduction) error {
	ids := make([]string, 0, len(items))
	args := make([]any, 0, 2*len(items))
	for _, item := range items {
		ids = append(ids, item.id)
		args = append(args, item.id, item.amount)
	}
	delta := "CASE id" + strings.Repeat(" WHEN ? THEN CAST(? AS BIGINT)", len(items)) + " ELSE 0 END"
	result := tx.Model(&model.TrafficGrant{}).Where("id IN ?", ids).
		Where("quota_bytes - used_bytes >= "+delta, args...).
		Update("used_bytes", gorm.Expr("used_bytes + "+delta, args...))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != int64(len(items)) {
		return fmt.Errorf("grant changed during billing")
	}
	return nil
}
