package service

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/wire"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestBatchRetryAndRateChange(t *testing.T) {
	db := pkgTestDB(t)
	now := time.Now()
	db.NowFunc = func() time.Time { return now }
	for _, row := range []any{&model.User{ID: "u", Email: "a", Credential: "a", SubToken: "s"}, &model.Node{ID: "n", Token: "tok", Name: "node", TrafficMultiplier: 1}} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	s := NewServerService(db)
	if s.ReportBatch("n", "a", []wire.UserTraffic{{Email: "a", Up: -1}}) == nil {
		t.Fatal("expected rollback")
	}
	for _, id := range []string{"a", "a", "b"} {
		if id == "b" {
			if err := db.Model(&model.Node{}).Where("id = ?", "n").Update("traffic_multiplier", 2).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := s.ReportBatch("n", id, []wire.UserTraffic{{Email: "a", Up: 100, Down: 10}}); err != nil {
			t.Fatal(err)
		}
	}
	svc := NewTrafficService(db)
	rows, count, err := svc.List("u", "", nil, nil, 1, 10)
	if err != nil || count != 1 || len(rows) != 1 || rows[0].UpTotal != 200 || rows[0].UpBilled != 300 || rows[0].DownBilled != 30 {
		t.Fatal(rows, count, err)
	}
	stats, err := svc.Stats("u", "", nil, nil)
	if err != nil || stats.Totals.UpBilled != 300 {
		t.Fatal(stats, err)
	}
	groups, _, err := svc.Aggregate("user", "u", "", nil, nil, 1, 10)
	if err != nil || len(groups) != 1 || groups[0].DownBilled != 30 {
		t.Fatal(groups, err)
	}
	var out bytes.Buffer
	if err := svc.ExportCSV(&out, "u", "", nil, nil); err != nil || !strings.Contains(out.String(), ",300,30") {
		t.Fatal(err, out.String())
	}
	var u model.User
	if err := db.First(&u).Error; err != nil || u.UpTotal != 300 || u.DownTotal != 30 {
		t.Fatal(err, u.UpTotal)
	}
}

func TestMultiNodeGrant(t *testing.T) {
	db := pkgTestDB(t)
	pool, _ := db.DB()
	pool.SetMaxOpenConns(1) // SQLite in-memory database has one connection
	if err := db.Create(&model.User{ID: "u", Email: "a", Credential: "a", SubToken: "s"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.TrafficGrant{ID: "g", UserID: "u", QuotaBytes: 100}).Error; err != nil {
		t.Fatal(err)
	}
	s := NewServerService(db)
	done := make(chan error, 2)
	for _, node := range []string{"n1", "n2"} {
		go func() { done <- s.ReportBatch(node, "same", []wire.UserTraffic{{Email: "a", Up: 80}}) }()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	var g model.TrafficGrant
	var u model.User
	if db.First(&g).Error != nil || db.First(&u).Error != nil || g.UsedBytes != 100 || u.PackageUsedBytes != 100 || u.UpTotal != 160 {
		t.Fatal(g, u.UpTotal, u.PackageUsedBytes)
	}
}

func TestReportAcrossChunks(t *testing.T) {
	db := pkgTestDB(t)
	var ds []wire.UserTraffic
	for i := 1; i <= 205; i++ {
		id := fmt.Sprintf("user%03d", i)
		if err := db.Create(&model.User{ID: id, Email: id, Credential: id, SubToken: id}).Error; err != nil {
			t.Fatal(err)
		}
		ds = append(ds, wire.UserTraffic{Email: id, Up: int64(i)})
	}
	counter := &queryCounter{Interface: db.Logger}
	db = db.Session(&gorm.Session{Logger: counter})
	if err := NewServerService(db).ReportBatch("n", "batch", ds); err != nil {
		t.Fatal(err)
	}
	t.Logf("205 users, %d SQL statements", counter.calls)
	if counter.calls > 20 {
		t.Fatal("per-user queries detected")
	}
	var sum int64
	if err := db.Model(&model.User{}).Select("SUM(up_total)").Scan(&sum).Error; err != nil || sum != 205*206/2 {
		t.Fatal(err, sum)
	}
}

func TestGrantBatchGuardAndFIFO(t *testing.T) {
	db := pkgTestDB(t)
	if err := db.Create(&model.User{ID: "u", Email: "a", Credential: "a", SubToken: "s"}).Error; err != nil {
		t.Fatal(err)
	}
	grants := []model.TrafficGrant{{ID: "1", UserID: "u", QuotaBytes: 10}, {ID: "2", UserID: "u", QuotaBytes: 20}}
	if err := db.Create(&grants).Error; err != nil {
		t.Fatal(err)
	}
	if err := NewServerService(db).ReportBatch("n", "batch", []wire.UserTraffic{{Email: "a", Up: 19}}); err != nil {
		t.Fatal(err)
	}
	if err := deductGrants(db, []deduction{{"2", 12}}); err == nil {
		t.Fatal("overdraft accepted")
	}
	var result []model.TrafficGrant
	if err := db.Order("id").Find(&result).Error; err != nil || len(result) != 2 || result[0].UsedBytes != 10 || result[1].UsedBytes != 9 {
		t.Fatal(result, err)
	}
}

type queryCounter struct {
	logger.Interface
	calls int
}

func (c *queryCounter) Trace(context.Context, time.Time, func() (string, int64), error) { c.calls++ }
