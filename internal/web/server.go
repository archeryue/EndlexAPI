// Package web serves EndlexAPI's page and its six operations:
//
//	GET  /apps                    list · current version · health · external reachability
//	GET  /apps/{name}/versions    image tags available to roll back to (and snapshots)
//	POST /apps/{name}/deploy      {git_ref}            build and verify, no traffic moves
//	POST /apps/{name}/switch                            put the verified candidate live
//	POST /apps/{name}/rollback    {to, restore_db}     back to the previous version
//	GET  /apps/{name}/logs        ?source=live|idle|mirror|run&tail=N
//
// POSTs accept JSON (answered with JSON) or a form from the page (answered with a
// redirect back to it). The page itself is GET /.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/archeryue/EndlexAPI/internal/access"
	"github.com/archeryue/EndlexAPI/internal/release"
	"github.com/archeryue/EndlexAPI/internal/watchdog"
)

//go:embed templates/*.html
var templates embed.FS

type Server struct {
	eng      *release.Engine
	wd       *watchdog.Watchdog
	verifier *access.Verifier // nil: no Access check (loopback / SSH tunnel only)
	version  string
	tmpl     *template.Template
}

func New(eng *release.Engine, wd *watchdog.Watchdog, verifier *access.Verifier, version string) *Server {
	t := template.Must(template.New("").Funcs(template.FuncMap{
		"ago":   ago,
		"short": shortRef,
		"bytes": humanBytes,
		"join":  strings.Join,
		"list3": func(a, b, c *release.Instance) []*release.Instance { return []*release.Instance{a, b, c} },
		"canSwitch": func(a appView) bool {
			if a.Mode == "bluegreen" {
				return a.Live != nil && a.Idle != nil && a.Idle.State == "running" && a.Idle.Health.OK
			}
			return a.Candidate != ""
		},
	}).ParseFS(templates, "templates/*.html"))
	return &Server{eng: eng, wd: wd, verifier: verifier, version: version, tmpl: t}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.page)
	mux.HandleFunc("GET /apps", s.listApps)
	mux.HandleFunc("GET /apps/{name}/versions", s.versions)
	mux.HandleFunc("POST /apps/{name}/deploy", s.deploy)
	mux.HandleFunc("POST /apps/{name}/switch", s.switchApp)
	mux.HandleFunc("POST /apps/{name}/rollback", s.rollback)
	mux.HandleFunc("GET /apps/{name}/logs", s.logs)
	return s.guard(mux)
}

// guard enforces Cloudflare Access (when configured) and same-origin POSTs.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		if s.verifier != nil {
			if _, err := s.verifier.Verify(r.Context(), r); err != nil {
				http.Error(w, "forbidden: "+err.Error(), http.StatusForbidden)
				return
			}
		}
		if r.Method == http.MethodPost {
			if o := r.Header.Get("Origin"); o != "" {
				u, err := url.Parse(o)
				if err != nil || u.Host != r.Host {
					http.Error(w, "forbidden: cross-origin request", http.StatusForbidden)
					return
				}
			}
			if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				http.Error(w, "forbidden: cross-site request", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// ------------------------------------------------------------------- JSON

type appView struct {
	*release.AppStatus
	External *watchdog.External `json:"external,omitempty"`
}

func (s *Server) views(ctx context.Context) []appView {
	sts := s.eng.StatusAll(ctx)
	out := make([]appView, len(sts))
	for i, st := range sts {
		out[i] = appView{AppStatus: st}
		if s.wd != nil {
			if e, ok := s.wd.ExternalFor(st.Name); ok {
				out[i].External = &e
			}
		}
	}
	return out
}

func (s *Server) listApps(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"apps": s.views(r.Context())})
}

func (s *Server) versions(w http.ResponseWriter, r *http.Request) {
	v, err := s.eng.Versions(r.Context(), r.PathValue("name"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	out, err := s.eng.Logs(r.Context(), r.PathValue("name"), r.URL.Query().Get("source"), tail)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, out)
}

func isForm(r *http.Request) bool {
	return !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json")
}

// params reads a POST body as JSON or as a form.
func params(r *http.Request) (map[string]string, error) {
	out := map[string]string{}
	if !isForm(r) {
		if r.ContentLength == 0 {
			return out, nil
		}
		var m map[string]any
		if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64*1024)).Decode(&m); err != nil {
			return nil, fmt.Errorf("bad JSON: %w", err)
		}
		for k, v := range m {
			switch x := v.(type) {
			case string:
				out[k] = x
			case bool:
				out[k] = strconv.FormatBool(x)
			}
		}
		return out, nil
	}
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	for k := range r.PostForm {
		out[k] = strings.TrimSpace(r.PostForm.Get(k))
	}
	return out, nil
}

func (s *Server) started(w http.ResponseWriter, r *http.Request, run *release.Run, err error) {
	if err != nil {
		if isForm(r) {
			s.flash(w, r, err.Error())
			return
		}
		writeErr(w, err)
		return
	}
	log.Printf("%s %s: run %s started", run.App, run.Op, run.ID)
	if isForm(r) {
		http.Redirect(w, r, "/#"+run.App, http.StatusSeeOther)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"run_id": run.ID, "app": run.App, "op": run.Op})
}

func (s *Server) deploy(w http.ResponseWriter, r *http.Request) {
	p, err := params(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	run, err := s.eng.Deploy(r.PathValue("name"), p["git_ref"])
	s.started(w, r, run, err)
}

func (s *Server) switchApp(w http.ResponseWriter, r *http.Request) {
	run, err := s.eng.Switch(r.PathValue("name"))
	s.started(w, r, run, err)
}

func (s *Server) rollback(w http.ResponseWriter, r *http.Request) {
	p, err := params(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	restore := p["restore_db"]
	if restore != "" && isForm(r) && p["confirm_restore"] != "on" {
		s.flash(w, r, "restoring a snapshot loses every write made after it: tick the confirmation box")
		return
	}
	run, err := s.eng.Rollback(r.PathValue("name"), p["to"], restore)
	s.started(w, r, run, err)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	switch {
	case errors.Is(err, release.ErrUnknownApp):
		code = http.StatusNotFound
	case errors.Is(err, release.ErrBusy):
		code = http.StatusConflict
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// ------------------------------------------------------------------- page

type pageData struct {
	Apps     []appView
	Versions map[string]*release.Versions
	Events   []watchdog.Event
	GaveUp   []string
	Flash    string
	Busy     bool
	Version  string
	Now      time.Time
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, flash string, code int) {
	ctx := r.Context()
	d := pageData{Apps: s.views(ctx), Versions: map[string]*release.Versions{}, Flash: flash, Version: s.version, Now: time.Now()}
	for _, a := range d.Apps {
		if v, err := s.eng.Versions(ctx, a.Name); err == nil {
			d.Versions[a.Name] = v
		}
		if a.Busy {
			d.Busy = true
		}
	}
	if s.wd != nil {
		d.Events = s.wd.Events()
		if len(d.Events) > 15 {
			d.Events = d.Events[:15]
		}
		d.GaveUp = s.wd.GaveUp()
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	if err := s.tmpl.ExecuteTemplate(w, "index.html", d); err != nil {
		log.Printf("render: %v", err)
	}
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, r.URL.Query().Get("flash"), http.StatusOK)
}

func (s *Server) flash(w http.ResponseWriter, r *http.Request, msg string) {
	s.render(w, r, msg, http.StatusConflict)
}

func ago(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return t.Local().Format("2006-01-02")
}

func shortRef(s string) string {
	if i := strings.IndexByte(s, ':'); i >= 0 {
		return s[i+1:]
	}
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
