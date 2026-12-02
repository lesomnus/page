// Package idtoken tells who sent a request by an OpenID Connect ID token that
// it verifies itself. go-oidc checks the token and go-jose the signature; this
// package chooses the issuer, keeps each issuer's discovery and keys, and
// remembers verified tokens so that a page's assets do not each cost a
// signature check.
package idtoken

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/textproto"
	"net/url"
	"sort"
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
	// ErrUnavailable: the token's issuer, or its keys, could not be had.
	ErrUnavailable = errors.New("idtoken: issuer unavailable")
)

const (
	DefaultHeader = "Authorization"
	// Leeway is the clock difference allowed on `exp` and `nbf`.
	Leeway = 30 * time.Second
)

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
	// JWKS, when said, is where the issuer's keys are fetched, and no
	// discovery is made: for a server that reaches the issuer's key endpoint
	// on its own network but not the public name in `iss`. Whoever answers at
	// this address decides who is who.
	JWKS string `yaml:"jwks,omitempty"`
}

// Identity is what a verified token says of who sent it.
type Identity struct {
	Issuer        string // the configured name
	Email         string
	EmailVerified bool
	Groups        []string
	// Identities are the person's accounts as the issuer names them, each
	// "<provider>:<subject>": the `identities` claim when it is a list of
	// strings, else none.
	Identities []string
	Expiry     time.Time
}

// Options are tests' and operators' knobs; zero values are the defaults.
type Options struct {
	Client    *http.Client     // for discovery and keys; default: 10 s timeout
	CacheSize int              // verified tokens remembered; default 4096
	Now       func() time.Time // default time.Now
	// Interval is the least time between two discoveries, or two fetches of
	// keys, of one issuer; default 30 s.
	Interval time.Duration
	// KeyMaxAge is the age of held keys after which the next token refreshes
	// them in the background; default 1 h.
	KeyMaxAge time.Duration
	// LogEvery bounds how often an unreachable issuer is logged; default 1 min.
	LogEvery time.Duration
	Logger   *slog.Logger // default slog.Default()
}

// Verifier is safe for concurrent use.
type Verifier struct {
	issuers []*issuer
	headers []string
	cache   *tokenCache
	client  *http.Client
	now     func() time.Time
	o       Options
	checks  atomic.Int64
}

type issuer struct {
	Issuer
	mu          sync.Mutex
	verifier    *oidc.IDTokenVerifier
	triedAt     time.Time // last discovery begun
	lastErr     error     // of the last discovery that failed
	discovering chan struct{}

	logMu    sync.Mutex
	loggedAt time.Time
	refused  int
}

// New checks the configuration and makes no request. Start asks every issuer
// for its discovery and keys in the background; until then, or when that
// fails, the first token of an issuer asks again (no more often than
// Interval), so an issuer that cannot be reached never stops a server.
func New(issuers []Issuer, o Options) (*Verifier, error) {
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 10 * time.Second}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Interval <= 0 {
		o.Interval = 30 * time.Second
	}
	if o.KeyMaxAge <= 0 {
		o.KeyMaxAge = time.Hour
	}
	if o.LogEvery <= 0 {
		o.LogEvery = time.Minute
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.CacheSize <= 0 {
		o.CacheSize = 4096
	}
	v := &Verifier{client: o.Client, now: o.Now, o: o, cache: newTokenCache(o.CacheSize)}
	names, urls, headers := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i, c := range issuers {
		if c.Name == "" || names[c.Name] {
			return nil, fmt.Errorf("issuers[%d]: a name is required and unique", i)
		}
		if !httpURL(c.Issuer) {
			return nil, fmt.Errorf("issuers[%d]: issuer must be an http(s) URL", i)
		}
		if c.JWKS != "" && !httpURL(c.JWKS) {
			return nil, fmt.Errorf("issuers[%d]: jwks must be an http(s) URL", i)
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

func httpURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

func validHeaderName(s string) bool {
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return s != ""
}

// Start asks each issuer for its discovery and keys in the background. It
// neither blocks nor fails.
func (v *Verifier) Start() {
	for _, is := range v.issuers {
		if is.JWKS != "" {
			v.o.Logger.Info("identity provider keys", "issuer", is.Name, "from", is.JWKS)
		} else {
			v.o.Logger.Info("identity provider keys", "issuer", is.Name, "from", "discovery")
		}
		v.discover(context.Background(), is, false)
	}
}

// Checks counts signature checks, for tests and metrics.
func (v *Verifier) Checks() int64 { return v.checks.Load() }

// Identify finds the token in the first configured header that holds one,
// picks the issuer by the token's own `iss` among the issuers reading that
// header, and verifies it with that issuer's keys only.
func (v *Verifier) Identify(ctx context.Context, h http.Header) (*Identity, error) {
	return v.IdentifyAmong(ctx, h, nil)
}

// IdentifyAmong is Identify with only the issuers accept names taken (nil
// takes all). To it the others are not configured: their headers are not read,
// and a token of theirs is ErrInvalid before any key is used or fetched.
func (v *Verifier) IdentifyAmong(ctx context.Context, h http.Header, accept func(name string) bool) (*Identity, error) {
	taken := func(is *issuer) bool { return accept == nil || accept(is.Name) }
	header, value := "", ""
	for _, name := range v.headers {
		read := false
		for _, is := range v.issuers {
			read = read || (is.Header == name && taken(is))
		}
		if !read {
			continue
		}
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
	if id := v.cache.get(key, v.now()); id != nil {
		if accept != nil && !accept(id.Issuer) {
			return nil, fmt.Errorf("%w: of no issuer taken here", ErrInvalid)
		}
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
	if !taken(is) {
		return nil, fmt.Errorf("%w: of no issuer taken here", ErrInvalid)
	}
	id, err := v.identify(ctx, is, raw)
	if errors.Is(err, ErrUnavailable) {
		v.refused(is, err)
	}
	if err != nil {
		return nil, err
	}
	v.cache.put(key, id)
	return id, nil
}

func (v *Verifier) identify(ctx context.Context, is *issuer, raw string) (*Identity, error) {
	verifier, err := v.discover(ctx, is, true)
	if err != nil {
		return nil, err
	}
	var o outcome
	token, err := verifier.Verify(context.WithValue(ctx, outcomeKey{}, &o), raw)
	if err != nil {
		if o.err != nil {
			return nil, o.err // the key set's own verdict, by type
		}
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	var claims struct {
		Email         string           `json:"email"`
		EmailVerified any              `json:"email_verified"`
		Groups        any              `json:"groups"`
		Identities    any              `json:"identities"`
		NotBefore     *json.RawMessage `json:"nbf"`
	}
	if err := token.Claims(&claims); err != nil {
		return nil, fmt.Errorf("%w: claims: %v", ErrInvalid, err)
	}
	now := v.now()
	if token.Expiry.IsZero() || !now.Before(token.Expiry.Add(Leeway)) {
		return nil, fmt.Errorf("%w: expired", ErrInvalid)
	}
	if claims.NotBefore != nil {
		var nbf float64
		if json.Unmarshal(*claims.NotBefore, &nbf) != nil {
			return nil, fmt.Errorf("%w: nbf", ErrInvalid)
		}
		if now.Add(Leeway).Before(time.Unix(int64(nbf), 0)) {
			return nil, fmt.Errorf("%w: not valid yet", ErrInvalid)
		}
	}
	id := &Identity{Issuer: is.Name, Email: claims.Email, EmailVerified: claims.EmailVerified == true, Expiry: token.Expiry}
	if groups, ok := claims.Groups.([]any); ok {
		for _, g := range groups {
			if s, ok := g.(string); ok {
				id.Groups = append(id.Groups, s)
			}
		}
	}
	id.Identities = stringList(claims.Identities)
	return id, nil
}

// stringList is a claim that must be a list of strings: anything else is none.
func stringList(claim any) []string {
	list, ok := claim.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, v := range list {
		s, ok := v.(string)
		if !ok {
			return nil
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// refused logs an issuer that cannot be reached at most once every LogEvery,
// with the number of requests refused since the last line.
func (v *Verifier) refused(is *issuer, err error) {
	is.logMu.Lock()
	is.refused++
	now := v.now()
	if !is.loggedAt.IsZero() && now.Sub(is.loggedAt) < v.o.LogEvery {
		is.logMu.Unlock()
		return
	}
	n := is.refused
	is.loggedAt, is.refused = now, 0
	is.logMu.Unlock()
	v.o.Logger.Warn("identity provider unavailable", "issuer", is.Name, "refused", n, slog.Any("err", err))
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

// discover returns the issuer's verifier once discovery has succeeded. A
// discovery is begun unless one is running or the last began less than
// Interval ago; with wait, the caller waits for the running one.
func (v *Verifier) discover(ctx context.Context, is *issuer, wait bool) (*oidc.IDTokenVerifier, error) {
	is.mu.Lock()
	if is.verifier != nil {
		defer is.mu.Unlock()
		return is.verifier, nil
	}
	ch := is.discovering
	if ch == nil {
		if !is.triedAt.IsZero() && v.now().Sub(is.triedAt) < v.o.Interval {
			err := is.lastErr
			is.mu.Unlock()
			return nil, fmt.Errorf("%w: %s: %v", ErrUnavailable, is.Name, err)
		}
		ch = make(chan struct{})
		is.discovering, is.triedAt = ch, v.now()
		go v.runDiscovery(is, ch)
	}
	is.mu.Unlock()
	if !wait {
		return nil, nil
	}
	select {
	case <-ch:
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %s: %v", ErrUnavailable, is.Name, ctx.Err())
	}
	is.mu.Lock()
	defer is.mu.Unlock()
	if is.verifier == nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrUnavailable, is.Name, is.lastErr)
	}
	return is.verifier, nil
}

func (v *Verifier) runDiscovery(is *issuer, done chan struct{}) {
	verifier, err := v.provider(is)
	is.mu.Lock()
	if err == nil {
		is.verifier, is.lastErr = verifier, nil
	} else {
		is.lastErr = err
	}
	is.discovering = nil
	is.mu.Unlock()
	close(done)
}

var signingAlgs = map[string]bool{
	oidc.RS256: true, oidc.RS384: true, oidc.RS512: true,
	oidc.ES256: true, oidc.ES384: true, oidc.ES512: true,
	oidc.PS256: true, oidc.PS384: true, oidc.PS512: true,
	oidc.EdDSA: true,
}

func (v *Verifier) provider(is *issuer) (*oidc.IDTokenVerifier, error) {
	ctx, cancel := context.WithTimeout(oidc.ClientContext(context.Background(), v.client), 10*time.Second)
	defer cancel()
	if is.JWKS != "" {
		// The deployment says where the keys are: no discovery. iss is still
		// compared with the configured issuer exactly.
		algs := make([]string, 0, len(signingAlgs))
		for a := range signingAlgs {
			algs = append(algs, a)
		}
		sort.Strings(algs)
		return v.verifierOf(ctx, is, is.JWKS, algs), nil
	}
	p, err := oidc.NewProvider(ctx, is.Issuer.Issuer)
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
	return v.verifierOf(ctx, is, meta.JWKS, algs), nil
}

func (v *Verifier) verifierOf(ctx context.Context, is *issuer, jwks string, algs []string) *oidc.IDTokenVerifier {
	keys := &keySet{url: jwks, client: v.client, now: v.now, interval: v.o.Interval, maxAge: v.o.KeyMaxAge, checks: &v.checks}
	// The keys are asked for with the discovery; their failure is not
	// discovery's: the first token asks again after Interval.
	keys.fetch(ctx, true)
	// exp and nbf are checked here, with Leeway; go-oidc's own check has
	// none on exp and five minutes on nbf.
	return oidc.NewVerifier(is.Issuer.Issuer, keys, &oidc.Config{ClientID: is.Audience, SupportedSigningAlgs: algs, SkipExpiryCheck: true})
}

// tokenCache remembers verified tokens by digest until they expire (with
// Leeway). It is a bounded LRU; the token itself is not kept.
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
	if !now.Before(id.Expiry.Add(Leeway)) {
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
