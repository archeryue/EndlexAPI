// Package release runs deploys, switches and rollbacks, and derives every app's state
// from Docker and Caddy. It stores nothing of its own: which version is live is read
// from the running container (exclusive) or Caddy's live config (bluegreen); what can
// be rolled back to is read from `docker images`.
package release

import (
	"context"
	"errors"
	"fmt"
	"io"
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

// Labels EndlexAPI puts on images and containers. They are how state is derived.
const (
	LabelApp      = "endlexapi.app"
	LabelRole     = "endlexapi.role" // live, slot, preflight, mirror
	LabelSlot     = "endlexapi.slot" // blue, green
	LabelPrevious = "endlexapi.previous"
	LabelSnapshot = "endlexapi.snapshot"
	LabelSHA      = "endlexapi.sha"
	LabelRef      = "endlexapi.ref"

	CandidateTag = "candidate"
)

// healthTimeout bounds a single status probe.
const healthTimeout = 3 * time.Second

var (
	ErrBusy       = errors.New("another operation is running for this app")
	ErrUnknownApp = errors.New("unknown app")
)

// Runtime is the slice of Docker the engine uses (implemented by *docker.Client).
type Runtime interface {
	Inspect(ctx context.Context, name string) (*docker.Container, error)
	Create(ctx context.Context, s docker.Spec) error
	Stop(ctx context.Context, name string, timeout time.Duration) error
	Remove(ctx context.Context, name string) error
	Restart(ctx context.Context, name string, timeout time.Duration) error
	Logs(ctx context.Context, name string, tail int) (string, error)
	ListImages(ctx context.Context, repo string, labels ...string) ([]docker.Image, error)
	InspectImage(ctx context.Context, ref string) (*docker.Image, error)
	Tag(ctx context.Context, src, repo, tag string) error
	Untag(ctx context.Context, ref string) error
	RemoveImage(ctx context.Context, ref string) error
	Build(ctx context.Context, buildContext io.Reader, o docker.BuildOptions, out io.Writer) error
}

// Router is the slice of Caddy the engine uses (implemented by *caddy.Client).
type Router interface {
	Upstream(ctx context.Context, site string) (string, error)
	EnsureRoute(ctx context.Context, site, host, dial string) (bool, error)
	SetUpstream(ctx context.Context, site, dial string) error
}

// Source fetches code (implemented by source.Git).
type Source interface {
	Resolve(ctx context.Context, app, repo, ref string) (string, error)
	Subject(ctx context.Context, app, sha string) string
	Archive(ctx context.Context, app, sha string) (io.ReadCloser, func() error, error)
}

type Engine struct {
	cfg    *config.Config
	rt     Runtime
	router Router
	src    Source
	now    func() time.Time

	locks map[string]*sync.Mutex

	mu       sync.Mutex
	last     map[string]*Run
	warnings map[string][]string
}

func New(cfg *config.Config, rt Runtime, router Router, src Source) *Engine {
	e := &Engine{
		cfg: cfg, rt: rt, router: router, src: src, now: time.Now,
		locks:    map[string]*sync.Mutex{},
		last:     map[string]*Run{},
		warnings: map[string][]string{},
	}
	for _, a := range cfg.Apps {
		e.locks[a.Name] = &sync.Mutex{}
	}
	return e
}

func (e *Engine) Config() *config.Config { return e.cfg }

func (e *Engine) app(name string) (*config.App, error) {
	a := e.cfg.App(name)
	if a == nil {
		return nil, fmt.Errorf("%w %q", ErrUnknownApp, name)
	}
	return a, nil
}

// Busy reports whether an operation holds the app's lock.
func (e *Engine) Busy(app string) bool {
	l := e.locks[app]
	if l == nil {
		return false
	}
	if l.TryLock() {
		l.Unlock()
		return false
	}
	return true
}

// LastRun returns the most recent run of an app, or nil.
func (e *Engine) LastRun(app string) *Run {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.last[app]
}

func (e *Engine) warn(app, msg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.warnings[app] = append(e.warnings[app], msg)
}

// Warnings returns standing warnings about an app (e.g. a route rebuilt at startup).
func (e *Engine) Warnings(app string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.warnings[app]...)
}

// ClearWarnings acknowledges an app's warnings.
func (e *Engine) ClearWarnings(app string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.warnings, app)
}

// start takes the app's lock and runs fn in the background as a new run. by, when
// set, names who asked for it and is the run log's first line.
func (e *Engine) start(appName, op, by string, fn func(ctx context.Context, run *Run, a *config.App) (string, string)) (*Run, error) {
	a, err := e.app(appName)
	if err != nil {
		return nil, err
	}
	l := e.locks[a.Name]
	if !l.TryLock() {
		return nil, ErrBusy
	}
	run := newRun(filepath.Join(e.cfg.StateDir, "runs", a.Name), a.Name, op, e.now())
	if by != "" {
		run.Logf("requested by %s", by)
	}
	e.mu.Lock()
	e.last[a.Name] = run
	e.mu.Unlock()
	go func() {
		ctx := context.Background()
		state, summary := StateFailed, "internal error"
		func() {
			defer func() {
				if p := recover(); p != nil {
					run.Logf("PANIC: %v", p)
					state, summary = StateFailed, fmt.Sprint("panic: ", p)
				}
			}()
			state, summary = fn(ctx, run, a)
		}()
		// Release the lock before the run reads as finished: anyone who sees the run
		// end (Wait, or its state on the page) can start the next operation at once.
		l.Unlock()
		run.finish(state, summary)
	}()
	return run, nil
}

func failed(run *Run, err error) (string, string) {
	run.Logf("ERROR: %v", err)
	return StateFailed, err.Error()
}

// ------------------------------------------------------------------ naming

func imageRef(a *config.App, tag string) string { return a.Name + ":" + tag }

// tagOf returns the tag part of a reference ("octopus:2026-11-28-a1b2c3d" -> "2026-...").
func tagOf(ref string) string {
	if i := strings.LastIndexByte(ref, ':'); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

// normalizeRef accepts "tag" or "app:tag".
func normalizeRef(a *config.App, s string) string {
	if strings.Contains(s, ":") {
		return s
	}
	return imageRef(a, s)
}

func slotName(a *config.App, slot string) string { return a.Name + "-" + slot }
func preflightName(a *config.App) string         { return a.Name + "-preflight" }
func mirrorName(a *config.App) string            { return a.Name + "-mirror" }

func (e *Engine) healthURL(a *config.App, port int) string {
	return fmt.Sprintf("http://127.0.0.1:%d%s", port, a.Health.Path)
}

// ------------------------------------------------------------------ images

// ensureImage resolves ref and returns the image for that sha, building it if needed.
func (e *Engine) ensureImage(ctx context.Context, run *Run, a *config.App, ref string) (string, string, error) {
	if ref == "" {
		ref = a.Source.Ref
	}
	run.Logf("fetching %s (%s)", a.Source.Repo, ref)
	sha, err := e.src.Resolve(ctx, a.Name, a.Source.Repo, ref)
	if err != nil {
		return "", "", err
	}
	run.Logf("%s resolves to %s %s", ref, sha[:12], e.src.Subject(ctx, a.Name, sha))

	imgs, err := e.rt.ListImages(ctx, a.Name, LabelSHA+"="+sha)
	if err != nil {
		return "", "", err
	}
	for _, img := range imgs {
		for _, t := range img.RepoTags {
			if strings.HasPrefix(t, a.Name+":") && tagOf(t) != CandidateTag {
				run.Logf("image %s already built from this sha; not rebuilding", t)
				return t, sha, nil
			}
		}
	}

	release := e.now().UTC().Format("2006-01-02") + "-" + sha[:7]
	ref2 := imageRef(a, release)
	run.Logf("building %s", ref2)
	tar, wait, err := e.src.Archive(ctx, a.Name, sha)
	if err != nil {
		return "", "", err
	}
	lw := docker.NewLineWriter(func(l string) { run.Logf("  | %s", l) })
	berr := e.rt.Build(ctx, tar, docker.BuildOptions{
		Tag:        ref2,
		Dockerfile: a.Source.Dockerfile,
		// The app bakes both into the image and reports them from /health:
		// GIT_SHA is what verify matches, RELEASE is the tag a person reads.
		BuildArgs: map[string]string{"GIT_SHA": sha, "RELEASE": release},
		Labels:    map[string]string{LabelApp: a.Name, LabelSHA: sha, LabelRef: ref},
	}, lw)
	lw.Flush()
	tar.Close()
	werr := wait()
	if berr != nil {
		return "", "", berr
	}
	if werr != nil {
		return "", "", werr
	}
	run.Logf("built %s", ref2)
	return ref2, sha, nil
}

func (e *Engine) imageSHA(ctx context.Context, ref string) string {
	img, err := e.rt.InspectImage(ctx, ref)
	if err != nil {
		return ""
	}
	return img.Labels[LabelSHA]
}

// ------------------------------------------------------------- containers

type role struct {
	name     string
	role     string
	slot     string
	hostPort int
	binds    []string // nil = the app's container.volumes
	env      map[string]string
	labels   map[string]string
	restart  string
}

func (e *Engine) spec(a *config.App, image string, r role) (docker.Spec, error) {
	var env []string
	if a.Container.EnvFile != "" {
		ev, err := config.ReadEnvFile(a.Container.EnvFile)
		if err != nil {
			return docker.Spec{}, fmt.Errorf("env_file: %w", err)
		}
		env = ev
	}
	for _, m := range []map[string]string{a.Container.Env, r.env} {
		for _, k := range sortedKeys(m) {
			env = append(env, k+"="+m[k])
		}
	}
	labels := map[string]string{LabelApp: a.Name, LabelRole: r.role}
	if r.slot != "" {
		labels[LabelSlot] = r.slot
	}
	for k, v := range r.labels {
		if v != "" {
			labels[k] = v
		}
	}
	binds := r.binds
	if binds == nil {
		binds = a.Container.Volumes
	}
	restart := r.restart
	if restart == "" {
		restart = "unless-stopped"
	}
	return docker.Spec{
		Name: r.name, Image: image, Env: env, Labels: labels, User: a.Container.User,
		Port: a.Container.Port, HostPort: r.hostPort, Binds: binds, Init: a.Container.Init,
		StopTimeout: a.Container.StopTimeout.Duration, Network: a.Container.Network,
		RestartPolicy: restart,
	}, nil
}

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func expand(vols []string, key, val string) []string {
	out := make([]string, len(vols))
	for i, v := range vols {
		out[i] = strings.ReplaceAll(v, "${"+key+"}", val)
	}
	return out
}

func (e *Engine) inspect(ctx context.Context, name string) (*docker.Container, error) {
	c, err := e.rt.Inspect(ctx, name)
	if errors.Is(err, docker.ErrNotFound) {
		return nil, nil
	}
	return c, err
}

// stopRemove stops and removes a container if it exists.
func (e *Engine) stopRemove(ctx context.Context, run *Run, a *config.App, name string) error {
	c, err := e.inspect(ctx, name)
	if err != nil || c == nil {
		return err
	}
	if c.Running {
		run.Logf("stopping %s (%s)", name, c.Image)
		if err := e.rt.Stop(ctx, name, a.Container.StopTimeout.Duration); err != nil {
			return err
		}
	}
	return e.rt.Remove(ctx, name)
}

func (e *Engine) logTail(ctx context.Context, run *Run, name string) {
	out, err := e.rt.Logs(ctx, name, 60)
	if err != nil {
		run.Logf("(no logs from %s: %v)", name, err)
		return
	}
	run.Logf("last logs of %s:", name)
	for _, l := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		run.Logf("  > %s", l)
	}
}

// waitUp waits for the container `name` to answer health on port with sha, and
// stops waiting the moment the container is no longer running.
func (e *Engine) waitUp(ctx context.Context, a *config.App, name string, port int, sha string) (health.Result, error) {
	return health.WaitWhile(ctx, e.healthURL(a, port), sha, a.Health.Timeout.Duration, a.Health.Interval.Duration,
		func(ctx context.Context) error {
			c, err := e.inspect(ctx, name)
			if err != nil {
				return nil // cannot tell; keep waiting for health
			}
			if c == nil {
				return fmt.Errorf("%s is gone", name)
			}
			switch c.State {
			case "exited", "dead", "restarting", "removing":
				return fmt.Errorf("%s stopped before it was healthy (%s)", name, c.State)
			}
			return nil
		})
}

// verify waits for health on the new version, requires it to stay healthy, and checks
// the public hostname answers too.
func (e *Engine) verify(ctx context.Context, run *Run, a *config.App, name string, port int, sha, host string) error {
	url := e.healthURL(a, port)
	run.Logf("verify: waiting for %s to report %s", url, short(sha))
	r, err := e.waitUp(ctx, a, name, port, sha)
	if err != nil {
		return err
	}
	run.Logf("verify: %s; holding for %s", r, a.Verify.Stable.Duration)
	if err := health.Stable(ctx, url, sha, a.Verify.Stable.Duration, a.Health.Interval.Duration); err != nil {
		return err
	}
	if host != "" && e.cfg.Watchdog.ExternalEnabled() {
		ext := "https://" + host + a.Health.Path
		if _, err := health.WaitFor(ctx, ext, sha, publicTimeout, 2*time.Second); err != nil {
			// Blame the public path only if the app is still up behind it.
			if r := health.Check(ctx, url, healthTimeout); !r.Matches(sha) {
				return fmt.Errorf("became unhealthy during the public check: %s", r)
			}
			return &publicError{url: ext, err: err}
		}
		run.Logf("verify: reachable through %s", ext)
	}
	return nil
}

// publicTimeout is how long a release waits to be seen through its public hostname.
var publicTimeout = 30 * time.Second

// publicError is verify's verdict on an app that is healthy on this machine but not
// seen through its public hostname: the fault is in between (tunnel, DNS, network).
type publicError struct {
	url string
	err error
}

func (e *publicError) Error() string {
	return fmt.Sprintf("not reachable through %s: %v", e.url, e.err)
}
func (e *publicError) Unwrap() error { return e.err }

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	if sha == "" {
		return "(any sha)"
	}
	return sha
}

// ---------------------------------------------------------------- snapshots

func (e *Engine) snapshotRoot(a *config.App) string {
	return filepath.Join(e.cfg.StateDir, "snapshots", a.Name)
}

func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// ------------------------------------------------------------------ gc

// gc removes images and snapshots beyond the app's keep count. Images in use (live,
// previous, idle slot, mirror, candidate) are never removed.
func (e *Engine) gc(ctx context.Context, run *Run, a *config.App) {
	inUse := e.imagesInUse(ctx, a)
	imgs, err := e.rt.ListImages(ctx, a.Name, LabelApp+"="+a.Name)
	if err != nil {
		run.Logf("gc: %v", err)
		return
	}
	kept := 0
	for _, img := range imgs {
		var refs []string
		protected := false
		for _, t := range img.RepoTags {
			if !strings.HasPrefix(t, a.Name+":") {
				continue
			}
			refs = append(refs, t)
			if inUse[t] || tagOf(t) == CandidateTag {
				protected = true
			}
		}
		if len(refs) == 0 {
			continue
		}
		if protected || kept < a.Keep {
			kept++
			continue
		}
		for _, r := range refs {
			if err := e.rt.RemoveImage(ctx, r); err != nil {
				run.Logf("gc: keep %s: %v", r, err)
			} else {
				run.Logf("gc: removed image %s", r)
			}
		}
	}
	snaps, _ := os.ReadDir(e.snapshotRoot(a))
	var ids []string
	for _, s := range snaps {
		if s.IsDir() && len(s.Name()) > len(idTime) {
			ids = append(ids, s.Name())
		}
	}
	// IDs start with a fixed-width timestamp; compare that, not the suffix.
	sort.Slice(ids, func(i, j int) bool { return ids[i][:len(idTime)] > ids[j][:len(idTime)] })
	for i, id := range ids {
		if i >= a.Keep {
			os.RemoveAll(filepath.Join(e.snapshotRoot(a), id))
			run.Logf("gc: removed snapshot %s", id)
		}
	}
}

// imagesInUse is every image reference an app's containers run or name as previous.
func (e *Engine) imagesInUse(ctx context.Context, a *config.App) map[string]bool {
	inUse := map[string]bool{}
	for _, n := range []string{a.Name, mirrorName(a), slotName(a, "blue"), slotName(a, "green")} {
		if c, _ := e.inspect(ctx, n); c != nil {
			inUse[c.Image] = true
			if p := c.Labels[LabelPrevious]; p != "" {
				inUse[p] = true
			}
		}
	}
	return inUse
}

// discard removes an image that failed verification, so it is never offered as a
// version to roll back to. An image some container still uses is kept.
//
// A failed image that is also the candidate — the same sha deployed again,
// passed once and failed now — stops being the candidate first. Otherwise the
// candidate tag would outlive the version tag and point at an image no switch
// can name.
func (e *Engine) discard(ctx context.Context, run *Run, a *config.App, img string) {
	cand := a.Name + ":" + CandidateTag
	if c, err := e.rt.InspectImage(ctx, cand); err == nil {
		if i, err := e.rt.InspectImage(ctx, img); err == nil && i.ID == c.ID {
			if err := e.rt.Untag(ctx, cand); err != nil {
				run.Logf("could not drop the candidate tag: %v", err)
			} else {
				run.Logf("%s is no longer the candidate", img)
			}
		}
	}
	if e.imagesInUse(ctx, a)[img] {
		return
	}
	if err := e.rt.RemoveImage(ctx, img); err != nil {
		run.Logf("could not remove the failed image %s: %v", img, err)
		return
	}
	run.Logf("removed the failed image %s", img)
}

// ---------------------------------------------------------------- operations

// Deploy builds ref (default: the app's configured ref) and verifies it without moving
// traffic: preflight for exclusive apps, the idle slot for bluegreen. With auto_switch
// it continues into Switch. by names who asked (see start).
func (e *Engine) Deploy(app, ref, by string) (*Run, error) {
	return e.start(app, "deploy", by, func(ctx context.Context, run *Run, a *config.App) (string, string) {
		if a.Mode == config.ModeBlueGreen {
			return e.deployBlueGreen(ctx, run, a, ref)
		}
		return e.deployExclusive(ctx, run, a, ref)
	})
}

// Switch puts the verified candidate live (exclusive) or moves traffic to the idle
// slot (bluegreen).
func (e *Engine) Switch(app, by string) (*Run, error) {
	return e.start(app, "switch", by, func(ctx context.Context, run *Run, a *config.App) (string, string) {
		if a.Mode == config.ModeBlueGreen {
			return e.switchBlueGreen(ctx, run, a)
		}
		return e.switchExclusive(ctx, run, a)
	})
}

// Rollback goes back to target (default: the version that was live before the current
// one). restoreSnapshot, exclusive apps only, also restores the databases from that
// snapshot — losing every write since it was taken.
func (e *Engine) Rollback(app, target, restoreSnapshot, by string) (*Run, error) {
	return e.start(app, "rollback", by, func(ctx context.Context, run *Run, a *config.App) (string, string) {
		if a.Mode == config.ModeBlueGreen {
			if restoreSnapshot != "" {
				return failed(run, errors.New("bluegreen apps have no snapshots to restore"))
			}
			return e.rollbackBlueGreen(ctx, run, a, target)
		}
		return e.rollbackExclusive(ctx, run, a, target, restoreSnapshot)
	})
}

// RefreshMirror re-copies live data into an exclusive app's mirror, keeping the mirror's
// version. It refuses when the live schema has moved past the mirror's.
func (e *Engine) RefreshMirror(app string) (*Run, error) {
	return e.start(app, "mirror", "", func(ctx context.Context, run *Run, a *config.App) (string, string) {
		return e.refreshMirrorNightly(ctx, run, a)
	})
}
