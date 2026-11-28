// Package config loads and validates apps.yaml, the only configuration EndlexAPI has.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration is a time.Duration written as "10m", "30s" in YAML.
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	d.Duration = v
	return nil
}

func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

const (
	ModeBlueGreen = "bluegreen"
	ModeExclusive = "exclusive"
)

type Config struct {
	Listen   string   `yaml:"listen"`
	StateDir string   `yaml:"state_dir"`
	Caddy    Caddy    `yaml:"caddy"`
	Docker   Docker   `yaml:"docker"`
	Access   *Access  `yaml:"access"`
	Watchdog Watchdog `yaml:"watchdog"`
	Apps     []*App   `yaml:"apps"`
}

type Caddy struct {
	Admin  string `yaml:"admin"`  // admin API base URL
	Server string `yaml:"server"` // server name in Caddy's JSON config
	Listen string `yaml:"listen"` // where the server listens (boot config only)
}

type Docker struct {
	Socket string `yaml:"socket"`
}

// Access enables verification of Cloudflare Access JWTs on every request.
type Access struct {
	TeamDomain string `yaml:"team_domain"` // e.g. myteam.cloudflareaccess.com
	AUD        string `yaml:"aud"`         // the Access application's audience tag
}

type Watchdog struct {
	Interval    Duration `yaml:"interval"`
	Failures    int      `yaml:"failures"`     // consecutive failed checks before a restart
	MaxRestarts int      `yaml:"max_restarts"` // restarts per window before giving up
	Window      Duration `yaml:"window"`
	External    *bool    `yaml:"external"` // probe public hostnames too
}

func (w Watchdog) ExternalEnabled() bool { return w.External == nil || *w.External }

type App struct {
	Name       string     `yaml:"name"`
	Mode       string     `yaml:"mode"`
	Host       string     `yaml:"host"`
	Source     Source     `yaml:"source"`
	Health     Health     `yaml:"health"`
	Container  Container  `yaml:"container"`
	Ports      []int      `yaml:"ports"` // bluegreen: host ports of the blue and green slots
	AutoSwitch bool       `yaml:"auto_switch"`
	Verify     Verify     `yaml:"verify"`
	Keep       int        `yaml:"keep"` // image tags kept per app
	Drain      *Drain     `yaml:"drain"`
	Data       *Data      `yaml:"data"`
	Preflight  *Preflight `yaml:"preflight"`
	Mirror     *Mirror    `yaml:"mirror"`
}

type Source struct {
	Repo       string `yaml:"repo"`       // anything `git clone --mirror` accepts
	Ref        string `yaml:"ref"`        // default ref to deploy
	Dockerfile string `yaml:"dockerfile"` // path inside the repo
}

type Health struct {
	Path     string   `yaml:"path"`
	Timeout  Duration `yaml:"timeout"`
	Interval Duration `yaml:"interval"`
}

type Container struct {
	Port        int               `yaml:"port"`      // port the app listens on inside the container
	HostPort    int               `yaml:"host_port"` // exclusive: published on 127.0.0.1
	User        string            `yaml:"user"`
	EnvFile     string            `yaml:"env_file"`
	Env         map[string]string `yaml:"env"`
	Volumes     []string          `yaml:"volumes"` // docker bind syntax: src:dst[:ro]
	Init        bool              `yaml:"init"`
	StopTimeout Duration          `yaml:"stop_timeout"`
	Network     string            `yaml:"network"`
}

type Verify struct {
	Stable Duration `yaml:"stable"` // must stay healthy this long after the switch
}

// Drain is the app-side contract that stops new work before a restart.
type Drain struct {
	TokenFile string   `yaml:"token_file"`
	Timeout   Duration `yaml:"timeout"`
}

// Data names an app's on-host state: a directory and the SQLite files in it.
type Data struct {
	Dir    string   `yaml:"dir"`
	SQLite []string `yaml:"sqlite"` // relative to Dir; snapshotted before every switch
}

type Preflight struct {
	HostPort int               `yaml:"host_port"`
	Copy     []string          `yaml:"copy"`    // extra paths (relative to data.dir) copied into the scratch dir
	Volumes  []string          `yaml:"volumes"` // ${SCRATCH} expands to the scratch dir
	Env      map[string]string `yaml:"env"`
	Smoke    []string          `yaml:"smoke"` // paths that must answer < 400
}

type Mirror struct {
	Host     string            `yaml:"host"`
	HostPort int               `yaml:"host_port"`
	Dir      string            `yaml:"dir"`     // the mirror's copy of data.dir
	Volumes  []string          `yaml:"volumes"` // ${MIRROR} expands to dir
	Env      map[string]string `yaml:"env"`
	Exclude  []string          `yaml:"exclude"` // rsync excludes, relative to data.dir
	Nightly  string            `yaml:"nightly"` // "HH:MM" local time, empty = off
}

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// Load reads, defaults and validates a config file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

func Parse(b []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	def := func(s *string, v string) {
		if *s == "" {
			*s = v
		}
	}
	defD := func(d *Duration, v time.Duration) {
		if d.Duration == 0 {
			d.Duration = v
		}
	}
	defI := func(i *int, v int) {
		if *i == 0 {
			*i = v
		}
	}
	def(&c.Listen, "127.0.0.1:8099")
	if c.StateDir == "" {
		home, _ := os.UserHomeDir()
		c.StateDir = filepath.Join(home, ".endlexapi")
	}
	def(&c.Caddy.Admin, "http://localhost:2019")
	def(&c.Caddy.Server, "main")
	def(&c.Caddy.Listen, "127.0.0.1:8088")
	def(&c.Docker.Socket, "/var/run/docker.sock")
	defD(&c.Watchdog.Interval, 15*time.Second)
	defI(&c.Watchdog.Failures, 3)
	defI(&c.Watchdog.MaxRestarts, 3)
	defD(&c.Watchdog.Window, 10*time.Minute)
	for _, a := range c.Apps {
		def(&a.Source.Dockerfile, "Dockerfile")
		def(&a.Source.Ref, "main")
		def(&a.Health.Path, "/health")
		defD(&a.Health.Timeout, 60*time.Second)
		defD(&a.Health.Interval, time.Second)
		defD(&a.Container.StopTimeout, 30*time.Second)
		defD(&a.Verify.Stable, 30*time.Second)
		defI(&a.Keep, 5)
		if a.Drain != nil {
			defD(&a.Drain.Timeout, 10*time.Minute)
		}
	}
}

func (c *Config) validate() error {
	var errs []error
	bad := func(f string, args ...any) { errs = append(errs, fmt.Errorf(f, args...)) }
	if !filepath.IsAbs(c.StateDir) {
		bad("state_dir must be absolute")
	}
	if c.Access != nil && (c.Access.TeamDomain == "" || c.Access.AUD == "") {
		bad("access needs team_domain and aud")
	}
	names := map[string]bool{}
	hosts := map[string]string{}
	ports := map[int]string{}
	claimPort := func(p int, who string) {
		if p <= 0 || p > 65535 {
			bad("%s: invalid port %d", who, p)
			return
		}
		if other, ok := ports[p]; ok {
			bad("%s: port %d already used by %s", who, p, other)
		}
		ports[p] = who
	}
	claimHost := func(h, who string) {
		if h == "" {
			return
		}
		if other, ok := hosts[h]; ok {
			bad("%s: host %s already used by %s", who, h, other)
		}
		hosts[h] = who
	}
	for _, a := range c.Apps {
		if !nameRE.MatchString(a.Name) {
			bad("app name %q: lowercase letters, digits and '-', starting with a letter", a.Name)
			continue
		}
		if names[a.Name] {
			bad("app %s: duplicate name", a.Name)
		}
		names[a.Name] = true
		w := "app " + a.Name
		if a.Source.Repo == "" {
			bad("%s: source.repo is required", w)
		}
		if !strings.HasPrefix(a.Health.Path, "/") {
			bad("%s: health.path must start with /", w)
		}
		if a.Container.Port == 0 {
			bad("%s: container.port is required", w)
		}
		claimHost(a.Host, w)
		switch a.Mode {
		case ModeBlueGreen:
			if len(a.Ports) != 2 {
				bad("%s: bluegreen needs ports: [blue, green]", w)
			}
			for _, p := range a.Ports {
				claimPort(p, w)
			}
			if a.Container.HostPort != 0 {
				bad("%s: bluegreen uses ports, not container.host_port", w)
			}
			if a.Drain != nil || a.Preflight != nil || a.Mirror != nil {
				bad("%s: drain, preflight and mirror are exclusive-mode features", w)
			}
		case ModeExclusive:
			if len(a.Ports) != 0 {
				bad("%s: exclusive uses container.host_port, not ports", w)
			}
			claimPort(a.Container.HostPort, w)
		default:
			bad("%s: mode must be %q or %q", w, ModeBlueGreen, ModeExclusive)
		}
		if a.Drain != nil && a.Drain.TokenFile == "" {
			bad("%s: drain.token_file is required", w)
		}
		if a.Data != nil {
			if !filepath.IsAbs(a.Data.Dir) {
				bad("%s: data.dir must be absolute", w)
			}
			for _, s := range a.Data.SQLite {
				if !isRelativeInside(s) {
					bad("%s: data.sqlite entry %q must be relative to data.dir", w, s)
				}
			}
		}
		if a.Preflight != nil {
			if a.Data == nil {
				bad("%s: preflight needs data", w)
			}
			claimPort(a.Preflight.HostPort, w+" preflight")
			for _, s := range a.Preflight.Copy {
				if !isRelativeInside(s) {
					bad("%s: preflight.copy entry %q must be relative to data.dir", w, s)
				}
			}
		}
		if m := a.Mirror; m != nil {
			if a.Data == nil {
				bad("%s: mirror needs data", w)
			}
			claimPort(m.HostPort, w+" mirror")
			claimHost(m.Host, w+" mirror")
			if !filepath.IsAbs(m.Dir) {
				bad("%s: mirror.dir must be absolute", w)
			}
			if a.Data != nil && (m.Dir == a.Data.Dir || strings.HasPrefix(m.Dir, a.Data.Dir+"/")) {
				bad("%s: mirror.dir must be outside data.dir", w)
			}
			if m.Nightly != "" {
				if _, err := time.Parse("15:04", m.Nightly); err != nil {
					bad("%s: mirror.nightly must be HH:MM", w)
				}
			}
		}
	}
	return errors.Join(errs...)
}

func isRelativeInside(p string) bool {
	if p == "" || filepath.IsAbs(p) {
		return false
	}
	c := filepath.Clean(p)
	return c != ".." && !strings.HasPrefix(c, "../")
}

// App returns the named app, or nil.
func (c *Config) App(name string) *App {
	for _, a := range c.Apps {
		if a.Name == name {
			return a
		}
	}
	return nil
}

// ReadEnvFile parses a docker-style env file: KEY=VALUE per line, '#' comments,
// values taken verbatim (no quote stripping, like `docker run --env-file`).
func ReadEnvFile(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimLeft(sc.Text(), " \t")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.Contains(line, "=") {
			continue
		}
		out = append(out, line)
	}
	return out, sc.Err()
}
