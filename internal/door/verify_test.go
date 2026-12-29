package door

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/lesomnus/page/internal/door/doortest"
)

var target = Binding{Audience: "page-app", TenantID: doortest.Tenant, Host: "app.example.com", Method: "GET"}

func testVerifier(t *testing.T, h http.HandlerFunc) *Verifier {
	t.Helper()
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	v, err := New(doortest.Issuer, server.URL+"/keys")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSignedRequest(t *testing.T) {
	key := doortest.New(t)
	var reads atomic.Int64
	v := testVerifier(t, func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		if r.Method != "GET" || r.URL.RequestURI() != "/keys" || r.Header.Get(Header) != "" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected request to the key endpoint")
		}
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{key.Public}})
	})
	now := time.Unix(1800000000, 0)
	v.now = func() time.Time { return now }
	token := func(extra map[string]any) string {
		c := doortest.Claims(now)
		for k, x := range extra {
			c[k] = x
		}
		return key.Sign(t, c)
	}
	raw := token(map[string]any{"email": "admin@office.example", "email_verified": true,
		"groups": []string{"ops"}, "identities": []string{"github:100", "provider:one:two"}})
	id, err := v.Verify(t.Context(), raw, target)
	if err != nil || id.Subject != doortest.Subject || id.Email != "admin@office.example" ||
		!slices.Equal(id.Groups, []string{"ops"}) || !slices.Equal(id.Identities, []string{"github:100", "provider:one:two"}) {
		t.Fatalf("verified identity: %v", err)
	}
	for _, extra := range []map[string]any{
		{}, {"groups": []string{}, "identities": []string{}}, {"iat": now.Unix() + 5}, {"exp": now.Unix() + 1},
	} {
		if _, err := v.Verify(t.Context(), token(extra), target); err != nil {
			t.Fatalf("valid profile: %v", err)
		}
	}
	reject := func(t *testing.T, raw string, want Binding) {
		t.Helper()
		if id, err := v.Verify(t.Context(), raw, want); err != ErrInvalid || id != nil {
			t.Fatalf("expected a generic refusal, got %v", err)
		}
	}
	for name, fields := range map[string]map[string]any{
		"other issuer":              {"iss": "https://other.example.com"},
		"other audience":            {"aud": "other"},
		"audience array":            {"aud": []string{"page-app"}},
		"another tenant":            {"tenant_id": doortest.Subject},
		"holder alias":              {"sub": "person"},
		"uppercase UUID":            {"sub": strings.ToUpper(doortest.Subject)},
		"empty UUID":                {"sub": "00000000-0000-0000-0000-000000000000"},
		"wrong host":                {"host": "other.example.com"},
		"noncanonical host":         {"host": "APP.example.com"},
		"host with port":            {"host": "app.example.com:443"},
		"wrong method":              {"method": "HEAD"},
		"future":                    {"iat": now.Unix() + 6},
		"expired":                   {"exp": now.Unix()},
		"invalid period":            {"iat": now.Unix() + 1, "exp": now.Unix() + 1},
		"too long":                  {"exp": now.Unix() + 31},
		"fractional time":           {"iat": float64(now.Unix()) + 0.5},
		"unverified":                {"email": "admin@office.example", "email_verified": false},
		"no verification":           {"email": "admin@office.example"},
		"no address":                {"email_verified": true},
		"string instead of boolean": {"email": "admin@office.example", "email_verified": "true"},
		"two addresses":             {"email": "a@b,c@d", "email_verified": true},
		"bad group":                 {"groups": []string{"GROUP"}},
		"partially invalid groups":  {"groups": []any{"ops", false}},
		"absent list value":         {"groups": nil},
		"bad account":               {"identities": []string{"123"}},
		"private extension":         {"extra": "unrequested"},
	} {
		t.Run(name, func(t *testing.T) { reject(t, token(fields), target) })
	}
	for _, field := range []string{"iss", "aud", "sub", "tenant_id", "host", "method", "iat", "exp"} {
		c := doortest.Claims(now)
		delete(c, field)
		reject(t, key.Sign(t, c), target)
	}
	for _, mutate := range []func(*Binding){
		func(b *Binding) { b.Method = "HEAD" }, func(b *Binding) { b.Host = "other.example.com" },
		func(b *Binding) { b.Audience = "other" }, func(b *Binding) { b.TenantID = doortest.Subject },
	} {
		b := target
		mutate(&b)
		reject(t, raw, b)
	}
	body, err := json.Marshal(doortest.Claims(now))
	if err != nil {
		t.Fatal(err)
	}
	header := func() *jose.SignerOptions { return (&jose.SignerOptions{}).WithHeader("kid", key.Public.KeyID) }
	for _, opt := range []*jose.SignerOptions{header().WithType("JWT"), header().WithType(tokenType).WithHeader("jku", "https://other.example.com"), (&jose.SignerOptions{}).WithType(tokenType)} {
		reject(t, key.SignRaw(t, opt, body), target)
	}
	reject(t, doortest.New(t).SignRaw(t, header().WithType(tokenType), body), target)
	dup := append([]byte(`{"aud":"page-app",`), body[1:]...)
	reject(t, key.SignRaw(t, header().WithType(tokenType), dup), target)
	for _, bad := range []string{"", "Bearer " + raw, raw + " ", raw + "," + raw, strings.Repeat("a", maxTokenBytes+1)} {
		reject(t, bad, target)
	}
	if reads.Load() != 1 {
		t.Fatalf("expected one key fetch, got %d", reads.Load())
	}
	now = now.Add(30 * time.Second)
	reject(t, raw, target)
}

func TestRotationAndOutage(t *testing.T) {
	a, b := doortest.New(t), doortest.New(t)
	var round atomic.Int64
	var reads atomic.Int64
	v := testVerifier(t, func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		keys := []jose.JSONWebKey{a.Public}
		switch round.Load() {
		case 1:
			keys = append(keys, b.Public)
		case 2:
			keys = []jose.JSONWebKey{b.Public}
		case 3:
			http.Error(w, "unavailable", 503)
			return
		}
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: keys})
	})
	now := time.Unix(1800000000, 0)
	v.now = func() time.Time { return now }
	accept := func(raw string, want error) {
		t.Helper()
		id, err := v.Verify(t.Context(), raw, target)
		if err != want || (id == nil) != (want != nil) {
			t.Errorf("want %v, got %v", want, err)
		}
	}
	old := a.Sign(t, doortest.Claims(now))
	var group sync.WaitGroup
	for range 12 {
		group.Go(func() { accept(old, nil) })
	}
	group.Wait()
	next := b.Sign(t, doortest.Claims(now))
	round.Store(1)
	accept(next, ErrInvalid)
	if reads.Load() != 1 {
		t.Fatalf("first fetch not shared: %d", reads.Load())
	}
	now = now.Add(retry)
	accept(next, nil)
	accept(old, nil)
	if reads.Load() != 2 {
		t.Fatalf("rotation: %d", reads.Load())
	}
	round.Store(2)
	now = now.Add(keyAge)
	accept(a.Sign(t, doortest.Claims(now)), ErrInvalid)
	accept(b.Sign(t, doortest.Claims(now)), nil)
	round.Store(3)
	now = now.Add(keyAge)
	accept(b.Sign(t, doortest.Claims(now)), ErrUnavailable)
	accept(b.Sign(t, doortest.Claims(now)), ErrUnavailable)
	if reads.Load() != 4 {
		t.Fatalf("outage: %d", reads.Load())
	}
	round.Store(2)
	now = now.Add(retry)
	accept(b.Sign(t, doortest.Claims(now)), nil)
}

func TestJWKSProfile(t *testing.T) {
	key := doortest.New(t)
	b, err := json.Marshal(key.Public)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"kid", "use", "alg", "x", "y", "crv", "kty", "d", "unrelated"} {
		var fields map[string]string
		if err := json.Unmarshal(b, &fields); err != nil {
			t.Fatal(err)
		}
		fields[change] = "unexpected"
		raw, err := json.Marshal(map[string]any{"keys": []any{fields}})
		if err != nil || parseKeys(raw) != nil {
			t.Errorf("accepted invalid %s field", change)
		}
	}
	for _, raw := range []string{`{"keys":[]}`, `{"keys":[` + string(b) + "," + string(b) + "]}", `{"keys":[` + string(b) + `],"keys":[]}`} {
		if parseKeys([]byte(raw)) != nil {
			t.Error("accepted incomplete or repeated keys")
		}
	}
	var followed atomic.Bool
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { followed.Store(true) }))
	defer sink.Close()
	for _, handler := range []http.HandlerFunc{
		func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, sink.URL, 302) },
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat(" ", maxKeyBytes+1)))
		},
		func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"keys":[]}`)) },
	} {
		v := testVerifier(t, handler)
		if _, err := v.Verify(t.Context(), key.Sign(t, doortest.Claims(time.Now())), target); err != ErrUnavailable {
			t.Fatalf("expected unavailable, got %v", err)
		}
	}
	if followed.Load() {
		t.Fatal("key endpoint redirect was followed")
	}
}
