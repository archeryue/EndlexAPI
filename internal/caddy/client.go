// Package caddy drives Caddy's admin API: it owns one route per site, each with an
// @id-tagged upstream, and switches traffic by PATCHing that upstream's dial address.
//
// Behaviour this relies on was tested against Caddy v2.11.9 (see docs/design.md):
// @id is JSON-only, `--resume` persists API changes across restarts, writes with a
// stale If-Match are rejected with 412, in-flight requests survive a PATCH.
package caddy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ErrNotFound means the @id (route or upstream) does not exist in the live config.
var ErrNotFound = errors.New("caddy: id not found")

const fallbackID = "endlexapi-fallback"

type Client struct {
	admin  string
	server string
	http   *http.Client
}

func New(admin, server string) *Client {
	return &Client{
		admin:  strings.TrimRight(admin, "/"),
		server: server,
		http:   &http.Client{Timeout: 10 * time.Second},
	}
}

func RouteID(site string) string    { return site + "-route" }
func UpstreamID(site string) string { return site + "-upstream" }

type statusError struct {
	code int
	body string
}

func (e *statusError) Error() string { return fmt.Sprintf("caddy: %d %s", e.code, e.body) }

func (c *Client) req(ctx context.Context, method, path, ifMatch string, body any) ([]byte, string, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, "", err
		}
		rd = bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(ctx, method, c.admin+path, rd)
	if err != nil {
		return nil, "", err
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if ifMatch != "" {
		r.Header.Set("If-Match", ifMatch)
	}
	resp, err := c.http.Do(r)
	if err != nil {
		return nil, "", fmt.Errorf("caddy %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == http.StatusNotFound && strings.Contains(string(b), "unknown object ID") {
		return nil, "", ErrNotFound
	}
	if resp.StatusCode >= 400 {
		return nil, "", &statusError{resp.StatusCode, strings.TrimSpace(string(b))}
	}
	return b, resp.Header.Get("Etag"), nil
}

func isConflict(err error) bool {
	var se *statusError
	return errors.As(err, &se) && se.code == http.StatusPreconditionFailed
}

// retry runs fn until it succeeds or fails with something other than a 412.
func retry(fn func() error) error {
	var err error
	for range 5 {
		if err = fn(); !isConflict(err) {
			return err
		}
	}
	return err
}

// Ping checks the admin API answers.
func (c *Client) Ping(ctx context.Context) error {
	_, _, err := c.req(ctx, http.MethodGet, "/config/", "", nil)
	return err
}

// Upstream returns the dial address a site's traffic goes to, or ErrNotFound.
func (c *Client) Upstream(ctx context.Context, site string) (string, error) {
	b, _, err := c.req(ctx, http.MethodGet, "/id/"+UpstreamID(site)+"/dial", "", nil)
	if err != nil {
		return "", err
	}
	var dial string
	if err := json.Unmarshal(b, &dial); err != nil {
		return "", fmt.Errorf("caddy: upstream %s: %w", site, err)
	}
	return dial, nil
}

func route(site, host, dial string) map[string]any {
	return map[string]any{
		"@id":   RouteID(site),
		"match": []any{map[string]any{"host": []string{host}}},
		"handle": []any{map[string]any{
			"handler":   "reverse_proxy",
			"upstreams": []any{map[string]any{"@id": UpstreamID(site), "dial": dial}},
		}},
		"terminal": true,
	}
}

func (c *Client) routesPath() string {
	return "/config/apps/http/servers/" + c.server + "/routes"
}

// EnsureRoute creates a site's route pointing at dial if it does not exist yet. An
// existing route is left exactly as it is — the live config is the source of truth for
// which slot serves. It reports whether a route was created.
func (c *Client) EnsureRoute(ctx context.Context, site, host, dial string) (bool, error) {
	if _, err := c.Upstream(ctx, site); err == nil {
		return false, nil
	} else if !errors.Is(err, ErrNotFound) {
		return false, err
	}
	err := retry(func() error {
		_, etag, err := c.req(ctx, http.MethodGet, c.routesPath(), "", nil)
		if err != nil {
			return err
		}
		// PUT on an array index inserts there: index 0 keeps every site ahead of the
		// catch-all 404 route at the end.
		_, _, err = c.req(ctx, http.MethodPut, c.routesPath()+"/0", etag, route(site, host, dial))
		return err
	})
	if err != nil {
		return false, fmt.Errorf("caddy: add route %s: %w", site, err)
	}
	return true, nil
}

// SetUpstream moves a site's traffic to dial. Atomic; requests in flight finish on the
// old upstream.
func (c *Client) SetUpstream(ctx context.Context, site, dial string) error {
	err := retry(func() error {
		_, etag, err := c.req(ctx, http.MethodGet, "/id/"+UpstreamID(site), "", nil)
		if err != nil {
			return err
		}
		_, _, err = c.req(ctx, http.MethodPatch, "/id/"+UpstreamID(site)+"/dial", etag, dial)
		return err
	})
	if err != nil {
		return fmt.Errorf("caddy: switch %s to %s: %w", site, dial, err)
	}
	return nil
}

// RemoveRoute deletes a site's route. A missing route is not an error.
func (c *Client) RemoveRoute(ctx context.Context, site string) error {
	_, _, err := c.req(ctx, http.MethodDelete, "/id/"+RouteID(site), "", nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// BootConfig is the minimal JSON config Caddy starts from (`caddy run --config boot.json
// --resume`). Sites are never in it: EndlexAPI adds them through the API, and --resume
// keeps them. It holds the parts that never change: the admin endpoint, one HTTP-only
// server on loopback behind cloudflared, the trusted-proxy settings, and a catch-all 404.
func BootConfig(adminAddr, server, listen string) ([]byte, error) {
	cfg := map[string]any{
		"admin": map[string]any{"listen": adminAddr},
		"apps": map[string]any{"http": map[string]any{"servers": map[string]any{
			server: map[string]any{
				"listen":          []string{listen},
				"automatic_https": map[string]any{"disable": true},
				// cloudflared connects from loopback. Without this Caddy overwrites
				// X-Forwarded-Proto with "http", breaking apps that build https URLs.
				"trusted_proxies":   map[string]any{"source": "static", "ranges": []string{"127.0.0.1/32", "::1/128"}},
				"client_ip_headers": []string{"CF-Connecting-IP", "X-Forwarded-For"},
				"routes": []any{map[string]any{
					"@id":    fallbackID,
					"handle": []any{map[string]any{"handler": "static_response", "status_code": 404, "body": "no such site\n"}},
				}},
			},
		}}},
	}
	return json.MarshalIndent(cfg, "", "  ")
}
