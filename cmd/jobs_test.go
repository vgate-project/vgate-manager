package cmd

import (
	"path/filepath"
	"testing"

	"github.com/vgate-project/vgate-manager/config"
)

func TestJobSQLiteBusyTimeout(t *testing.T) {
	for suffix, want := range map[string]int{"": 5000, "?_pragma=busy_timeout(1234)": 1234} {
		cfg := config.DefaultConfig()
		cfg.DB = config.DBConfig{Dialect: "sqlite", DSN: filepath.Join(t.TempDir(), "jobs.db") + suffix, MaxIdleConns: 1, MaxOpenConns: 2}
		db, err := initDB(cfg)
		if err != nil {
			t.Fatal(err)
		}
		sql, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		var got int
		if err = sql.QueryRow("PRAGMA busy_timeout").Scan(&got); err != nil || got != want {
			t.Fatal(err, got, want)
		}
		sql.Close()
	}
}
