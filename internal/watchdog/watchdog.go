// Package watchdog keeps apps alive. Docker's restart policy only acts when a process
// exits; a hung, alive, unhealthy container is left alone by plain Docker. The watchdog
// probes every running instance over loopback, restarts one after N consecutive failed
// probes, and gives up (and says so) when restarts keep failing. It also probes each
// public hostname, so a dead tunnel is visible too.
package watchdog

import (
	"context"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/archeryue/EndlexAPI/internal/config"
	"github.com/archeryue/EndlexAPI/internal/health"
	"github.com/archeryue/EndlexAPI/internal/release"
)

type Restarter interface {
	Restart(ctx context.Context, name string, timeout time.Duration) error
}

// State is what the watchdog reads (implemented by *release.Engine).
type State interface {
	Busy(app string) bool
	Instances(ctx context.Context, a *config.App) ([]*release.Instance, error)
}

type Event struct {
	At      time.Time `json:"at"`
	App     string    `json:"app"`
	Message string    `json:"message"`
}

type External struct {
	Host   string        `json:"host"`
	Result health.Result `json:"result"`
}

type Watchdog struct {
	cfg *config.Config
	eng State
	rt  Restarter

	mu       sync.Mutex
	fails    map[string]int         // container -> consecutive failed probes
	restarts map[string][]time.Time // container -> recent restarts
	gaveUp   map[string]bool
	pending  map[string]bool     // restarted, not yet seen healthy
	external map[string]External // app -> last public probe
	events   []Event
}

func New(cfg *config.Config, eng State, rt Restarter) *Watchdog {
	return &Watchdog{
		cfg: cfg, eng: eng, rt: rt,
		fails: map[string]int{}, restarts: map[string][]time.Time{},
		gaveUp: map[string]bool{}, pending: map[string]bool{}, external: map[string]External{},
	}
}

func (w *Watchdog) Run(ctx context.Context) {
	t := time.NewTicker(w.cfg.Watchdog.Interval.Duration)
	defer t.Stop()
	for {
		w.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// event records msg for the console and, since those are lost on restart, the journal.
func (w *Watchdog) event(app, msg string) {
	log.Printf("watchdog: %s: %s", app, msg)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.events = append(w.events, Event{At: time.Now(), App: app, Message: msg})
	if len(w.events) > 200 {
		w.events = w.events[len(w.events)-200:]
	}
}

// Events returns recent watchdog events, newest first.
func (w *Watchdog) Events() []Event {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]Event, len(w.events))
	for i, e := range w.events {
		out[len(out)-1-i] = e
	}
	return out
}

// ExternalFor returns the last public probe of an app.
func (w *Watchdog) ExternalFor(app string) (External, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e, ok := w.external[app]
	return e, ok
}

// GaveUp lists containers the watchdog stopped restarting.
func (w *Watchdog) GaveUp() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for k, v := range w.gaveUp {
		if v {
			out = append(out, k)
		}
	}
	return out
}

// Tick runs one round of probes.
func (w *Watchdog) Tick(ctx context.Context) {
	var wg sync.WaitGroup
	for _, a := range w.cfg.Apps {
		wg.Go(func() { w.checkApp(ctx, a) })
	}
	wg.Wait()
}

func (w *Watchdog) checkApp(ctx context.Context, a *config.App) {
	if a.Host != "" && w.cfg.Watchdog.ExternalEnabled() {
		r := health.Check(ctx, "https://"+a.Host+a.Health.Path, 10*time.Second)
		w.mu.Lock()
		prev, had := w.external[a.Name]
		w.external[a.Name] = External{Host: a.Host, Result: r}
		w.mu.Unlock()
		if had && prev.Result.OK != r.OK {
			if r.OK {
				w.event(a.Name, a.Host+" reachable again")
			} else {
				w.event(a.Name, a.Host+" unreachable from outside: "+r.Error)
			}
		}
	}
	if w.eng.Busy(a.Name) {
		return // a release is changing containers on purpose
	}
	ins, err := w.eng.Instances(ctx, a)
	if err != nil {
		w.event(a.Name, "cannot read state: "+err.Error())
		return
	}
	for _, in := range ins {
		w.checkInstance(ctx, a, in)
	}
}

func (w *Watchdog) checkInstance(ctx context.Context, a *config.App, in *release.Instance) {
	name := in.Container
	if in.State != "running" {
		// Exited or restarting: Docker's restart policy owns this case.
		return
	}
	if in.Health.OK {
		w.mu.Lock()
		recovered := w.pending[name] || w.gaveUp[name]
		w.fails[name] = 0
		w.gaveUp[name] = false
		w.pending[name] = false
		w.mu.Unlock()
		if recovered {
			w.event(a.Name, name+" healthy again")
		}
		return
	}
	w.mu.Lock()
	w.fails[name]++
	n := w.fails[name]
	if n < w.cfg.Watchdog.Failures || w.gaveUp[name] {
		w.mu.Unlock()
		return
	}
	now := time.Now()
	var recent []time.Time
	for _, t := range w.restarts[name] {
		if now.Sub(t) < w.cfg.Watchdog.Window.Duration {
			recent = append(recent, t)
		}
	}
	if len(recent) >= w.cfg.Watchdog.MaxRestarts {
		w.gaveUp[name] = true
		w.restarts[name] = recent
		w.mu.Unlock()
		w.event(a.Name, name+" still unhealthy after "+strconv.Itoa(len(recent))+" restarts in "+w.cfg.Watchdog.Window.String()+"; no more restarts until it recovers")
		return
	}
	w.restarts[name] = append(recent, now)
	w.fails[name] = 0
	w.pending[name] = true
	w.mu.Unlock()

	w.event(a.Name, name+" unhealthy for "+strconv.Itoa(n)+" probes ("+in.Health.Error+"); restarting")
	if err := w.rt.Restart(ctx, name, a.Container.StopTimeout.Duration); err != nil {
		w.event(a.Name, "restart "+name+" failed: "+err.Error())
	}
}
