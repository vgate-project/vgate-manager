package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/vgate-project/vgate-manager/config"
	"github.com/vgate-project/vgate-manager/internal/api"
	"github.com/vgate-project/vgate-manager/internal/scheduler"
	"github.com/vgate-project/vgate-manager/internal/service"
)

func TestJobsAuthorizationAndExecution(t *testing.T) {
	db := setupTestDB(t)
	sql, _ := db.DB()
	sql.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&scheduler.Run{}); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.JWT.Secret = "test-secret"
	auth := service.NewAuthService(db, cfg.JWT.Secret, time.Hour, time.Hour)
	jobs := scheduler.New(db)
	app := api.BuildRouter(db, cfg, auth, service.NewSystemConfigService(db), &http.Server{}, jobs)
	token := bootstrapAdminAndLogin(t, db, app.Engine)
	if _, err := auth.CreateAdmin("staff", "StaffUser123", "admin"); err != nil {
		t.Fatal(err)
	}
	staff, _, _, err := auth.AdminLogin("staff", "StaffUser123")
	if err != nil {
		t.Fatal(err)
	}
	jobs.Start(context.Background())
	defer jobs.Stop()
	request := func(method, path, key string, code int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/admin/jobs"+path, nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	request("GET", "", "", 401)
	request("GET", "", staff, 403)
	request("POST", "/quota.reset/run", staff, 403)
	request("POST", "/invalid/run", token, 404)
	var list []scheduler.Status
	if err := json.Unmarshal(request("GET", "", token, 200), &list); err != nil || len(list) != 7 {
		t.Fatal(list, err)
	}
	request("POST", "/traffic.reminder/run", token, 202)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ready := true
		for _, s := range jobs.List() {
			if s.Running || s.Last == nil && s.Name != "traffic.alert" {
				ready = false
			}
			if s.Last != nil && s.Last.Error != "" {
				t.Fatal(s.Name, s.Last.Error)
			}
		}
		if ready {
			deadline = time.Time{}
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !deadline.IsZero() {
		t.Fatal("startup jobs did not finish")
	}
	var history []scheduler.Run
	if err := json.Unmarshal(request("GET", "/traffic.reminder/history", token, 200), &history); err != nil || len(history) != 1 || history[0].Trigger != "manual" {
		t.Fatal(history, err)
	}
}
