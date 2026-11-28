package caddy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// These tests run a real Caddy. Point CADDY_BIN at a caddy binary to enable them.

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

type caddyProc struct {
	t      *testing.T
	bin    string
	dir    string
	boot   string
	admin  string
	listen string
	cmd    *exec.Cmd
}

func startCaddy(t *testing.T) *caddyProc {
	t.Helper()
	bin := os.Getenv("CADDY_BIN")
	if bin == "" {
		t.Skip("CADDY_BIN not set")
	}
	dir := t.TempDir()
	p := &caddyProc{
		t: t, bin: bin, dir: dir,
		admin:  fmt.Sprintf("localhost:%d", freePort(t)),
		listen: fmt.Sprintf("127.0.0.1:%d", freePort(t)),
	}
	b, err := BootConfig(p.admin, "main", p.listen)
	if err != nil {
		t.Fatal(err)
	}
	p.boot = filepath.Join(dir, "boot.json")
	if err := os.WriteFile(p.boot, b, 0o644); err != nil {
		t.Fatal(err)
	}
	p.run()
	t.Cleanup(p.stop)
	return p
}

func (p *caddyProc) run() {
	p.cmd = exec.Command(p.bin, "run", "--config", p.boot, "--resume")
	p.cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+filepath.Join(p.dir, "cfg"), "XDG_DATA_HOME="+filepath.Join(p.dir, "data"))
	if err := p.cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	c := p.client()
	deadline := time.Now().Add(10 * time.Second)
	for c.Ping(context.Background()) != nil {
		if time.Now().After(deadline) {
			p.t.Fatal("caddy did not come up")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (p *caddyProc) stop() {
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
		p.cmd = nil
	}
}

func (p *caddyProc) client() *Client { return New("http://"+p.admin, "main") }

func (p *caddyProc) get(host string) (int, string) {
	p.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "http://"+p.listen+"/", nil)
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func backend(t *testing.T, name string) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s proto=%s", name, r.Header.Get("X-Forwarded-Proto"))
	}))
	t.Cleanup(s.Close)
	return s.Listener.Addr().String()
}

func TestRoutesSwitchAndResume(t *testing.T) {
	p := startCaddy(t)
	ctx := context.Background()
	c := p.client()
	blue, green := backend(t, "blue"), backend(t, "green")

	if _, err := c.Upstream(ctx, "octopus"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Upstream before route: %v", err)
	}
	if code, _ := p.get("octo.example"); code != 404 {
		t.Fatalf("unknown host: got %d, want 404 from the fallback", code)
	}

	created, err := c.EnsureRoute(ctx, "octopus", "octo.example", blue)
	if err != nil || !created {
		t.Fatalf("EnsureRoute: created=%v err=%v", created, err)
	}
	if _, err := c.EnsureRoute(ctx, "site-a", "a.example", green); err != nil {
		t.Fatal(err)
	}
	if code, body := p.get("octo.example"); code != 200 || body[:4] != "blue" {
		t.Fatalf("after route: %d %q", code, body)
	}

	// An existing route is never overwritten.
	created, err = c.EnsureRoute(ctx, "octopus", "octo.example", green)
	if err != nil || created {
		t.Fatalf("second EnsureRoute: created=%v err=%v", created, err)
	}
	if d, _ := c.Upstream(ctx, "octopus"); d != blue {
		t.Fatalf("EnsureRoute changed the upstream to %s", d)
	}

	if err := c.SetUpstream(ctx, "octopus", green); err != nil {
		t.Fatal(err)
	}
	if _, body := p.get("octo.example"); body[:5] != "green" {
		t.Fatalf("after switch: %q", body)
	}
	if _, body := p.get("a.example"); body[:5] != "green" {
		t.Fatalf("other site disturbed: %q", body)
	}
	if code, _ := p.get("nope.example"); code != 404 {
		t.Fatalf("unknown host after routes: %d", code)
	}

	// Restart with --resume: the switched state survives.
	p.stop()
	p.run()
	if d, err := c.Upstream(ctx, "octopus"); err != nil || d != green {
		t.Fatalf("after resume: %q %v", d, err)
	}

	if err := c.SetUpstream(ctx, "missing", blue); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetUpstream on missing site: %v", err)
	}
	if err := c.RemoveRoute(ctx, "site-a"); err != nil {
		t.Fatal(err)
	}
	if code, _ := p.get("a.example"); code != 404 {
		t.Fatalf("removed route still served: %d", code)
	}
}

func TestTrustedProxyKeepsForwardedProto(t *testing.T) {
	p := startCaddy(t)
	ctx := context.Background()
	c := p.client()
	if _, err := c.EnsureRoute(ctx, "octopus", "octo.example", backend(t, "blue")); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, "http://"+p.listen+"/", nil)
	req.Host = "octo.example"
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := string(b); got != "blue proto=https" {
		t.Fatalf("got %q, want the https scheme preserved", got)
	}
}
