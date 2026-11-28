package release

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Run states.
const (
	StateRunning    = "running"
	StateDone       = "done"
	StateFailed     = "failed"      // production untouched
	StateRolledBack = "rolled_back" // the switch happened, failed, and was undone
	StateBroken     = "broken"      // even the rollback did not come up
)

const keepLines = 4000

// idTime prefixes run and snapshot IDs: UTC, millisecond precision, sorts as text.
const idTime = "20060102T150405.000"

// Run is one operation on one app: its log and outcome. Runs are kept in memory (the
// latest per app) and their logs on disk; neither is a source of truth for app state.
type Run struct {
	ID      string
	App     string
	Op      string
	Started time.Time

	mu      sync.Mutex
	state   string
	summary string
	ended   time.Time
	lines   []string
	file    *os.File
	done    chan struct{}
}

type RunInfo struct {
	ID      string    `json:"id"`
	App     string    `json:"app"`
	Op      string    `json:"op"`
	State   string    `json:"state"`
	Summary string    `json:"summary,omitempty"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitzero"`
	Log     []string  `json:"log,omitempty"`
}

func newRun(dir, app, op string, now time.Time) *Run {
	r := &Run{
		ID:      now.UTC().Format(idTime) + "-" + op,
		App:     app,
		Op:      op,
		Started: now,
		state:   StateRunning,
		done:    make(chan struct{}),
	}
	if dir != "" {
		if err := os.MkdirAll(dir, 0o755); err == nil {
			r.file, _ = os.OpenFile(filepath.Join(dir, r.ID+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		}
	}
	return r
}

// Logf appends one timestamped line.
func (r *Run) Logf(format string, args ...any) {
	line := time.Now().Format("15:04:05") + "  " + fmt.Sprintf(format, args...)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
	if len(r.lines) > keepLines {
		r.lines = r.lines[len(r.lines)-keepLines:]
	}
	if r.file != nil {
		fmt.Fprintln(r.file, line)
	}
}

func (r *Run) finish(state, summary string) {
	r.Logf("== %s: %s", state, summary)
	r.mu.Lock()
	r.state, r.summary, r.ended = state, summary, time.Now()
	if r.file != nil {
		r.file.Close()
		r.file = nil
	}
	r.mu.Unlock()
	close(r.done)
}

// Wait blocks until the run has finished.
func (r *Run) Wait() { <-r.done }

func (r *Run) State() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

// Info returns the run's metadata and the last tail log lines (all of them if tail < 0).
func (r *Run) Info(tail int) RunInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	lines := r.lines
	if tail >= 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	return RunInfo{
		ID: r.ID, App: r.App, Op: r.Op, State: r.state, Summary: r.summary,
		Started: r.Started, Ended: r.ended, Log: append([]string(nil), lines...),
	}
}
