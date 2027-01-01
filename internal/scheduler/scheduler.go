// Package scheduler runs one serial worker per registered job.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

type triggerKey struct{}

func IsEvent(ctx context.Context) bool { return ctx.Value(triggerKey{}) == "event" }

type Job struct {
	Name, Schedule        string
	Next                  func(time.Time) time.Time
	Immediate, Persistent bool
	Timeout               time.Duration
	KeepEventSchedule     bool
	Calendar              bool
	Run                   func(context.Context) error
}

func Every(d time.Duration) func(time.Time) time.Time {
	return func(t time.Time) time.Time { return t.Add(d) }
}

type Run struct {
	ID       uint64    `gorm:"primaryKey" json:"id"`
	Name     string    `gorm:"index" json:"name"`
	Trigger  string    `json:"trigger"`
	Started  time.Time `gorm:"index" json:"started"`
	Duration int64     `json:"duration_ms"`
	Error    string    `json:"error,omitempty"`
}

func (Run) TableName() string { return "scheduler_runs" }

type Status struct {
	Name     string    `json:"name"`
	Schedule string    `json:"schedule"`
	Running  bool      `json:"running"`
	Next     time.Time `json:"next"`
	Last     *Run      `json:"last,omitempty"`
}
type worker struct {
	job           Job
	status        Status
	manual, event chan struct{}
	history       []Run
}
type Scheduler struct {
	mu     sync.Mutex
	jobs   []*worker
	db     *gorm.DB
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func New(db *gorm.DB) *Scheduler { return &Scheduler{db: db} }
func (s *Scheduler) find(name string) *worker {
	for _, w := range s.jobs {
		if w.job.Name == name {
			return w
		}
	}
	return nil
}
func (s *Scheduler) Register(j Job) {
	if s.find(j.Name) != nil || j.Name == "" || j.Next == nil || j.Run == nil || j.Timeout <= 0 {
		panic("invalid job: " + j.Name)
	}
	w := &worker{job: j, status: Status{Name: j.Name, Schedule: j.Schedule}, manual: make(chan struct{}, 1), event: make(chan struct{}, 1)}
	s.jobs = append(s.jobs, w)
}
func (s *Scheduler) Start(parent context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	s.cancel = cancel
	for _, w := range s.jobs {
		if s.db != nil {
			if err := s.db.Where("name = ?", w.job.Name).Order("id DESC").Limit(20).Find(&w.history).Error; err != nil {
				log.Warn(err)
			}
			if len(w.history) > 0 {
				w.status.Last = &w.history[0]
			}
		}
		w.status.Next = w.job.Next(time.Now())
		if w.job.Immediate {
			w.status.Next = time.Now()
		}
		s.wg.Add(1)
		go s.loop(ctx, w)
	}
}
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.mu.Unlock()
	s.wg.Wait()
}
func (s *Scheduler) List() []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Status, 0, len(s.jobs))
	for _, w := range s.jobs {
		out = append(out, w.status)
	}
	return out
}
func (s *Scheduler) History(name string) []Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.find(name); w != nil {
		return append([]Run{}, w.history...)
	}
	return nil
}

var ErrBusy = errors.New("job already running or scheduler stopped")
var ErrUnknown = errors.New("unknown job")

func (s *Scheduler) Trigger(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.find(name)
	if w == nil {
		return ErrUnknown
	}
	if w.status.Running || s.cancel == nil {
		return ErrBusy
	}
	w.status.Running = true
	w.manual <- struct{}{}
	return nil
}

// Coalesce events received while the previous run is still in flight.
func (s *Scheduler) Notify(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.find(name); w != nil {
		select {
		case w.event <- struct{}{}:
		default:
		}
	}
}
func (s *Scheduler) loop(ctx context.Context, w *worker) {
	defer s.wg.Done()
	failures := 0
	for ctx.Err() == nil {
		s.mu.Lock()
		next := w.status.Next
		s.mu.Unlock()
		timer := time.NewTimer(time.Until(next))
		trigger := "scheduled"
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-w.event:
			trigger = "event"
		case <-w.manual:
			trigger = "manual"
		}
		timer.Stop()
		s.mu.Lock()
		if trigger != "manual" && w.status.Running {
			if trigger == "event" {
				select {
				case w.event <- struct{}{}:
				default:
				}
			}
			<-w.manual
			trigger = "manual"
		}
		w.status.Running = true
		s.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		run := Run{Name: w.job.Name, Started: time.Now(), Trigger: trigger}
		err := execute(context.WithValue(ctx, triggerKey{}, trigger), w.job)
		run.Duration = time.Since(run.Started).Milliseconds()
		if trigger != "event" || !w.job.KeepEventSchedule {
			// A manual run just before a calendar boundary may finish after it.
			// Preserve the missed tick so a due check still takes place.
			next = w.job.Next(run.Started)
			if !next.After(time.Now()) && !w.job.Calendar {
				next = w.job.Next(time.Now())
			}
		}
		if err != nil {
			log.Errorf("job %s: %v", run.Name, err)
			run.Error = "Execution failed. Check Manager logs."
			if errors.Is(err, context.DeadlineExceeded) {
				run.Error = "Execution timed out"
			}
			failures++
			retry := time.Now().Add(time.Minute << min(failures-1, 5))
			if retry.Before(next) {
				next = retry
			}
		} else {
			failures = 0
		}
		if s.db != nil && (w.job.Persistent || err != nil || trigger == "manual") {
			if e := s.db.Create(&run).Error; e != nil {
				log.Warnf("job history: %v", e)
			}
		}
		s.mu.Lock()
		w.status.Running = false
		w.status.Next = next
		w.status.Last = &run
		w.history = append([]Run{run}, w.history[:min(len(w.history), 19)]...)
		s.mu.Unlock()
	}
}
func execute(parent context.Context, j Job) (err error) {
	ctx, cancel := context.WithTimeout(parent, j.Timeout)
	defer cancel()
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("panic: %v\n%s", v, debug.Stack())
		}
	}()
	if err = j.Run(ctx); err == nil {
		err = ctx.Err()
	}
	return
}
