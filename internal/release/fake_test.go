package release

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/archeryue/EndlexAPI/internal/caddy"
	"github.com/archeryue/EndlexAPI/internal/docker"
)

// fakeDocker is an in-memory Docker whose containers are real HTTP servers on their
// published port. An image's behaviour comes from test labels set at build time:
//
//	test.health   "fail" -> the health endpoint answers 500
//	test.migrate  SQL run against the app's database when the container starts
//	test.needs-no-column  "table.column": unhealthy if that column exists (an old
//	                      version that cannot read a newer schema)
type fakeDocker struct {
	t       *testing.T
	dataDir string // the app's data path inside containers
	db      string // main database, relative to dataDir

	mu         sync.Mutex
	images     map[string]*docker.Image // by ref
	containers map[string]*fakeContainer
	behaviour  map[string]map[string]string // sha -> test labels
	drain      *fakeDrain
	created    []string // container names, in creation order
}

type fakeContainer struct {
	c   docker.Container
	s   docker.Spec
	srv *http.Server
}

type fakeDrain struct {
	mu     sync.Mutex
	on     bool
	active int
	sticky bool // active never drops: drain times out
	calls  []bool
	unauth int
	token  string
}

func newFakeDocker(t *testing.T, dataDir, db string) *fakeDocker {
	f := &fakeDocker{
		t: t, dataDir: dataDir, db: db,
		images:     map[string]*docker.Image{},
		containers: map[string]*fakeContainer{},
		behaviour:  map[string]map[string]string{},
	}
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, c := range f.containers {
			if c.srv != nil {
				c.srv.Close()
			}
		}
	})
	return f
}

func (f *fakeDocker) Inspect(_ context.Context, name string) (*docker.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[name]
	if !ok {
		return nil, docker.ErrNotFound
	}
	cp := c.c
	return &cp, nil
}

func (f *fakeDocker) hostDataDir(s docker.Spec) string {
	for _, b := range s.Binds {
		parts := strings.Split(b, ":")
		if len(parts) >= 2 && parts[1] == f.dataDir {
			return parts[0]
		}
	}
	return ""
}

func (f *fakeDocker) Create(_ context.Context, s docker.Spec) error {
	f.mu.Lock()
	if _, ok := f.containers[s.Name]; ok {
		f.mu.Unlock()
		return fmt.Errorf("container %s already exists", s.Name)
	}
	img, ok := f.images[s.Image]
	if !ok {
		f.mu.Unlock()
		return fmt.Errorf("no such image %s", s.Image)
	}
	f.mu.Unlock()

	beh := img.Labels
	hostData := f.hostDataDir(s)
	if sqlText := beh["test.migrate"]; sqlText != "" && hostData != "" {
		db, err := sql.Open("sqlite", filepath.Join(hostData, f.db))
		if err != nil {
			return err
		}
		_, err = db.Exec(sqlText)
		db.Close()
		if err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	if beh["test.exit"] != "" {
		// Starts, then exits at once: nothing ever listens on its port.
		f.mu.Lock()
		defer f.mu.Unlock()
		f.containers[s.Name] = &fakeContainer{
			c: docker.Container{ID: fmt.Sprintf("%s-%d", s.Name, len(f.created)), Name: s.Name, Image: s.Image,
				State: "exited", StartedAt: time.Now(), Labels: s.Labels},
			s: s,
		}
		f.created = append(f.created, s.Name)
		return nil
	}
	passive := false
	for _, e := range s.Env {
		if e == "APP_PASSIVE=1" {
			passive = true
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if beh["test.health"] == "fail" {
			http.Error(w, "boom", 500)
			return
		}
		if nc := beh["test.needs-no-column"]; nc != "" && hostData != "" && hasColumn(hostData, f.db, nc) {
			http.Error(w, "unknown column", 500)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"sha": beh[LabelSHA], "passive": passive})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "home") })
	mux.HandleFunc("/api/admin/activity", func(w http.ResponseWriter, r *http.Request) {
		d := f.drain
		if d == nil || r.Header.Get("Authorization") != "Bearer "+d.token {
			if d != nil {
				d.mu.Lock()
				d.unauth++
				d.mu.Unlock()
			}
			http.Error(w, "no", 401)
			return
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.on && !d.sticky && d.active > 0 {
			d.active--
		}
		json.NewEncoder(w).Encode(map[string]int{"active": d.active})
	})
	mux.HandleFunc("/api/admin/drain", func(w http.ResponseWriter, r *http.Request) {
		d := f.drain
		if d == nil || r.Header.Get("Authorization") != "Bearer "+d.token {
			http.Error(w, "no", 401)
			return
		}
		var body struct{ On bool }
		json.NewDecoder(r.Body).Decode(&body)
		d.mu.Lock()
		d.on = body.On
		d.calls = append(d.calls, body.On)
		d.mu.Unlock()
		w.WriteHeader(204)
	})
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s.HostPort))
	if err != nil {
		return fmt.Errorf("port %d: %w", s.HostPort, err)
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(l)

	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers[s.Name] = &fakeContainer{
		c: docker.Container{ID: fmt.Sprintf("%s-%d", s.Name, len(f.created)), Name: s.Name, Image: s.Image,
			State: "running", Running: true, StartedAt: time.Now(), Labels: s.Labels},
		s: s, srv: srv,
	}
	f.created = append(f.created, s.Name)
	return nil
}

func hasColumn(dir, db, tc string) bool {
	tbl, col, _ := strings.Cut(tc, ".")
	d, err := sql.Open("sqlite", "file:"+filepath.Join(dir, db)+"?mode=ro")
	if err != nil {
		return false
	}
	defer d.Close()
	rows, err := d.Query("SELECT name FROM pragma_table_info(?)", tbl)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		rows.Scan(&n)
		if n == col {
			return true
		}
	}
	return false
}

func (f *fakeDocker) Stop(_ context.Context, name string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[name]
	if !ok {
		return docker.ErrNotFound
	}
	if c.srv != nil {
		c.srv.Close()
		c.srv = nil
	}
	c.c.Running, c.c.State = false, "exited"
	if f.drain != nil {
		f.drain.mu.Lock()
		f.drain.on = false // drain lives in the process's memory
		f.drain.mu.Unlock()
	}
	return nil
}

func (f *fakeDocker) Remove(ctx context.Context, name string) error {
	f.Stop(ctx, name, 0)
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.containers, name)
	return nil
}

func (f *fakeDocker) Restart(context.Context, string, time.Duration) error { return nil }
func (f *fakeDocker) Logs(context.Context, string, int) (string, error)    { return "log line\n", nil }

func (f *fakeDocker) ListImages(_ context.Context, repo string, labels ...string) ([]docker.Image, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	byID := map[string]*docker.Image{}
	for ref, img := range f.images {
		if !strings.HasPrefix(ref, repo+":") {
			continue
		}
		ok := true
		for _, l := range labels {
			k, v, _ := strings.Cut(l, "=")
			if img.Labels[k] != v {
				ok = false
			}
		}
		if ok {
			byID[img.ID] = img
		}
	}
	var out []docker.Image
	for _, img := range byID {
		out = append(out, *img)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

func (f *fakeDocker) InspectImage(_ context.Context, ref string) (*docker.Image, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	img, ok := f.images[ref]
	if !ok {
		return nil, docker.ErrNotFound
	}
	cp := *img
	return &cp, nil
}

func (f *fakeDocker) Tag(_ context.Context, src, repo, tag string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	img, ok := f.images[src]
	if !ok {
		return docker.ErrNotFound
	}
	ref := repo + ":" + tag
	if old, ok := f.images[ref]; ok {
		old.RepoTags = without(old.RepoTags, ref)
	}
	img.RepoTags = append(without(img.RepoTags, ref), ref)
	f.images[ref] = img
	return nil
}

func without(s []string, x string) []string {
	var out []string
	for _, v := range s {
		if v != x {
			out = append(out, v)
		}
	}
	return out
}

func (f *fakeDocker) Untag(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if img, ok := f.images[ref]; ok {
		img.RepoTags = without(img.RepoTags, ref)
		delete(f.images, ref)
	}
	return nil
}

func (f *fakeDocker) RemoveImage(ctx context.Context, ref string) error { return f.Untag(ctx, ref) }

func (f *fakeDocker) Build(_ context.Context, r io.Reader, o docker.BuildOptions, out io.Writer) error {
	io.Copy(io.Discard, r)
	f.mu.Lock()
	defer f.mu.Unlock()
	labels := map[string]string{}
	for k, v := range o.Labels {
		labels[k] = v
	}
	for k, v := range f.behaviour[o.Labels[LabelSHA]] {
		labels[k] = v
	}
	fmt.Fprintf(out, "Step 1/1 : build %s\n", o.Tag)
	if labels["test.build"] == "fail" {
		return fmt.Errorf("gate failed")
	}
	img := &docker.Image{ID: "sha256:" + o.Labels[LabelSHA], RepoTags: []string{o.Tag}, Created: time.Now().Add(time.Duration(len(f.images)) * time.Millisecond), Labels: labels}
	f.images[o.Tag] = img
	return nil
}

func (f *fakeDocker) running(name string) *docker.Container {
	c, err := f.Inspect(context.Background(), name)
	if err != nil || !c.Running {
		return nil
	}
	return c
}

// fakeRouter is Caddy's live config reduced to site -> dial.
type fakeRouter struct {
	mu     sync.Mutex
	routes map[string]string
}

func (r *fakeRouter) Upstream(_ context.Context, site string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.routes[site]
	if !ok {
		return "", caddy.ErrNotFound
	}
	return d, nil
}

func (r *fakeRouter) EnsureRoute(_ context.Context, site, _, d string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.routes[site]; ok {
		return false, nil
	}
	r.routes[site] = d
	return true, nil
}

func (r *fakeRouter) SetUpstream(_ context.Context, site, d string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.routes[site]; !ok {
		return caddy.ErrNotFound
	}
	r.routes[site] = d
	return nil
}

// fakeSource resolves refs from a map.
type fakeSource struct{ refs map[string]string }

func (s *fakeSource) Resolve(_ context.Context, _, _, ref string) (string, error) {
	sha, ok := s.refs[ref]
	if !ok {
		return "", fmt.Errorf("unknown ref %q", ref)
	}
	return sha, nil
}
func (s *fakeSource) Subject(context.Context, string, string) string { return "subject" }
func (s *fakeSource) Archive(context.Context, string, string) (io.ReadCloser, func() error, error) {
	return io.NopCloser(strings.NewReader("")), func() error { return nil }, nil
}
