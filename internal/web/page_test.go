package web

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/archeryue/EndlexAPI/internal/health"
	"github.com/archeryue/EndlexAPI/internal/release"
	"github.com/archeryue/EndlexAPI/internal/watchdog"
)

// pages are the states the console has to show well. Set ENDLEXAPI_PREVIEW_DIR to write
// each one out as HTML for a look in a browser.
func pages() map[string]pageData {
	now := time.Now()
	ok := func(sha string) health.Result { return health.Result{OK: true, Status: 200, SHA: sha, At: now} }
	live := &release.Instance{Role: "live", Container: "octopus", Image: "octopus:2026-11-28-bd84769", State: "running",
		Since: now.Add(-3*time.Hour - 12*time.Minute), Previous: "octopus:2026-11-27-e235e7b", Port: 8090,
		Host: "octo.example.com", Health: ok("bd84769aa")}
	mirror := &release.Instance{Role: "mirror", Container: "octopus-mirror", Image: "octopus:2026-11-27-e235e7b", State: "running",
		Since: now.Add(-3 * time.Hour), Snapshot: "20261128T073012.345-switch", Port: 8080, Host: "bak.example.com",
		Health: health.Result{OK: true, Status: 200, Passive: true, At: now}}
	vers := &release.Versions{
		Versions: []release.Version{
			{Ref: "octopus:2026-11-28-bd84769", SHA: "bd84769aa", GitRef: "main", Created: now.Add(-4 * time.Hour), Live: true},
			{Ref: "octopus:2026-11-27-e235e7b", SHA: "e235e7baa", GitRef: "main", Created: now.Add(-30 * time.Hour), Previous: true, Mirror: true},
			{Ref: "octopus:2026-11-26-449f683", SHA: "449f683aa", GitRef: "endlexapi-deploy", Created: now.Add(-50 * time.Hour)},
		},
		Snapshots: []release.Snapshot{{ID: "20261128T073012.345-switch", Taken: now.Add(-3 * time.Hour), Bytes: 48 << 20}},
	}
	staging := func() appView {
		l := *live
		l.Container, l.Image, l.Port, l.Host = "octopus-staging", "octopus-staging:2026-11-28-449f683", 8092, "staging.example.com"
		return appView{AppStatus: &release.AppStatus{Name: "octopus-staging", Mode: "exclusive", Host: l.Host, Live: &l,
			Candidate: "octopus-staging:2026-11-28-9c01d2e",
			LastRun: &release.RunInfo{ID: "20261128T090000.000-deploy", Op: "deploy", State: "done", Summary: "candidate octopus-staging:2026-11-28-9c01d2e verified",
				Started: now.Add(-9 * time.Minute), Ended: now.Add(-6 * time.Minute), Log: []string{"build ok", "gates ok", "preflight ok"}}}}
	}
	blue := appView{AppStatus: &release.AppStatus{Name: "blog", Mode: "bluegreen", Host: "blog.example.com",
		Live: &release.Instance{Role: "live", Slot: "blue", Container: "blog-blue", Image: "blog:2026-11-20-1a2b3c4", State: "running", Since: now.Add(-200 * time.Hour), Port: 9001, Health: ok("")},
		Idle: &release.Instance{Role: "idle", Slot: "green", Container: "blog-green", Image: "blog:2026-11-28-5d6e7f8", State: "running", Since: now.Add(-2 * time.Minute), Port: 9002, Health: ok("")}}}
	octo := appView{AppStatus: &release.AppStatus{Name: "octopus", Mode: "exclusive", Host: "octo.example.com", Live: live, Mirror: mirror},
		External: &watchdog.External{Host: "octo.example.com", Result: ok("")}}
	events := []watchdog.Event{
		{At: now.Add(-40 * time.Minute), App: "octopus-staging", Message: "octopus-staging healthy again after restart"},
		{At: now.Add(-41 * time.Minute), App: "octopus-staging", Message: "octopus-staging failed 3 probes: restarting (1 of 3 in 10m)"},
	}

	running := octo
	running.AppStatus = &release.AppStatus{Name: "octopus", Mode: "exclusive", Host: "octo.example.com", Live: live, Mirror: mirror, Busy: true,
		LastRun: &release.RunInfo{ID: "20261128T100000.000-switch", Op: "switch", State: "running", Started: now.Add(-41 * time.Second),
			Log: []string{"10:00:00 drain: waiting for 1 running task", "10:00:12 drain: idle", "10:00:12 snapshot: 48 MB", "10:00:13 stop octopus", "10:00:15 start octopus:2026-11-28-bd84769", "10:00:16 waiting for health…"}}}

	broken := octo
	bl := *live
	bl.Health = health.Result{Error: "Get \"http://127.0.0.1:8090/health\": connection refused", At: now}
	broken.AppStatus = &release.AppStatus{Name: "octopus", Mode: "exclusive", Host: "octo.example.com", Live: &bl, Mirror: mirror,
		Warnings: []string{"a snapshot restore is in progress elsewhere"},
		LastRun: &release.RunInfo{ID: "20261128T100000.000-switch", Op: "switch", State: "rolled_back", Summary: "new version failed verify; rolled back to octopus:2026-11-27-e235e7b",
			Started: now.Add(-5 * time.Minute), Ended: now.Add(-4 * time.Minute), Log: []string{"verify: sha mismatch", "rollback: ok"}}}
	broken.External = &watchdog.External{Host: "octo.example.com", Result: health.Result{Error: "502", At: now}}

	base := func(apps ...appView) pageData {
		vs := map[string]*release.Versions{}
		for _, a := range apps {
			vs[a.Name] = vers
		}
		return pageData{Apps: apps, Versions: vs, Watchdog: true, Version: "v0.3.0", Now: now}
	}
	all := base(octo, staging(), blue)
	all.Events = events
	busy := base(running, staging())
	bad := base(broken, staging())
	bad.GaveUp = []string{"octopus"}
	bad.Flash = "another operation is running for this app"
	return map[string]pageData{"healthy": all, "busy": busy, "broken": bad, "empty": {Version: "dev", Now: now}}
}

func TestPageRenders(t *testing.T) {
	s := New(nil, nil, nil, "test")
	dir := os.Getenv("ENDLEXAPI_PREVIEW_DIR")
	for name, d := range pages() {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			s.write(w, 200, d)
			body := w.Body.String()
			if w.Code != 200 || !strings.Contains(body, "</html>") {
				t.Fatalf("code %d, body:\n%s", w.Code, body)
			}
			for _, a := range d.Apps {
				if !strings.Contains(body, `id="`+a.Name+`"`) {
					t.Errorf("no card for %s", a.Name)
				}
			}
			if dir != "" {
				os.WriteFile(filepath.Join(dir, name+".html"), w.Body.Bytes(), 0o644)
			}
		})
	}
}

func TestPageSummary(t *testing.T) {
	p := pages()
	h, b, r := p["healthy"], p["broken"], p["busy"]
	h.summarize()
	b.summarize()
	r.summarize()
	if h.Attention != 0 || h.Total != 5 || h.Busy {
		t.Errorf("healthy: attention %d total %d busy %v", h.Attention, h.Total, h.Busy)
	}
	if b.Attention != 1 {
		t.Errorf("broken: attention %d, want 1", b.Attention)
	}
	if !r.Busy {
		t.Error("busy: not busy")
	}
}

func TestReleaseTag(t *testing.T) {
	for ref, want := range map[string][2]string{
		"octopus:2026-11-28-bd84769":         {"2026-11-28", "bd84769"},
		"octopus-staging:2026-11-28-449f683": {"2026-11-28", "449f683"},
		"octopus:candidate":                  {"", "candidate"},
	} {
		if got := [2]string{builtOf(ref), shaOf(ref)}; got != want {
			t.Errorf("%s: got %v want %v", ref, got, want)
		}
	}
}
