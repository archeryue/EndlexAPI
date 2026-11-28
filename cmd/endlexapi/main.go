// Command endlexapi is the deploy & rollback console for the sites on this machine.
//
//	endlexapi serve      [-config path]   run the console, the watchdog and the mirrors
//	endlexapi check      [-config path]   validate the config and the dependencies
//	endlexapi caddy-boot [-config path]   print Caddy's boot config (JSON)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/archeryue/EndlexAPI/internal/access"
	"github.com/archeryue/EndlexAPI/internal/caddy"
	"github.com/archeryue/EndlexAPI/internal/config"
	"github.com/archeryue/EndlexAPI/internal/docker"
	"github.com/archeryue/EndlexAPI/internal/release"
	"github.com/archeryue/EndlexAPI/internal/source"
	"github.com/archeryue/EndlexAPI/internal/watchdog"
	"github.com/archeryue/EndlexAPI/internal/web"
)

// version is set at build time: -ldflags "-X main.version=..."
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	home, _ := os.UserHomeDir()
	cfgPath := fs.String("config", filepath.Join(home, ".endlexapi", "apps.yaml"), "config file")
	fs.Parse(os.Args[2:])

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	switch cmd {
	case "serve":
		err = serve(cfg)
	case "check":
		err = check(cfg)
	case "caddy-boot":
		err = caddyBoot(cfg)
	default:
		usage()
	}
	if err != nil {
		log.Fatal(err)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: endlexapi serve|check|caddy-boot [-config path]")
	os.Exit(2)
}

func adminAddr(cfg *config.Config) (string, error) {
	u, err := url.Parse(cfg.Caddy.Admin)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("caddy.admin %q is not a URL", cfg.Caddy.Admin)
	}
	return u.Host, nil
}

func caddyBoot(cfg *config.Config) error {
	addr, err := adminAddr(cfg)
	if err != nil {
		return err
	}
	b, err := caddy.BootConfig(addr, cfg.Caddy.Server, cfg.Caddy.Listen)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(append(b, '\n'))
	return err
}

func requireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen %q: %w", addr, err)
	}
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("listen %q: EndlexAPI only listens on loopback; reach it through cloudflared or an SSH tunnel", addr)
	}
	return nil
}

func check(cfg *config.Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var errs []error
	report := func(what string, err error) {
		if err != nil {
			fmt.Printf("FAIL  %s: %v\n", what, err)
			errs = append(errs, err)
		} else {
			fmt.Printf("ok    %s\n", what)
		}
	}
	report("listen "+cfg.Listen+" is loopback", requireLoopback(cfg.Listen))
	report("docker "+cfg.Docker.Socket, docker.New(cfg.Docker.Socket).Ping(ctx))
	report("caddy "+cfg.Caddy.Admin, caddy.New(cfg.Caddy.Admin, cfg.Caddy.Server).Ping(ctx))
	for _, a := range cfg.Apps {
		if a.Container.EnvFile != "" {
			_, err := config.ReadEnvFile(a.Container.EnvFile)
			report(a.Name+": env_file", err)
		}
		if a.Drain != nil {
			_, err := os.Stat(a.Drain.TokenFile)
			report(a.Name+": drain token", err)
		}
		if a.Data != nil {
			_, err := os.Stat(a.Data.Dir)
			report(a.Name+": data dir", err)
		}
	}
	fmt.Printf("%d app(s); state in %s\n", len(cfg.Apps), cfg.StateDir)
	return errors.Join(errs...)
}

func serve(cfg *config.Config) error {
	if err := requireLoopback(cfg.Listen); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return err
	}
	dk := docker.New(cfg.Docker.Socket)
	cd := caddy.New(cfg.Caddy.Admin, cfg.Caddy.Server)
	eng := release.New(cfg, dk, cd, source.Git{Dir: filepath.Join(cfg.StateDir, "repos")})
	wd := watchdog.New(cfg, eng, dk)
	var verifier *access.Verifier
	if cfg.Access != nil {
		verifier = access.New(cfg.Access.TeamDomain, cfg.Access.AUD)
	} else {
		log.Printf("access: not configured; every request to %s is trusted (loopback / SSH tunnel only)", cfg.Listen)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go reconcile(ctx, eng)
	go wd.Run(ctx)
	go nightlyMirrors(ctx, cfg, eng)

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           web.New(eng, wd, verifier, version).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Printf("endlexapi %s listening on %s, %d app(s)", version, cfg.Listen, len(cfg.Apps))

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Printf("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(shutdownCtx)
	// Never exit in the middle of a switch: wait for running operations to finish.
	for {
		busy := false
		for _, a := range cfg.Apps {
			if eng.Busy(a.Name) {
				busy = true
				log.Printf("waiting for the running %s operation to finish", a.Name)
			}
		}
		if !busy {
			return nil
		}
		time.Sleep(2 * time.Second)
	}
}

// reconcile makes sure Caddy knows every site, retrying until Caddy answers.
func reconcile(ctx context.Context, eng *release.Engine) {
	for {
		err := eng.Reconcile(ctx)
		if err == nil {
			log.Printf("caddy: routes reconciled")
			return
		}
		log.Printf("caddy: reconcile: %v (retrying in 10s)", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
	}
}

// nightlyMirrors refreshes each mirror's data at its configured local time.
func nightlyMirrors(ctx context.Context, cfg *config.Config, eng *release.Engine) {
	for _, a := range cfg.Apps {
		if a.Mirror == nil || a.Mirror.Nightly == "" {
			continue
		}
		go func() {
			at, _ := time.Parse("15:04", a.Mirror.Nightly)
			for {
				now := time.Now()
				next := time.Date(now.Year(), now.Month(), now.Day(), at.Hour(), at.Minute(), 0, 0, now.Location())
				if !next.After(now) {
					next = next.AddDate(0, 0, 1)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Until(next)):
				}
				for {
					run, err := eng.RefreshMirror(a.Name)
					if errors.Is(err, release.ErrBusy) {
						select {
						case <-ctx.Done():
							return
						case <-time.After(10 * time.Minute):
							continue
						}
					}
					if err != nil {
						log.Printf("%s mirror: %v", a.Name, err)
					} else {
						run.Wait()
						info := run.Info(0)
						log.Printf("%s mirror: %s %s", a.Name, info.State, info.Summary)
					}
					break
				}
			}
		}()
	}
}
