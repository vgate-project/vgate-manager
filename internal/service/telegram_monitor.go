package service

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	"github.com/vgate-project/vgate-manager/internal/model"
)

// monitorNodes compares each real node's current online state to the last
// observed state and emits a single node_up / node_down alert on transition.
// Virtual child nodes (parent_id IS NOT NULL) never poll and would always
// appear offline, so they are excluded — alerts only fire for nodes that
// actually produce traffic data.
func (s *TelegramService) monitorNodes(ctx context.Context) error {
	var nodes []model.Node
	if err := s.db.WithContext(ctx).Where("parent_id IS NULL").Find(&nodes).Error; err != nil {
		return err
	}
	for i := range nodes {
		n := &nodes[i]
		online := n.IsOnline()
		prev, seen := s.prevOnline[n.ID]
		if !seen {
			s.prevOnline[n.ID] = online
			continue
		}
		if online == prev {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		key, msg := CfgKeyAlertNodeDown, fmt.Sprintf("Node %q went offline.", n.Name)
		if online {
			key, msg = CfgKeyAlertNodeUp, fmt.Sprintf("Node %q is back online.", n.Name)
		}
		if err := s.NotifyAdminEvent(key, msg); err != nil {
			return err
		}
		s.prevOnline[n.ID] = online
	}
	return nil
}

// monitorTraffic scans users with a finite quota and alerts once when their
// cumulative usage reaches the quota. The guard is cleared automatically when a
// user drops back under quota (e.g. after a monthly / plan reset).
func (s *TelegramService) monitorTraffic(ctx context.Context, emails []string) error {
	cfg, err := s.sysCfg.GetTelegramConfig()
	if err != nil || !cfg.Enabled || !cfg.AlertTraffic {
		return err
	}
	q := s.db.WithContext(ctx).Select("id,email,up_total,down_total,quota_bytes").Where("quota_bytes > 0")
	full := len(emails) == 0
	if full {
		q = q.Where("up_total + down_total >= quota_bytes")
	} else {
		q = q.Where("email IN ?", emails)
	}
	seen := map[string]bool{}
	var users []model.User
	err = q.FindInBatches(&users, 100, func(_ *gorm.DB, _ int) error {
		for _, u := range users {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if u.UpTotal+u.DownTotal < u.QuotaBytes {
				s.clearAlert(u.ID)
				continue
			}
			seen[u.ID] = true
			s.alertMu.Lock()
			alerted := s.trafficAlerted[u.ID]
			s.trafficAlerted[u.ID] = true
			s.alertMu.Unlock()
			if !alerted {
				if err := s.NotifyAdminEvent(CfgKeyAlertTrafficExceeded, fmt.Sprintf("User %s has exceeded the traffic quota (%s / %s).", u.Email, formatBytes(u.UpTotal+u.DownTotal), formatBytes(u.QuotaBytes))); err != nil {
					s.clearAlert(u.ID)
					return err
				}
			}
		}
		return nil
	}).Error
	if full && err == nil {
		s.alertMu.Lock()
		s.trafficAlerted = seen
		s.alertMu.Unlock()
	}
	return err
}
func (s *TelegramService) clearAlert(id string) {
	s.alertMu.Lock()
	defer s.alertMu.Unlock()
	delete(s.trafficAlerted, id)
}
