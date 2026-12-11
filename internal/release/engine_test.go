package release

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/archeryue/EndlexAPI/internal/config"
)

const (
	shaA = "aaaaaaa1111111111111111111111111111111111"
	shaB = "bbbbbbb2222222222222222222222222222222222"
	shaC = "ccccccc3333333333333333333333333333333333"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

type rig struct {
	t      *testing.T
	e      *Engine
	f      *fakeDocker
	router *fakeRouter
	a      *config.App
	data   string
	state  string
}

func off() *bool { b := false; return &b }

func newRig(t *testing.T, mode string, mutate func(a *config.App)) *rig {
	t.Helper()
	drainPoll = 20 * time.Millisecond
	root := t.TempDir()
	data := filepath.Join(root, "data")
	os.MkdirAll(data, 0o755)
	a := &config.App{
		Name: "octopus", Mode: mode, Host: "octo.example",
		Source:    config.Source{Repo: "repo", Ref: "main", Dockerfile: "Dockerfile"},
		Health:    config.Health{Path: "/health", Timeout: config.Duration{Duration: 2 * time.Second}, Interval: config.Duration{Duration: 20 * time.Millisecond}},
		Container: config.Container{Port: 8090, Volumes: []string{data + ":/data"}, StopTimeout: config.Duration{Duration: time.Second}},
		Verify:    config.Verify{Stable: config.Duration{Duration: 100 * time.Millisecond}},
		Keep:      5,
	}
	if mode == config.ModeExclusive {
		a.Container.HostPort = freePort(t)
		a.Data = &config.Data{Dir: data, SQLite: []string{"app.db"}}
	} else {
		a.Ports = []int{freePort(t), freePort(t)}
	}
	if mutate != nil {
		mutate(a)
	}
	cfg := &config.Config{StateDir: filepath.Join(root, "state"), Apps: []*config.App{a}, Watchdog: config.Watchdog{External: off()}}
	f := newFakeDocker(t, "/data", "app.db")
	router := &fakeRouter{routes: map[string]string{}}
	src := &fakeSource{refs: map[string]string{"main": shaA, "next": shaB, "third": shaC}}
	e := New(cfg, f, router, src)
	r := &rig{t: t, e: e, f: f, router: router, a: a, data: data, state: cfg.StateDir}
	r.exec("CREATE TABLE IF NOT EXISTS msgs (id INTEGER PRIMARY KEY, body TEXT)")
	return r
}

func (r *rig) exec(q string) {
	r.t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(r.data, "app.db"))
	if err != nil {
		r.t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(q); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) rows() int {
	r.t.Helper()
	db, _ := sql.Open("sqlite", filepath.Join(r.data, "app.db"))
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM msgs").Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) do(op func() (*Run, error), want string) RunInfo {
	r.t.Helper()
	run, err := op()
	if err != nil {
		r.t.Fatal(err)
	}
	run.Wait()
	info := run.Info(-1)
	if info.State != want {
		r.t.Fatalf("%s: state %s (%s), want %s\n%s", info.Op, info.State, info.Summary, want, strings.Join(info.Log, "\n"))
	}
	return info
}

func (r *rig) liveImage() string {
	r.t.Helper()
	c := r.f.running(r.a.Name)
	if c == nil {
		r.t.Fatal("nothing live")
	}
	return c.Image
}

func (r *rig) release(ref string) {
	r.t.Helper()
	r.do(func() (*Run, error) { return r.e.Deploy(r.a.Name, ref, "") }, StateDone)
	r.do(func() (*Run, error) { return r.e.Switch(r.a.Name, "") }, StateDone)
}

func tagFor(sha string) string {
	return "octopus:" + time.Now().UTC().Format("2006-01-02") + "-" + sha[:7]
}

// ------------------------------------------------------------------ exclusive

func TestExclusiveReleaseAndRollback(t *testing.T) {
	r := newRig(t, config.ModeExclusive, nil)
	r.release("main")
	if got := r.liveImage(); got != tagFor(shaA) {
		t.Fatalf("live %s", got)
	}

	// Deploy only verifies: nothing live changes, the candidate is tagged.
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "next", "") }, StateDone)
	if got := r.liveImage(); got != tagFor(shaA) {
		t.Fatalf("deploy changed live to %s", got)
	}
	st, _ := r.e.Status(context.Background(), "octopus")
	if st.Candidate != tagFor(shaB) {
		t.Fatalf("candidate %q", st.Candidate)
	}

	info := r.do(func() (*Run, error) { return r.e.Switch("octopus", "service token abc.access") }, StateDone)
	if len(info.Log) == 0 || !strings.HasSuffix(info.Log[0], "requested by service token abc.access") {
		t.Fatalf("first log line should name who asked: %q", info.Log)
	}
	live := r.f.running("octopus")
	if live.Image != tagFor(shaB) || live.Labels[LabelPrevious] != tagFor(shaA) {
		t.Fatalf("after switch: %s previous=%s", live.Image, live.Labels[LabelPrevious])
	}
	if _, err := r.f.InspectImage(context.Background(), "octopus:candidate"); err == nil {
		t.Fatal("candidate tag survived the switch")
	}
	snaps, _ := os.ReadDir(filepath.Join(r.state, "snapshots", "octopus"))
	if len(snaps) != 2 {
		t.Fatalf("want a snapshot per switch, got %d", len(snaps))
	}

	// Rollback with no target goes to the recorded previous version, and records
	// the version it left as its own previous, so a second rollback goes forward.
	r.do(func() (*Run, error) { return r.e.Rollback("octopus", "", "", "") }, StateDone)
	if live := r.f.running("octopus"); live.Image != tagFor(shaA) || live.Labels[LabelPrevious] != tagFor(shaB) {
		t.Fatalf("after rollback: %s previous=%s", live.Image, live.Labels[LabelPrevious])
	}
	r.do(func() (*Run, error) { return r.e.Rollback("octopus", "", "", "") }, StateDone)
	if got := r.liveImage(); got != tagFor(shaB) {
		t.Fatalf("second rollback: %s", got)
	}

	// No two Octopus processes ever ran at once: every live container was created
	// only after the previous one was gone.
	vs, _ := r.e.Versions(context.Background(), "octopus")
	if len(vs.Versions) != 2 || len(vs.Snapshots) != 4 {
		t.Fatalf("versions %+v", vs)
	}
}

func TestExclusiveFailedVerifyRollsBack(t *testing.T) {
	r := newRig(t, config.ModeExclusive, nil)
	r.release("main")
	r.f.behaviour[shaB] = map[string]string{"test.health": "fail"}

	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "next", "") }, StateDone) // no preflight configured
	info := r.do(func() (*Run, error) { return r.e.Switch("octopus", "") }, StateRolledBack)
	if got := r.liveImage(); got != tagFor(shaA) {
		t.Fatalf("live after failed switch: %s\n%s", got, strings.Join(info.Log, "\n"))
	}
	// The candidate stays tagged, so a fixed health endpoint is a redeploy away.
	if _, err := r.f.InspectImage(context.Background(), "octopus:candidate"); err != nil {
		t.Fatal("candidate tag was dropped after a failed switch")
	}
}

// A new version migrates the schema and then fails; the old version cannot read the new
// schema. The pre-switch snapshot is restored automatically, within the verify window.
func TestExclusiveRestoresSnapshotWhenOldVersionCannotReadNewSchema(t *testing.T) {
	r := newRig(t, config.ModeExclusive, nil)
	r.f.behaviour[shaA] = map[string]string{"test.needs-no-column": "msgs.created_at"}
	r.release("main")
	r.exec("INSERT INTO msgs (body) VALUES ('before the release')")

	r.f.behaviour[shaB] = map[string]string{
		"test.migrate": "ALTER TABLE msgs ADD COLUMN created_at TEXT",
		"test.health":  "fail",
	}
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "next", "") }, StateDone)
	info := r.do(func() (*Run, error) { return r.e.Switch("octopus", "") }, StateRolledBack)
	if !strings.Contains(info.Summary, "data restored") {
		t.Fatalf("summary %q", info.Summary)
	}
	if got := r.liveImage(); got != tagFor(shaA) {
		t.Fatalf("live %s", got)
	}
	if hasColumn(r.data, "app.db", "msgs.created_at") {
		t.Fatal("the migration survived the restore")
	}
	if n := r.rows(); n != 1 {
		t.Fatalf("restored database has %d rows, want the 1 written before the release", n)
	}
}

// The public path is down (tunnel, DNS, this host's network) while the app itself is
// fine. The switch is undone, but that says nothing about the data: the snapshot must
// not be restored, even though the schema changed, and the old version is not "broken".
func TestExclusivePublicFailureNeverRestoresData(t *testing.T) {
	r := newRig(t, config.ModeExclusive, nil)
	r.release("main")

	old := publicTimeout
	publicTimeout = 50 * time.Millisecond
	t.Cleanup(func() { publicTimeout = old })
	on := true
	r.e.cfg.Watchdog.External = &on
	noTLS := httptest.NewServer(http.NotFoundHandler()) // https to it always fails
	t.Cleanup(noTLS.Close)
	r.a.Host = noTLS.Listener.Addr().String()

	r.f.behaviour[shaB] = map[string]string{
		// The second statement stands for a write made after the snapshot.
		"test.migrate": "ALTER TABLE msgs ADD COLUMN created_at TEXT; INSERT INTO msgs (body) VALUES ('after the snapshot')",
	}
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "next", "") }, StateDone)
	info := r.do(func() (*Run, error) { return r.e.Switch("octopus", "") }, StateRolledBack)
	if got := r.liveImage(); got != tagFor(shaA) {
		t.Fatalf("live %s", got)
	}
	if n := r.rows(); n != 1 {
		t.Fatalf("%d rows, want 1: a write made after the snapshot was lost", n)
	}
	if !strings.Contains(info.Summary, "not reachable through") {
		t.Fatalf("summary does not say the public check failed: %q", info.Summary)
	}
}

func TestExclusiveSchemaUnchangedAndOldFailsIsBroken(t *testing.T) {
	r := newRig(t, config.ModeExclusive, nil)
	r.release("main")
	// Both versions fail now (e.g. the machine is broken): restoring data cannot help.
	r.f.mu.Lock()
	r.f.images[tagFor(shaA)].Labels["test.health"] = "fail"
	r.f.mu.Unlock()
	r.f.behaviour[shaB] = map[string]string{"test.health": "fail"}
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "next", "") }, StateDone)
	info := r.do(func() (*Run, error) { return r.e.Switch("octopus", "") }, StateBroken)
	if !strings.Contains(info.Summary, "schema is unchanged") {
		t.Fatalf("summary %q", info.Summary)
	}
}

func TestPreflightRunsPassiveOnACopyAndGuardsProduction(t *testing.T) {
	var pfPort int
	r := newRig(t, config.ModeExclusive, func(a *config.App) {
		pfPort = freePort(t)
		a.Preflight = &config.Preflight{
			HostPort: pfPort, Copy: []string{"master.key"},
			Volumes: []string{"${SCRATCH}:/data"},
			Env:     map[string]string{"APP_PASSIVE": "1"}, Smoke: []string{"/"},
		}
	})
	os.WriteFile(filepath.Join(r.data, "master.key"), []byte("k"), 0o600)
	r.release("main")
	r.exec("INSERT INTO msgs (body) VALUES ('live row')")

	// A migrating version: the migration must hit the scratch copy, never live data.
	r.f.behaviour[shaB] = map[string]string{"test.migrate": "ALTER TABLE msgs ADD COLUMN created_at TEXT"}
	info := r.do(func() (*Run, error) { return r.e.Deploy("octopus", "next", "") }, StateDone)
	if hasColumn(r.data, "app.db", "msgs.created_at") {
		t.Fatal("preflight migrated the live database")
	}
	if !strings.Contains(strings.Join(info.Log, "\n"), "preflight: passed") {
		t.Fatalf("no preflight in log:\n%s", strings.Join(info.Log, "\n"))
	}
	if r.f.running("octopus-preflight") != nil {
		t.Fatal("preflight container left running")
	}
	if _, err := os.Stat(filepath.Join(r.state, "scratch", "octopus-preflight")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("scratch dir left behind")
	}

	// A version that fails preflight never becomes a candidate.
	r.f.behaviour[shaC] = map[string]string{"test.health": "fail"}
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "third", "") }, StateFailed)
	if _, err := r.f.InspectImage(context.Background(), tagFor(shaC)); err == nil {
		t.Fatal("an image that failed preflight is still offered for rollback")
	}
	st, _ := r.e.Status(context.Background(), "octopus")
	if st.Candidate != tagFor(shaB) {
		t.Fatalf("candidate %q after a failed preflight", st.Candidate)
	}
	if got := r.liveImage(); got != tagFor(shaA) {
		t.Fatalf("live %s", got)
	}
}

func withPreflightCopy(t *testing.T) func(a *config.App) {
	return func(a *config.App) {
		a.Preflight = &config.Preflight{
			HostPort: freePort(t), Copy: []string{"master.key"},
			Volumes: []string{"${SCRATCH}:/data"}, Smoke: []string{"/"},
		}
	}
}

// The first deploy of an app: no database and no key yet. Nothing to copy is
// not an error — the new version starts empty, live or in preflight.
func TestPreflightOfAFreshInstallCopiesNothing(t *testing.T) {
	r := newRig(t, config.ModeExclusive, withPreflightCopy(t))
	os.Remove(filepath.Join(r.data, "app.db"))
	info := r.do(func() (*Run, error) { return r.e.Deploy("octopus", "main", "") }, StateDone)
	if !strings.Contains(strings.Join(info.Log, "\n"), "master.key does not exist; not copied") {
		t.Fatalf("log:\n%s", strings.Join(info.Log, "\n"))
	}
}

// A database without its key is an ordinary install for an app that writes the
// key lazily (Octopus does, on its first stored secret): nothing to copy.
func TestPreflightCopiesOnlyWhatExists(t *testing.T) {
	r := newRig(t, config.ModeExclusive, withPreflightCopy(t))
	info := r.do(func() (*Run, error) { return r.e.Deploy("octopus", "main", "") }, StateDone)
	if !strings.Contains(strings.Join(info.Log, "\n"), "master.key does not exist; not copied") {
		t.Fatalf("log:\n%s", strings.Join(info.Log, "\n"))
	}
}

// The same sha deployed twice, passing preflight once and failing the second
// time (the data changed in between): it must stop being the candidate, not
// leave a candidate tag on an image that no longer has a version.
func TestFailedRedeployOfTheCandidateDropsIt(t *testing.T) {
	r := newRig(t, config.ModeExclusive, withPreflightCopy(t))
	r.release("main")
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "next", "") }, StateDone)
	r.f.mu.Lock()
	r.f.images[tagFor(shaB)].Labels["test.health"] = "fail"
	r.f.mu.Unlock()
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "next", "") }, StateFailed)
	if _, err := r.f.InspectImage(context.Background(), "octopus:"+CandidateTag); err == nil {
		t.Fatal("the candidate tag outlived the image that failed")
	}
	info := r.do(func() (*Run, error) { return r.e.Switch("octopus", "") }, StateFailed)
	if !strings.Contains(info.Summary, "no candidate") {
		t.Fatalf("switch: %q", info.Summary)
	}
	if got := r.liveImage(); got != tagFor(shaA) {
		t.Fatalf("live %s", got)
	}
}

// A version that exits as soon as it starts is a failure the moment it exits,
// not when the health timeout runs out: in preflight that is only time, during
// a switch it is the site down for the whole timeout before the rollback.
func TestAContainerThatExitsFailsAtOnce(t *testing.T) {
	r := newRig(t, config.ModeExclusive, func(a *config.App) {
		a.Health.Timeout = config.Duration{Duration: 30 * time.Second}
		withPreflightCopy(t)(a)
	})
	r.release("main")

	r.f.behaviour[shaB] = map[string]string{"test.exit": "1"}
	start := time.Now()
	info := r.do(func() (*Run, error) { return r.e.Deploy("octopus", "next", "") }, StateFailed)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("preflight waited %s for a container that had exited", took)
	}
	if !strings.Contains(info.Summary, "stopped before it was healthy (exited)") {
		t.Fatalf("summary %q", info.Summary)
	}

	// The same failure past preflight (preflight off): the switch rolls back
	// at once, and the old version is live again.
	r.a.Preflight = nil
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "next", "") }, StateDone)
	start = time.Now()
	r.do(func() (*Run, error) { return r.e.Switch("octopus", "") }, StateRolledBack)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("switch took %s to give up on a container that had exited", took)
	}
	if got := r.liveImage(); got != tagFor(shaA) {
		t.Fatalf("live %s after the rollback", got)
	}
}

func TestDrainWaitsForIdleAndTimesOutSafely(t *testing.T) {
	tok := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tok, []byte("s3cret\n"), 0o600)
	r := newRig(t, config.ModeExclusive, func(a *config.App) {
		a.Drain = &config.Drain{TokenFile: tok, Timeout: config.Duration{Duration: 500 * time.Millisecond}}
	})
	r.f.drain = &fakeDrain{token: "s3cret"}
	r.release("main") // first release: nothing live, no drain

	r.f.drain.active = 3
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "next", "") }, StateDone)
	r.do(func() (*Run, error) { return r.e.Switch("octopus", "") }, StateDone)
	if got := r.liveImage(); got != tagFor(shaB) {
		t.Fatalf("live %s", got)
	}
	if len(r.f.drain.calls) == 0 || !r.f.drain.calls[0] {
		t.Fatalf("drain calls %v", r.f.drain.calls)
	}

	// Work that never finishes: the switch is abandoned, drain turned off, live untouched.
	r.f.drain.calls = nil
	r.f.drain.active, r.f.drain.sticky = 1, true
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "third", "") }, StateDone)
	info := r.do(func() (*Run, error) { return r.e.Switch("octopus", "") }, StateFailed)
	if got := r.liveImage(); got != tagFor(shaB) {
		t.Fatalf("live changed to %s after a drain timeout", got)
	}
	if c := r.f.drain.calls; len(c) != 2 || !c[0] || c[1] {
		t.Fatalf("want drain on then off, got %v\n%s", c, strings.Join(info.Log, "\n"))
	}
	if r.f.drain.unauth != 0 {
		t.Fatal("drain requests were sent without the token")
	}
}

func TestMirrorGetsOutgoingVersionOnItsOwnCopy(t *testing.T) {
	var mirrorDir string
	r := newRig(t, config.ModeExclusive, func(a *config.App) {
		mirrorDir = filepath.Join(t.TempDir(), "mirror")
		a.Mirror = &config.Mirror{
			Host: "bak.example", HostPort: freePort(t), Dir: mirrorDir,
			Volumes: []string{"${MIRROR}:/data"},
			Env:     map[string]string{"APP_PASSIVE": "1"},
			Exclude: []string{"secrets"},
		}
	})
	os.MkdirAll(filepath.Join(r.data, "secrets"), 0o700)
	os.WriteFile(filepath.Join(r.data, "secrets", "token"), []byte("t"), 0o600)
	os.WriteFile(filepath.Join(r.data, "notes.txt"), []byte("n"), 0o644)
	r.release("main")
	if r.f.running("octopus-mirror") != nil {
		t.Fatal("first release has no outgoing version, so no mirror")
	}
	r.exec("INSERT INTO msgs (body) VALUES ('seen by the mirror')")
	r.release("next")

	m := r.f.running("octopus-mirror")
	if m == nil || m.Image != tagFor(shaA) {
		t.Fatalf("mirror: %+v", m)
	}
	if !strings.Contains(strings.Join(r.f.containers["octopus-mirror"].s.Env, " "), "APP_PASSIVE=1") {
		t.Fatal("mirror not passive")
	}
	if _, err := os.Stat(filepath.Join(mirrorDir, "notes.txt")); err != nil {
		t.Fatal("data not synced")
	}
	if _, err := os.Stat(filepath.Join(mirrorDir, "secrets")); err == nil {
		t.Fatal("excluded path copied into the mirror")
	}
	db, _ := sql.Open("sqlite", filepath.Join(mirrorDir, "app.db"))
	defer db.Close()
	var n int
	db.QueryRow("SELECT count(*) FROM msgs").Scan(&n)
	if n != 1 {
		t.Fatalf("mirror db has %d rows", n)
	}

	// A rollback leaves the mirror alone.
	r.do(func() (*Run, error) { return r.e.Rollback("octopus", "", "", "") }, StateDone)
	if m := r.f.running("octopus-mirror"); m == nil || m.Image != tagFor(shaA) {
		t.Fatalf("rollback touched the mirror: %+v", m)
	}

	// Nightly refresh keeps the version; refuses when the live schema moved on.
	r.do(func() (*Run, error) { return r.e.RefreshMirror("octopus") }, StateDone)
	r.exec("ALTER TABLE msgs ADD COLUMN created_at TEXT")
	info := r.do(func() (*Run, error) { return r.e.RefreshMirror("octopus") }, StateDone)
	if !strings.HasPrefix(info.Summary, "skipped") {
		t.Fatalf("summary %q", info.Summary)
	}
}

func TestBusyAndManualRestore(t *testing.T) {
	r := newRig(t, config.ModeExclusive, nil)
	r.release("main")
	r.exec("INSERT INTO msgs (body) VALUES ('one')")
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "next", "") }, StateDone)
	r.do(func() (*Run, error) { return r.e.Switch("octopus", "") }, StateDone)
	r.exec("INSERT INTO msgs (body) VALUES ('two')")

	vs, _ := r.e.Versions(context.Background(), "octopus")
	snap := vs.Snapshots[0].ID // taken at the switch to B: one row
	run, err := r.e.Rollback("octopus", "", snap, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.e.Deploy("octopus", "third", ""); !errors.Is(err, ErrBusy) {
		t.Fatalf("concurrent op: %v", err)
	}
	run.Wait()
	if s := run.State(); s != StateDone {
		t.Fatalf("restore rollback %s\n%s", s, strings.Join(run.Info(-1).Log, "\n"))
	}
	if n := r.rows(); n != 1 {
		t.Fatalf("restored %d rows, want 1", n)
	}
	info := r.do(func() (*Run, error) { return r.e.Rollback("octopus", "", "../../etc", "") }, StateFailed)
	if !strings.Contains(info.Summary, "invalid snapshot id") {
		t.Fatal(info.Summary)
	}
}

// ----------------------------------------------------------------- bluegreen

func TestBlueGreenDeploySwitchRollback(t *testing.T) {
	r := newRig(t, config.ModeBlueGreen, func(a *config.App) { a.Data = nil })
	blue, green := dial(r.a.Ports[0]), dial(r.a.Ports[1])

	// First deploy routes immediately: there is nothing to protect.
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "main", "") }, StateDone)
	if d := r.router.routes["octopus"]; d != blue {
		t.Fatalf("first route %s", d)
	}

	// Second deploy fills the idle slot; traffic stays until switch.
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "next", "") }, StateDone)
	if d := r.router.routes["octopus"]; d != blue {
		t.Fatalf("deploy moved traffic to %s", d)
	}
	r.do(func() (*Run, error) { return r.e.Switch("octopus", "") }, StateDone)
	if d := r.router.routes["octopus"]; d != green {
		t.Fatalf("switch: %s", d)
	}
	if r.f.running("octopus-blue") == nil {
		t.Fatal("previous version not kept warm")
	}

	// Rollback to the warm slot creates nothing.
	before := len(r.f.created)
	r.do(func() (*Run, error) { return r.e.Rollback("octopus", "", "", "") }, StateDone)
	if d := r.router.routes["octopus"]; d != blue {
		t.Fatalf("rollback: %s", d)
	}
	if len(r.f.created) != before {
		t.Fatal("rollback to a warm slot started a container")
	}

	// A candidate that fails health never receives traffic.
	r.f.behaviour[shaC] = map[string]string{"test.health": "fail"}
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "third", "") }, StateFailed)
	if d := r.router.routes["octopus"]; d != blue {
		t.Fatalf("failed candidate got traffic: %s", d)
	}
	if r.f.running("octopus-green") != nil {
		t.Fatal("failed candidate left running")
	}
	if _, err := r.f.InspectImage(context.Background(), tagFor(shaC)); err == nil {
		t.Fatal("failed candidate image kept")
	}
	// ...and with the warm slot gone, rollback restarts the previous image.
	r.do(func() (*Run, error) { return r.e.Rollback("octopus", tagFor(shaB), "", "") }, StateDone)
	if d := r.router.routes["octopus"]; d != green {
		t.Fatalf("rollback by tag: %s", d)
	}
}

func TestReconcileRebuildsMissingBlueGreenRoute(t *testing.T) {
	r := newRig(t, config.ModeBlueGreen, func(a *config.App) { a.Data = nil })
	r.do(func() (*Run, error) { return r.e.Deploy("octopus", "main", "") }, StateDone)
	delete(r.router.routes, "octopus") // Caddy lost its autosave
	if err := r.e.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := r.router.routes["octopus"]; d != dial(r.a.Ports[0]) {
		t.Fatalf("rebuilt route %q", d)
	}
	if w := r.e.Warnings("octopus"); len(w) != 1 {
		t.Fatalf("warnings %v", w)
	}
}

func TestDeployOfUnknownRefFailsCleanly(t *testing.T) {
	r := newRig(t, config.ModeExclusive, nil)
	info := r.do(func() (*Run, error) { return r.e.Deploy("octopus", "nope", "") }, StateFailed)
	if !strings.Contains(info.Summary, "unknown ref") {
		t.Fatal(info.Summary)
	}
	if _, err := r.e.Deploy("ghost", "", ""); !errors.Is(err, ErrUnknownApp) {
		t.Fatal(err)
	}
}
