// Package idtokentest serves an OpenID Connect issuer from httptest for tests:
// discovery and keys, keys that rotate, and an issuer that goes down.
package idtokentest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

type Issuer struct {
	t        testing.TB
	server   *httptest.Server
	mu       sync.Mutex
	keys     map[string]*ecdsa.PrivateKey // served by kid
	signing  string                       // kid that signs
	down     bool
	requests atomic.Int64
	keyReads atomic.Int64
}

// New starts an issuer serving one key, "k1".
func New(t testing.TB) *Issuer {
	t.Helper()
	is := &Issuer{t: t, keys: map[string]*ecdsa.PrivateKey{}}
	is.server = httptest.NewServer(http.HandlerFunc(is.serve))
	t.Cleanup(is.server.Close)
	is.Rotate("k1")
	return is
}

func (is *Issuer) URL() string { return is.server.URL }

// Requests counts every request the issuer received.
func (is *Issuer) Requests() int64 { return is.requests.Load() }

// KeyRequests counts the requests for the key set (JWKS).
func (is *Issuer) KeyRequests() int64 { return is.keyReads.Load() }

// Rotate replaces the served keys by a new one under kid, which signs from now.
func (is *Issuer) Rotate(kid string) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		is.t.Fatal(err)
	}
	is.mu.Lock()
	defer is.mu.Unlock()
	is.keys = map[string]*ecdsa.PrivateKey{kid: key}
	is.signing = kid
}

// Key is the signing key and its kid.
func (is *Issuer) Key() (*ecdsa.PrivateKey, string) {
	is.mu.Lock()
	defer is.mu.Unlock()
	return is.keys[is.signing], is.signing
}

// SetDown makes every request fail with 503, or serve again.
func (is *Issuer) SetDown(down bool) {
	is.mu.Lock()
	is.down = down
	is.mu.Unlock()
}

func (is *Issuer) serve(w http.ResponseWriter, r *http.Request) {
	is.requests.Add(1)
	if r.URL.Path == "/keys" {
		is.keyReads.Add(1)
	}
	is.mu.Lock()
	defer is.mu.Unlock()
	if is.down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                is.server.URL,
			"jwks_uri":                              is.server.URL + "/keys",
			"authorization_endpoint":                is.server.URL + "/auth",
			"token_endpoint":                        is.server.URL + "/token",
			"id_token_signing_alg_values_supported": []string{"ES256"},
		})
	case "/keys":
		var set jose.JSONWebKeySet
		for kid, key := range is.keys {
			set.Keys = append(set.Keys, jose.JSONWebKey{Key: &key.PublicKey, KeyID: kid, Algorithm: "ES256", Use: "sig"})
		}
		json.NewEncoder(w).Encode(set)
	default:
		http.NotFound(w, r)
	}
}

// Claims are a good token's claims for audience "gateway", valid for an hour
// from now: alice@example.com, verified, in groups ops and dev. An extra
// value replaces a claim; a nil one removes it.
func (is *Issuer) Claims(now time.Time, extra map[string]any) map[string]any {
	c := map[string]any{"iss": is.URL(), "sub": "u1", "aud": "gateway", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "email": "alice@example.com", "email_verified": true, "groups": []string{"ops", "dev"}}
	for k, v := range extra {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return c
}

// Sign signs claims with the issuer's current key.
func (is *Issuer) Sign(claims map[string]any) string {
	key, kid := is.Key()
	return is.SignWith(key, kid, claims)
}

// SignWith signs claims with any key, under any kid.
func (is *Issuer) SignWith(key *ecdsa.PrivateKey, kid string, claims map[string]any) string {
	is.t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", kid))
	if err != nil {
		is.t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		is.t.Fatal(err)
	}
	jws, err := signer.Sign(payload)
	if err != nil {
		is.t.Fatal(err)
	}
	raw, err := jws.CompactSerialize()
	if err != nil {
		is.t.Fatal(err)
	}
	return raw
}
