package serving

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/lesomnus/page/internal/deploy"
	"github.com/lesomnus/page/internal/door"
	"github.com/lesomnus/page/internal/door/doortest"
	"github.com/lesomnus/page/internal/idtoken/idtokentest"
	"github.com/lesomnus/page/internal/storage"
)

func doorAccess(t *testing.T) (Access, *idtokentest.Issuer, *idtokentest.Issuer) {
	t.Helper()
	staff, guests := idtokentest.New(t), idtokentest.New(t)
	base := issuerOf("staff", staff, deploy.Rule{Email: "*@example.com"})
	base.On = []string{"base"}
	external := issuerOf("guests", guests)
	external.On = []string{"hosts"}
	external.Header = "X-Guest-ID"
	return Access{Issuers: []AccessIssuer{base, external}, Door: &DoorAccess{
		Issuer: doortest.Issuer, JWKS: doortest.Issuer + "/keys",
		Sites: []DoorSite{{Site: "app", Host: "app.example.com", Audience: "page-app", TenantID: doortest.Tenant, PolicyIssuer: "staff"}},
	}}, staff, guests
}

func TestDoorOnOneBaseSite(t *testing.T) {
	c := deploy.New(storage.NewMemory())
	token := deploy.AliasToken("branch", "demo")
	app := publish(t, c, "app", "first", map[string]string{"index.html": "app", "pages.json": askedPublic})
	preview := publish(t, c, "app", "next", map[string]string{"index.html": "preview"})
	save(t, c, app, map[string]deploy.Alias{token: {Kind: "branch", Name: "demo", Revision: "next", Release: preview.ID}})
	declare(t, c, "app", &deploy.Access{Inherit: false, Allow: []deploy.Rule{
		{Group: "ops", Issuer: "staff"}, {Account: "github:123", Issuer: "staff"},
		{Email: "alice@example.com"}, {Group: "guests", Issuer: "guests"},
	}})
	claimHosts(t, c, "app", deploy.HostClaim{Host: "report.example.io", Since: claimedAt})
	for _, name := range []string{"second", "closed", "public"} {
		save(t, c, publish(t, c, name, "first", map[string]string{"index.html": name}), nil)
	}
	access, staff, guests := doorAccess(t)
	access.Public = []string{"public"}
	second := DoorSite{Site: "second", Host: "second.example.com", Audience: "page-second", TenantID: doortest.Subject, PolicyIssuer: "staff"}
	access.Door.Sites = append(access.Door.Sites, second)
	key := doortest.New(t)
	var reads atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{key.Public}})
	}))
	t.Cleanup(s.Close)
	access.Door.JWKS = s.URL + "/keys"
	h := hostsHandler(t, c, Config{Access: access})
	taken := h.TakenHosts()
	now := time.Now()
	proof := func(extra map[string]any) string {
		claims := doortest.Claims(now)
		for k, v := range extra {
			claims[k] = v
		}
		return key.Sign(t, claims)
	}
	em := map[string]any{"email": "alice@example.com", "email_verified": true}
	signed := proof(em)
	byKey := map[string]string{door.Header: signed}
	byBrowser := bearer(staff.Sign(staff.Claims(now, nil)))
	byGuest := map[string]string{"X-Guest-ID": guests.Sign(guests.Claims(now, nil))}
	host := "app.example.com"
	check := func(handler http.Handler, method, host string, headers map[string]string, want int) {
		t.Helper()
		w := request(handler, method, host, "/", headers)
		if w.Code != want {
			t.Fatalf("%s %s: want %d, got %d", method, host, want, w.Code)
		}
		if want == 200 && host != "public.example.com" && !strings.HasPrefix(w.Header().Get("Cache-Control"), "private") {
			t.Error("protected response is cacheable by shared caches")
		}
		if want != 200 && (w.Header().Get("Cache-Control") != "no-store" || (w.Header().Get("WWW-Authenticate") == "Bearer") != (want == 401)) {
			t.Error("unexpected challenge or cache policy")
		}
		if w.Header().Get(door.Header) != "" || w.Header().Get("Authorization") != "" || strings.Contains(w.Body.String(), signed) || strings.Contains(w.Body.String(), "alice@example.com") {
			t.Error("response disclosed a credential or identity")
		}
	}
	check(h, "GET", host, nil, 401)
	check(h, "GET", host, byBrowser, 200)
	check(taken, "GET", "report.example.io", byGuest, 200)
	check(h, "GET", "closed.example.com", byKey, 401)
	check(h, "GET", deploy.Host("example.com", "flat", "app", token), byKey, 401)
	check(taken, "GET", "report.example.io", byKey, 401)
	check(h, "GET", "public.example.com", nil, 200)
	check(h, "GET", host, map[string]string{door.Header: signed, "Authorization": byBrowser["Authorization"]}, 401)
	check(h, "GET", host, map[string]string{door.Header: signed, "X-Guest-ID": byGuest["X-Guest-ID"]}, 401)
	check(h, "GET", host, map[string]string{door.Header: "", "Authorization": byBrowser["Authorization"]}, 401)
	r := httptest.NewRequest("GET", "http://"+host+"/", nil)
	r.Header.Add(door.Header, signed)
	r.Header.Add(door.Header, signed)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 || reads.Load() != 0 {
		t.Fatalf("duplicate or out-of-scope credentials reached Door: %d, %d", w.Code, reads.Load())
	}

	check(h, "GET", "APP.Example.com.:443", byKey, 200)
	check(h, "GET", host, map[string]string{door.Header: proof(map[string]any{"groups": []string{"ops"}})}, 200)
	check(h, "GET", host, map[string]string{door.Header: proof(map[string]any{"identities": []string{"github:123"}})}, 200)
	check(h, "GET", host, map[string]string{door.Header: proof(map[string]any{"groups": []string{"guests"}})}, 403)
	check(h, "GET", host, map[string]string{door.Header: proof(nil)}, 403)
	// The common staff allow is absent at app and inherited at second.
	check(h, "GET", host, map[string]string{door.Header: proof(map[string]any{"email": "member@example.com", "email_verified": true})}, 403)
	check(h, "GET", second.Host, byKey, 401)
	other := map[string]any{"host": second.Host, "aud": second.Audience, "email": "member@example.com", "email_verified": true}
	check(h, "GET", second.Host, map[string]string{door.Header: proof(other)}, 401)
	other["tenant_id"] = second.TenantID
	check(h, "GET", second.Host, map[string]string{door.Header: proof(other)}, 200)
	check(h, "HEAD", host, byKey, 401)
	check(h, "HEAD", host, map[string]string{door.Header: proof(map[string]any{"method": "HEAD", "groups": []string{"ops"}})}, 200)
	if reads.Load() != 1 {
		t.Fatalf("got %d key reads", reads.Load())
	}

	// A changed site decision is applied even with a warm key set.
	declare(t, c, "app", &deploy.Access{Inherit: false})
	if err := h.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(h, "GET", host, byKey, 403)
	check(h, "GET", host, byBrowser, 403)

	// An unavailable Door key server affects no browser sign-in.
	s.Close()
	fresh := gated(t, c, access)
	check(fresh, "GET", host, byKey, 503)
	check(fresh, "GET", host, byBrowser, 403)
	access.Door = nil
	disabled := gated(t, c, access)
	check(disabled, "GET", host, byKey, 401)
	check(disabled, "GET", host, map[string]string{door.Header: signed, "Authorization": byBrowser["Authorization"]}, 403)
}

func TestDoorConfiguration(t *testing.T) {
	ok, _, _ := doorAccess(t)
	if err := ok.ValidateFor("example.com"); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*Access, *DoorAccess, *DoorSite){
		"no policy":        func(a *Access, d *DoorAccess, b *DoorSite) { a.Issuers = nil },
		"untrusted JWKS":   func(a *Access, d *DoorAccess, b *DoorSite) { d.JWKS = "http://door.example.com/keys" },
		"no JWKS":          func(a *Access, d *DoorAccess, b *DoorSite) { d.JWKS = "" },
		"bad issuer":       func(a *Access, d *DoorAccess, b *DoorSite) { d.Issuer = "https://user@example.com" },
		"same issuer":      func(a *Access, d *DoorAccess, b *DoorSite) { d.Issuer = a.Issuers[0].Issuer.Issuer },
		"same keys":        func(a *Access, d *DoorAccess, b *DoorSite) { a.Issuers[0].JWKS = d.JWKS },
		"same header":      func(a *Access, d *DoorAccess, b *DoorSite) { a.Issuers[0].Header = "x-door-assertion" },
		"absent site":      func(a *Access, d *DoorAccess, b *DoorSite) { d.Sites = nil },
		"repeated site":    func(a *Access, d *DoorAccess, b *DoorSite) { d.Sites = append(d.Sites, *b) },
		"public site":      func(a *Access, d *DoorAccess, b *DoorSite) { a.Public = []string{b.Site} },
		"unmapped":         func(a *Access, d *DoorAccess, b *DoorSite) { b.PolicyIssuer = "" },
		"both listeners":   func(a *Access, d *DoorAccess, b *DoorSite) { a.Issuers[0].On = nil },
		"guest":            func(a *Access, d *DoorAccess, b *DoorSite) { b.PolicyIssuer = "guests" },
		"no tenant":        func(a *Access, d *DoorAccess, b *DoorSite) { b.TenantID = "" },
		"invalid audience": func(a *Access, d *DoorAccess, b *DoorSite) { b.Audience = "*" },
		"no audience":      func(a *Access, d *DoorAccess, b *DoorSite) { b.Audience = "" },
		"wrong domain":     func(a *Access, d *DoorAccess, b *DoorSite) { b.Host = "app.example.io" },
		"wrong site":       func(a *Access, d *DoorAccess, b *DoorSite) { b.Host = "another.example.com" },
	} {
		t.Run(name, func(t *testing.T) {
			a, _, _ := doorAccess(t)
			edit(&a, a.Door, &a.Door.Sites[0])
			if err := a.ValidateFor("example.com"); err == nil {
				t.Error("accepted invalid setup")
			}
		})
	}
}
