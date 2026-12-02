package idtoken

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lesomnus/page/internal/idtoken/idtokentest"
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func bearer(raw string) http.Header { return http.Header{"Authorization": {"Bearer " + raw}} }

func newVerifier(t *testing.T, c *clock, issuers ...Issuer) *Verifier {
	t.Helper()
	v, err := New(issuers, Options{Now: c.Now, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestIdentify(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	other := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"}, Issuer{Name: "guests", Issuer: other.URL(), Audience: "gateway"})
	if is.Requests() != 0 {
		t.Fatal("New made a request")
	}

	id, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), nil))))
	if err != nil {
		t.Fatal(err)
	}
	if id.Issuer != "staff" || id.Email != "alice@example.com" || !id.EmailVerified || len(id.Groups) != 2 || id.Groups[0] != "ops" {
		t.Fatalf("identity %+v", id)
	}
	id, err = v.Identify(ctx, bearer(other.Sign(other.Claims(c.Now(), map[string]any{"groups": nil}))))
	if err != nil || id.Issuer != "guests" || id.Groups != nil {
		t.Fatalf("second issuer: %+v %v", id, err)
	}

	stranger := idtokentest.New(t)
	strangerKey, _ := stranger.Key()
	otherKey, _ := other.Key()
	for name, tc := range map[string]struct {
		header http.Header
		want   error
	}{
		"no token":            {http.Header{}, ErrNoToken},
		"not bearer":          {http.Header{"Authorization": {"Basic YWxpY2U6cHc="}}, ErrInvalid},
		"not a jwt":           {bearer("abc"), ErrInvalid},
		"wrong iss":           {bearer(stranger.Sign(stranger.Claims(c.Now(), nil))), ErrInvalid},
		"iss of another":      {bearer(is.Sign(is.Claims(c.Now(), map[string]any{"iss": other.URL()}))), ErrInvalid},
		"wrong aud":           {bearer(is.Sign(is.Claims(c.Now(), map[string]any{"aud": "elsewhere"}))), ErrInvalid},
		"expired":             {bearer(is.Sign(is.Claims(c.Now(), map[string]any{"exp": c.Now().Add(-time.Minute).Unix()}))), ErrInvalid},
		"bad signature":       {bearer(is.SignWith(strangerKey, "k1", is.Claims(c.Now(), nil))), ErrInvalid},
		"no exp":              {bearer(is.Sign(is.Claims(c.Now(), map[string]any{"exp": nil}))), ErrInvalid},
		"signed by other key": {bearer(is.SignWith(otherKey, "k1", is.Claims(c.Now(), nil))), ErrInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := v.Identify(ctx, tc.header); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestEmailVerifiedMustBeTrue(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	for _, value := range []any{nil, false, "true"} {
		id, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), map[string]any{"email_verified": value}))))
		if err != nil || id.EmailVerified {
			t.Fatalf("email_verified %v: %+v %v", value, id, err)
		}
	}
}

func TestOtherHeader(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway", Header: "x-id-token"})
	raw := is.Sign(is.Claims(c.Now(), nil))
	for _, value := range []string{raw, "Bearer " + raw} {
		if _, err := v.Identify(ctx, http.Header{"X-Id-Token": {value}}); err != nil {
			t.Fatalf("%q: %v", value[:6], err)
		}
	}
	// The issuer reads its own header only.
	if _, err := v.Identify(ctx, bearer(raw)); !errors.Is(err, ErrNoToken) {
		t.Fatalf("token in Authorization: %v", err)
	}
}

func TestKeysRotate(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	if _, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), nil)))); err != nil {
		t.Fatal(err)
	}
	is.Rotate("k2")
	// Within the interval of the last fetch, the answer is from what is held.
	if _, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), map[string]any{"sub": "early"})))); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown kid within the interval: %v", err)
	}
	c.Add(31 * time.Second)
	reads := is.KeyRequests()
	if _, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), nil)))); err != nil {
		t.Fatalf("first token of a rotated key: %v", err)
	}
	if is.KeyRequests() != reads+1 {
		t.Fatalf("rotation fetched %d times", is.KeyRequests()-reads)
	}
}

func otherKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestUnknownKidFloodFetchesOnce(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	if _, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), nil)))); err != nil {
		t.Fatal(err)
	}
	c.Add(31 * time.Second)
	reads := is.KeyRequests()
	forged := otherKey(t)
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			raw := is.SignWith(forged, "unknown", is.Claims(c.Now(), map[string]any{"sub": i}))
			if _, err := v.Identify(ctx, bearer(raw)); !errors.Is(err, ErrInvalid) || errors.Is(err, ErrUnavailable) {
				t.Errorf("forged token: %v", err)
			}
		})
	}
	wg.Wait()
	for i := range 20 {
		raw := is.SignWith(forged, "unknown-"+string(rune('a'+i)), is.Claims(c.Now(), nil))
		if _, err := v.Identify(ctx, bearer(raw)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("forged token: %v", err)
		}
	}
	if got := is.KeyRequests() - reads; got != 1 {
		t.Fatalf("a flood of unknown kids fetched the keys %d times in one interval", got)
	}
}

func TestKnownKidBadSignatureFetchesNothing(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	if _, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), nil)))); err != nil {
		t.Fatal(err)
	}
	c.Add(time.Minute)
	reads := is.KeyRequests()
	forged := otherKey(t)
	for i := range 20 {
		if _, err := v.Identify(ctx, bearer(is.SignWith(forged, "k1", is.Claims(c.Now(), map[string]any{"sub": i})))); !errors.Is(err, ErrInvalid) {
			t.Fatalf("bad signature: %v", err)
		}
	}
	if got := is.KeyRequests() - reads; got != 0 {
		t.Fatalf("bad signatures of a held kid fetched the keys %d times", got)
	}
}

func TestOldKeysAreRefreshedInTheBackground(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	if _, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), nil)))); err != nil {
		t.Fatal(err)
	}
	reads := is.KeyRequests()
	c.Add(61 * time.Minute)
	if _, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), nil)))); err != nil {
		t.Fatalf("held key past its age: %v", err)
	}
	eventually(t, func() bool { return is.KeyRequests() == reads+1 })
}

func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	for range 200 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}

func TestIssuerDownAtStartComesBack(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	is.SetDown(true)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	v.Start() // does not block
	eventually(t, func() bool {
		v.issuers[0].mu.Lock()
		defer v.issuers[0].mu.Unlock()
		return !v.issuers[0].triedAt.IsZero() && v.issuers[0].discovering == nil
	})
	asked := is.Requests()
	if asked == 0 {
		t.Fatal("Start asked nothing")
	}
	raw := is.Sign(is.Claims(c.Now(), nil))
	// Until the retry interval has passed, an issuer that is down is not asked again.
	if _, err := v.Identify(ctx, bearer(raw)); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalid) || is.Requests() != asked {
		t.Fatalf("within the interval: %v, %d requests", err, is.Requests()-asked)
	}
	is.SetDown(false)
	c.Add(31 * time.Second)
	if _, err := v.Identify(ctx, bearer(raw)); err != nil {
		t.Fatalf("issuer back: %v", err)
	}
}

func TestStartAsksForKeysAhead(t *testing.T) {
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	v.Start()
	eventually(t, func() bool { return is.KeyRequests() == 1 })
	reads := is.Requests()
	if _, err := v.Identify(context.Background(), bearer(is.Sign(is.Claims(c.Now(), nil)))); err != nil {
		t.Fatal(err)
	}
	if is.Requests() != reads {
		t.Fatal("the first token waited for a request")
	}
}

func TestKeysUnreachableIsUnavailable(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	if _, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), nil)))); err != nil {
		t.Fatal(err)
	}
	is.SetDown(true)
	// Keys already held still verify.
	if _, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), map[string]any{"sub": "u2"})))); err != nil {
		t.Fatalf("held key while the issuer is down: %v", err)
	}
	// A key it does not hold cannot be had: the issuer is unavailable, not
	// the token invalid.
	is.Rotate("k2")
	c.Add(31 * time.Second)
	_, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), nil))))
	if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown key while keys are unreachable: %v", err)
	}
}

func TestKeysNeverHadIsUnavailable(t *testing.T) {
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	// Discovery answers; the key set does not.
	keys := &keySet{url: is.URL() + "/missing", client: http.DefaultClient, now: c.Now, interval: 30 * time.Second, maxAge: time.Hour, checks: &v.checks}
	o := &outcome{}
	_, err := keys.VerifySignature(context.WithValue(context.Background(), outcomeKey{}, o), is.Sign(is.Claims(c.Now(), nil)))
	if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalid) || o.err != err {
		t.Fatalf("keys never had: %v", err)
	}
}

type records struct {
	mu      sync.Mutex
	refused []int64
}

func (r *records) Enabled(context.Context, slog.Level) bool { return true }
func (r *records) Handle(_ context.Context, rec slog.Record) error {
	rec.Attrs(func(a slog.Attr) bool {
		if a.Key == "refused" {
			r.mu.Lock()
			r.refused = append(r.refused, a.Value.Int64())
			r.mu.Unlock()
		}
		return true
	})
	return nil
}
func (r *records) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *records) WithGroup(string) slog.Handler      { return r }

func TestOutageIsLoggedOnceAMinute(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	is.SetDown(true)
	c := &clock{now: time.Now()}
	log := &records{}
	v, err := New([]Issuer{{Name: "staff", Issuer: is.URL(), Audience: "gateway"}}, Options{Now: c.Now, Logger: slog.New(log)})
	if err != nil {
		t.Fatal(err)
	}
	raw := is.Sign(is.Claims(c.Now(), nil))
	for range 10 {
		if _, err := v.Identify(ctx, bearer(raw)); !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
	}
	c.Add(61 * time.Second)
	if _, err := v.Identify(ctx, bearer(raw)); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if len(log.refused) != 2 || log.refused[0] != 1 || log.refused[1] != 10 {
		t.Fatalf("logged %v, want one line, then one a minute later counting 10", log.refused)
	}
}

func TestClockLeeway(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	now := c.Now()
	for name, tc := range map[string]struct {
		claims map[string]any
		ok     bool
	}{
		"expired 20 s ago":      {map[string]any{"exp": now.Add(-20 * time.Second).Unix()}, true},
		"expired 40 s ago":      {map[string]any{"exp": now.Add(-40 * time.Second).Unix()}, false},
		"valid in 20 s (nbf)":   {map[string]any{"nbf": now.Add(20 * time.Second).Unix()}, true},
		"valid in 40 s (nbf)":   {map[string]any{"nbf": now.Add(40 * time.Second).Unix()}, false},
		"valid since 1 h (nbf)": {map[string]any{"nbf": now.Add(-time.Hour).Unix()}, true},
	} {
		_, err := v.Identify(ctx, bearer(is.Sign(is.Claims(now, tc.claims))))
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestVerifiedTokensAreRemembered(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	raw := is.Sign(is.Claims(c.Now(), map[string]any{"exp": c.Now().Add(time.Minute).Unix()}))
	if _, err := v.Identify(ctx, bearer(raw)); err != nil {
		t.Fatal(err)
	}
	checks := v.Checks()
	if checks == 0 {
		t.Fatal("no signature check counted")
	}
	for range 5 {
		if _, err := v.Identify(ctx, bearer(raw)); err != nil {
			t.Fatal(err)
		}
	}
	if v.Checks() != checks {
		t.Fatalf("a remembered token was checked again: %d checks", v.Checks()-checks)
	}
	c.Add(2 * time.Minute)
	if _, err := v.Identify(ctx, bearer(raw)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expired token served from memory: %v", err)
	}
	if v.Checks() == checks {
		t.Fatal("an expired token was not checked again")
	}
}

func TestIdentities(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	for _, tc := range []struct {
		name  string
		value any
		want  []string
	}{
		{"a list of strings", []string{"github:12345", "oidc:https://idp.example.com:u1"}, []string{"github:12345", "oidc:https://idp.example.com:u1"}},
		{"absent", nil, nil},
		{"a string", "github:12345", nil},
		{"a list with other than strings", []any{"github:12345", 12345}, nil},
		{"an object", map[string]any{"github": "12345"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), map[string]any{"identities": tc.value}))))
			if err != nil || !reflect.DeepEqual(id.Identities, tc.want) {
				t.Fatalf("identities %v: %+v %v", tc.value, id, err)
			}
		})
	}
}

// The verified-token cache keeps what was read of the token, identities
// included, and the second request costs no signature check.
func TestRememberedTokenKeepsIdentities(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	raw := is.Sign(is.Claims(c.Now(), map[string]any{"identities": []string{"github:12345"}}))
	if id, err := v.Identify(ctx, bearer(raw)); err != nil || !reflect.DeepEqual(id.Identities, []string{"github:12345"}) {
		t.Fatalf("first: %+v %v", id, err)
	}
	checks := v.Checks()
	id, err := v.Identify(ctx, bearer(raw))
	if err != nil || !reflect.DeepEqual(id.Identities, []string{"github:12345"}) {
		t.Fatalf("remembered: %+v %v", id, err)
	}
	if v.Checks() != checks {
		t.Fatal("a remembered token was checked again")
	}
}

func TestTokenCacheIsBounded(t *testing.T) {
	c := newTokenCache(2)
	now := time.Now()
	for i := range 3 {
		c.put([32]byte{byte(i)}, &Identity{Expiry: now.Add(time.Hour)})
	}
	if c.order.Len() != 2 || c.get([32]byte{0}, now) != nil || c.get([32]byte{2}, now) == nil {
		t.Fatal("cache not bounded to its size, oldest first")
	}
}

func TestConfiguration(t *testing.T) {
	for name, issuers := range map[string][]Issuer{
		"no name":          {{Issuer: "https://sso.example.com", Audience: "a"}},
		"duplicate name":   {{Name: "a", Issuer: "https://sso.example.com", Audience: "a"}, {Name: "a", Issuer: "https://sso.example.io", Audience: "a"}},
		"duplicate issuer": {{Name: "a", Issuer: "https://sso.example.com", Audience: "a"}, {Name: "b", Issuer: "https://sso.example.com", Audience: "a"}},
		"not a URL":        {{Name: "a", Issuer: "sso.example.com", Audience: "a"}},
		"no audience":      {{Name: "a", Issuer: "https://sso.example.com"}},
		"bad header":       {{Name: "a", Issuer: "https://sso.example.com", Audience: "a", Header: "X Id"}},
	} {
		if _, err := New(issuers, Options{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// An issuer whose public name the server cannot reach, and whose keys the
// deployment names: the test issuer's key endpoint.
const unreachable = "https://guests.example.invalid"

func byJWKS(is *idtokentest.Issuer) Issuer {
	return Issuer{Name: "guests", Issuer: unreachable, Audience: "gateway", JWKS: is.URL() + "/keys"}
}

func TestJWKSMakesNoDiscovery(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, byJWKS(is))
	id, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), map[string]any{"iss": unreachable}))))
	if err != nil || id.Issuer != "guests" || id.Email != "alice@example.com" {
		t.Fatalf("token verified by the named keys: %+v %v", id, err)
	}
	if is.KeyRequests() != 1 || is.Requests() != is.KeyRequests() {
		t.Fatalf("requests %d, of which keys %d: a discovery was made", is.Requests(), is.KeyRequests())
	}
	// iss is still compared with the configured issuer exactly.
	for _, iss := range []string{is.URL(), unreachable + "/", "http://guests.example.invalid"} {
		if _, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), map[string]any{"iss": iss})))); !errors.Is(err, ErrInvalid) {
			t.Fatalf("iss %q: %v", iss, err)
		}
	}
}

func TestJWKSKeysRotateAndAreFetchedAtMostOnceAnInterval(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, byJWKS(is))
	claims := func(extra map[string]any) map[string]any {
		if extra == nil {
			extra = map[string]any{}
		}
		extra["iss"] = unreachable
		return is.Claims(c.Now(), extra)
	}
	if _, err := v.Identify(ctx, bearer(is.Sign(claims(nil)))); err != nil {
		t.Fatal(err)
	}
	is.Rotate("k2")
	if _, err := v.Identify(ctx, bearer(is.Sign(claims(map[string]any{"sub": "early"})))); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown kid within the interval: %v", err)
	}
	c.Add(31 * time.Second)
	reads := is.KeyRequests()
	if _, err := v.Identify(ctx, bearer(is.Sign(claims(nil)))); err != nil {
		t.Fatalf("first token of a rotated key: %v", err)
	}
	if is.KeyRequests() != reads+1 {
		t.Fatalf("rotation fetched %d times", is.KeyRequests()-reads)
	}
	c.Add(31 * time.Second)
	reads = is.KeyRequests()
	forged := otherKey(t)
	for i := range 20 {
		raw := is.SignWith(forged, "unknown-"+string(rune('a'+i)), claims(nil))
		if _, err := v.Identify(ctx, bearer(raw)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("forged token: %v", err)
		}
	}
	if got := is.KeyRequests() - reads; got != 1 {
		t.Fatalf("unknown kids fetched the keys %d times in one interval", got)
	}
	if is.Requests() != is.KeyRequests() {
		t.Fatal("a discovery was made")
	}
}

func TestJWKSMustBeAnHTTPURL(t *testing.T) {
	for _, jwks := range []string{"issuer.internal:4444/keys", "ftp://issuer.internal/keys", "http:///keys"} {
		_, err := New([]Issuer{{Name: "guests", Issuer: unreachable, Audience: "gateway", JWKS: jwks}}, Options{})
		if err == nil || !strings.Contains(err.Error(), "jwks") {
			t.Errorf("%q: %v", jwks, err)
		}
	}
	if _, err := New([]Issuer{{Name: "guests", Issuer: unreachable, Audience: "gateway", JWKS: "http://issuer.internal:4444/.well-known/jwks.json"}}, Options{}); err != nil {
		t.Fatal(err)
	}
}
