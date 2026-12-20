package service

import (
	"crypto/rand"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/wire"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// VGATE_TEST_POSTGRES is a PostgreSQL URL. Keep all fixtures in a private schema.
func TestPostgresConcurrentReports(t *testing.T) {
	raw := os.Getenv("VGATE_TEST_POSTGRES")
	if raw == "" {
		t.Skip("set VGATE_TEST_POSTGRES to run the multi-connection test")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	open := func() *gorm.DB {
		db, err := gorm.Open(postgres.Open(u.String()), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		pool, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pool.Close() })
		return db
	}
	root := open()
	schema := "vgate_test_" + rand.Text()
	if err := root.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Exec("DROP SCHEMA " + schema + " CASCADE").Error; err != nil {
			t.Error(err)
		}
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db := open()
	now := time.Now()
	db.NowFunc = func() time.Time { return now }
	if err := db.AutoMigrate(&model.User{}, &model.Node{}, &model.TrafficReport{}, &model.TrafficGrant{}, &model.TrafficHourlyStat{}, &model.UserNodeTraffic{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.User{ID: "u", Email: "a", Credential: "a", SubToken: "s"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.TrafficGrant{ID: "g", UserID: "u", QuotaBytes: 100}).Error; err != nil {
		t.Fatal(err)
	}
	svc := NewServerService(db)
	start := make(chan struct{})
	done := make(chan error, 32)
	for i := range 32 {
		go func() {
			<-start
			done <- svc.ReportBatch(fmt.Sprint(i%4), fmt.Sprint(i%16), []wire.UserTraffic{{Email: "a", Up: 20}})
		}()
	}
	close(start)
	for range 32 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	var g model.TrafficGrant
	var user model.User
	if db.First(&g).Error != nil || db.First(&user).Error != nil || g.UsedBytes != 100 || user.PackageUsedBytes != 100 || user.UpTotal != 320 {
		t.Fatal(g.UsedBytes, user.PackageUsedBytes, user.UpTotal)
	}
	rows, _, err := NewTrafficService(db).List("u", "", nil, nil, 1, 10)
	if err != nil || len(rows) != 4 || rows[0].UpBilled != 80 {
		t.Fatal(rows, err)
	}
}
