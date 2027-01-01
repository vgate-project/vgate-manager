// Package cmd provides the cobra CLI for the vgate manager.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vgate-project/vgate-manager/config"
	"github.com/vgate-project/vgate-manager/internal/api"
	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/scheduler"
	"github.com/vgate-project/vgate-manager/internal/service"

	"github.com/glebarez/sqlite"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var cfgFile string
var captchaEnabled bool

var rootCmd = &cobra.Command{
	Use:   "vgate-manager",
	Short: "vgate manager API server",
	Run: func(cmd *cobra.Command, args []string) {
		run(cmd)
	},
}

func init() {
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file (default is ./config.yml)")
	rootCmd.PersistentFlags().BoolVar(&captchaEnabled, "captcha-enabled", false, "enable Cloudflare Turnstile captcha on auth endpoints (overrides DB setting only when explicitly set)")
}

// Execute is the single entry point called from main().
func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(cmd *cobra.Command) {
	cfg, err := config.Load(cfgFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		os.Exit(1)
	}

	// Initial logger from config.yml defaults; re-applied below once DB-backed
	// overrides (log.level / log.format) are loaded.
	applyLogger(cfg.Log)

	db, err := initDB(cfg)
	if err != nil {
		log.Fatalf("failed to init database: %v", err)
	}

	if err := db.AutoMigrate(
		&scheduler.Run{}, &model.Admin{},
		&model.Node{},
		&model.User{},
		&model.UserNode{},
		&model.UserNodeTraffic{},
		&model.TrafficHourlyStat{}, &model.TrafficReport{},
		&model.RefreshToken{},
		&model.SystemConfig{},
		&model.InviteCode{},
		&model.EmailVerification{},
		&model.RedemptionCode{},
		&model.RedemptionRecord{},
		&model.Announcement{},
		&model.Plan{},
		&model.TrafficPackage{},
		&model.TrafficGrant{},
		&model.Order{},
		&model.BalanceTransaction{},
		&model.Ticket{},
		&model.TicketMessage{},
		&model.TicketReadState{},
	); err != nil {
		log.Fatalf("failed to migrate database: %v", err)
	}

	// migrations must be called in order
	migrations(db)

	// Merge DB-backed runtime config overrides on top of config.yml defaults.
	// If the DB read fails we fall back to config.yml so the service still
	// starts; the failure is logged but non-fatal. ApplyOverrides also writes
	// any missing migrated key's DefaultConfig value back into the database.
	sysCfg := service.NewSystemConfigService(db)
	merged := cfg
	if dbCfg, err := sysCfg.ApplyOverrides(cfg); err != nil {
		log.Warnf("system-config override failed, using config.yml defaults: %v", err)
	} else {
		merged = dbCfg
	}
	// Re-apply logger now that DB overrides for log.level / log.format are known.
	applyLogger(merged.Log)

	// An explicit --captcha-enabled flag overrides the DB-backed captcha switch
	// at startup; when the flag is omitted we leave the runtime/existing DB
	// value untouched so an admin can still toggle it live.
	if cmd.PersistentFlags().Changed("captcha-enabled") {
		if err := sysCfg.SetAll(map[string]string{
			service.CfgKeyCaptchaTurnstileEnabled: strconv.FormatBool(captchaEnabled),
		}); err != nil {
			log.Warnf("failed to apply --captcha-enabled flag: %v", err)
		} else {
			state := "disabled"
			if captchaEnabled {
				state = "enabled"
			}
			log.Infof("captcha (Turnstile) %s via --captcha-enabled flag", state)
		}
	}

	// Auth service + first-run admin bootstrap (config-seeded, idempotent).
	authSvc := service.NewAuthService(db, merged.JWT.Secret,
		time.Duration(merged.JWT.AccessTTLSecs)*time.Second,
		time.Duration(merged.JWT.RefreshTTLSecs)*time.Second)
	authSvc.SetConfigService(sysCfg)
	if pw, err := authSvc.BootstrapAdmin(merged.Admin.Bootstrap.Username, merged.Admin.Bootstrap.Password); err != nil {
		log.Errorf("admin bootstrap: %v", err)
	} else if pw != "" {
		log.Warnf("=================================================================")
		log.Warnf(" INITIAL ADMIN CREATED — username: %s  password: %s", merged.Admin.Bootstrap.Username, pw)
		log.Warnf(" This password is shown ONLY ONCE. Save it now; it cannot be recovered.")
		log.Warnf("=================================================================")
	} else {
		log.Infof("admin bootstrap complete (default admin: %s)", merged.Admin.Bootstrap.Username)
	}

	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", merged.Server.Port),
		ReadTimeout:  time.Duration(merged.Server.ReadTimeoutSecs) * time.Second,
		WriteTimeout: time.Duration(merged.Server.WriteTimeoutSecs) * time.Second,
	}
	jobs := scheduler.New(db)
	app := api.BuildRouter(db, merged, authSvc, sysCfg, srv, jobs)
	srv.Handler = app.Engine
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	jobs.Start(ctx)
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()
	log.Infof("vgate manager listening on %s", srv.Addr)
	select {
	case <-ctx.Done():
	case err := <-done:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server error: %v", err)
		}
	}
	cancel()
	shutdown, release := context.WithTimeout(context.Background(), 45*time.Second)
	defer release()
	stopped := make(chan struct{})
	go func() { jobs.Stop(); app.StopBot(); close(stopped) }()
	if err := srv.Shutdown(shutdown); err != nil {
		log.Warn(err)
	}
	select {
	case <-shutdown.Done():
		log.Warn("shutdown timeout")
	case <-stopped:
	}
}

// applyLogger configures the global logrus logger from the given LogConfig.
func applyLogger(lc config.LogConfig) {
	level, err := log.ParseLevel(lc.Level)
	if err != nil {
		level = log.InfoLevel
	}
	log.SetLevel(level)
	if lc.Format == "json" {
		log.SetFormatter(&log.JSONFormatter{})
	} else {
		log.SetFormatter(&log.TextFormatter{FullTimestamp: true})
	}
}

func initDB(cfg *config.Config) (*gorm.DB, error) {
	var dialector gorm.Dialector
	switch cfg.DB.Dialect {
	case "postgres":
		dialector = postgres.Open(cfg.DB.DSN)
	default:
		// Give concurrent startup jobs and reports time to release SQLite's
		// writer lock. Respect an explicit timeout in the deployment DSN.
		dsn := cfg.DB.DSN
		if !strings.Contains(strings.ToLower(dsn), "busy_timeout") {
			sep := "?"
			if strings.Contains(dsn, "?") {
				sep = "&"
			}
			dsn += sep + "_pragma=busy_timeout(5000)"
		}
		dialector = sqlite.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{})
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(cfg.DB.MaxOpenConns)
	sqlDB.SetMaxIdleConns(cfg.DB.MaxIdleConns)
	return db, nil
}
