package health

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A connection whose path has silently died (its local IPv6 address was removed,
// 2026-12-10) must not fail later probes when new connections work.
func TestCheckSurvivesDeadConnection(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("probe used %s, want HTTP/2", r.Proto)
		}
		io.WriteString(w, `{"sha":"abcdef1234"}`)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	// A forwarder that can black-hole the connections open so far: bytes are
	// swallowed, with no FIN or RST, while new connections pass.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var epoch atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				c.Close()
				return
			}
			born := epoch.Load()
			pipe := func(dst, src net.Conn) {
				defer dst.Close()
				b := make([]byte, 32<<10)
				for {
					n, err := src.Read(b)
					if err != nil {
						return
					}
					if epoch.Load() == born {
						dst.Write(b[:n])
					}
				}
			}
			go pipe(up, c)
			go pipe(c, up)
		}
	}()

	// The package's own transport, trusting the test certificate.
	tr, _ := client.Transport.(*http.Transport)
	if tr == nil {
		tr = http.DefaultTransport.(*http.Transport)
	}
	tr = tr.Clone()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	old := client
	client = &http.Client{Transport: tr, CheckRedirect: old.CheckRedirect}
	defer func() { client = old; tr.CloseIdleConnections() }()

	url := "https://" + ln.Addr().String() + "/health"
	if r := Check(context.Background(), url, 2*time.Second); !r.OK {
		t.Fatalf("first probe: %s", r)
	}
	epoch.Add(1)
	for i := range 5 {
		if r := Check(context.Background(), url, 500*time.Millisecond); !r.OK {
			t.Errorf("probe %d after the connection died: %s", i+1, r)
		}
	}
}
