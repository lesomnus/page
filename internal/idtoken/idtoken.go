// Package idtoken tells who sent a request by an OpenID Connect ID token that
// it verifies itself. Signatures and keys are go-oidc's (and go-jose's); this
// package chooses the issuer, finds each issuer's keys lazily, and remembers
// verified tokens so that a page's assets do not each cost a signature check.
package idtoken

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

var (
	// ErrNoToken: the request carries no token in any configured header.
	ErrNoToken = errors.New("idtoken: no token")
	// ErrInvalid: the token is malformed, expired, of no configured issuer or
	// fails verification.
	ErrInvalid = errors.New("idtoken: invalid token")
	// ErrUnavailable: the token's issuer could not be reached for its keys.
	ErrUnavailable = errors.New("idtoken: issuer unavailable")
)

const DefaultHeader = "Authorization"

// Issuer is one identity provider whose tokens are accepted.
type Issuer struct {
	// Name is how rules and status refer to the issuer.
	Name string `yaml:"name"`
	// Issuer is the `iss` a token must carry; keys are found by discovery.
	Issuer string `yaml:"issuer"`
	// Audience must be among the token's `aud`.
	Audience string `yaml:"audience"`
	// Header holds the token: `Bearer <jwt>` in Authorization (the default),
	// the token itself or `Bearer <jwt>` in any other header.
	Header string `yaml:"header,omitempty"`
}

// Identity is what a verified token says of who sent it.
type Identity struct {
	Issuer        string // the configured name
	Email         string
	EmailVerified bool
	Groups        []string
	Expiry        time.Time
}

// Options are tests' and operators' knobs; zero values are the defaults.
type Options struct {
	Client    *http.Client     // for discovery and keys; default: 10 s timeout
	CacheSize int              // verified tokens remembered; default 4096
	Now       func() time.Time // default time.Now
	// RetryMin and RetryMax bound the wait between discovery attempts of an
	// issuer that could not be reached; defaults 1 s and 1 min.
	RetryMin, RetryMax time.Duration
}

// Verifier is safe for concurrent use.
type Verifier struct {
	issuers []*issuer
	headers []string
	cache   *tokenCache
	client  *http.Client
	now     func() time.Time
	retry   [2]time.Duration
	checks  atomic.Int64
}

type issuer struct {
	Issuer
	mu       sync.Mutex
	verifier *oidc.IDTokenVerifier
	next     time.Time // no discovery before this, after a failure
	wait     time.Duration
}

// New checks the configuration and makes no request: discovery waits for the
// first token of each issuer, so an issuer that cannot be reached never stops
// a server from starting.
func New(issuers []Issuer, o Options) (*Verifier, error) {
	v := &Verifier{client: o.Client, now: o.Now, retry: [2]time.Duration{o.RetryMin, o.RetryMax}}
	if v.client == nil {
		v.client = &http.Client{Timeout: 10 * time.Second}
	}
	if v.now == nil {
		v.now = time.Now
	}
	if v.retry[0] <= 0 {
		v.retry[0] = time.Second
	}
	if v.retry[1] < v.retry[0] {
		v.retry[1] = max(time.Minute, v.retry[0])
	}
	size := o.CacheSize
	if size <= 0 {
		size = 4096
	}
	v.cache = newTokenCache(size)
	names, urls, headers := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i, c := range issuers {
		if c.Name == "" || names[c.Name] {
			return nil, fmt.Errorf("issuers[%d]: a name is required and unique", i)
		}
		u, err := url.Parse(c.Issuer)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("issuers[%d]: issuer must be an http(s) URL", i)
		}
		if urls[c.Issuer] {
			return nil, fmt.Errorf("issuers[%d]: issuer %s is configured twice", i, c.Issuer)
		}
		if c.Audience == "" {
			return nil, fmt.Errorf("issuers[%d]: audience is required", i)
		}
		if c.Header == "" {
			c.Header = DefaultHeader
		}
		if !validHeaderName(c.Header) {
			return nil, fmt.Errorf("issuers[%d]: invalid header name", i)
		}
		c.Header = textproto.CanonicalMIMEHeaderKey(c.Header)
		names[c.Name], urls[c.Issuer] = true, true
		if !headers[c.Header] {
			headers[c.Header] = true
			v.headers = append(v.headers, c.Header)
		}
		v.issuers = append(v.issuers, &issuer{Issuer: c})
	}
	return v, nil
}

func validHeaderName(s string) bool {
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return s != ""
}

// Checks counts signature checks, for tests and metrics.
func (v *Verifier) Checks() int64 { return v.checks.Load() }

// Identify finds the token in the first configured header that holds one,
// picks the issuer by the token's own `iss` among the issuers reading that
// header, and verifies it with that issuer's keys only.
func (v *Verifier) Identify(ctx context.Context, h http.Header) (*Identity, error) {
	header, value := "", ""
	for _, name := range v.headers {
		if value = h.Get(name); value != "" {
			header = name
			break
		}
	}
	if header == "" {
		return nil, ErrNoToken
	}
	raw, ok := tokenOf(header, value)
	if !ok {
		return nil, fmt.Errorf("%w: not a bearer token", ErrInvalid)
	}
	key := sha256.Sum256([]byte(header + "\x00" + raw))
	now := v.now()
	if id := v.cache.get(key, now); id != nil {
		return id, nil
	}
	iss, ok := unverifiedIssuer(raw)
	if !ok {
		return nil, fmt.Errorf("%w: malformed", ErrInvalid)
	}
	var is *issuer
	for _, candidate := range v.issuers {
		if candidate.Issuer.Issuer == iss && candidate.Header == header {
			is = candidate
			break
		}
	}
	if is == nil {
		return nil, fmt.Errorf("%w: of no configured issuer", ErrInvalid)
	}
	verifier, err := v.discover(ctx, is)
	if err != nil {
		return nil, err
	}
	// go-oidc flattens its key set's error into text; the key set marks a
	// failure to obtain keys here instead.
	var unavailable atomic.Bool
	token, err := verifier.Verify(context.WithValue(ctx, unavailableKey{}, &unavailable), raw)
	if err != nil {
		if unavailable.Load() {
			return nil, fmt.Errorf("%w: %s: %v", ErrUnavailable, is.Name, err)
		}
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	var claims struct {
		Email         string `json:"email"`
		EmailVerified any    `json:"email_verified"`
		Groups        any    `json:"groups"`
	}
	if err := token.Claims(&claims); err != nil {
		return nil, fmt.Errorf("%w: claims: %v", ErrInvalid, err)
	}
	id := &Identity{Issuer: is.Name, Email: claims.Email, EmailVerified: claims.EmailVerified == true, Expiry: token.Expiry}
	if groups, ok := claims.Groups.([]any); ok {
		for _, g := range groups {
			if s, ok := g.(string); ok {
				id.Groups = append(id.Groups, s)
			}
		}
	}
	v.cache.put(key, id)
	return id, nil
}

func tokenOf(header, value string) (string, bool) {
	scheme, rest, found := strings.Cut(value, " ")
	if found && strings.EqualFold(scheme, "Bearer") {
		value = strings.TrimSpace(rest)
	} else if header == DefaultHeader {
		return "", false
	}
	return value, value != "" && strings.Count(value, ".") == 2
}

// unverifiedIssuer reads `iss` only to choose whose keys verify the token.
func unverifiedIssuer(raw string) (string, bool) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}
	var claims struct {
		Issuer string `json:"iss"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Issuer == "" {
		return "", false
	}
	return claims.Issuer, true
}

// discover runs discovery once per issuer, on demand. After a failure it
// answers ErrUnavailable at once until the next attempt is due, waiting a
// little longer each time, so an issuer that is down costs one request per
// interval rather than one per request.
func (v *Verifier) discover(ctx context.Context, is *issuer) (*oidc.IDTokenVerifier, error) {
	is.mu.Lock()
	defer is.mu.Unlock()
	if is.verifier != nil {
		return is.verifier, nil
	}
	now := v.now()
	if now.Before(is.next) {
		return nil, fmt.Errorf("%w: %s", ErrUnavailable, is.Name)
	}
	verifier, err := v.provider(ctx, is)
	if err != nil {
		if ctx.Err() != nil {
			// The asker left; that says nothing of the issuer.
			return nil, fmt.Errorf("%w: %s: %v", ErrUnavailable, is.Name, err)
		}
		if is.wait == 0 {
			is.wait = v.retry[0]
		} else {
			is.wait = min(2*is.wait, v.retry[1])
		}
		is.next = now.Add(is.wait)
		return nil, fmt.Errorf("%w: %s: %v", ErrUnavailable, is.Name, err)
	}
	is.verifier, is.wait, is.next = verifier, 0, time.Time{}
	return verifier, nil
}

var signingAlgs = map[string]bool{
	oidc.RS256: true, oidc.RS384: true, oidc.RS512: true,
	oidc.ES256: true, oidc.ES384: true, oidc.ES512: true,
	oidc.PS256: true, oidc.PS384: true, oidc.PS512: true,
	oidc.EdDSA: true,
}

func (v *Verifier) provider(ctx context.Context, is *issuer) (*oidc.IDTokenVerifier, error) {
	// The client context carries only the HTTP client; a request's
	// cancellation must not cut a discovery other requests wait on.
	clientCtx := oidc.ClientContext(context.Background(), v.client)
	discoverCtx, cancel := context.WithTimeout(clientCtx, 10*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	p, err := oidc.NewProvider(discoverCtx, is.Issuer.Issuer)
	if err != nil {
		return nil, err
	}
	var meta struct {
		JWKS string   `json:"jwks_uri"`
		Algs []string `json:"id_token_signing_alg_values_supported"`
	}
	if err := p.Claims(&meta); err != nil || meta.JWKS == "" {
		return nil, errors.New("discovery document has no jwks_uri")
	}
	var algs []string
	for _, a := range meta.Algs {
		if signingAlgs[a] {
			algs = append(algs, a)
		}
	}
	keys := &keySet{remote: oidc.NewRemoteKeySet(clientCtx, meta.JWKS), checks: &v.checks}
	return oidc.NewVerifier(is.Issuer.Issuer, keys, &oidc.Config{ClientID: is.Audience, SupportedSigningAlgs: algs, Now: v.now}), nil
}

// keySet is go-oidc's remote key set, which keeps the keys and fetches them
// again when a token names one it does not hold. It tells keys that could
// not be fetched (ErrUnavailable) from a signature no key verifies.
type keySet struct {
	remote *oidc.RemoteKeySet
	checks *atomic.Int64
}

// noKeyVerifies is go-oidc's own message for a token none of the freshly
// fetched keys verifies; any other failure of the remote set is a failure to
// obtain keys. The tests pin this against the version in go.mod.
const noKeyVerifies = "failed to verify id token signature"

type unavailableKey struct{}

func (k *keySet) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	k.checks.Add(1)
	payload, err := k.remote.VerifySignature(ctx, jwt)
	if err != nil && err.Error() != noKeyVerifies {
		if flag, ok := ctx.Value(unavailableKey{}).(*atomic.Bool); ok {
			flag.Store(true)
		}
	}
	return payload, err
}

// tokenCache remembers verified tokens by digest until they expire. It is a
// bounded LRU; the token itself is not kept.
type tokenCache struct {
	mu    sync.Mutex
	size  int
	order *list.List
	items map[[32]byte]*list.Element
}

type cached struct {
	key [32]byte
	id  *Identity
}

func newTokenCache(size int) *tokenCache {
	return &tokenCache{size: size, order: list.New(), items: map[[32]byte]*list.Element{}}
}

func (c *tokenCache) get(key [32]byte, now time.Time) *Identity {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[key]
	if !ok {
		return nil
	}
	id := e.Value.(*cached).id
	if !now.Before(id.Expiry) {
		c.order.Remove(e)
		delete(c.items, key)
		return nil
	}
	c.order.MoveToFront(e)
	return id
}

func (c *tokenCache) put(key [32]byte, id *Identity) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[key]; ok {
		e.Value.(*cached).id = id
		c.order.MoveToFront(e)
		return
	}
	c.items[key] = c.order.PushFront(&cached{key, id})
	for c.order.Len() > c.size {
		last := c.order.Back()
		c.order.Remove(last)
		delete(c.items, last.Value.(*cached).key)
	}
}
