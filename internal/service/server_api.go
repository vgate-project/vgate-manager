// Package service contains the manager's business logic. The ServerService
// implements the three server-facing endpoints consumed by vgate nodes.
package service

import (
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/wire"
)

type ServerService struct {
	periods   *SystemConfigService
	onTraffic func([]wire.UserTraffic)
	db        *gorm.DB
}

func (s *ServerService) configureBilling(cfg *SystemConfigService, notify func([]wire.UserTraffic)) {
	s.periods = cfg
	s.onTraffic = notify
}
func NewServerService(db *gorm.DB) *ServerService {
	return &ServerService{db: db}
}

// FetchConfig materializes a node's stored JSON config into the wire.Config
// shape the node expects from GET /server/config. A virtual child node has no
// server of its own, so if one is passed we resolve its parent's config. For a
// real node the config also carries the sid → virtual child mapping so the
// node can attribute reported traffic to the entry point the client used.
func (s *ServerService) FetchConfig(node *model.Node) (*wire.Config, error) {
	if node.ParentID != nil {
		var parent model.Node
		if err := s.db.First(&parent, "id = ?", *node.ParentID).Error; err != nil {
			return nil, fmt.Errorf("resolve parent node: %w", err)
		}
		node = &parent
	}
	cfg, err := nodeToConfig(node)
	if err != nil {
		return nil, err
	}
	var children []model.Node
	if err := s.db.Select("id", "reality_sid", "traffic_multiplier").
		Where("parent_id = ? AND reality_sid <> ?", node.ID, "").
		Find(&children).Error; err != nil {
		return nil, fmt.Errorf("load child short ids: %w", err)
	}
	cfg.TrafficMultipliers = map[string]float64{"": node.TrafficMultiplier, node.ID: node.TrafficMultiplier}
	for _, child := range children {
		cfg.TrafficMultipliers[child.ID] = child.TrafficMultiplier
	}
	if len(children) > 0 {
		cfg.TrafficSIDs = make([]wire.TrafficSID, 0, len(children))
		for _, c := range children {
			cfg.TrafficSIDs = append(cfg.TrafficSIDs, wire.TrafficSID{NodeID: c.ID, SID: c.RealitySID})
		}
	}
	// The delivered whitelist combines every entry point's short ID — the real
	// node's own first, then its legacy stored entries, then each virtual
	// child's. One sid per node; the server accepts them all and the
	// traffic_sids map above attributes each to its entry point.
	if cfg.Stream.Security == "reality" && cfg.Stream.RealityConfig != nil {
		seen := make(map[string]bool)
		combined := make([]string, 0, len(children)+1)
		add := func(sid string) {
			if sid != "" && !seen[sid] {
				seen[sid] = true
				combined = append(combined, sid)
			}
		}
		add(node.RealitySID) // the node's own first
		for _, sid := range cfg.Stream.RealityConfig.ShortIds {
			add(sid) // legacy stored entries
		}
		for _, c := range children {
			add(c.RealitySID)
		}
		cfg.Stream.RealityConfig.ShortIds = combined
	}
	return cfg, nil
}

// FetchUsers returns the active, non-expired, under-quota users a node serves,
// in the wire.User shape the node expects from GET /server/users. Eligibility is
// the level tier (user.level >= node.level) by default; an explicit
// user_nodes.override grant adds users above the node's level. Because users may
// reach this server through any of its virtual child IPs, eligibility is the
// union over the node and its virtual children.
func (s *ServerService) FetchUsers(nodeID string) ([]wire.User, error) {
	userIDs, err := s.servingUserIDs(nodeID)
	if err != nil {
		return nil, err
	}
	if len(userIDs) == 0 {
		return []wire.User{}, nil
	}

	var users []model.User
	now := time.Now()
	err = s.db.
		Where("users.id IN ?", userIDs).
		Where("users.enabled = ?", true).
		Where("users.email_verified = ?", true).
		Where("users.expire_at IS NULL OR users.expire_at > ?", now).
		Where("users.quota_bytes = -1 OR (users.up_total + users.down_total) < (users.quota_bytes + COALESCE(users.traffic_quota_bytes, 0))").
		Find(&users).Error
	if err != nil {
		return nil, err
	}
	result := make([]wire.User, 0, len(users))
	for _, u := range users {
		var exp time.Time
		if u.ExpireAt != nil {
			exp = *u.ExpireAt
		}
		result = append(result, wire.User{
			// ID is the rotatable VLESS credential (user.Credential), NOT the
			// internal primary key. A leaked credential can be regenerated
			// without disturbing the user's primary key / relationships.
			ID:       u.Credential,
			Email:    u.Email,
			Level:    u.Level,
			ExpireAt: exp,
			// Per-user speed limits (bytes/sec, 0 = unlimited). The node
			// applies min(node global limit, this limit).
			SpeedLimitUpBps:   u.SpeedLimitUpBps,
			SpeedLimitDownBps: u.SpeedLimitDownBps,
		})
	}
	return result, nil
}

// FetchUsage returns per-user accounting snapshots (effective traffic cap and
// manager-side used bytes) for the users a node serves — the same eligibility
// and liveness filters as FetchUsers minus the quota filter, since the payload
// itself tells the node when a user has crossed the cap. Served by
// GET /server/usage; consumed by the node's local quota enforcement.
func (s *ServerService) FetchUsage(nodeID string) ([]wire.UserUsage, error) {
	userIDs, err := s.servingUserIDs(nodeID)
	if err != nil {
		return nil, err
	}
	if len(userIDs) == 0 {
		return []wire.UserUsage{}, nil
	}

	var rows []struct {
		Email             string
		QuotaBytes        int64
		TrafficQuotaBytes int64
		UpTotal           int64
		DownTotal         int64
	}
	now := time.Now()
	err = s.db.Model(&model.User{}).
		Select("users.email, users.quota_bytes, COALESCE(users.traffic_quota_bytes, 0) AS traffic_quota_bytes, users.up_total, users.down_total").
		Where("users.id IN ?", userIDs).
		Where("users.enabled = ?", true).
		Where("users.email_verified = ?", true).
		Where("users.expire_at IS NULL OR users.expire_at > ?", now).
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	result := make([]wire.UserUsage, 0, len(rows))
	for _, r := range rows {
		quota := r.QuotaBytes
		if quota != -1 {
			quota += r.TrafficQuotaBytes
		}
		result = append(result, wire.UserUsage{
			Email:      r.Email,
			QuotaBytes: quota,
			UsedBytes:  r.UpTotal + r.DownTotal,
		})
	}
	return result, nil
}

// servingUserIDs returns the union of enabled, email-verified user IDs
// eligible on the node itself or any of its virtual children (level tier or
// an explicit user_nodes.override grant). Shared by FetchUsers and
// FetchUsage; expiry and quota filtering is applied by the callers.
func (s *ServerService) servingUserIDs(nodeID string) ([]string, error) {
	// Collect the node itself plus its virtual children (id + level).
	var siblings []struct {
		ID    string `gorm:"column:id"`
		Level int    `gorm:"column:level"`
	}
	if err := s.db.Model(&model.Node{}).Select("id", "level").
		Where("id = ? OR parent_id = ?", nodeID, nodeID).
		Scan(&siblings).Error; err != nil {
		return nil, err
	}

	idSet := make(map[string]struct{})
	for _, sib := range siblings {
		ids, err := s.eligibleUserIDs(sib.ID, sib.Level)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			idSet[id] = struct{}{}
		}
	}
	userIDs := make([]string, 0, len(idSet))
	for id := range idSet {
		userIDs = append(userIDs, id)
	}
	return userIDs, nil
}

// eligibleUserIDs returns the IDs of enabled users eligible for a single node by
// level tier or explicit override. Expiry/quota filtering is applied later by
// the caller on the merged set.
func (s *ServerService) eligibleUserIDs(nodeID string, nodeLevel int) ([]string, error) {
	var ids []string
	err := s.db.Model(&model.User{}).
		Distinct("users.id").
		Where("users.enabled = ?", true).
		Where("users.email_verified = ?", true).
		Where("users.level >= ? OR EXISTS (SELECT 1 FROM user_nodes un WHERE un.user_id = users.id AND un.node_id = ? AND un.override = ?)", nodeLevel, nodeID, true).
		Pluck("users.id", &ids).Error
	return ids, err
}

// nodeToConfig deserializes a Node's JSON config columns into the wire.Config
// shape. Network/Security/Port come from scalar columns; Settings/TLSConfig/
// RealityConfig/VLESS from JSON columns.
func nodeToConfig(node *model.Node) (*wire.Config, error) {
	cfg := &wire.Config{
		Port: node.Port,
		Stream: wire.Stream{
			Network:  node.Network,
			Security: node.Security,
		},
	}
	if len(node.Settings) > 0 {
		var settings map[string]any
		if err := json.Unmarshal(node.Settings, &settings); err != nil {
			return nil, fmt.Errorf("decode stream settings: %w", err)
		}
		cfg.Stream.Settings = settings
	}
	if node.TLSConfig != nil && len(*node.TLSConfig) > 0 {
		var tls wire.TLSConfig
		if err := json.Unmarshal(*node.TLSConfig, &tls); err != nil {
			return nil, fmt.Errorf("decode tls config: %w", err)
		}
		cfg.Stream.TLSConfig = &tls
	}
	if node.RealityConfig != nil && len(*node.RealityConfig) > 0 {
		var rc wire.RealityConfig
		if err := json.Unmarshal(*node.RealityConfig, &rc); err != nil {
			return nil, fmt.Errorf("decode reality config: %w", err)
		}
		cfg.Stream.RealityConfig = &rc
	}
	if node.VLESS != nil && len(*node.VLESS) > 0 {
		var vl wire.VLESS
		if err := json.Unmarshal(*node.VLESS, &vl); err != nil {
			return nil, fmt.Errorf("decode vless config: %w", err)
		}
		cfg.VLESS = vl
	}
	if node.Flow != nil {
		cfg.VLESS.Flow = *node.Flow
	}
	cfg.SpeedLimitUpBps = node.SpeedLimitUpBps
	cfg.SpeedLimitDownBps = node.SpeedLimitDownBps
	cfg.IdleConnTimeoutSeconds = node.IdleConnTimeoutSeconds
	return cfg, nil
}
