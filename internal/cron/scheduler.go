package cron

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/auzzybuilds/trellis/internal/store"
)

// Executor runs one job and returns its output text. Delivery is the
// executor's responsibility or the scheduler's Deliver callback.
type Executor func(ctx context.Context, job store.CronJob) (string, error)

// Deliverer sends a job result to a target such as "telegram:123".
type Deliverer func(ctx context.Context, target, text string) error

// Options configures a Scheduler.
type Options struct {
	Store      *store.Store
	Exec       Executor
	Deliver    Deliverer
	Missed     string // "run" (default) or "skip"
	Location   *time.Location
	Now        func() time.Time
	Tick       time.Duration
	LogPath    string
	JobTimeout time.Duration
}

// Scheduler runs due jobs and keeps their state in the store.
type Scheduler struct {
	store   *store.Store
	exec    Executor
	deliver Deliverer
	missed  string
	loc     *time.Location
	now     func() time.Time
	tick    time.Duration
	logPath string
	jobTO   time.Duration

	mu      sync.Mutex
	onRun   func(job store.CronJob, output string, err error)
	running map[string]bool
	wg      sync.WaitGroup
}

// New builds a Scheduler. Exec is required for jobs to do anything.
func New(opts Options) (*Scheduler, error) {
	if opts.Store == nil {
		return nil, errors.New("cron: store is required")
	}
	if opts.Missed == "" {
		opts.Missed = "run"
	}
	if opts.Missed != "run" && opts.Missed != "skip" {
		return nil, fmt.Errorf("cron: missed must be run or skip, got %q", opts.Missed)
	}
	if opts.Location == nil {
		opts.Location = time.Local
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Tick <= 0 {
		opts.Tick = time.Second
	}
	if opts.JobTimeout <= 0 {
		opts.JobTimeout = 10 * time.Minute
	}
	return &Scheduler{
		store: opts.Store, exec: opts.Exec, deliver: opts.Deliver, missed: opts.Missed,
		loc: opts.Location, now: opts.Now, tick: opts.Tick, logPath: opts.LogPath, jobTO: opts.JobTimeout,
		running: map[string]bool{},
	}, nil
}

// SetOnRun installs a callback invoked after each scheduled or manual run.
func (s *Scheduler) SetOnRun(fn func(job store.CronJob, output string, err error)) {
	s.mu.Lock()
	s.onRun = fn
	s.mu.Unlock()
}

// Location returns the scheduler's time zone.
func (s *Scheduler) Location() *time.Location { return s.loc }

// Next returns the next fire time for an expression after t.
func (s *Scheduler) Next(expr string, after time.Time) (time.Time, error) {
	sched, err := Parse(expr)
	if err != nil {
		return time.Time{}, err
	}
	return sched.Next(after.In(s.loc)), nil
}

// newID generates a short random job id.
func newID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("job-%d", time.Now().UnixNano())
	}
	return "job-" + hex.EncodeToString(b[:])
}

// Add validates and stores a new job, filling ID, CreatedAt and NextRun.
func (s *Scheduler) Add(job store.CronJob) (*store.CronJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addLocked(job)
}

func (s *Scheduler) addLocked(job store.CronJob) (*store.CronJob, error) {
	if _, err := Parse(job.Schedule); err != nil {
		return nil, err
	}
	if job.Prompt == "" && job.Skill == "" {
		return nil, errors.New("cron: job needs a prompt or a skill")
	}
	if job.Deliver == "" {
		job.Deliver = "local"
	}
	if job.Missed == "" {
		job.Missed = "inherit"
	}
	if job.Missed != "inherit" && job.Missed != "run" && job.Missed != "skip" {
		return nil, fmt.Errorf("cron: missed must be inherit, run or skip, got %q", job.Missed)
	}
	if job.ID == "" {
		job.ID = newID()
	}
	now := s.now().In(s.loc)
	if job.CreatedAt.IsZero() {
		job.CreatedAt = now
	}
	next, err := s.Next(job.Schedule, now)
	if err != nil {
		return nil, err
	}
	if next.IsZero() {
		return nil, fmt.Errorf("cron: schedule %q never fires (check the day and month)", job.Schedule)
	}
	job.NextRun = next
	job.Enabled = true
	if err := s.store.AddCronJob(job); err != nil {
		return nil, err
	}
	return &job, nil
}

// Remove deletes a job.
func (s *Scheduler) Remove(id string) (bool, error) {
	return s.store.RemoveCronJob(id)
}

// RunNow executes a job immediately, records the run and delivers the output.
func (s *Scheduler) RunNow(ctx context.Context, id string) (string, error) {
	job, err := s.store.GetCronJob(id)
	if err != nil {
		return "", fmt.Errorf("cron: job %q: %w", id, err)
	}
	started := s.now()
	output, runErr := s.execute(ctx, *job)
	finished := s.now()
	_ = s.store.RecordCronRun(id, started, finished, runErr == nil, output)
	if err := s.deliverOutput(ctx, *job, output, runErr); err != nil && runErr == nil {
		runErr = err
	}
	s.notify(*job, output, runErr)
	return output, runErr
}

func (s *Scheduler) execute(ctx context.Context, job store.CronJob) (string, error) {
	if s.exec == nil {
		return "", errors.New("cron: no executor configured")
	}
	cctx, cancel := context.WithTimeout(ctx, s.jobTO)
	defer cancel()
	out, err := s.exec(cctx, job)
	if err != nil {
		if out == "" {
			out = "error: " + err.Error()
		} else {
			out += "\nerror: " + err.Error()
		}
	}
	return out, err
}

// deliverOutput sends output to the job's target. "local" is handled by the
// executor's log or the scheduler's local log.
func (s *Scheduler) deliverOutput(ctx context.Context, job store.CronJob, output string, runErr error) error {
	target := job.Deliver
	if target == "" {
		target = "local"
	}
	if s.deliver == nil {
		if target == "local" {
			return nil
		}
		return fmt.Errorf("cron: no deliverer configured for target %q", target)
	}
	text := output
	if runErr != nil && text == "" {
		text = "job failed: " + runErr.Error()
	}
	return s.deliver(ctx, target, text)
}

func (s *Scheduler) notify(job store.CronJob, output string, err error) {
	s.mu.Lock()
	fn := s.onRun
	s.mu.Unlock()
	if fn != nil {
		fn(job, output, err)
	}
}

// Tick runs every job whose NextRun is due and returns the ids it ran.
// Concurrent calls are safe: a job already running is skipped.
func (s *Scheduler) Tick(ctx context.Context) []string {
	jobs, err := s.store.ListCronJobs()
	if err != nil {
		return nil
	}
	now := s.now().In(s.loc)
	var ran []string
	for _, job := range jobs {
		if !job.Enabled || job.NextRun.IsZero() || now.Before(job.NextRun) {
			continue
		}
		if !s.claim(job.ID) {
			continue
		}
		ran = append(ran, job.ID)
		s.goRun(ctx, job)
	}
	return ran
}

// goRun starts one claimed job and tracks it so Start can wait for running
// jobs before the caller closes the store.
func (s *Scheduler) goRun(ctx context.Context, job store.CronJob) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.runClaimed(ctx, job)
	}()
}

// runClaimed executes a claimed job, records the run, advances NextRun,
// delivers the output and notifies the callback.
func (s *Scheduler) runClaimed(ctx context.Context, job store.CronJob) {
	defer s.release(job.ID)
	started := s.now()
	out, runErr := s.execute(ctx, job)
	finished := s.now()
	_ = s.store.RecordCronRun(job.ID, started, finished, runErr == nil, out)
	next, _ := s.Next(job.Schedule, finished.In(s.loc))
	_ = s.store.SetCronRun(job.ID, finished, next)
	if derr := s.deliverOutput(ctx, job, out, runErr); derr != nil && runErr == nil {
		runErr = derr
	}
	s.notify(job, out, runErr)
}

func (s *Scheduler) claim(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[id] {
		return false
	}
	s.running[id] = true
	return true
}

func (s *Scheduler) release(id string) {
	s.mu.Lock()
	delete(s.running, id)
	s.mu.Unlock()
}

// CatchUp handles jobs that became due while Trellis was not running. A job
// that is due now is either executed once (policy run) or skipped (policy
// skip) and its NextRun is moved forward. It returns the ids that ran.
func (s *Scheduler) CatchUp(ctx context.Context) []string {
	jobs, err := s.store.ListCronJobs()
	if err != nil {
		return nil
	}
	now := s.now().In(s.loc)
	var ran []string
	for _, job := range jobs {
		if !job.Enabled {
			continue
		}
		if job.NextRun.IsZero() {
			next, err := s.Next(job.Schedule, now)
			if err != nil {
				continue
			}
			_ = s.store.SetCronRun(job.ID, job.LastRun, next)
			continue
		}
		if now.Before(job.NextRun) {
			continue
		}
		policy := job.Missed
		if policy == "" || policy == "inherit" {
			policy = s.missed
		}
		if policy == "run" && s.claim(job.ID) {
			ran = append(ran, job.ID)
			s.goRun(ctx, job)
			continue
		}
		// Skip: move the next run forward to after now.
		next, err := s.Next(job.Schedule, now)
		if err == nil {
			_ = s.store.SetCronRun(job.ID, job.LastRun, next)
		}
	}
	return ran
}

// Start performs catch-up and then runs Tick on every interval until ctx is
// cancelled.
func (s *Scheduler) Start(ctx context.Context) error {
	s.CatchUp(ctx)
	ticker := time.NewTicker(s.tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// Wait for running jobs so the caller can close the store safely.
			s.wg.Wait()
			return ctx.Err()
		case <-ticker.C:
			s.Tick(ctx)
		}
	}
}

// LogPath returns the configured local log path.
func (s *Scheduler) LogPath() string { return s.logPath }
