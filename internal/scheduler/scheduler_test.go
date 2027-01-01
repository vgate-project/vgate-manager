package scheduler

import (
	"context"
	"errors"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"testing"
	"time"
)

func TestSerialManualHistoryAndShutdown(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.AutoMigrate(&Run{}); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	j := Job{Name: "example", Next: Every(time.Hour), Timeout: time.Second, Run: func(ctx context.Context) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	s := New(db)
	s.Register(j)
	s.Start(context.Background())
	if s.Trigger("other") != ErrUnknown || s.Trigger(j.Name) != nil {
		t.Fatal("trigger")
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
	if s.Trigger(j.Name) != ErrBusy || !s.List()[0].Running {
		t.Fatal("overlap")
	}
	close(release)
	until := time.Now().Add(2 * time.Second)
	for s.List()[0].Running && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	s.Stop()
	s = New(db)
	s.Register(j)
	s.Start(context.Background())
	defer s.Stop()
	h := s.History(j.Name)
	if len(h) != 1 || h[0].Error != "" || h[0].Trigger != "manual" {
		t.Fatal(h)
	}
}
func TestPanicAndTimeout(t *testing.T) {
	j := Job{Timeout: time.Millisecond, Run: func(context.Context) error { panic("boom") }}
	if execute(context.Background(), j) == nil {
		t.Fatal("panic escaped")
	}
	j.Run = func(ctx context.Context) error { <-ctx.Done(); return nil }
	if !errors.Is(execute(context.Background(), j), context.DeadlineExceeded) {
		t.Fatal("no deadline")
	}
}
