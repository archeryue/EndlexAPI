// Package health implements the app health contract: an endpoint that answers 200 only
// when the app can serve, with a JSON body carrying at least the git sha it was built from.
package health

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type Result struct {
	OK      bool      `json:"ok"`
	Status  int       `json:"status,omitempty"`
	SHA     string    `json:"sha,omitempty"`
	Schema  string    `json:"schema,omitempty"`
	Passive bool      `json:"passive,omitempty"`
	Error   string    `json:"error,omitempty"`
	At      time.Time `json:"at"`
}

// Every probe dials afresh, as a new visitor would. A kept connection whose path has
// died silently (this host's IPv6 address rotating is enough) hangs each probe that
// reuses it, and an HTTP/2 request that times out does not retire its connection: the
// sites then look down until the kernel gives the socket up, about 15 minutes later.
var transport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableKeepAlives = true
	return t
}()

var client = &http.Client{
	Transport: transport,
	// A redirect means the app is not answering its health path itself.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Check performs one probe of url.
func Check(ctx context.Context, url string, timeout time.Duration) Result {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r := Result{At: time.Now()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		r.Error = err.Error()
		return r
	}
	resp, err := client.Do(req)
	if err != nil {
		r.Error = err.Error()
		return r
	}
	defer resp.Body.Close()
	r.Status = resp.StatusCode
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		r.Error = fmt.Sprintf("status %d", resp.StatusCode)
		return r
	}
	var body struct {
		SHA     string `json:"sha"`
		Schema  string `json:"schema"`
		Passive bool   `json:"passive"`
	}
	_ = json.Unmarshal(b, &body) // a non-JSON 200 is healthy, just without a version
	r.OK, r.SHA, r.Schema, r.Passive = true, body.SHA, body.Schema, body.Passive
	return r
}

// SameSHA compares a full and an abbreviated sha.
func SameSHA(a, b string) bool {
	if len(a) < 7 || len(b) < 7 {
		return false
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	return strings.HasPrefix(b, a)
}

// Matches reports whether r is healthy and, when want is set, built from want.
func (r Result) Matches(want string) bool {
	return r.OK && (want == "" || SameSHA(r.SHA, want))
}

func (r Result) String() string {
	if !r.OK {
		return "unhealthy: " + r.Error
	}
	if r.SHA != "" {
		return "healthy, sha " + short(r.SHA)
	}
	return "healthy"
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// WaitFor polls url until it is healthy and built from want, or timeout passes.
func WaitFor(ctx context.Context, url, want string, timeout, interval time.Duration) (Result, error) {
	return WaitWhile(ctx, url, want, timeout, interval, nil)
}

// WaitWhile is WaitFor that gives up as soon as alive reports the process is
// gone. A container that exits at once would otherwise be waited for until the
// timeout — during a release, that is the site down for the whole of it before
// the rollback even starts.
func WaitWhile(ctx context.Context, url, want string, timeout, interval time.Duration, alive func(context.Context) error) (Result, error) {
	deadline := time.Now().Add(timeout)
	var last Result
	for {
		last = Check(ctx, url, 5*time.Second)
		if last.Matches(want) {
			return last, nil
		}
		if alive != nil {
			if err := alive(ctx); err != nil {
				return last, err
			}
		}
		if time.Now().After(deadline) {
			if last.OK {
				return last, fmt.Errorf("healthy but serving sha %q, want %s", last.SHA, short(want))
			}
			return last, fmt.Errorf("not healthy within %s: %s", timeout, last.Error)
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// Stable requires url to stay healthy (and on want) for d.
func Stable(ctx context.Context, url, want string, d, interval time.Duration) error {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if r := Check(ctx, url, 5*time.Second); !r.Matches(want) {
			return fmt.Errorf("became unhealthy during the %s stability window: %s", d, r)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
	return nil
}
