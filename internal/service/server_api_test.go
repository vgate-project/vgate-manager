package service

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/wire"
)

func pkgTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(
		&model.User{}, &model.Node{}, &model.Plan{}, &model.PlanPrice{},
		&model.TrafficPackage{}, &model.Order{}, &model.TrafficGrant{},
		&model.UserNodeTraffic{}, &model.TrafficHourlyStat{}, &model.TrafficReport{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// TestReportTrafficChargesPackagesFirst verifies that traffic is charged to an
// active grant (FIFO) before the base plan quota, and that the global
// up_total/down_total still grow by the full delta.
func TestReportTrafficChargesPackagesFirst(t *testing.T) {
	db := pkgTestDB(t)
	user := model.User{ID: "u1", Credential: "u1", Email: "u1@example.com", SubToken: "s1",
		Level: 1, QuotaBytes: 1000, TrafficQuotaBytes: 500, PackageUsedBytes: 0}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	grant := model.TrafficGrant{ID: "g1", UserID: "u1", Source: model.GrantSourceTrafficPackage,
		SourceID: "tp1", Name: "Pack 500", QuotaBytes: 500, GrantedAt: time.Now()}
	if err := db.Create(&grant).Error; err != nil {
		t.Fatal(err)
	}

	svc := NewServerService(db)

	// First report: 300 bytes total (up=100, down=200). All fits in the grant.
	if err := svc.ReportTraffic("n1", []wire.UserTraffic{{Email: "u1@example.com", Up: 100, Down: 200}}); err != nil {
		t.Fatal(err)
	}
	assertGrantUsed(t, db, "g1", 300)
	assertUserCols(t, db, "u1", map[string]int64{
		"package_used_bytes": 300, "up_total": 100, "down_total": 200, "traffic_quota_bytes": 500,
	})

	// Second report: 400 bytes (up=400). Total used = 700 > capacity 500, so
	// 200 more package + 200 base.
	if err := svc.ReportTraffic("n1", []wire.UserTraffic{{Email: "u1@example.com", Up: 400, Down: 0}}); err != nil {
		t.Fatal(err)
	}
	assertGrantUsed(t, db, "g1", 500) // grant capped at its quota
	assertUserCols(t, db, "u1", map[string]int64{
		"package_used_bytes": 500, "up_total": 500, "down_total": 200, "traffic_quota_bytes": 500,
	})
	// base used = (up+down) - package_used = 700 - 500 = 200
	var u model.User
	db.Where("id = ?", "u1").First(&u)
	if got := u.BaseUsedBytes(); got != 200 {
		t.Errorf("BaseUsedBytes = %d, want 200", got)
	}
}

// TestReportTrafficNoGrantIsBaseOnly verifies a user with no grants charges
// everything to the base quota (package_used_bytes stays 0).
func TestReportTrafficNoGrantIsBaseOnly(t *testing.T) {
	db := pkgTestDB(t)
	user := model.User{ID: "u2", Credential: "u2", Email: "u2@example.com", SubToken: "s2",
		Level: 1, QuotaBytes: 1000, TrafficQuotaBytes: 0, PackageUsedBytes: 0}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	svc := NewServerService(db)
	if err := svc.ReportTraffic("n1", []wire.UserTraffic{{Email: "u2@example.com", Up: 100, Down: 200}}); err != nil {
		t.Fatal(err)
	}
	assertUserCols(t, db, "u2", map[string]int64{
		"package_used_bytes": 0, "up_total": 100, "down_total": 200,
	})
}

// TestResetDueQuotasPreservesPackage verifies the monthly reset zeroes only the
// base-plan usage and keeps the package-used portion.
func TestResetDueQuotasPreservesPackage(t *testing.T) {
	db := pkgTestDB(t)
	// base used = 500, package used = 300 → up/down split 400/400.
	user := model.User{ID: "u4", Credential: "u4", Email: "u4@example.com", SubToken: "s4",
		Level: 1, QuotaBytes: 1000, TrafficQuotaBytes: 500, PackageUsedBytes: 300,
		UpTotal: 400, DownTotal: 400, QuotaResetEnabled: true}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	svc := NewUserService(db, nil)
	if _, err := svc.ResetDueQuotas(); err != nil {
		t.Fatal(err)
	}
	// base zeroed, package (300) preserved, split ~150/150.
	assertUserCols(t, db, "u4", map[string]int64{
		"package_used_bytes": 300, "up_total": 150, "down_total": 150,
	})
}

func assertGrantUsed(t *testing.T, db *gorm.DB, id string, want int64) {
	t.Helper()
	var g model.TrafficGrant
	if err := db.Where("id = ?", id).First(&g).Error; err != nil {
		t.Fatalf("load grant %s: %v", id, err)
	}
	if g.UsedBytes != want {
		t.Errorf("grant %s used_bytes = %d, want %d", id, g.UsedBytes, want)
	}
}

func assertUserCols(t *testing.T, db *gorm.DB, id string, cols map[string]int64) {
	t.Helper()
	var u model.User
	if err := db.Where("id = ?", id).First(&u).Error; err != nil {
		t.Fatalf("load user %s: %v", id, err)
	}
	for col, want := range cols {
		var got int64
		switch col {
		case "package_used_bytes":
			got = u.PackageUsedBytes
		case "up_total":
			got = u.UpTotal
		case "down_total":
			got = u.DownTotal
		case "traffic_quota_bytes":
			got = u.TrafficQuotaBytes
		}
		if got != want {
			t.Errorf("user %s %s = %d, want %d", id, col, got, want)
		}
	}
}

// TestReportTrafficAttributesToVirtualChild verifies per-entry attribution:
// a delta carrying a child node_id is booked to that child using the CHILD's
// own multiplier (virtual children no longer inherit the parent's), unknown or
// empty node_ids fall back to the reporting node, and the per-hour deltas in
// traffic_hourly_stats are split per entry point (raw, un-multiplied bytes).
func TestReportTrafficAttributesToVirtualChild(t *testing.T) {
	db := pkgTestDB(t)
	user := model.User{ID: "u1", Credential: "u1", Email: "u1@example.com", SubToken: "s1",
		Level: 1, QuotaBytes: 1000000}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	parent := model.Node{ID: "n1", Name: "real", Token: "tok-n1", Address: "p:443", Port: 443,
		Network: "tcp", Security: "none", TrafficMultiplier: 2, Enabled: true}
	childParent := parent.ID
	child := model.Node{ID: "c1", Name: "virt", Token: "c1", Address: "1.1.1.1",
		Network: "tcp", Security: "none", ParentID: &childParent, TrafficMultiplier: 3, Enabled: true}
	if err := db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}

	svc := NewServerService(db)
	err := svc.ReportTraffic("n1", []wire.UserTraffic{
		{Email: "u1@example.com", NodeID: "c1", Up: 100, Down: 0},  // child entry, own 3x → up 300
		{Email: "u1@example.com", NodeID: "nope", Up: 0, Down: 50}, // unknown → parent, 2x → down 100
		{Email: "u1@example.com", Up: 10, Down: 10},                // legacy empty → parent, 2x
	})
	if err != nil {
		t.Fatal(err)
	}

	var rows []model.UserNodeTraffic
	if err := db.Where("user_id = ?", "u1").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	byNode := map[string]model.UserNodeTraffic{}
	for _, r := range rows {
		byNode[r.NodeID] = r
	}
	c, ok := byNode["c1"]
	if !ok {
		t.Fatalf("no user_node_traffic row for virtual child c1: %+v", rows)
	}
	if c.UpTotal != 300 || c.DownTotal != 0 {
		t.Errorf("child row = up %d / down %d, want 300 / 0 (child's own multiplier 3, not parent's 2)", c.UpTotal, c.DownTotal)
	}
	p, ok := byNode["n1"]
	if !ok {
		t.Fatalf("no user_node_traffic row for real node n1: %+v", rows)
	}
	if p.UpTotal != 20 || p.DownTotal != 120 {
		t.Errorf("parent row = up %d / down %d, want 20 / 120", p.UpTotal, p.DownTotal)
	}

	// Hourly deltas are split per entry point and hold the RAW (un-multiplied)
	// bytes: child 100 up, parent 10 up / 60 down (50 unknown + 10 legacy).
	hour := time.Now().UTC().Truncate(time.Hour)
	var stats []model.TrafficHourlyStat
	if err := db.Where("user_id = ? AND hour = ?", "u1", hour).Find(&stats).Error; err != nil {
		t.Fatal(err)
	}
	byStatNode := map[string]model.TrafficHourlyStat{}
	for _, s := range stats {
		byStatNode[s.NodeID] = s
	}
	cs, ok := byStatNode["c1"]
	if !ok {
		t.Fatalf("no hourly stat row for c1: %+v", stats)
	}
	if cs.UpTotal != 100 || cs.DownTotal != 0 {
		t.Errorf("hourly stat c1 = up %d / down %d, want raw 100 / 0", cs.UpTotal, cs.DownTotal)
	}
	ps, ok := byStatNode["n1"]
	if !ok {
		t.Fatalf("no hourly stat row for n1: %+v", stats)
	}
	if ps.UpTotal != 10 || ps.DownTotal != 60 {
		t.Errorf("hourly stat n1 = up %d / down %d, want raw 10 / 60", ps.UpTotal, ps.DownTotal)
	}
}

// TestReportTrafficAggregatesHourlyStatInBatch verifies that multiple deltas
// for the same (user, entry point) inside one report batch merge into a single
// hourly row instead of colliding in the ON CONFLICT upsert.
func TestReportTrafficAggregatesHourlyStatInBatch(t *testing.T) {
	db := pkgTestDB(t)
	user := model.User{ID: "u1", Credential: "u1", Email: "u1@example.com", SubToken: "s1",
		Level: 1, QuotaBytes: 1000000}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	node := model.Node{ID: "n1", Name: "real", Token: "tok-n1", Address: "p:443", Port: 443,
		Network: "tcp", Security: "none", Enabled: true}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}

	svc := NewServerService(db)
	err := svc.ReportTraffic("n1", []wire.UserTraffic{
		{Email: "u1@example.com", Up: 30, Down: 0},
		{Email: "u1@example.com", Up: 70, Down: 0}, // same (user, node, hour) key as above
	})
	if err != nil {
		t.Fatal(err)
	}

	hour := time.Now().UTC().Truncate(time.Hour)
	var stat model.TrafficHourlyStat
	if err := db.Where("user_id = ? AND node_id = ? AND hour = ?", "u1", "n1", hour).First(&stat).Error; err != nil {
		t.Fatalf("find stat: %v", err)
	}
	if stat.UpTotal != 100 {
		t.Errorf("batch-merged hourly up = %d, want 100", stat.UpTotal)
	}
}

// TestFetchConfigIncludesTrafficSIDs verifies FetchConfig hands the node the
// sid → virtual child mapping used for entry-point attribution.
func TestFetchConfigIncludesTrafficSIDs(t *testing.T) {
	db := pkgTestDB(t)
	parent := model.Node{ID: "n1", Name: "real", Token: "tok-n1", Address: "p:443", Port: 443,
		Network: "tcp", Security: "reality", Enabled: true}
	childParent := parent.ID
	child := model.Node{ID: "c1", Name: "virt", Token: "c1", Address: "1.1.1.1",
		Network: "tcp", Security: "reality", ParentID: &childParent, RealitySID: "1234abcd", Enabled: true}
	if err := db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}

	svc := NewServerService(db)
	cfg, err := svc.FetchConfig(&parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.TrafficSIDs) != 1 || cfg.TrafficSIDs[0].NodeID != "c1" || cfg.TrafficSIDs[0].SID != "1234abcd" {
		t.Errorf("TrafficSIDs = %+v, want [{c1 1234abcd}]", cfg.TrafficSIDs)
	}
}

// TestFetchConfigCombinesShortIDs verifies the delivered whitelist combines
// the node's own sid (first), its legacy stored entries, and every virtual
// child's sid — deduplicated.
func TestFetchConfigCombinesShortIDs(t *testing.T) {
	db := pkgTestDB(t)
	parent := model.Node{ID: "n1", Name: "real", Token: "tok-n1", Address: "p:443", Port: 443,
		Network: "tcp", Security: "reality", RealitySID: "ownsid12", Enabled: true}
	rc := wire.RealityConfig{ServerName: "www.example.com", ShortIds: []string{"legacy01", "ownsid12"}}
	b, _ := json.Marshal(rc)
	parent.RealityConfig = new(datatypes.JSON(b))
	if err := db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	childParent := parent.ID
	c1 := model.Node{ID: "c1", Name: "c1", Token: "tok-c1", Address: "1.1.1.1",
		Network: "tcp", Security: "reality", ParentID: &childParent, RealitySID: "childa01", Enabled: true}
	c2 := model.Node{ID: "c2", Name: "c2", Token: "tok-c2", Address: "2.2.2.2",
		Network: "tcp", Security: "reality", ParentID: &childParent, RealitySID: "childb02", Enabled: true}
	if err := db.Create(&c1).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&c2).Error; err != nil {
		t.Fatal(err)
	}

	cfg, err := NewServerService(db).FetchConfig(&parent)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"ownsid12", "legacy01", "childa01", "childb02"}
	if !reflect.DeepEqual(cfg.Stream.RealityConfig.ShortIds, want) {
		t.Errorf("delivered short_ids = %v, want %v", cfg.Stream.RealityConfig.ShortIds, want)
	}
}

// TestFetchConfigDeliversIdleTimeout verifies the per-node idle-connection
// timeout reaches the wire config, and that a virtual child inherits its
// parent's value (FetchConfig resolves the parent).
func TestFetchConfigDeliversIdleTimeout(t *testing.T) {
	db := pkgTestDB(t)
	parent := model.Node{ID: "n1", Name: "real", Token: "tok-n1", Address: "p:443", Port: 443,
		Network: "tcp", Security: "reality", IdleConnTimeoutSeconds: 300, Enabled: true}
	if err := db.Create(&parent).Error; err != nil {
		t.Fatal(err)
	}
	childParent := parent.ID
	child := model.Node{ID: "c1", Name: "virt", Token: "tok-c1", Address: "1.1.1.1",
		Network: "tcp", Security: "reality", ParentID: &childParent, Enabled: true}
	if err := db.Create(&child).Error; err != nil {
		t.Fatal(err)
	}

	svc := NewServerService(db)
	cfg, err := svc.FetchConfig(&parent)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IdleConnTimeoutSeconds != 300 {
		t.Errorf("real node IdleConnTimeoutSeconds = %d, want 300", cfg.IdleConnTimeoutSeconds)
	}
	childCfg, err := svc.FetchConfig(&child)
	if err != nil {
		t.Fatal(err)
	}
	if childCfg.IdleConnTimeoutSeconds != 300 {
		t.Errorf("virtual child IdleConnTimeoutSeconds = %d, want 300 (inherited from parent)", childCfg.IdleConnTimeoutSeconds)
	}
}

// TestValidateNodeIdleTimeoutBounds verifies the stored range for the idle
// sweep threshold: disabled (0) and a day are fine, negative or beyond a day
// are rejected.
func TestValidateNodeIdleTimeoutBounds(t *testing.T) {
	for _, sec := range []int{0, 300, 86400} {
		if err := validateNode(&model.Node{Name: "n", Address: "a:1", Port: 443, Network: "tcp", Security: "reality", IdleConnTimeoutSeconds: sec}); err != nil {
			t.Errorf("IdleConnTimeoutSeconds=%d rejected: %v", sec, err)
		}
	}
	for _, sec := range []int{-1, 86401} {
		if err := validateNode(&model.Node{Name: "n", Address: "a:1", Port: 443, Network: "tcp", Security: "reality", IdleConnTimeoutSeconds: sec}); err == nil {
			t.Errorf("IdleConnTimeoutSeconds=%d accepted, want rejection", sec)
		}
	}
}
