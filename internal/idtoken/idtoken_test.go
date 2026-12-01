package idtoken

import (
	"context"
	"errors"
	"net/http"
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
	v, err := New(issuers, Options{Now: c.Now, RetryMin: time.Second, RetryMax: 4 * time.Second})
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
	if _, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), nil)))); err != nil {
		t.Fatalf("token of a rotated key: %v", err)
	}
}

func TestIssuerDownAtStartComesBack(t *testing.T) {
	ctx := context.Background()
	is := idtokentest.New(t)
	is.SetDown(true)
	c := &clock{now: time.Now()}
	v := newVerifier(t, c, Issuer{Name: "staff", Issuer: is.URL(), Audience: "gateway"})
	raw := is.Sign(is.Claims(c.Now(), nil))
	if _, err := v.Identify(ctx, bearer(raw)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("issuer down: %v", err)
	}
	asked := is.Requests()
	// Until the next attempt is due, an issuer that is down is not asked again.
	if _, err := v.Identify(ctx, bearer(raw)); !errors.Is(err, ErrUnavailable) || is.Requests() != asked {
		t.Fatalf("asked again at once: %v, %d requests", err, is.Requests()-asked)
	}
	is.SetDown(false)
	c.Add(2 * time.Second)
	if _, err := v.Identify(ctx, bearer(raw)); err != nil {
		t.Fatalf("issuer back: %v", err)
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
	// A key it does not hold cannot be fetched: the issuer is unavailable,
	// not the token invalid.
	is.Rotate("k2")
	if _, err := v.Identify(ctx, bearer(is.Sign(is.Claims(c.Now(), nil)))); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unknown key while keys are unreachable: %v", err)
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
