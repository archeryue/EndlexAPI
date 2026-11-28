package config

import (
	"strings"
	"testing"
	"time"
)

const base = `
state_dir: /tmp/s
apps:
  - name: octopus
    mode: exclusive
    host: octo.example
    source: { repo: git@example:o.git }
    container: { port: 8090, host_port: 8090 }
    data: { dir: /data, sqlite: [octopus.db] }
    drain: { token_file: /t }
    mirror: { host: bak.example, host_port: 8080, dir: /mirror }
  - name: site
    mode: bluegreen
    host: a.example
    source: { repo: /r }
    container: { port: 80 }
    ports: [8010, 8011]
`

func TestDefaults(t *testing.T) {
	c, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	a := c.App("octopus")
	if c.Listen != "127.0.0.1:8099" || a.Health.Path != "/health" || a.Drain.Timeout.Duration != 10*time.Minute ||
		a.Verify.Stable.Duration != 30*time.Second || a.Source.Ref != "main" || a.Keep != 5 {
		t.Fatalf("defaults: %+v", c)
	}
}

func TestValidation(t *testing.T) {
	cases := map[string][2]string{
		"port clash":         {"port: 8090, host_port: 8090 }", "port: 8090, host_port: 8010 }"},
		"host clash":         {"host: a.example\n    source: { repo: /r }", "host: octo.example\n    source: { repo: /r }"},
		"mirror inside data": {"dir: /mirror }", "dir: /data/mirror }"},
		"relative sqlite":    {"sqlite: [octopus.db]", "sqlite: [../x.db]"},
		"bad mode":           {"mode: bluegreen", "mode: canary"},
		"bluegreen drain":    {"ports: [8010, 8011]", "ports: [8010, 8011]\n    drain: { token_file: /t }"},
		"unknown field":      {"mode: exclusive", "mode: exclusive\n    replicas: 3"},
		"bad name":           {"name: site", "name: Site_A"},
	}
	for name, c := range cases {
		y := strings.Replace(base, c[0], c[1], 1)
		if y == base {
			t.Fatalf("%s: replacement did not apply", name)
		}
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
