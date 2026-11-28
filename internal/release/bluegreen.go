package release

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/archeryue/EndlexAPI/internal/caddy"
	"github.com/archeryue/EndlexAPI/internal/config"
	"github.com/archeryue/EndlexAPI/internal/docker"
	"github.com/archeryue/EndlexAPI/internal/health"
)

// Bluegreen apps keep two slots resident. Caddy's live config says which one serves;
// the other holds either the candidate (after a deploy) or the warm previous version
// (after a switch).

var slots = []string{"blue", "green"}

func slotPort(a *config.App, slot string) int {
	if slot == "green" {
		return a.Ports[1]
	}
	return a.Ports[0]
}

func dial(port int) string { return "127.0.0.1:" + strconv.Itoa(port) }

func otherSlot(s string) string {
	if s == "blue" {
		return "green"
	}
	return "blue"
}

// servingSlot reads Caddy's live config. "" means no route exists yet.
func (e *Engine) servingSlot(ctx context.Context, a *config.App) (string, error) {
	d, err := e.router.Upstream(ctx, a.Name)
	if errors.Is(err, caddy.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for _, s := range slots {
		if d == dial(slotPort(a, s)) {
			return s, nil
		}
	}
	return "", fmt.Errorf("caddy sends %s to %s, which is neither slot", a.Name, d)
}

func (e *Engine) startSlot(ctx context.Context, run *Run, a *config.App, slot, img, previous string) error {
	name := slotName(a, slot)
	if err := e.stopRemove(ctx, run, a, name); err != nil {
		return err
	}
	spec, err := e.spec(a, img, role{
		name: name, role: "slot", slot: slot, hostPort: slotPort(a, slot),
		labels: map[string]string{LabelPrevious: previous},
	})
	if err != nil {
		return err
	}
	run.Logf("starting %s in the %s slot (127.0.0.1:%d)", img, slot, slotPort(a, slot))
	if err := e.rt.Create(ctx, spec); err != nil {
		return err
	}
	sha := e.imageSHA(ctx, img)
	r, err := health.WaitFor(ctx, e.healthURL(a, slotPort(a, slot)), sha, a.Health.Timeout.Duration, a.Health.Interval.Duration)
	if err != nil {
		e.logTail(ctx, run, name)
		if rerr := e.rt.Remove(ctx, name); rerr != nil {
			run.Logf("could not remove %s: %v", name, rerr)
		}
		return err
	}
	run.Logf("%s slot: %s", slot, r)
	return nil
}

func (e *Engine) deployBlueGreen(ctx context.Context, run *Run, a *config.App, ref string) (string, string) {
	img, _, err := e.ensureImage(ctx, run, a, ref)
	if err != nil {
		return failed(run, err)
	}
	serving, err := e.servingSlot(ctx, a)
	if err != nil {
		return failed(run, err)
	}
	idle, previous := "blue", ""
	if serving != "" {
		idle = otherSlot(serving)
		if c, _ := e.inspect(ctx, slotName(a, serving)); c != nil {
			if c.Image == img {
				return StateDone, img + " is already live"
			}
			previous = c.Image
		}
	}
	if c, _ := e.inspect(ctx, slotName(a, idle)); c != nil {
		run.Logf("the %s slot held %s; replacing it with the candidate", idle, c.Image)
	}
	if err := e.startSlot(ctx, run, a, idle, img, previous); err != nil {
		e.discard(ctx, run, a, img)
		return failed(run, fmt.Errorf("candidate did not become healthy: %w", err))
	}
	if serving == "" {
		run.Logf("first release of %s: routing traffic to it", a.Name)
		return e.switchBlueGreen(ctx, run, a)
	}
	if !a.AutoSwitch {
		return StateDone, fmt.Sprintf("%s is healthy in the %s slot; switch to move traffic", img, idle)
	}
	return e.switchBlueGreen(ctx, run, a)
}

// switchBlueGreen moves traffic to the idle slot, which must be running and healthy.
func (e *Engine) switchBlueGreen(ctx context.Context, run *Run, a *config.App) (string, string) {
	serving, err := e.servingSlot(ctx, a)
	if err != nil {
		return failed(run, err)
	}
	target := "blue"
	if serving != "" {
		target = otherSlot(serving)
	}
	c, err := e.inspect(ctx, slotName(a, target))
	if err != nil {
		return failed(run, err)
	}
	if c == nil || !c.Running {
		return failed(run, fmt.Errorf("the %s slot is not running; nothing to switch to", target))
	}
	sha := e.imageSHA(ctx, c.Image)
	if r := health.Check(ctx, e.healthURL(a, slotPort(a, target)), healthTimeout); !r.Matches(sha) {
		return failed(run, fmt.Errorf("the %s slot is not healthy: %s", target, r))
	}
	d := dial(slotPort(a, target))
	if serving == "" {
		if _, err := e.router.EnsureRoute(ctx, a.Name, a.Host, d); err != nil {
			return failed(run, err)
		}
	} else if err := e.router.SetUpstream(ctx, a.Name, d); err != nil {
		return failed(run, err)
	}
	run.Logf("traffic for %s now goes to the %s slot (%s)", a.Host, target, c.Image)
	if a.Host != "" && e.cfg.Watchdog.ExternalEnabled() {
		ext := "https://" + a.Host + a.Health.Path
		if _, err := health.WaitFor(ctx, ext, sha, 30*time.Second, 2*time.Second); err != nil {
			run.Logf("WARNING not reachable through %s: %v", ext, err)
		}
	}
	e.gc(ctx, run, a)
	return StateDone, c.Image + " is live in the " + target + " slot"
}

func (e *Engine) rollbackBlueGreen(ctx context.Context, run *Run, a *config.App, target string) (string, string) {
	serving, err := e.servingSlot(ctx, a)
	if err != nil {
		return failed(run, err)
	}
	if serving == "" {
		return failed(run, errors.New("nothing is live yet"))
	}
	live, err := e.inspect(ctx, slotName(a, serving))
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
	if live != nil && live.Image == ref {
		return failed(run, fmt.Errorf("%s is already live", ref))
	}
	idle := otherSlot(serving)
	ic, _ := e.inspect(ctx, slotName(a, idle))
	warm := ic != nil && ic.Running && ic.Image == ref &&
		health.Check(ctx, e.healthURL(a, slotPort(a, idle)), healthTimeout).Matches(e.imageSHA(ctx, ref))
	if warm {
		run.Logf("%s is still warm in the %s slot", ref, idle)
	} else {
		if _, err := e.rt.InspectImage(ctx, ref); errors.Is(err, docker.ErrNotFound) {
			return failed(run, fmt.Errorf("image %s no longer exists", ref))
		}
		prev := ""
		if live != nil {
			prev = live.Image
		}
		if err := e.startSlot(ctx, run, a, idle, ref, prev); err != nil {
			return failed(run, err)
		}
	}
	return e.switchBlueGreen(ctx, run, a)
}
