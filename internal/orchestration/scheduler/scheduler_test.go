package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution/state/store"
)

func TestNext(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, tokyo)
	for schedule, want := range map[string]time.Time{
		"30 8 * * *":              time.Date(2026, 12, 27, 8, 30, 0, 0, tokyo),
		"@daily":                  time.Date(2026, 12, 27, 0, 0, 0, 0, tokyo),
		"every 90m":               now.Add(90 * time.Minute),
		"at 2026-12-31 09:00":     time.Date(2026, 12, 31, 9, 0, 0, 0, tokyo),
		"at 2026-12-31T00:00:00Z": time.Date(2026, 12, 31, 9, 0, 0, 0, tokyo),
		"at 2020-01-01 00:00":     {},
	} {
		if got, err := Next(schedule, "Asia/Tokyo", now); err != nil || !got.Equal(want) {
			t.Errorf("Next(%q) = %v, %v; want %v", schedule, got, err, want)
		}
	}
	for _, bad := range []string{"", "soon", "every 1s", "every -5m", "@every 1s", "61 * * * *", "at noon", "CRON_TZ=UTC 0 0 * * *"} {
		if got, err := Next(bad, "Asia/Tokyo", now); err == nil {
			t.Errorf("Next(%q) = %v, want an error", bad, got)
		}
	}
}

func setup(t *testing.T, run Runner) (*Scheduler, store.Job) {
	t.Helper()
	h := home.Home{Root: t.TempDir()}
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(h.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	j := store.Job{ID: "j1", Name: "job", Schedule: "every 1h", Timezone: "UTC", Prompt: "p", Workspace: "@home", Backend: "b",
		Permissions: home.DenyAll, Enabled: true, NextRun: time.Now().Add(-5 * time.Hour).Truncate(time.Second)}
	if err := st.CreateJob(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	return &Scheduler{Home: h, Store: st, Run: run}, j
}

func reload(t *testing.T, s *Scheduler) (store.Job, []store.Run) {
	t.Helper()
	j, err := s.Store.Job(t.Context(), "job")
	if err != nil {
		t.Fatal(err)
	}
	runs, err := s.Store.Runs(t.Context(), j.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	return j, runs
}

func TestMissedSlotsCollapseIntoOneRun(t *testing.T) {
	calls := 0
	s, j := setup(t, func(context.Context, store.Job) (string, string, error) { calls++; return "s", "done", nil })
	if _, err := s.execute(t.Context(), j, false); err != nil {
		t.Fatal(err)
	}
	// A second scheduler that still holds the old view of the job.
	if _, err := s.execute(t.Context(), j, false); !errors.Is(err, store.ErrBusy) {
		t.Fatalf("the same slot ran twice: %v", err)
	}
	j, runs := reload(t, s)
	if calls != 1 || len(runs) != 1 || runs[0].Status != store.RunOK || time.Until(j.NextRun) < 59*time.Minute {
		t.Fatalf("calls %d, runs %+v, next %v", calls, runs, j.NextRun)
	}
}

func TestFailuresBackOff(t *testing.T) {
	s, j := setup(t, func(context.Context, store.Job) (string, string, error) { return "", "", errors.New("boom") })
	j.Schedule = "every 1m"
	for range 3 {
		j.NextRun = time.Now().Truncate(time.Second)
		if err := s.Store.SetJobEnabled(t.Context(), j.ID, true, j.NextRun); err != nil {
			t.Fatal(err)
		}
		if run, err := s.execute(t.Context(), j, false); err != nil || run.Status != store.RunFailed || run.Detail != "boom" {
			t.Fatalf("%+v %v", run, err)
		}
		j.Failures++ // as the scheduler would have read it
	}
	got, _ := reload(t, s)
	if wait := time.Until(got.NextRun); wait < 14*time.Minute || wait > 16*time.Minute {
		t.Fatalf("next run in %v after three failures", wait)
	}
}

func TestDeadRunsAreClosedAndLiveOnesKept(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	s, j := setup(t, func(context.Context, store.Job) (string, string, error) {
		close(started)
		<-release
		return "s", "ok", nil
	})
	if _, err := s.Store.ClaimRun(t.Context(), j, j.NextRun, time.Now()); err != nil { // a process that then died
		t.Fatal(err)
	}
	if err := s.reap(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, runs := reload(t, s); runs[0].Status != store.RunInterrupted {
		t.Fatalf("%+v", runs)
	}
	done := make(chan error)
	go func() { _, err := s.execute(context.WithoutCancel(t.Context()), j, true); done <- err }()
	<-started
	if err := s.reap(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunNow(t.Context(), j); !errors.Is(err, store.ErrBusy) {
		t.Errorf("overlapping run: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got, runs := reload(t, s); runs[0].Status != store.RunOK || !got.NextRun.Equal(j.NextRun) {
		t.Fatalf("a manual run changed the schedule or was reaped: %+v %+v", got, runs)
	}
}
