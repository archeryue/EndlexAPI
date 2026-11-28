// Package docker talks to the Docker Engine REST API over its unix socket.
//
// Only the dozen calls EndlexAPI needs, with plain net/http — the same approach as
// the Caddy client. Image builds are the exception: they shell out to `docker build`
// so they get BuildKit (see Build).
package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

// APIVersion is pinned so a daemon upgrade cannot change response shapes under us.
// 1.44 is the oldest version Docker 29 still accepts.
const APIVersion = "v1.44"

// ErrNotFound is returned when a container or image does not exist.
var ErrNotFound = errors.New("not found")

type Client struct {
	http   *http.Client
	socket string
}

func New(socket string) *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}
	return &Client{http: &http.Client{Transport: tr}, socket: socket}
}

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("docker: %d %s", e.Status, e.Message) }

func (c *Client) do(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	u := "http://docker/" + APIVersion + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker %s %s: %w", method, path, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, ErrNotFound
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		var m struct{ Message string }
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		if json.Unmarshal(b, &m) != nil || m.Message == "" {
			m.Message = strings.TrimSpace(string(b))
		}
		return nil, &apiError{resp.StatusCode, m.Message}
	}
	return resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, q url.Values, body, out any) error {
	resp, err := c.do(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func filters(kv map[string][]string) url.Values {
	b, _ := json.Marshal(kv)
	return url.Values{"filters": {string(b)}}
}

// Ping checks that the daemon answers.
func (c *Client) Ping(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodGet, "/_ping", nil, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// ---------------------------------------------------------------- containers

type Container struct {
	ID        string
	Name      string
	Image     string // the reference the container was created from, e.g. octopus:2026-11-28-a1b2c3d
	ImageID   string
	State     string // created, running, exited, restarting, ...
	Running   bool
	StartedAt time.Time
	Labels    map[string]string
}

type inspectResp struct {
	ID    string `json:"Id"`
	Name  string
	Image string
	State struct {
		Status    string
		Running   bool
		StartedAt string
	}
	Config struct {
		Image  string
		Labels map[string]string
	}
}

func (r inspectResp) container() *Container {
	t, _ := time.Parse(time.RFC3339Nano, r.State.StartedAt)
	return &Container{
		ID:        r.ID,
		Name:      strings.TrimPrefix(r.Name, "/"),
		Image:     r.Config.Image,
		ImageID:   r.Image,
		State:     r.State.Status,
		Running:   r.State.Running,
		StartedAt: t,
		Labels:    r.Config.Labels,
	}
}

// Inspect returns the container, or ErrNotFound.
func (c *Client) Inspect(ctx context.Context, name string) (*Container, error) {
	var r inspectResp
	if err := c.doJSON(ctx, http.MethodGet, "/containers/"+url.PathEscape(name)+"/json", nil, nil, &r); err != nil {
		return nil, err
	}
	return r.container(), nil
}

// ListContainers returns all containers (running or not) carrying every given label.
func (c *Client) ListContainers(ctx context.Context, labels map[string]string) ([]*Container, error) {
	var ls []string
	for k, v := range labels {
		ls = append(ls, k+"="+v)
	}
	q := filters(map[string][]string{"label": ls})
	q.Set("all", "1")
	var rows []struct {
		ID string `json:"Id"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/containers/json", q, nil, &rows); err != nil {
		return nil, err
	}
	out := make([]*Container, 0, len(rows))
	for _, r := range rows {
		ct, err := c.Inspect(ctx, r.ID)
		if errors.Is(err, ErrNotFound) {
			continue // removed between list and inspect
		}
		if err != nil {
			return nil, err
		}
		out = append(out, ct)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Spec is everything EndlexAPI sets on a container it creates.
type Spec struct {
	Name          string
	Image         string
	Env           []string
	Labels        map[string]string
	User          string
	Port          int // inside the container
	HostPort      int // published on 127.0.0.1
	Binds         []string
	Init          bool
	StopTimeout   time.Duration
	Network       string
	RestartPolicy string // "unless-stopped" or "no"
}

// Create creates and starts a container.
func (c *Client) Create(ctx context.Context, s Spec) error {
	port := strconv.Itoa(s.Port) + "/tcp"
	init := s.Init
	hc := map[string]any{
		"Binds":         s.Binds,
		"PortBindings":  map[string]any{port: []map[string]string{{"HostIp": "127.0.0.1", "HostPort": strconv.Itoa(s.HostPort)}}},
		"RestartPolicy": map[string]string{"Name": s.RestartPolicy},
		"Init":          &init,
	}
	if s.Network != "" {
		hc["NetworkMode"] = s.Network
	}
	body := map[string]any{
		"Image":        s.Image,
		"Env":          s.Env,
		"Labels":       s.Labels,
		"User":         s.User,
		"ExposedPorts": map[string]any{port: struct{}{}},
		"StopTimeout":  int(s.StopTimeout.Seconds()),
		"HostConfig":   hc,
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/containers/create", url.Values{"name": {s.Name}}, body, &created); err != nil {
		return fmt.Errorf("create %s: %w", s.Name, err)
	}
	if err := c.doJSON(ctx, http.MethodPost, "/containers/"+created.ID+"/start", nil, nil, nil); err != nil {
		return fmt.Errorf("start %s: %w", s.Name, err)
	}
	return nil
}

// Stop stops a container and waits for it to exit. Stopping a stopped container is not an error.
func (c *Client) Stop(ctx context.Context, name string, timeout time.Duration) error {
	q := url.Values{"t": {strconv.Itoa(int(timeout.Seconds()))}}
	err := c.doJSON(ctx, http.MethodPost, "/containers/"+url.PathEscape(name)+"/stop", q, nil, nil)
	if err != nil {
		return fmt.Errorf("stop %s: %w", name, err)
	}
	// stop returns once the container has exited; confirm it.
	ct, err := c.Inspect(ctx, name)
	if err != nil {
		return err
	}
	if ct.Running {
		return fmt.Errorf("stop %s: still running", name)
	}
	return nil
}

// Remove force-removes a container. A missing container is not an error.
func (c *Client) Remove(ctx context.Context, name string) error {
	err := c.doJSON(ctx, http.MethodDelete, "/containers/"+url.PathEscape(name), url.Values{"force": {"1"}}, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

func (c *Client) Restart(ctx context.Context, name string, timeout time.Duration) error {
	q := url.Values{"t": {strconv.Itoa(int(timeout.Seconds()))}}
	return c.doJSON(ctx, http.MethodPost, "/containers/"+url.PathEscape(name)+"/restart", q, nil, nil)
}

// Logs returns the last `tail` lines of stdout+stderr.
func (c *Client) Logs(ctx context.Context, name string, tail int) (string, error) {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {strconv.Itoa(tail)}}
	resp, err := c.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(name)+"/logs", q, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", err
	}
	if resp.Header.Get("Content-Type") == "application/vnd.docker.raw-stream" {
		return string(raw), nil // TTY container: not multiplexed
	}
	return Demux(raw), nil
}

// Demux turns Docker's multiplexed stream (8-byte frame headers) into plain text.
func Demux(b []byte) string {
	var out strings.Builder
	for len(b) >= 8 {
		n := int(binary.BigEndian.Uint32(b[4:8]))
		b = b[8:]
		if n > len(b) {
			n = len(b)
		}
		out.Write(b[:n])
		b = b[n:]
	}
	return out.String()
}

// -------------------------------------------------------------------- images

type Image struct {
	ID       string
	RepoTags []string
	Created  time.Time
	Labels   map[string]string
}

// ListImages returns images whose reference matches repo (e.g. "octopus"), newest first.
// Extra label filters ("k=v") narrow the result.
func (c *Client) ListImages(ctx context.Context, repo string, labels ...string) ([]Image, error) {
	f := map[string][]string{"reference": {repo}}
	if len(labels) > 0 {
		f["label"] = labels
	}
	var rows []struct {
		ID       string `json:"Id"`
		RepoTags []string
		Created  int64
		Labels   map[string]string
	}
	if err := c.doJSON(ctx, http.MethodGet, "/images/json", filters(f), nil, &rows); err != nil {
		return nil, err
	}
	out := make([]Image, 0, len(rows))
	for _, r := range rows {
		out = append(out, Image{ID: r.ID, RepoTags: r.RepoTags, Created: time.Unix(r.Created, 0), Labels: r.Labels})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// InspectImage returns the image, or ErrNotFound.
func (c *Client) InspectImage(ctx context.Context, ref string) (*Image, error) {
	var r struct {
		ID       string `json:"Id"`
		RepoTags []string
		Created  string
		Config   struct{ Labels map[string]string }
	}
	if err := c.doJSON(ctx, http.MethodGet, "/images/"+ref+"/json", nil, nil, &r); err != nil {
		return nil, err
	}
	t, _ := time.Parse(time.RFC3339Nano, r.Created)
	return &Image{ID: r.ID, RepoTags: r.RepoTags, Created: t, Labels: r.Config.Labels}, nil
}

// Tag adds repo:tag to an existing image.
func (c *Client) Tag(ctx context.Context, src, repo, tag string) error {
	return c.doJSON(ctx, http.MethodPost, "/images/"+src+"/tag", url.Values{"repo": {repo}, "tag": {tag}}, nil, nil)
}

// Untag removes one reference. The image itself stays while other tags point at it.
func (c *Client) Untag(ctx context.Context, ref string) error {
	err := c.doJSON(ctx, http.MethodDelete, "/images/"+ref, url.Values{"noprune": {"1"}}, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// RemoveImage deletes an image reference; dangling layers are pruned.
func (c *Client) RemoveImage(ctx context.Context, ref string) error {
	err := c.doJSON(ctx, http.MethodDelete, "/images/"+ref, nil, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// BuildOptions describe one `docker build`.
type BuildOptions struct {
	Tag        string
	Dockerfile string
	BuildArgs  map[string]string
	Labels     map[string]string
}

// Build runs `docker build` with the tar build context on stdin, streaming output to out.
// The CLI is used (not the API) so builds go through BuildKit, which the classic API
// builder lacks (cache mounts, multi-platform syntax, and future Dockerfile features).
func (c *Client) Build(ctx context.Context, buildContext io.Reader, o BuildOptions, out io.Writer) error {
	args := []string{"build", "--progress=plain", "-t", o.Tag, "-f", o.Dockerfile}
	for _, k := range sortedKeys(o.BuildArgs) {
		args = append(args, "--build-arg", k+"="+o.BuildArgs[k])
	}
	for _, k := range sortedKeys(o.Labels) {
		args = append(args, "--label", k+"="+o.Labels[k])
	}
	args = append(args, "-")
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(cmd.Environ(), "DOCKER_HOST=unix://"+c.socket)
	cmd.Stdin = buildContext
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker build: %w", err)
	}
	return nil
}

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// LineWriter calls fn for every complete line written to it.
type LineWriter struct {
	fn  func(string)
	buf []byte
}

func NewLineWriter(fn func(string)) *LineWriter { return &LineWriter{fn: fn} }

func (w *LineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.fn(string(w.buf[:i]))
		w.buf = w.buf[i+1:]
	}
	return len(p), nil
}

// Flush emits a trailing partial line.
func (w *LineWriter) Flush() {
	if len(w.buf) > 0 {
		w.fn(string(w.buf))
		w.buf = nil
	}
}
