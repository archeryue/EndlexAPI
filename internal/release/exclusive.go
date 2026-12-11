package release

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/archeryue/EndlexAPI/internal/config"
	"github.com/archeryue/EndlexAPI/internal/docker"
	"github.com/archeryue/EndlexAPI/internal/health"
	"github.com/archeryue/EndlexAPI/internal/sqlitesnap"
)

// Exclusive apps run one process at a time: a second instance on the same data is
// unsafe (for Octopus: startup sweeps, a second scheduler, migrations under a live
// process). So a release verifies the new version against a copy of the data, then
// stops the old process and starts the new one.

func (e *Engine) deployExclusive(ctx context.Context, run *Run, a *config.App, ref string) (string, string) {
	img, sha, err := e.ensureImage(ctx, run, a, ref)
	if err != nil {
		return failed(run, err)
	}
	if live, _ := e.inspect(ctx, a.Name); live != nil && live.Image == img {
		return StateDone, img + " is already live"
	}
	if a.Preflight != nil {
		if err := e.preflight(ctx, run, a, img, sha); err != nil {
			e.discard(ctx, run, a, img)
			return failed(run, fmt.Errorf("preflight: %w", err))
		}
	} else {
		run.Logf("no preflight configured")
	}
	if err := e.rt.Tag(ctx, img, a.Name, CandidateTag); err != nil {
		return failed(run, err)
	}
	run.Logf("%s is the candidate", img)
	if !a.AutoSwitch {
		return StateDone, img + " passed; switch to put it live"
	}
	return e.switchExclusive(ctx, run, a)
}

// preflight runs the new image in passive mode against a snapshot of the live data.
func (e *Engine) preflight(ctx context.Context, run *Run, a *config.App, img, sha string) error {
	p := a.Preflight
	scratch := filepath.Join(e.cfg.StateDir, "scratch", preflightName(a))
	name := preflightName(a)
	if err := e.rt.Remove(ctx, name); err != nil {
		return err
	}
	if err := os.RemoveAll(scratch); err != nil {
		return err
	}
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		return err
	}
	defer func() {
		if err := e.rt.Remove(context.Background(), name); err != nil {
			run.Logf("preflight cleanup: %v", err)
		}
		os.RemoveAll(scratch)
	}()

	for _, db := range a.Data.SQLite {
		src := filepath.Join(a.Data.Dir, db)
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			run.Logf("preflight: %s does not exist yet; the new version starts it empty", db)
			continue
		}
		if err := sqlitesnap.Snapshot(src, filepath.Join(scratch, db)); err != nil {
			return err
		}
		run.Logf("preflight: snapshot of %s", db)
	}
	for _, c := range p.Copy {
		// Not there yet is the app's own business: Octopus, for one, writes
		// master.key only when it first stores a secret, so a database without
		// it is an ordinary install. The copy runs on what production has.
		if _, err := os.Stat(filepath.Join(a.Data.Dir, c)); errors.Is(err, os.ErrNotExist) {
			run.Logf("preflight: %s does not exist; not copied", c)
			continue
		}
		if err := copyPath(ctx, filepath.Join(a.Data.Dir, c), filepath.Join(scratch, c)); err != nil {
			return err
		}
		run.Logf("preflight: copied %s", c)
	}

	binds := expand(p.Volumes, "SCRATCH", scratch)
	if len(binds) == 0 {
		binds = []string{scratch + ":" + a.Data.Dir}
	}
	spec, err := e.spec(a, img, role{
		name: name, role: "preflight", hostPort: p.HostPort, binds: binds, env: p.Env, restart: "no",
	})
	if err != nil {
		return err
	}
	run.Logf("preflight: starting %s on 127.0.0.1:%d", img, p.HostPort)
	if err := e.rt.Create(ctx, spec); err != nil {
		return err
	}
	r, err := e.waitUp(ctx, a, name, p.HostPort, sha)
	if err != nil {
		e.logTail(ctx, run, name)
		return err
	}
	if !r.Passive {
		run.Logf("preflight: WARNING the app does not report passive mode in its health body")
	}
	for _, path := range p.Smoke {
		r := health.Check(ctx, fmt.Sprintf("http://127.0.0.1:%d%s", p.HostPort, path), 10*time.Second)
		if r.Status == 0 || r.Status >= 400 {
			e.logTail(ctx, run, name)
			return fmt.Errorf("smoke %s: %s", path, r.Error)
		}
		run.Logf("preflight: smoke %s -> %d", path, r.Status)
	}
	run.Logf("preflight: passed (%s)", r)
	return nil
}

// copyPath copies a file or directory tree with rsync, preserving attributes.
func copyPath(ctx context.Context, src, dst string) error {
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if fi.IsDir() {
		src, dst = src+"/", dst+"/"
	}
	out, err := exec.CommandContext(ctx, "rsync", "-a", "--", src, dst).CombinedOutput()
	if err != nil {
		return fmt.Errorf("rsync %s: %w: %s", src, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (e *Engine) switchExclusive(ctx context.Context, run *Run, a *config.App) (string, string) {
	cand, err := e.rt.InspectImage(ctx, imageRef(a, CandidateTag))
	if errors.Is(err, docker.ErrNotFound) {
		return failed(run, errors.New("no candidate: deploy first"))
	}
	if err != nil {
		return failed(run, err)
	}
	img := ""
	for _, t := range cand.RepoTags {
		if strings.HasPrefix(t, a.Name+":") && tagOf(t) != CandidateTag {
			img = t
		}
	}
	if img == "" {
		return failed(run, errors.New("candidate image has no version tag"))
	}
	state, summary := e.replace(ctx, run, a, img, cand.Labels[LabelSHA], "", true)
	if state == StateDone {
		if err := e.rt.Untag(ctx, imageRef(a, CandidateTag)); err != nil {
			run.Logf("could not drop the candidate tag: %v", err)
		}
		e.gc(ctx, run, a)
	}
	return state, summary
}

func (e *Engine) rollbackExclusive(ctx context.Context, run *Run, a *config.App, target, restore string) (string, string) {
	live, err := e.inspect(ctx, a.Name)
	if err != nil {
		return failed(run, err)
	}
	if target == "" {
		if live == nil || live.Labels[LabelPrevious] == "" {
			return failed(run, errors.New("no previous version recorded; name a version to roll back to"))
		}
		target = live.Labels[LabelPrevious]
	}
	ref := normalizeRef(a, target)
	img, err := e.rt.InspectImage(ctx, ref)
	if errors.Is(err, docker.ErrNotFound) {
		return failed(run, fmt.Errorf("image %s no longer exists", ref))
	}
	if err != nil {
		return failed(run, err)
	}
	if live != nil && live.Image == ref && restore == "" {
		return failed(run, fmt.Errorf("%s is already live", ref))
	}
	if restore != "" {
		if a.Data == nil {
			return failed(run, errors.New("this app has no data to restore"))
		}
		if strings.ContainsAny(restore, "/\\") || restore == "." || restore == ".." {
			return failed(run, errors.New("invalid snapshot id"))
		}
		if _, err := os.Stat(filepath.Join(e.snapshotRoot(a), restore)); err != nil {
			return failed(run, fmt.Errorf("snapshot %s: %w", restore, err))
		}
		run.Logf("will restore the databases from snapshot %s: writes made after it are lost", restore)
	}
	run.Logf("rolling back to %s", ref)
	return e.replace(ctx, run, a, ref, img.Labels[LabelSHA], restore, false)
}

// replace swaps the live container for one running img. It is the only code path that
// touches a live exclusive app.
//
// Order: drain -> snapshot -> stop -> (restore) -> start -> verify. Any failure before
// stop leaves production as it was. A failed verify brings the previous version back; if
// that fails too and the schema changed, the pre-switch snapshot is restored.
//
// refreshMirror is set for forward releases: the outgoing version becomes the mirror.
// A rollback leaves the mirror as it is.
func (e *Engine) replace(ctx context.Context, run *Run, a *config.App, img, sha, restore string, refreshMirror bool) (string, string) {
	live, err := e.inspect(ctx, a.Name)
	if err != nil {
		return failed(run, err)
	}
	port := a.Container.HostPort

	if live != nil && live.Running && a.Drain != nil {
		d, err := newDrainer(port, a.Drain.TokenFile)
		if err != nil {
			return failed(run, err)
		}
		run.Logf("drain: asking %s to stop starting work (timeout %s)", a.Name, a.Drain.Timeout.Duration)
		if err := d.drain(ctx, run, a.Drain.Timeout.Duration); err != nil {
			return failed(run, err)
		}
		defer func() {
			// Drain state lives in the old process's memory, so stopping it clears
			// drain. If we bail out before the stop, turn it off explicitly.
			if c, _ := e.inspect(context.Background(), a.Name); c != nil && c.ID == live.ID && c.Running {
				d.undrain(run)
			}
		}()
	}

	oldRef, oldSHA := "", ""
	var oldLabels map[string]string
	if live != nil {
		oldRef, oldLabels = live.Image, live.Labels
		oldSHA = e.imageSHA(ctx, oldRef)
	}

	snapID, fpBefore := "", ""
	if a.Data != nil && len(a.Data.SQLite) > 0 {
		from := "none"
		if oldRef != "" {
			from = tagOf(oldRef)
		}
		snapID = e.now().UTC().Format(idTime) + "-" + from
		dir := filepath.Join(e.snapshotRoot(a), snapID)
		for _, db := range a.Data.SQLite {
			src := filepath.Join(a.Data.Dir, db)
			if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err := sqlitesnap.Snapshot(src, filepath.Join(dir, db)); err != nil {
				return failed(run, err)
			}
		}
		fpBefore, _ = sqlitesnap.Fingerprint(filepath.Join(dir, a.Data.SQLite[0]))
		run.Logf("snapshot %s taken", snapID)
	}

	if live != nil {
		if err := e.stopRemove(ctx, run, a, a.Name); err != nil {
			// The old container may still be running: do not start a second one.
			return failed(run, fmt.Errorf("could not stop the live container: %w", err))
		}
	}

	if restore != "" {
		if err := e.installSnapshot(run, a, restore, a.Data.Dir); err != nil {
			run.Logf("restore failed: %v", err)
			return e.bringBack(ctx, run, a, oldRef, oldSHA, oldLabels, "", "", fmt.Errorf("restore: %w", err))
		}
	}

	labels := map[string]string{LabelPrevious: oldRef}
	if err := e.startLive(ctx, run, a, img, labels); err == nil {
		err = e.verify(ctx, run, a, a.Name, port, sha, a.Host)
		if err == nil {
			summary := img + " is live"
			if refreshMirror && a.Mirror != nil && oldRef != "" && snapID != "" {
				if err := e.refreshMirror(ctx, run, a, oldRef, filepath.Join(e.snapshotRoot(a), snapID), snapID); err != nil {
					run.Logf("WARNING mirror refresh failed: %v", err)
					summary += "; mirror refresh failed"
				}
			}
			return StateDone, summary
		}
		run.Logf("verify failed: %v", err)
		e.logTail(ctx, run, a.Name)
	} else {
		run.Logf("start failed: %v", err)
	}
	if err := e.stopRemove(ctx, run, a, a.Name); err != nil {
		return StateBroken, fmt.Sprintf("could not remove the failed %s: %v", img, err)
	}
	return e.bringBack(ctx, run, a, oldRef, oldSHA, oldLabels, snapID, fpBefore, fmt.Errorf("%s failed verification", img))
}

// bringBack restarts the version that was live before a failed replace.
func (e *Engine) bringBack(ctx context.Context, run *Run, a *config.App, oldRef, oldSHA string, oldLabels map[string]string, snapID, fpBefore string, cause error) (string, string) {
	if oldRef == "" {
		return StateFailed, cause.Error() + "; nothing was live before"
	}
	run.Logf("rolling back to %s", oldRef)
	labels := map[string]string{LabelPrevious: oldLabels[LabelPrevious]}
	err := e.startLive(ctx, run, a, oldRef, labels)
	if err == nil {
		err = e.verify(ctx, run, a, a.Name, a.Container.HostPort, oldSHA, a.Host)
	}
	if err == nil {
		return StateRolledBack, cause.Error() + "; " + oldRef + " is live again"
	}
	// The old version runs and is healthy here; only its public hostname fails. Its
	// data is not at fault, and restoring the snapshot would lose writes for nothing.
	if unseen := (*publicError)(nil); errors.As(err, &unseen) {
		run.Logf("WARNING %s is healthy on this machine but %v; leaving its data alone", oldRef, err)
		return StateRolledBack, cause.Error() + "; " + oldRef + " is live again, but " + err.Error()
	}
	run.Logf("previous version did not come back: %v", err)
	e.logTail(ctx, run, a.Name)

	if snapID == "" || fpBefore == "" {
		return StateBroken, "rollback failed: " + err.Error()
	}
	fpNow, _ := sqlitesnap.Fingerprint(filepath.Join(a.Data.Dir, a.Data.SQLite[0]))
	if fpNow == fpBefore {
		return StateBroken, "rollback failed and the schema is unchanged, so restoring data would not help: " + err.Error()
	}
	run.Logf("the schema changed (%s -> %s); restoring snapshot %s", fpBefore, fpNow, snapID)
	if err := e.stopRemove(ctx, run, a, a.Name); err != nil {
		return StateBroken, err.Error()
	}
	if err := e.installSnapshot(run, a, snapID, a.Data.Dir); err != nil {
		return StateBroken, "restore failed: " + err.Error()
	}
	err = e.startLive(ctx, run, a, oldRef, labels)
	if err == nil {
		err = e.verify(ctx, run, a, a.Name, a.Container.HostPort, oldSHA, a.Host)
	}
	if unseen := (*publicError)(nil); errors.As(err, &unseen) {
		run.Logf("WARNING %s is healthy on this machine but %v", oldRef, err)
		return StateRolledBack, cause.Error() + "; " + oldRef + " is live again on data restored from " + snapID + ", but " + err.Error()
	}
	if err != nil {
		return StateBroken, "rollback with restored data failed: " + err.Error()
	}
	return StateRolledBack, cause.Error() + "; " + oldRef + " is live again on data restored from " + snapID
}

func (e *Engine) startLive(ctx context.Context, run *Run, a *config.App, img string, labels map[string]string) error {
	spec, err := e.spec(a, img, role{name: a.Name, role: "live", hostPort: a.Container.HostPort, labels: labels})
	if err != nil {
		return err
	}
	run.Logf("starting %s on 127.0.0.1:%d", img, a.Container.HostPort)
	return e.rt.Create(ctx, spec)
}

func (e *Engine) installSnapshot(run *Run, a *config.App, snapID, into string) error {
	dir := filepath.Join(e.snapshotRoot(a), snapID)
	for _, db := range a.Data.SQLite {
		src := filepath.Join(dir, db)
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := sqlitesnap.Install(src, filepath.Join(into, db)); err != nil {
			return err
		}
		run.Logf("installed %s from snapshot %s", db, snapID)
	}
	return nil
}
