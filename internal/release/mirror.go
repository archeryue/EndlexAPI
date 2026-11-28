package release

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/archeryue/EndlexAPI/internal/config"
	"github.com/archeryue/EndlexAPI/internal/health"
	"github.com/archeryue/EndlexAPI/internal/sqlitesnap"
)

// The mirror is an exclusive app's previous stable version running in passive mode on
// a copy of the live data (bak.endlex.ai for Octopus). Writes made in it are discarded
// at the next refresh. Two containers never open the same database: the mirror always
// works on its own copy, mounted at the live data path inside its container so every
// absolute path stored in the data still resolves.

// refreshMirror recreates the mirror from img, with databases from snapDir and the rest
// of the data directory synced from live.
func (e *Engine) refreshMirror(ctx context.Context, run *Run, a *config.App, img, snapDir, snapID string) error {
	m := a.Mirror
	name := mirrorName(a)
	run.Logf("mirror: refreshing %s with %s and snapshot %s", name, img, snapID)
	if err := e.stopRemove(ctx, run, a, name); err != nil {
		return err
	}
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		return err
	}

	// Everything except the databases (installed from the snapshot below) and the
	// configured excludes, e.g. CLI sign-in state that must never be shared.
	args := []string{"-a", "--delete"}
	for _, db := range a.Data.SQLite {
		for _, sfx := range []string{"", "-wal", "-shm", "-journal"} {
			args = append(args, "--exclude=/"+db+sfx)
		}
	}
	for _, x := range m.Exclude {
		args = append(args, "--exclude=/"+strings.TrimPrefix(x, "/"))
	}
	args = append(args, "--", a.Data.Dir+"/", m.Dir+"/")
	if out, err := exec.CommandContext(ctx, "rsync", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("rsync: %w: %s", err, strings.TrimSpace(string(out)))
	}
	run.Logf("mirror: synced %s -> %s", a.Data.Dir, m.Dir)

	for _, db := range a.Data.SQLite {
		src := filepath.Join(snapDir, db)
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := sqlitesnap.Install(src, filepath.Join(m.Dir, db)); err != nil {
			return err
		}
	}

	binds := expand(m.Volumes, "MIRROR", m.Dir)
	if len(binds) == 0 {
		binds = []string{m.Dir + ":" + a.Data.Dir}
	}
	spec, err := e.spec(a, img, role{
		name: name, role: "mirror", hostPort: m.HostPort, binds: binds, env: m.Env,
		labels: map[string]string{LabelSnapshot: snapID},
	})
	if err != nil {
		return err
	}
	if err := e.rt.Create(ctx, spec); err != nil {
		return err
	}
	sha := e.imageSHA(ctx, img)
	r, err := health.WaitFor(ctx, e.healthURL(a, m.HostPort), sha, a.Health.Timeout.Duration, a.Health.Interval.Duration)
	if err != nil {
		e.logTail(ctx, run, name)
		return fmt.Errorf("mirror did not come up: %w", err)
	}
	if !r.Passive {
		run.Logf("mirror: WARNING the app does not report passive mode")
	}
	run.Logf("mirror: %s on 127.0.0.1:%d (%s)", img, m.HostPort, r)
	return nil
}

// refreshMirrorNightly re-copies today's live data into the mirror, keeping its version.
// The mirror's version must be able to read the data, so the refresh only happens when
// the live schema is exactly the mirror's.
func (e *Engine) refreshMirrorNightly(ctx context.Context, run *Run, a *config.App) (string, string) {
	if a.Mirror == nil || a.Data == nil || len(a.Data.SQLite) == 0 {
		return failed(run, errors.New("this app has no mirror"))
	}
	mc, err := e.inspect(ctx, mirrorName(a))
	if err != nil {
		return failed(run, err)
	}
	if mc == nil {
		return StateDone, "no mirror yet; the next release creates it"
	}
	scratch := filepath.Join(e.cfg.StateDir, "scratch", mirrorName(a))
	os.RemoveAll(scratch)
	defer os.RemoveAll(scratch)
	for _, db := range a.Data.SQLite {
		src := filepath.Join(a.Data.Dir, db)
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := sqlitesnap.Snapshot(src, filepath.Join(scratch, db)); err != nil {
			return failed(run, err)
		}
	}
	main := a.Data.SQLite[0]
	fpLive, err := sqlitesnap.Fingerprint(filepath.Join(scratch, main))
	if err != nil {
		return failed(run, err)
	}
	fpMirror, err := sqlitesnap.Fingerprint(filepath.Join(a.Mirror.Dir, main))
	if err != nil {
		return failed(run, err)
	}
	if fpLive != fpMirror {
		return StateDone, fmt.Sprintf("skipped: live schema %s differs from the mirror's %s; the next release refreshes it", fpLive, fpMirror)
	}
	id := e.now().UTC().Format(idTime) + "-nightly"
	if err := e.refreshMirror(ctx, run, a, mc.Image, scratch, id); err != nil {
		return failed(run, err)
	}
	return StateDone, "mirror refreshed with today's data"
}
