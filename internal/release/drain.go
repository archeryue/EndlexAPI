package release

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// The drain contract (see docs/design.md), served by the app on its own port:
//
//	GET  /api/admin/activity  -> 200 {"active": <int>, ...}   work in flight
//	POST /api/admin/drain     {"on": true|false} -> 2xx       stop/resume starting work
//
// Both authenticated with "Authorization: Bearer <deploy token>".

// drainPoll is how often activity is polled while draining.
var drainPoll = 2 * time.Second

type drainer struct {
	base  string
	token string
	http  *http.Client
}

func newDrainer(port int, tokenFile string) (*drainer, error) {
	b, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("drain token: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return nil, fmt.Errorf("drain token file %s is empty", tokenFile)
	}
	return &drainer{
		base:  fmt.Sprintf("http://127.0.0.1:%d", port),
		token: tok,
		http:  &http.Client{Timeout: 10 * time.Second},
	}, nil
}

func (d *drainer) call(ctx context.Context, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, d.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (d *drainer) set(ctx context.Context, on bool) error {
	return d.call(ctx, http.MethodPost, "/api/admin/drain", map[string]bool{"on": on}, nil)
}

func (d *drainer) active(ctx context.Context) (int, error) {
	var a struct {
		Active *int `json:"active"`
	}
	if err := d.call(ctx, http.MethodGet, "/api/admin/activity", nil, &a); err != nil {
		return 0, err
	}
	if a.Active == nil {
		return 0, fmt.Errorf("activity response has no \"active\" count")
	}
	return *a.Active, nil
}

// drain turns drain mode on and waits until nothing is in flight. On any failure it
// turns drain mode back off before returning the error.
func (d *drainer) drain(ctx context.Context, run *Run, timeout time.Duration) error {
	if err := d.set(ctx, true); err != nil {
		return fmt.Errorf("drain on: %w", err)
	}
	deadline := time.Now().Add(timeout)
	last := -1
	for {
		n, err := d.active(ctx)
		if err == nil && n == 0 {
			run.Logf("drained: nothing in flight")
			return nil
		}
		if err == nil && n != last {
			run.Logf("draining: %d in flight", n)
			last = n
		}
		if err != nil {
			run.Logf("activity: %v", err)
		}
		if time.Now().After(deadline) {
			d.undrain(run)
			if err != nil {
				return fmt.Errorf("drain: %w", err)
			}
			return fmt.Errorf("still %d in flight after %s; deploy abandoned", n, timeout)
		}
		select {
		case <-ctx.Done():
			d.undrain(run)
			return ctx.Err()
		case <-time.After(drainPoll):
		}
	}
}

func (d *drainer) undrain(run *Run) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := d.set(ctx, false); err != nil {
		run.Logf("WARNING: could not turn drain mode off: %v", err)
	} else {
		run.Logf("drain mode off")
	}
}
