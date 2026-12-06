// Package access verifies Cloudflare Access JWTs (the Cf-Access-Jwt-Assertion header),
// so a misconfigured Access policy fails closed instead of open.
package access

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

const Header = "Cf-Access-Jwt-Assertion"

type Verifier struct {
	issuer   string
	aud      string
	certsURL string
	http     *http.Client
	now      func() time.Time

	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	fetched time.Time
}

// New verifies tokens issued by https://<teamDomain> for the given audience tag.
func New(teamDomain, aud string) *Verifier {
	iss := "https://" + strings.TrimSuffix(strings.TrimPrefix(teamDomain, "https://"), "/")
	return &Verifier{
		issuer: iss, aud: aud, certsURL: iss + "/cdn-cgi/access/certs",
		http: &http.Client{Timeout: 10 * time.Second}, now: time.Now,
	}
}

// Identity is who a verified token belongs to: a person (Email) or, for a
// Cloudflare Access service token, the token's client id (ServiceToken).
type Identity struct {
	Email        string
	ServiceToken string
}

// String names the identity for a run log.
func (id *Identity) String() string {
	switch {
	case id == nil:
		return ""
	case id.Email != "":
		return id.Email
	case id.ServiceToken != "":
		return "service token " + id.ServiceToken
	}
	return "an Access token with no identity"
}

var ErrNoToken = errors.New("no Cloudflare Access token")

// Verify checks the request's Access token and returns who it belongs to.
func (v *Verifier) Verify(ctx context.Context, r *http.Request) (*Identity, error) {
	tok := r.Header.Get(Header)
	if tok == "" {
		return nil, ErrNoToken
	}
	return v.VerifyToken(ctx, tok)
}

func (v *Verifier) VerifyToken(ctx context.Context, tok string) (*Identity, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed token")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeSeg(parts[0], &hdr); err != nil {
		return nil, fmt.Errorf("token header: %w", err)
	}
	if hdr.Alg != "RS256" {
		return nil, fmt.Errorf("unexpected alg %q", hdr.Alg)
	}
	key, err := v.key(ctx, hdr.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("bad signature encoding")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig); err != nil {
		return nil, errors.New("bad signature")
	}
	var claims struct {
		Aud   audience `json:"aud"`
		Iss   string   `json:"iss"`
		Exp   int64    `json:"exp"`
		Nbf   int64    `json:"nbf"`
		Email string   `json:"email"`
		CN    string   `json:"common_name"` // service tokens carry the client id here
	}
	if err := decodeSeg(parts[1], &claims); err != nil {
		return nil, fmt.Errorf("token claims: %w", err)
	}
	now := v.now().Unix()
	if claims.Exp == 0 || now >= claims.Exp {
		return nil, errors.New("token expired")
	}
	if claims.Nbf != 0 && now < claims.Nbf-60 {
		return nil, errors.New("token not yet valid")
	}
	if claims.Iss != v.issuer {
		return nil, fmt.Errorf("issuer %q, want %q", claims.Iss, v.issuer)
	}
	if !claims.Aud.has(v.aud) {
		return nil, errors.New("token is for another Access application")
	}
	return &Identity{Email: claims.Email, ServiceToken: claims.CN}, nil
}

type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

func (a audience) has(s string) bool {
	for _, x := range a {
		if x == s {
			return true
		}
	}
	return false
}

func decodeSeg(s string, out any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// key returns the signing key for kid, refreshing the key set when kid is unknown or
// the cached set is older than an hour (Cloudflare rotates keys).
func (v *Verifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if k, ok := v.keys[kid]; ok && v.now().Sub(v.fetched) < time.Hour {
		return k, nil
	}
	if err := v.refresh(ctx); err != nil {
		if k, ok := v.keys[kid]; ok {
			return k, nil // keep working on a cached key if Cloudflare is unreachable
		}
		return nil, err
	}
	k, ok := v.keys[kid]
	if !ok {
		return nil, fmt.Errorf("unknown signing key %q", kid)
	}
	return k, nil
}

func (v *Verifier) refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.certsURL, nil)
	if err != nil {
		return err
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return fmt.Errorf("access certs: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("access certs: status %d", resp.StatusCode)
	}
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		return fmt.Errorf("access certs: %w", err)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	if len(keys) == 0 {
		return errors.New("access certs: no RSA keys")
	}
	v.keys, v.fetched = keys, v.now()
	return nil
}
