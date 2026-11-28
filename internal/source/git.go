// Package source fetches app source code into bare mirrors and exports build contexts.
package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Git keeps one bare mirror per app under dir. Fetches touch only the mirror; a build
// context is exported with `git archive`, so no working tree ever exists.
type Git struct {
	Dir string
}

func (g Git) mirror(app string) string { return filepath.Join(g.Dir, app+".git") }

func run(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// Resolve fetches the app's repo and resolves ref (branch, tag or sha) to a full sha.
func (g Git) Resolve(ctx context.Context, app, repo, ref string) (string, error) {
	m := g.mirror(app)
	if _, err := os.Stat(m); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(g.Dir, 0o755); err != nil {
			return "", err
		}
		if _, err := run(ctx, g.Dir, "clone", "--mirror", repo, m); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	} else {
		// The repo URL may have changed in the config since the mirror was made.
		if _, err := run(ctx, m, "remote", "set-url", "origin", repo); err != nil {
			return "", err
		}
		if _, err := run(ctx, m, "remote", "update", "--prune"); err != nil {
			return "", err
		}
	}
	sha, err := run(ctx, m, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("unknown ref %q: %w", ref, err)
	}
	return sha, nil
}

// Subject returns a commit's subject line, for run logs.
func (g Git) Subject(ctx context.Context, app, sha string) string {
	s, _ := run(ctx, g.mirror(app), "log", "-1", "--format=%s", sha)
	return s
}

// Archive streams a tar of the tree at sha. Close the reader, then call wait.
func (g Git) Archive(ctx context.Context, app, sha string) (io.ReadCloser, func() error, error) {
	cmd := exec.CommandContext(ctx, "git", "archive", "--format=tar", sha)
	cmd.Dir = g.mirror(app)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	wait := func() error {
		if err := cmd.Wait(); err != nil {
			return fmt.Errorf("git archive: %w: %s", err, strings.TrimSpace(errb.String()))
		}
		return nil
	}
	return out, wait, nil
}
