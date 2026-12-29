// Package scheduler runs prompts on a schedule. Every slot runs at most once:
// it is consumed in the database before the work starts, so a crash loses a run
// rather than repeating one.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/robfig/cron/v3"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution/state/store"
)

const (
	// tick is short because timers stop while a Mac sleeps: comparing the wall
	// clock often is what makes a job run soon after waking up.
	tick          = 15 * time.Second
	maxConcurrent = 2
	atPrefix      = "at "
	everyPrefix   = "every "
	minEvery      = time.Minute
)

// backoff delays the next scheduled run after consecutive failures.
var backoff = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// Next returns the first time after now at which a schedule fires, or zero if
// it never will again. A schedule is a five-field cron expression, a descriptor
// such as "@daily", "every 30m", or "at 2026-12-31 09:00".
func Next(schedule, timezone string, now time.Time) (time.Time, error) {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return time.Time{}, err
	}
	if at, ok := strings.CutPrefix(schedule, atPrefix); ok {
		for _, layout := range []string{time.RFC3339, "2006-01-02 15:04", "2006-01-02T15:04"} {
			if t, err := time.ParseInLocation(layout, strings.TrimSpace(at), loc); err == nil {
				if !t.After(now) {
					return time.Time{}, nil
				}
				return t, nil
			}
		}
		return time.Time{}, fmt.Errorf("invalid time in %q, want \"at 2026-12-31 09:00\"", schedule)
	}
	if every, ok := strings.CutPrefix(schedule, everyPrefix); ok {
		d, err := time.ParseDuration(strings.TrimSpace(every))
		if err != nil {
			return time.Time{}, err
		}
		if d < minEvery {
			return time.Time{}, fmt.Errorf("%q is too frequent, the minimum is %s", schedule, minEvery)
		}
		return now.Add(d), nil
	}
	if strings.HasPrefix(schedule, "TZ=") || strings.HasPrefix(schedule, "CRON_TZ=") || strings.HasPrefix(schedule, "@every") {
		return time.Time{}, fmt.Errorf("unsupported schedule %q", schedule)
	}
	spec, err := cron.ParseStandard(schedule)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid schedule %q: %w", schedule, err)
	}
	return spec.Next(now.In(loc)), nil
}

// Runner executes a job's prompt and returns the session it used and its answer.
type Runner func(ctx context.Context, j store.Job) (sessionID, answer string, err error)

type Scheduler struct {
	Home  home.Home
	Store *store.Store
	Run   Runner
}

func (s *Scheduler) jobLock(jobID string) *flock.Flock {
	return flock.New(filepath.Join(s.Home.RunDir(), "job-"+jobID+".lock"))
}

// Serve runs due jobs until ctx ends, then waits for active runs to stop.
func (s *Scheduler) Serve(ctx context.Context) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	slots := make(chan struct{}, maxConcurrent)
	timer := time.NewTicker(tick)
	defer timer.Stop()
	for {
		if err := s.reap(ctx); err != nil && ctx.Err() == nil {
			slog.Error("scheduler", "error", err)
		}
		due, err := s.Store.DueJobs(ctx, time.Now())
		if err != nil && ctx.Err() == nil {
			slog.Error("scheduler", "error", err)
		}
	dispatch:
		for _, job := range due {
			select {
			case slots <- struct{}{}:
			default:
				break dispatch // the job stays due and is picked up when a slot is free
			}
			wg.Go(func() {
				defer func() { <-slots }()
				run, err := s.execute(ctx, job, false)
				switch {
				case errors.Is(err, store.ErrBusy):
				case err != nil:
					slog.Error("job", "name", job.Name, "error", err)
				default:
					slog.Info("job finished", "name", job.Name, "status", run.Status, "session", run.SessionID)
				}
			})
		}
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
	}
}

// RunNow runs a job immediately without changing its schedule.
func (s *Scheduler) RunNow(ctx context.Context, job store.Job) (store.Run, error) {
	if err := s.reap(ctx); err != nil {
		return store.Run{}, err
	}
	return s.execute(ctx, job, true)
}

func (s *Scheduler) execute(ctx context.Context, job store.Job, manual bool) (store.Run, error) {
	lock := s.jobLock(job.ID)
	if ok, err := lock.TryLock(); err != nil {
		return store.Run{}, err
	} else if !ok {
		return store.Run{}, store.ErrBusy
	}
	defer lock.Unlock()

	now := time.Now()
	next := job.NextRun
	if !manual {
		// Computed from now, so slots missed during downtime collapse into this run.
		var err error
		if next, err = Next(job.Schedule, job.Timezone, now); err != nil {
			return store.Run{}, errors.Join(err, s.Store.SetJobEnabled(ctx, job.ID, false, time.Time{}))
		}
	}
	id, err := s.Store.ClaimRun(ctx, job, next, now)
	if err != nil {
		return store.Run{}, err
	}
	run := store.Run{ID: id, JobID: job.ID, StartedAt: now, Status: store.RunOK}
	var answer string
	run.SessionID, answer, err = s.Run(ctx, job)
	run.FinishedAt, run.Detail = time.Now(), clip(answer, 2000)
	if err != nil {
		run.Status, run.Detail = store.RunFailed, err.Error()
		if ctx.Err() != nil {
			run.Status = store.RunInterrupted
		}
	}
	retry := time.Time{}
	if !manual {
		retry = run.FinishedAt.Add(backoff[min(job.Failures, len(backoff)-1)])
	}
	return run, s.Store.FinishRun(context.WithoutCancel(ctx), run, retry)
}

// reap closes runs whose process is gone, recognised by their free lock.
func (s *Scheduler) reap(ctx context.Context) error {
	runs, err := s.Store.RunningRuns(ctx)
	if err != nil {
		return err
	}
	for _, run := range runs {
		lock := s.jobLock(run.JobID)
		ok, err := lock.TryLock()
		if err != nil {
			return err
		}
		if !ok {
			continue // still running, here or in another process
		}
		err = s.Store.InterruptRun(ctx, run.ID)
		if err = errors.Join(err, lock.Unlock()); err != nil {
			return err
		}
	}
	return nil
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
