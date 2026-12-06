package access

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func sign(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": kid, "typ": "JWT"})
	c, _ := json.Marshal(claims)
	in := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + b64(sig)
}

func TestVerify(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	fetches := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kid": "k1", "kty": "RSA", "n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}))
	defer srv.Close()

	v := New("team.cloudflareaccess.com", "aud-123")
	v.certsURL = srv.URL
	now := time.Now()
	good := map[string]any{"aud": []string{"aud-123"}, "iss": "https://team.cloudflareaccess.com", "exp": now.Add(time.Hour).Unix(), "email": "me@example.com"}
	ctx := context.Background()

	id, err := v.VerifyToken(ctx, sign(t, key, "k1", good))
	if err != nil || id.Email != "me@example.com" {
		t.Fatalf("good token: %v %+v", err, id)
	}
	if _, err := v.VerifyToken(ctx, sign(t, key, "k1", good)); err != nil || fetches != 1 {
		t.Fatalf("keys should be cached: fetches=%d err=%v", fetches, err)
	}

	if id.String() != "me@example.com" {
		t.Errorf("person: %q", id.String())
	}
	// A service token carries its client id in common_name and no email.
	svc := with(without(good, "email"), "common_name", "abc123.access")
	id, err = v.VerifyToken(ctx, sign(t, key, "k1", svc))
	if err != nil || id.Email != "" || id.ServiceToken != "abc123.access" || id.String() != "service token abc123.access" {
		t.Fatalf("service token: %v %+v", err, id)
	}

	cases := map[string]string{
		"wrong key":      sign(t, other, "k1", good),
		"unknown kid":    sign(t, key, "k2", good),
		"other audience": sign(t, key, "k1", with(good, "aud", "aud-999")),
		"other issuer":   sign(t, key, "k1", with(good, "iss", "https://evil.cloudflareaccess.com")),
		"expired":        sign(t, key, "k1", with(good, "exp", now.Add(-time.Minute).Unix())),
		"no exp":         sign(t, key, "k1", without(good, "exp")),
		"garbage":        "a.b.c",
		"alg none":       b64([]byte(`{"alg":"none","kid":"k1"}`)) + "." + b64([]byte(`{}`)) + ".",
	}
	for name, tok := range cases {
		if _, err := v.VerifyToken(ctx, tok); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Tampering with the claims breaks the signature.
	tok := sign(t, key, "k1", good)
	parts := strings.Split(tok, ".")
	evil, _ := json.Marshal(with(good, "email", "attacker@example.com"))
	if _, err := v.VerifyToken(ctx, parts[0]+"."+b64(evil)+"."+parts[2]); err == nil {
		t.Error("tampered claims accepted")
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if _, err := v.Verify(ctx, req); err != ErrNoToken {
		t.Errorf("missing header: %v", err)
	}
}

func with(m map[string]any, k string, v any) map[string]any {
	out := map[string]any{}
	for a, b := range m {
		out[a] = b
	}
	out[k] = v
	return out
}

func without(m map[string]any, k string) map[string]any {
	out := with(m, k, nil)
	delete(out, k)
	return out
}
