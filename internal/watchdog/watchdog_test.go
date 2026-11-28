package watchdog

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/archeryue/EndlexAPI/internal/config"
	"github.com/archeryue/EndlexAPI/internal/health"
	"github.com/archeryue/EndlexAPI/internal/release"
)

type fakeState struct {
	mu      sync.Mutex
	healthy bool
	busy    bool
}

func (f *fakeState) Busy(string) bool { f.mu.Lock(); defer f.mu.Unlock(); return f.busy }
func (f *fakeState) Instances(context.Context, *config.App) ([]*release.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []*release.Instance{{Container: "app", State: "running", Health: health.Result{OK: f.healthy, Error: "timeout"}}}, nil
}

type fakeRT struct{ restarts int }

func (f *fakeRT) Restart(context.Context, string, time.Duration) error { f.restarts++; return nil }

func off() *bool { b := false; return &b }

func TestRestartsAfterFailuresAndGivesUp(t *testing.T) {
	cfg := &config.Config{
		Watchdog: config.Watchdog{Failures: 2, MaxRestarts: 2, Window: config.Duration{Duration: time.Hour}, External: off()},
		Apps:     []*config.App{{Name: "app"}},
	}
	st := &fakeState{healthy: false}
	rt := &fakeRT{}
	w := New(cfg, st, rt)
	ctx := context.Background()

	w.Tick(ctx)
	if rt.restarts != 0 {
		t.Fatal("restarted after one failed probe")
	}
	w.Tick(ctx) // 2nd failure -> restart 1
	w.Tick(ctx)
	w.Tick(ctx) // -> restart 2
	if rt.restarts != 2 {
		t.Fatalf("restarts %d, want 2", rt.restarts)
	}
	w.Tick(ctx)
	w.Tick(ctx) // would be restart 3: over the limit, give up
	if rt.restarts != 2 || len(w.GaveUp()) != 1 {
		t.Fatalf("restarts %d gaveUp %v", rt.restarts, w.GaveUp())
	}

	// A release in progress is left alone.
	st.busy = true
	w.Tick(ctx)
	st.busy = false

	st.healthy = true
	w.Tick(ctx)
	if len(w.GaveUp()) != 0 {
		t.Fatal("still given up after recovering")
	}
	if ev := w.Events(); !strings.Contains(ev[0].Message, "healthy again") {
		t.Fatalf("newest event %q", ev[0].Message)
	}
}
