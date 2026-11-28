package release

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/archeryue/EndlexAPI/internal/config"
	"github.com/archeryue/EndlexAPI/internal/docker"
	"github.com/archeryue/EndlexAPI/internal/health"
)

// Instance is one container of an app, as Docker and a health probe see it now.
type Instance struct {
	Role      string        `json:"role"` // live, idle, mirror
	Slot      string        `json:"slot,omitempty"`
	Container string        `json:"container"`
	Image     string        `json:"image,omitempty"`
	State     string        `json:"state"` // running, exited, ..., or "missing"
	Since     time.Time     `json:"since,omitzero"`
	Previous  string        `json:"previous,omitempty"`
	Snapshot  string        `json:"snapshot,omitempty"`
	Port      int           `json:"port"`
	Host      string        `json:"host,omitempty"`
	Health    health.Result `json:"health"`
}

type AppStatus struct {
	Name      string    `json:"name"`
	Mode      string    `json:"mode"`
	Host      string    `json:"host,omitempty"`
	Live      *Instance `json:"live,omitempty"`
	Idle      *Instance `json:"idle,omitempty"`
	Mirror    *Instance `json:"mirror,omitempty"`
	Candidate string    `json:"candidate,omitempty"`
	Busy      bool      `json:"busy"`
	LastRun   *RunInfo  `json:"last_run,omitempty"`
	Warnings  []string  `json:"warnings,omitempty"`
	Error     string    `json:"error,omitempty"`
}

func (e *Engine) instance(ctx context.Context, a *config.App, name, role, slot string, port int, host string) *Instance {
	in := &Instance{Role: role, Slot: slot, Container: name, Port: port, Host: host, State: "missing"}
	c, err := e.inspect(ctx, name)
	if err != nil {
		in.State = "error: " + err.Error()
		return in
	}
	if c == nil {
		return in
	}
	in.Image, in.State, in.Since = c.Image, c.State, c.StartedAt
	in.Previous, in.Snapshot = c.Labels[LabelPrevious], c.Labels[LabelSnapshot]
	if c.Running {
		in.Health = health.Check(ctx, e.healthURL(a, port), healthTimeout)
	} else {
		in.Health = health.Result{Error: "not running", At: time.Now()}
	}
	return in
}

// Instances lists the containers EndlexAPI keeps running for an app, as the watchdog
// should see them.
func (e *Engine) Instances(ctx context.Context, a *config.App) ([]*Instance, error) {
	st := e.status(ctx, a, false)
	if st.Error != "" {
		return nil, errors.New(st.Error)
	}
	var out []*Instance
	for _, in := range []*Instance{st.Live, st.Idle, st.Mirror} {
		if in != nil && in.State != "missing" {
			out = append(out, in)
		}
	}
	return out, nil
}

// Status derives an app's state from Docker and Caddy.
func (e *Engine) Status(ctx context.Context, app string) (*AppStatus, error) {
	a, err := e.app(app)
	if err != nil {
		return nil, err
	}
	return e.status(ctx, a, true), nil
}

// StatusAll returns every app's status, probing them concurrently.
func (e *Engine) StatusAll(ctx context.Context) []*AppStatus {
	out := make([]*AppStatus, len(e.cfg.Apps))
	var wg sync.WaitGroup
	for i, a := range e.cfg.Apps {
		wg.Go(func() { out[i] = e.status(ctx, a, true) })
	}
	wg.Wait()
	return out
}

func (e *Engine) status(ctx context.Context, a *config.App, withRun bool) *AppStatus {
	st := &AppStatus{Name: a.Name, Mode: a.Mode, Host: a.Host, Busy: e.Busy(a.Name), Warnings: e.Warnings(a.Name)}
	if withRun {
		if r := e.LastRun(a.Name); r != nil {
			info := r.Info(30)
			st.LastRun = &info
		}
	}
	switch a.Mode {
	case config.ModeExclusive:
		st.Live = e.instance(ctx, a, a.Name, "live", "", a.Container.HostPort, a.Host)
		if img, err := e.rt.InspectImage(ctx, imageRef(a, CandidateTag)); err == nil {
			for _, t := range img.RepoTags {
				if strings.HasPrefix(t, a.Name+":") && tagOf(t) != CandidateTag {
					st.Candidate = t
				}
			}
		}
		if m := a.Mirror; m != nil {
			st.Mirror = e.instance(ctx, a, mirrorName(a), "mirror", "", m.HostPort, m.Host)
		}
	case config.ModeBlueGreen:
		serving, err := e.servingSlot(ctx, a)
		if err != nil {
			st.Error = err.Error()
			return st
		}
		if serving == "" {
			// No route: show both slots as idle so a half-done first deploy is visible.
			st.Idle = e.instance(ctx, a, slotName(a, "blue"), "idle", "blue", slotPort(a, "blue"), "")
			return st
		}
		idle := otherSlot(serving)
		st.Live = e.instance(ctx, a, slotName(a, serving), "live", serving, slotPort(a, serving), a.Host)
		st.Idle = e.instance(ctx, a, slotName(a, idle), "idle", idle, slotPort(a, idle), "")
	}
	return st
}

// Version is one image an app can be rolled back to.
type Version struct {
	Ref       string    `json:"ref"`
	SHA       string    `json:"sha,omitempty"`
	GitRef    string    `json:"git_ref,omitempty"`
	Created   time.Time `json:"created"`
	Live      bool      `json:"live,omitempty"`
	Previous  bool      `json:"previous,omitempty"`
	Idle      bool      `json:"idle,omitempty"`
	Mirror    bool      `json:"mirror,omitempty"`
	Candidate bool      `json:"candidate,omitempty"`
}

type Snapshot struct {
	ID    string    `json:"id"`
	Taken time.Time `json:"taken"`
	Bytes int64     `json:"bytes"`
}

type Versions struct {
	Versions  []Version  `json:"versions"`
	Snapshots []Snapshot `json:"snapshots,omitempty"`
}

func (e *Engine) Versions(ctx context.Context, app string) (*Versions, error) {
	a, err := e.app(app)
	if err != nil {
		return nil, err
	}
	st := e.status(ctx, a, false)
	imgs, err := e.rt.ListImages(ctx, a.Name, LabelApp+"="+a.Name)
	if err != nil {
		return nil, err
	}
	out := &Versions{}
	for _, img := range imgs {
		cand := false
		for _, t := range img.RepoTags {
			if t == imageRef(a, CandidateTag) {
				cand = true
			}
		}
		for _, t := range img.RepoTags {
			if !strings.HasPrefix(t, a.Name+":") || tagOf(t) == CandidateTag {
				continue
			}
			v := Version{Ref: t, SHA: img.Labels[LabelSHA], GitRef: img.Labels[LabelRef], Created: img.Created, Candidate: cand}
			if st.Live != nil {
				v.Live = st.Live.Image == t
				v.Previous = st.Live.Previous == t
			}
			v.Idle = st.Idle != nil && st.Idle.Image == t
			v.Mirror = st.Mirror != nil && st.Mirror.Image == t
			out.Versions = append(out.Versions, v)
		}
	}
	if ents, err := os.ReadDir(e.snapshotRoot(a)); err == nil {
		for _, d := range ents {
			if !d.IsDir() {
				continue
			}
			t, _ := time.Parse(idTime, strings.SplitN(d.Name(), "-", 2)[0])
			out.Snapshots = append(out.Snapshots, Snapshot{ID: d.Name(), Taken: t, Bytes: dirSize(filepath.Join(e.snapshotRoot(a), d.Name()))})
		}
		sort.Slice(out.Snapshots, func(i, j int) bool { return out.Snapshots[i].Taken.After(out.Snapshots[j].Taken) })
	}
	return out, nil
}

// Logs returns text for source: "live" (default), "idle", "mirror" container logs, or
// "run" for the last operation's log.
func (e *Engine) Logs(ctx context.Context, app, source string, tail int) (string, error) {
	a, err := e.app(app)
	if err != nil {
		return "", err
	}
	if tail <= 0 || tail > 5000 {
		tail = 300
	}
	if source == "run" {
		r := e.LastRun(a.Name)
		if r == nil {
			return "", errors.New("no run since EndlexAPI started; older run logs are in " + filepath.Join(e.cfg.StateDir, "runs", a.Name))
		}
		return strings.Join(r.Info(tail).Log, "\n") + "\n", nil
	}
	st := e.status(ctx, a, false)
	var in *Instance
	switch source {
	case "", "live":
		in = st.Live
	case "idle":
		in = st.Idle
	case "mirror":
		in = st.Mirror
	default:
		return "", fmt.Errorf("unknown log source %q", source)
	}
	if in == nil || in.State == "missing" {
		return "", fmt.Errorf("no %s container", source)
	}
	return e.rt.Logs(ctx, in.Container, tail)
}

// Reconcile makes sure Caddy has a route for every site. Existing routes are never
// changed. A bluegreen route that has gone missing (Caddy's autosave lost) is rebuilt
// toward a running, healthy slot and flagged for the operator to confirm.
func (e *Engine) Reconcile(ctx context.Context) error {
	var errs []error
	for _, a := range e.cfg.Apps {
		switch a.Mode {
		case config.ModeExclusive:
			if a.Host != "" {
				if _, err := e.router.EnsureRoute(ctx, a.Name, a.Host, dial(a.Container.HostPort)); err != nil {
					errs = append(errs, err)
				}
			}
			if m := a.Mirror; m != nil && m.Host != "" {
				if _, err := e.router.EnsureRoute(ctx, mirrorName(a), m.Host, dial(m.HostPort)); err != nil {
					errs = append(errs, err)
				}
			}
		case config.ModeBlueGreen:
			serving, err := e.servingSlot(ctx, a)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if serving != "" || a.Host == "" {
				continue
			}
			var best *docker.Container
			for _, s := range slots {
				c, _ := e.inspect(ctx, slotName(a, s))
				if c == nil || !c.Running {
					continue
				}
				if !health.Check(ctx, e.healthURL(a, slotPort(a, s)), healthTimeout).OK {
					continue
				}
				if best == nil || c.StartedAt.After(best.StartedAt) {
					best = c
				}
			}
			if best == nil {
				continue // nothing deployed yet
			}
			slot := best.Labels[LabelSlot]
			if _, err := e.router.EnsureRoute(ctx, a.Name, a.Host, dial(slotPort(a, slot))); err != nil {
				errs = append(errs, err)
				continue
			}
			e.warn(a.Name, fmt.Sprintf("Caddy had no route for %s; rebuilt it toward the %s slot (%s). Confirm this is the version that should be live.", a.Host, slot, best.Image))
		}
	}
	return errors.Join(errs...)
}
