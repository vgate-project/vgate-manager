package service

import (
	"testing"
	"time"

	"github.com/vgate-project/vgate-manager/internal/model"
)

// TestFetchUsageQuotaSemantics verifies GET /server/usage payload semantics:
// the effective cap folds in traffic_quota_bytes (bonus pool), -1 stays
// unlimited, used = up_total + down_total, and an OVER-QUOTA user is still
// included (unlike /users, the payload itself reports the crossing so the
// node can enforce locally), while disabled/expired users are excluded.
func TestFetchUsageQuotaSemantics(t *testing.T) {
	db := vdb(t)
	ss := NewServerService(db)

	node := &model.Node{Name: "n", Address: "n:443", Port: 443, Network: "tcp", Security: "none", Level: 0, Enabled: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}

	seed := func(email, cred string, quota, trafficQuota, up, down int64) {
		t.Helper()
		u := &model.User{
			ID: cred, Credential: cred, Email: email, SubToken: "sub-" + cred,
			QuotaBytes: quota, TrafficQuotaBytes: trafficQuota,
			UpTotal: up, DownTotal: down,
			Enabled: true, EmailVerified: true,
		}
		if err := db.Create(u).Error; err != nil {
			t.Fatalf("seed %s: %v", email, err)
		}
	}
	seed("capped@example.com", "aaa", 100, 50, 40, 30)     // effective cap 150, used 70
	seed("unlimited@example.com", "bbb", -1, 50, 10, 20)   // -1 passthrough (bonus ignored)
	seed("overquota@example.com", "ccc", 100, 0, 200, 300) // over cap — must still be listed
	seed("disabled@example.com", "ddd", 100, 0, 1, 1)
	if err := db.Model(&model.User{}).Where("email = ?", "disabled@example.com").Update("enabled", false).Error; err != nil {
		t.Fatalf("disable user: %v", err)
	}
	expired := &model.User{
		ID: "eee", Credential: "eee", Email: "expired@example.com", SubToken: "sub-eee",
		QuotaBytes: 100, ExpireAt: &time.Time{},
		Enabled: true, EmailVerified: true,
	}
	if err := db.Create(expired).Error; err != nil {
		t.Fatalf("seed expired: %v", err)
	}

	usage, err := ss.FetchUsage(node.ID)
	if err != nil {
		t.Fatalf("FetchUsage: %v", err)
	}
	got := map[string][2]int64{}
	for _, u := range usage {
		got[u.Email] = [2]int64{u.QuotaBytes, u.UsedBytes}
	}
	if q := got["capped@example.com"]; q != [2]int64{150, 70} {
		t.Errorf("capped = quota %d used %d, want 150 / 70 (base + bonus folded in)", q[0], q[1])
	}
	if q := got["unlimited@example.com"]; q != [2]int64{-1, 30} {
		t.Errorf("unlimited = quota %d used %d, want -1 / 30", q[0], q[1])
	}
	if q, ok := got["overquota@example.com"]; !ok {
		t.Error("over-quota user missing from usage (must be listed — the payload reports the crossing)")
	} else if q != [2]int64{100, 500} {
		t.Errorf("overquota = quota %d used %d, want 100 / 500", q[0], q[1])
	}
	if _, ok := got["disabled@example.com"]; ok {
		t.Error("disabled user present in usage, want excluded")
	}
	if _, ok := got["expired@example.com"]; ok {
		t.Error("expired user present in usage, want excluded")
	}

	// Cross-check against /users: the over-quota user is NOT in the user list
	// (manager-side filter), confirming the two endpoints' distinct roles.
	users, err := ss.FetchUsers(node.ID)
	if err != nil {
		t.Fatalf("FetchUsers: %v", err)
	}
	for _, u := range users {
		if u.Email == "overquota@example.com" {
			t.Error("over-quota user present in /users, want excluded by the quota filter")
		}
	}
}
