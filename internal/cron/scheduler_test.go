package cron

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/verkstaddev/trellis/internal/store"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func newScheduler(t *testing.T, opts Options) (*Scheduler, *store.Store, *testClock) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "cron.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	clk := &testClock{t: at("2026-03-04 08:00")}
	opts.Store = st
	if opts.Now == nil {
		opts.Now = clk.Now
	}
	if opts.Location == nil {
		opts.Location = time.UTC
	}
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return s, st, clk
}

func TestSchedulerNewValidation(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("nil store should fail")
	}
	st := openStore(t)
	for _, missed := range []string{"run", "skip", "never"} {
		_, err := New(Options{Store: st, Missed: missed})
		if missed == "never" && err == nil {
			t.Error("invalid missed policy should fail")
		}
		if missed != "never" && err != nil {
			t.Errorf("missed %q: %v", missed, err)
		}
	}
	s, err := New(Options{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	if s.Location() != time.Local {
		t.Errorf("default location = %v", s.Location())
	}
	if s.LogPath() != "" {
		t.Errorf("default log path = %q", s.LogPath())
	}
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestSchedulerAdd(t *testing.T) {
	ran := make(chan string, 4)
	s, st, _ := newScheduler(t, Options{
		Exec: func(ctx context.Context, job store.CronJob) (string, error) {
			ran <- job.ID
			return "output for " + job.ID, nil
		},
	})
	if _, err := s.Add(store.CronJob{Schedule: "bad", Prompt: "x"}); err == nil {
		t.Error("bad schedule should fail")
	}
	if _, err := s.Add(store.CronJob{Schedule: "* * * * *"}); err == nil {
		t.Error("job without prompt or skill should fail")
	}
	if _, err := s.Add(store.CronJob{Schedule: "* * * * *", Prompt: "x", Missed: "sometimes"}); err == nil {
		t.Error("bad missed value should fail")
	}
	job, err := s.Add(store.CronJob{Schedule: "0 9 * * *", Prompt: "daily check", Skill: "deploy-site"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(job.ID, "job-") || len(job.ID) < 8 {
		t.Errorf("generated id = %q", job.ID)
	}
	if !job.Enabled || job.Deliver != "local" || job.Missed != "inherit" {
		t.Errorf("defaults = %+v", job)
	}
	if !job.NextRun.Equal(at("2026-03-04 09:00")) {
		t.Errorf("NextRun = %v", job.NextRun)
	}
	if !job.CreatedAt.Equal(at("2026-03-04 08:00")) {
		t.Errorf("CreatedAt = %v", job.CreatedAt)
	}
	stored, err := st.GetCronJob(job.ID)
	if err != nil || stored.Prompt != "daily check" || stored.Skill != "deploy-site" {
		t.Fatalf("stored job = %+v, %v", stored, err)
	}
	// Explicit id, deliver and missed are kept.
	j2, err := s.Add(store.CronJob{ID: "fixed", Schedule: "*/5 * * * *", Skill: "typo-fix", Deliver: "telegram:42", Missed: "skip"})
	if err != nil {
		t.Fatal(err)
	}
	if j2.ID != "fixed" || j2.Deliver != "telegram:42" || j2.Missed != "skip" || !j2.NextRun.Equal(at("2026-03-04 08:05")) {
		t.Errorf("j2 = %+v", j2)
	}
	// Duplicate explicit id surfaces the store error.
	if _, err := s.Add(store.CronJob{ID: "fixed", Schedule: "* * * * *", Prompt: "dup"}); err == nil {
		t.Error("duplicate id should fail")
	}
	if _, err := s.Next("nope", at("2026-03-04 08:00")); err == nil {
		t.Error("Next with a bad expression should fail")
	}
	if next, err := s.Next("0 9 * * *", at("2026-03-04 10:00")); err != nil || !next.Equal(at("2026-03-05 09:00")) {
		t.Errorf("Next = %v, %v", next, err)
	}
	_ = ran
}

func TestSchedulerRunNow(t *testing.T) {
	var gotJob store.CronJob
	var delivered []string
	type note struct {
		id  string
		out string
		err error
	}
	notes := make(chan note, 4)
	s, st, clk := newScheduler(t, Options{
		Exec: func(ctx context.Context, job store.CronJob) (string, error) {
			gotJob = job
			if strings.Contains(job.Prompt, "fail") {
				return "partial output", errors.New("executor broke")
			}
			return "job done: " + job.Prompt, nil
		},
		Deliver: func(ctx context.Context, target, text string) error {
			delivered = append(delivered, target+"::"+text)
			return nil
		},
	})
	s.SetOnRun(func(job store.CronJob, output string, err error) {
		notes <- note{job.ID, output, err}
	})
	job, err := s.Add(store.CronJob{ID: "j1", Schedule: "0 9 * * *", Prompt: "say hello", Deliver: "discord:9"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.RunNow(context.Background(), "j1")
	if err != nil || out != "job done: say hello" {
		t.Fatalf("RunNow = %q, %v", out, err)
	}
	if gotJob.ID != job.ID || gotJob.Prompt != "say hello" {
		t.Errorf("executor job = %+v", gotJob)
	}
	if len(delivered) != 1 || delivered[0] != "discord:9::job done: say hello" {
		t.Errorf("delivered = %v", delivered)
	}
	n := <-notes
	if n.id != "j1" || n.err != nil || n.out != "job done: say hello" {
		t.Errorf("note = %+v", n)
	}
	clk.Set(at("2026-03-04 08:10"))
	_, _ = s.RunNow(context.Background(), "j1")
	runs, _ := st.ListCronRuns("j1", 10)
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(runs))
	}
	if !runs[0].OK || !runs[0].FinishedAt.Equal(at("2026-03-04 08:10")) || runs[0].Output != "job done: say hello" {
		t.Errorf("latest run = %+v", runs[0])
	}
	<-notes

	// Failing job: output is returned, error recorded, still delivered.
	if _, err := s.Add(store.CronJob{ID: "j2", Schedule: "0 9 * * *", Prompt: "please fail", Deliver: "local"}); err != nil {
		t.Fatal(err)
	}
	out, err = s.RunNow(context.Background(), "j2")
	if err == nil || !strings.Contains(err.Error(), "executor broke") {
		t.Fatalf("failing RunNow error = %v", err)
	}
	if !strings.Contains(out, "partial output") || !strings.Contains(out, "executor broke") {
		t.Errorf("failing output = %q", out)
	}
	runs, _ = st.ListCronRuns("j2", 10)
	if len(runs) != 1 || runs[0].OK {
		t.Errorf("failed run record = %+v", runs)
	}
	<-notes
	if len(delivered) != 3 {
		t.Errorf("delivered count = %d: %v", len(delivered), delivered)
	}
	// Unknown job id.
	if _, err := s.RunNow(context.Background(), "nope"); err == nil {
		t.Error("RunNow on missing job should fail")
	}
}

func TestSchedulerErrors(t *testing.T) {
	// No executor configured.
	s, _, _ := newScheduler(t, Options{})
	if _, err := s.Add(store.CronJob{ID: "j", Schedule: "* * * * *", Prompt: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunNow(context.Background(), "j"); err == nil || !strings.Contains(err.Error(), "no executor") {
		t.Errorf("no executor error = %v", err)
	}
	// Non-local target without a deliverer.
	s2, _, _ := newScheduler(t, Options{Exec: func(context.Context, store.CronJob) (string, error) { return "ok", nil }})
	_, _ = s2.Add(store.CronJob{ID: "remote", Schedule: "* * * * *", Prompt: "x", Deliver: "telegram:1"})
	if _, err := s2.RunNow(context.Background(), "remote"); err == nil || !strings.Contains(err.Error(), "no deliverer") {
		t.Errorf("no deliverer error = %v", err)
	}
	// Executor errors with empty output still fill the text with the error.
	s3, _, _ := newScheduler(t, Options{Exec: func(context.Context, store.CronJob) (string, error) { return "", errors.New("boom") }})
	_, _ = s3.Add(store.CronJob{ID: "bad", Schedule: "* * * * *", Prompt: "x"})
	out, err := s3.RunNow(context.Background(), "bad")
	if err == nil || !strings.Contains(out, "error: boom") {
		t.Errorf("bad output = %q, err = %v", out, err)
	}
	// A deliverer error is reported when the run itself succeeded.
	s4, _, _ := newScheduler(t, Options{
		Exec:    func(context.Context, store.CronJob) (string, error) { return "ok", nil },
		Deliver: func(context.Context, string, string) error { return errors.New("send failed") },
	})
	_, _ = s4.Add(store.CronJob{ID: "d", Schedule: "* * * * *", Prompt: "x", Deliver: "discord:1"})
	if _, err := s4.RunNow(context.Background(), "d"); err == nil || !strings.Contains(err.Error(), "send failed") {
		t.Errorf("deliver error = %v", err)
	}
	// Remove deletes the job and its history.
	if ok, err := s4.Remove("d"); err != nil || !ok {
		t.Errorf("Remove = %v, %v", ok, err)
	}
	if ok, _ := s4.Remove("d"); ok {
		t.Error("second Remove should report false")
	}
}

func TestSchedulerTick(t *testing.T) {
	done := make(chan string, 10)
	s, st, clk := newScheduler(t, Options{
		Exec: func(ctx context.Context, job store.CronJob) (string, error) {
			return "ran " + job.ID, nil
		},
	})
	s.SetOnRun(func(job store.CronJob, output string, err error) {
		done <- job.ID
	})
	due, _ := s.Add(store.CronJob{ID: "due", Schedule: "0 7 * * *", Prompt: "due job"})
	later, _ := s.Add(store.CronJob{ID: "later", Schedule: "0 10 5 3 *", Prompt: "later job"})
	disabled, _ := s.Add(store.CronJob{ID: "off", Schedule: "*/5 * * * *", Prompt: "off job"})
	disabled.Enabled = false
	if err := st.UpdateCronJob(*disabled); err != nil {
		t.Fatal(err)
	}
	// Before due time nothing runs.
	if ids := s.Tick(context.Background()); len(ids) != 0 {
		t.Fatalf("early Tick ran %v", ids)
	}
	clk.Set(due.NextRun)
	ran := s.Tick(context.Background())
	if len(ran) != 1 || ran[0] != "due" {
		t.Fatalf("Tick ran %v, want [due]", ran)
	}
	select {
	case id := <-done:
		if id != "due" {
			t.Errorf("onRun id = %q", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("job did not finish")
	}
	// Wait for the run bookkeeping to settle, then check the next run moved on.
	deadline := time.Now().Add(3 * time.Second)
	for {
		j, _ := st.GetCronJob("due")
		if j.LastRun.Equal(clk.Now()) {
			if !j.NextRun.Equal(at("2026-03-06 07:00")) {
				t.Errorf("next run after tick = %v", j.NextRun)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job state not updated: %+v", j)
		}
		time.Sleep(10 * time.Millisecond)
	}
	runs, _ := st.ListCronRuns("due", 10)
	if len(runs) != 1 || !runs[0].OK || runs[0].Output != "ran due" {
		t.Errorf("runs = %+v", runs)
	}
	// Tick again at the same time: nothing is due.
	if ids := s.Tick(context.Background()); len(ids) != 0 {
		t.Errorf("second Tick ran %v", ids)
	}
	// At 10:00 the second job runs; disabled job stays off.
	clk.Set(later.NextRun)
	ran = s.Tick(context.Background())
	if len(ran) != 1 || ran[0] != "later" {
		t.Fatalf("Tick at 10:00 ran %v", ran)
	}
	<-done
	if j, _ := st.GetCronJob("off"); !j.LastRun.IsZero() {
		t.Errorf("disabled job ran: %+v", j)
	}
}

func TestSchedulerTickSkipsRunningJob(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{}, 2)
	s, _, clk := newScheduler(t, Options{
		Exec: func(ctx context.Context, job store.CronJob) (string, error) {
			close(started)
			<-release
			return "finished", nil
		},
	})
	s.SetOnRun(func(job store.CronJob, output string, err error) { done <- struct{}{} })
	job, _ := s.Add(store.CronJob{ID: "slow", Schedule: "*/5 * * * *", Prompt: "slow job"})
	clk.Set(job.NextRun)
	if ran := s.Tick(context.Background()); len(ran) != 1 {
		t.Fatalf("first Tick = %v", ran)
	}
	<-started
	// While the job is running, another Tick must not claim it.
	if ran := s.Tick(context.Background()); len(ran) != 0 {
		t.Fatalf("concurrent Tick ran %v", ran)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not finish")
	}
}

func TestSchedulerCatchUp(t *testing.T) {
	t.Run("run policy runs once", func(t *testing.T) {
		done := make(chan struct{}, 4)
		s, st, clk := newScheduler(t, Options{
			Missed: "run",
			Exec:   func(ctx context.Context, job store.CronJob) (string, error) { return "caught up " + job.ID, nil },
		})
		s.SetOnRun(func(job store.CronJob, output string, err error) { done <- struct{}{} })
		job, _ := s.Add(store.CronJob{ID: "missed", Schedule: "0 9 * * *", Prompt: "daily"})
		// Simulate the process being down for three days.
		clk.Set(at("2026-03-07 12:00"))
		ran := s.CatchUp(context.Background())
		if len(ran) != 1 || ran[0] != "missed" {
			t.Fatalf("CatchUp = %v", ran)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("catch-up job did not finish")
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			j, _ := st.GetCronJob(job.ID)
			if j.LastRun.Equal(at("2026-03-07 12:00")) {
				if !j.NextRun.Equal(at("2026-03-08 09:00")) {
					t.Errorf("next after catch-up = %v", j.NextRun)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("job state not updated: %+v", j)
			}
			time.Sleep(10 * time.Millisecond)
		}
		runs, _ := st.ListCronRuns("missed", 10)
		if len(runs) != 1 {
			t.Fatalf("missed job should run exactly once, got %d runs", len(runs))
		}
		// A second CatchUp at the same time does nothing.
		if ran := s.CatchUp(context.Background()); len(ran) != 0 {
			t.Errorf("second CatchUp ran %v", ran)
		}
	})
	t.Run("skip policy moves next forward", func(t *testing.T) {
		s, st, clk := newScheduler(t, Options{
			Missed: "skip",
			Exec:   func(ctx context.Context, job store.CronJob) (string, error) { return "should not run", nil },
		})
		job, _ := s.Add(store.CronJob{ID: "skipped", Schedule: "0 9 * * *", Prompt: "daily"})
		clk.Set(at("2026-03-07 12:00"))
		if ran := s.CatchUp(context.Background()); len(ran) != 0 {
			t.Fatalf("skip policy ran %v", ran)
		}
		j, _ := st.GetCronJob(job.ID)
		if !j.LastRun.IsZero() {
			t.Errorf("skipped job has LastRun %v", j.LastRun)
		}
		if !j.NextRun.Equal(at("2026-03-08 09:00")) {
			t.Errorf("next after skip = %v, want 2026-03-08 09:00", j.NextRun)
		}
		if runs, _ := st.ListCronRuns(job.ID, 10); len(runs) != 0 {
			t.Errorf("skipped job recorded runs: %+v", runs)
		}
	})
	t.Run("per job policy overrides scheduler", func(t *testing.T) {
		s, st, clk := newScheduler(t, Options{
			Missed: "skip",
			Exec:   func(ctx context.Context, job store.CronJob) (string, error) { return "ran " + job.ID, nil },
		})
		done := make(chan struct{}, 2)
		s.SetOnRun(func(job store.CronJob, output string, err error) { done <- struct{}{} })
		_, _ = s.Add(store.CronJob{ID: "force", Schedule: "0 9 * * *", Prompt: "run me", Missed: "run"})
		_, _ = s.Add(store.CronJob{ID: "skipme", Schedule: "0 9 * * *", Prompt: "skip me", Missed: "skip"})
		clk.Set(at("2026-03-07 12:00"))
		ran := s.CatchUp(context.Background())
		if len(ran) != 1 || ran[0] != "force" {
			t.Fatalf("CatchUp = %v", ran)
		}
		<-done
		time.Sleep(20 * time.Millisecond)
		if runs, _ := st.ListCronRuns("skipme", 10); len(runs) != 0 {
			t.Errorf("skipme ran: %+v", runs)
		}
	})
	t.Run("disabled and future jobs untouched", func(t *testing.T) {
		s, st, clk := newScheduler(t, Options{Missed: "run",
			Exec: func(ctx context.Context, job store.CronJob) (string, error) {
				t.Errorf("unexpected run of %s", job.ID)
				return "", nil
			},
		})
		off, _ := s.Add(store.CronJob{ID: "off", Schedule: "0 9 * * *", Prompt: "x"})
		off.Enabled = false
		_ = st.UpdateCronJob(*off)
		_, _ = s.Add(store.CronJob{ID: "future", Schedule: "0 9 * * *", Prompt: "x"})
		clk.Set(at("2026-03-04 08:30"))
		if ran := s.CatchUp(context.Background()); len(ran) != 0 {
			t.Errorf("CatchUp ran %v", ran)
		}
	})
	t.Run("zero next run is initialised without running", func(t *testing.T) {
		s, st, clk := newScheduler(t, Options{Missed: "run",
			Exec: func(ctx context.Context, job store.CronJob) (string, error) {
				t.Error("should not run")
				return "", nil
			},
		})
		if err := st.AddCronJob(store.CronJob{ID: "legacy", Schedule: "0 9 * * *", Prompt: "x", Enabled: true}); err != nil {
			t.Fatal(err)
		}
		clk.Set(at("2026-03-04 08:00"))
		if ran := s.CatchUp(context.Background()); len(ran) != 0 {
			t.Fatalf("CatchUp = %v", ran)
		}
		j, _ := st.GetCronJob("legacy")
		if !j.NextRun.Equal(at("2026-03-04 09:00")) {
			t.Errorf("initialised next run = %v", j.NextRun)
		}
	})
}

func TestSchedulerStart(t *testing.T) {
	done := make(chan struct{}, 1)
	s, st, _ := newScheduler(t, Options{
		Tick: 10 * time.Millisecond,
		Exec: func(ctx context.Context, job store.CronJob) (string, error) { return "tick", nil },
	})
	s.SetOnRun(func(job store.CronJob, output string, err error) { done <- struct{}{} })
	// RunNow set a LastRun in the past; a due job is added for CatchUp.
	job, _ := s.Add(store.CronJob{ID: "ticky", Schedule: "* * * * *", Prompt: "every minute"})
	past := at("2026-03-04 07:59")
	if err := st.SetCronRun(job.ID, past, past); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- s.Start(ctx) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not run the due job")
	}
	// Tick keeps running: move NextRun into the past and expect another run.
	deadline := time.Now().Add(3 * time.Second)
	for {
		j, _ := st.GetCronJob("ticky")
		if j.LastRun.Equal(at("2026-03-04 08:00")) {
			_ = st.SetCronRun("ticky", j.LastRun, at("2026-03-04 08:00"))
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("catch-up did not complete: %+v", j)
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ticker did not run the job again")
	}
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Start returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not stop on cancel")
	}
}

func TestSchedulerWithLocation(t *testing.T) {
	loc := time.FixedZone("AEST", 10*3600)
	st := openStore(t)
	s, err := New(Options{Store: st, Location: loc})
	if err != nil {
		t.Fatal(err)
	}
	// 23:30 UTC on March 4 is 09:30 on March 5 in UTC+10.
	next, err := s.Next("0 10 * * *", time.Date(2026, 3, 4, 23, 30, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if !next.Equal(time.Date(2026, 3, 5, 10, 0, 0, 0, loc)) {
		t.Errorf("next in location = %v", next)
	}
}
