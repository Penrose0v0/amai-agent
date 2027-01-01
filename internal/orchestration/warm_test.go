package orchestration

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"amai-agent/internal/execution"
)

func TestWarm(t *testing.T) {
	a, f, s := setup(t)
	warm := func() {
		t.Helper()
		if err := a.Warm(t.Context(), s.ID); err != nil {
			t.Fatal(err)
		}
	}
	warm()
	turn(t, a, s, "the first question")
	warm()
	// The backend lost the session: the next turn hands over what was said.
	f.warm = func(_ context.Context, n int) error {
		if n == 3 {
			return execution.ErrContextLost
		}
		return nil
	}
	warm()
	turn(t, a, s, "another one")
	if !strings.Contains(f.last(), "the first question") || f.resume[1] != "" {
		t.Errorf("resumed %q with\n%s", f.resume[1], f.last())
	}
	old, renewed := "a/amai-"+s.ID+"-g1", "a/amai-"+s.ID+"-g2"
	if want := []string{old + " ", old + " native-a", old + " native-a", renewed + " "}; !slices.Equal(f.warmed, want) {
		t.Errorf("warmed %q, want %q", f.warmed, want)
	}
	if want := []string{old, renewed}; !slices.Equal(f.names, want) {
		t.Errorf("prompted %q, want %q", f.names, want)
	}
	// A session in use is warm.
	f.during = func(execution.Turn) { warm() }
	turn(t, a, s, "a third")
	if len(f.warmed) != 4 {
		t.Errorf("warmed during a turn: %q", f.warmed)
	}
}

// Nothing was said in a session that was only warmed up, so nobody has to hear
// that the backend did not keep it.
func TestLosingAnUnusedSessionIsNoNews(t *testing.T) {
	a, f, s := setup(t)
	f.reply = func(n int, _ string) (execution.Result, error) {
		if n == 1 {
			return execution.Result{}, execution.ErrContextLost
		}
		return execution.Result{Text: "ok", StopReason: "end_turn", SessionID: "native"}, nil
	}
	m, err := a.Turn(t.Context(), s.ID, "hello", TurnOptions{Emit: func(e execution.Event) { t.Errorf("event: %+v", e) }})
	if err != nil || m.Text != "ok" {
		t.Errorf("%+v, %v", m, err)
	}
}

func TestTurnsWaitForWarmingUp(t *testing.T) {
	a, f, s := setup(t)
	synctest.Test(t, func(t *testing.T) {
		ready := make(chan struct{})
		f.warm = func(ctx context.Context, _ int) error {
			select {
			case <-ready:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		warmed, asked := make(chan error, 1), make(chan error, 1)
		ask := func(ctx context.Context) {
			go func() {
				_, err := a.Turn(ctx, s.ID, "hello", TurnOptions{})
				asked <- err
			}()
			synctest.Wait()
		}
		start := func() {
			go func() { warmed <- a.Warm(context.Background(), s.ID) }()
			synctest.Wait()
		}

		start()
		if err := a.Warm(context.Background(), s.ID); err != nil || len(f.warmed) != 1 {
			t.Errorf("a second time at once: %v, %q", err, f.warmed)
		}
		ask(context.Background())
		if len(f.sent) != 0 {
			t.Error("prompted before the backend was ready")
		}
		ready <- struct{}{}
		if err := errors.Join(<-warmed, <-asked); err != nil || len(f.sent) != 1 {
			t.Errorf("%v, sent %q", err, f.sent)
		}

		// Whoever gives up does not wait for it.
		start()
		ctx, cancel := context.WithCancel(context.Background())
		ask(ctx)
		cancel()
		if err := <-warmed; !errors.Is(err, context.Canceled) {
			t.Errorf("warming up was not interrupted: %v", err)
		}
		<-asked

		// A backend that never gets ready does not block the session for good.
		start()
		began := time.Now()
		ask(context.Background())
		if err := <-asked; err != nil || time.Since(began) != warmTimeout {
			t.Errorf("%v after %v", err, time.Since(began))
		}
		if err := <-warmed; !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
	})
}
