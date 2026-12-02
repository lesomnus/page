package serving

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/page/internal/deploy"
	"github.com/lesomnus/page/internal/idtoken"
	"github.com/lesomnus/page/internal/idtoken/idtokentest"
	"github.com/lesomnus/page/internal/storage"
)

const askedPublic = `{"schemaVersion":1,"headers":[{"from":"/*","set":{"Cache-Control":"public, max-age=600, s-maxage=3600"}}],"assets":{"immutable":["/assets/*"]}}`

// declare stores what the production head said of the site.
func declare(t *testing.T, c *deploy.Catalog, name string, access *deploy.Access) {
	t.Helper()
	site, err := c.GetSite(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	site.Declared = &deploy.Declared{Revision: "head", Access: access}
	if err := c.SaveSite(context.Background(), site); err != nil {
		t.Fatal(err)
	}
}

func gated(t *testing.T, c *deploy.Catalog, access Access) *Handler {
	t.Helper()
	h, err := New(c, Config{BaseDomain: "example.com", Access: access})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	if err := h.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	return h
}

func issuerOf(name string, is *idtokentest.Issuer, allow ...deploy.Rule) AccessIssuer {
	a := AccessIssuer{Allow: allow}
	a.Name, a.Issuer.Issuer, a.Audience = name, is.URL(), "gateway"
	return a
}

func bearer(raw string) map[string]string { return map[string]string{"Authorization": "Bearer " + raw} }

func TestAccessDecision(t *testing.T) {
	staff, guests := idtokentest.New(t), idtokentest.New(t)
	now := time.Now()
	c := deploy.New(storage.NewMemory())
	sites := map[string]*deploy.Access{
		"open":     nil, // says nothing: the common allow decides
		"exact":    {Inherit: false, Allow: []deploy.Rule{{Email: "Alice@Example.com"}}},
		"domain":   {Inherit: false, Allow: []deploy.Rule{{Email: "*@example.com"}}},
		"group":    {Inherit: false, Allow: []deploy.Rule{{Group: "ops"}}},
		"bound":    {Inherit: false, Allow: []deploy.Rule{{Email: "alice@example.com", Issuer: "guests"}}},
		"inherits": {Inherit: true, Allow: []deploy.Rule{{Email: "nobody@example.com"}}},
		"closed":   {Inherit: false, Allow: []deploy.Rule{{Email: "nobody@example.com"}}},
		"nobody":   {Inherit: false, Allow: []deploy.Rule{}},
		"welcome":  {Inherit: false, Allow: []deploy.Rule{}},
	}
	for name, access := range sites {
		r := publish(t, c, name, "first", map[string]string{"index.html": name})
		save(t, c, r, nil)
		if access != nil {
			declare(t, c, name, access)
		}
	}
	// The common allow of staff admits a verified address at example.com.
	h := gated(t, c, Access{Issuers: []AccessIssuer{issuerOf("staff", staff, deploy.Rule{Email: "*@example.com"}), issuerOf("guests", guests)}, Public: []string{"welcome"}})

	alice := staff.Sign(staff.Claims(now, nil))
	aliceGuest := guests.Sign(guests.Claims(now, nil))
	unverified := staff.Sign(staff.Claims(now, map[string]any{"email_verified": false, "groups": nil}))
	noClaim := staff.Sign(staff.Claims(now, map[string]any{"email_verified": nil, "groups": nil}))
	stranger := idtokentest.New(t)
	foreign := stranger.Sign(stranger.Claims(now, nil))
	for _, tc := range []struct {
		name, site string
		headers    map[string]string
		status     int
	}{
		{"public without a token", "welcome", nil, 200},
		{"no token", "open", nil, 401},
		{"malformed token", "open", bearer("not-a-token"), 401},
		{"token of an issuer not configured", "open", bearer(foreign), 401},
		{"common allow", "open", bearer(alice), 200},
		{"no common allow for guests", "open", bearer(aliceGuest), 403},
		{"exact address, any case", "exact", bearer(alice), 200},
		{"domain", "domain", bearer(alice), 200},
		{"group", "group", bearer(alice), 200},
		{"issuer-bound rule, its issuer", "bound", bearer(aliceGuest), 200},
		{"issuer-bound rule, another issuer", "bound", bearer(alice), 403},
		{"inherit keeps the common allow", "inherits", bearer(alice), 200},
		{"inherit false keeps the common allow out", "closed", bearer(alice), 403},
		{"inherit false without rules refuses everybody", "nobody", bearer(alice), 403},
		{"email_verified false matches no email rule", "exact", bearer(unverified), 403},
		{"email_verified absent matches no email rule", "domain", bearer(noClaim), 403},
		{"unverified address and the common allow", "open", bearer(unverified), 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := request(h, "GET", tc.site+".example.com", "/", tc.headers)
			if w.Code != tc.status {
				t.Fatalf("got %d %q", w.Code, w.Body.String())
			}
			switch tc.status {
			case 200:
				if w.Body.String() != tc.site {
					t.Fatalf("body %q", w.Body.String())
				}
			case 401:
				if w.Header().Get("WWW-Authenticate") != "Bearer" || w.Body.String() != bodySignIn+"\n" || w.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("401 answer: %v %q", w.Header(), w.Body.String())
				}
			case 403:
				if w.Header().Get("WWW-Authenticate") != "" || w.Body.String() != bodyNotAllowed+"\n" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
					t.Fatalf("403 answer: %v %q", w.Header(), w.Body.String())
				}
			}
		})
	}
	if w := request(h, "GET", "unknown.example.com", "/", nil); w.Code != 404 {
		t.Fatalf("unknown host: %d", w.Code)
	}
}

func TestAccountRules(t *testing.T) {
	staff, guests := idtokentest.New(t), idtokentest.New(t)
	now := time.Now()
	c := deploy.New(storage.NewMemory())
	sites := map[string]*deploy.Access{
		"open":   nil, // the common allow decides
		"closed": {Inherit: false, Allow: []deploy.Rule{{Email: "nobody@example.com"}}},
		"app":    {Inherit: false, Allow: []deploy.Rule{{Account: "github:12345"}}},
		"bound":  {Inherit: false, Allow: []deploy.Rule{{Account: "github:12345", Issuer: "guests"}}},
		"colons": {Inherit: false, Allow: []deploy.Rule{{Account: "oidc:https://idp.example.com:u1"}}},
	}
	for name, access := range sites {
		save(t, c, publish(t, c, name, "first", map[string]string{"index.html": name}), nil)
		if access != nil {
			declare(t, c, name, access)
		}
	}
	// The common allow of staff admits one account and nothing else.
	h := gated(t, c, Access{Issuers: []AccessIssuer{issuerOf("staff", staff, deploy.Rule{Account: "github:777"}), issuerOf("guests", guests)}})
	with := func(is *idtokentest.Issuer, identities any) map[string]string {
		return bearer(is.Sign(is.Claims(now, map[string]any{"identities": identities})))
	}
	for _, tc := range []struct {
		name, site string
		headers    map[string]string
		status     int
	}{
		{"the account among the token's", "app", with(staff, []string{"google:1", "github:12345"}), 200},
		{"another account", "app", with(staff, []string{"github:123456"}), 403},
		{"a prefix of it", "app", with(staff, []string{"github:1234"}), 403},
		{"another case", "app", with(staff, []string{"GitHub:12345"}), 403},
		{"surrounded by spaces", "app", with(staff, []string{" github:12345 "}), 403},
		{"claim absent", "app", bearer(staff.Sign(staff.Claims(now, nil))), 403},
		{"claim a string", "app", with(staff, "github:12345"), 403},
		{"claim a list with other than strings", "app", with(staff, []any{"github:12345", 12345}), 403},
		{"issuer-bound, its issuer", "bound", with(guests, []string{"github:12345"}), 200},
		{"issuer-bound, another issuer", "bound", with(staff, []string{"github:12345"}), 403},
		{"a subject holding colons, whole", "colons", with(staff, []string{"oidc:https://idp.example.com:u1"}), 200},
		{"a subject holding colons, cut", "colons", with(staff, []string{"oidc:https://idp.example.com"}), 403},
		{"common allow by account", "open", with(staff, []string{"github:777"}), 200},
		{"common allow, another account", "open", with(staff, []string{"github:12345"}), 403},
		{"inherit false keeps the common account out", "closed", with(staff, []string{"github:777"}), 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := request(h, "GET", tc.site+".example.com", "/", tc.headers)
			if w.Code != tc.status {
				t.Fatalf("got %d %q", w.Code, w.Body.String())
			}
			if tc.status == 200 && w.Body.String() != tc.site {
				t.Fatalf("body %q", w.Body.String())
			}
			if tc.status == 403 && w.Body.String() != bodyNotAllowed+"\n" {
				t.Fatalf("403 answer: %q", w.Body.String())
			}
		})
	}
}

func TestPublicIsTheProductionHostOnly(t *testing.T) {
	staff := idtokentest.New(t)
	c := deploy.New(storage.NewMemory())
	first := publish(t, c, "welcome", "first", map[string]string{"index.html": "welcome"})
	preview := publish(t, c, "welcome", "preview", map[string]string{"index.html": "preview"})
	token := deploy.AliasToken("branch", "feature/x")
	save(t, c, first, map[string]deploy.Alias{token: {Kind: "branch", Name: "feature/x", Revision: "preview", Release: preview.ID}})
	h := gated(t, c, Access{Issuers: []AccessIssuer{issuerOf("staff", staff, deploy.Rule{Email: "*@example.com"})}, Public: []string{"welcome"}})
	if w := request(h, "GET", "welcome.example.com", "/", nil); w.Code != 200 || w.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("public production: %d %v", w.Code, w.Header())
	}
	host := deploy.Host("example.com", "flat", "welcome", token)
	if w := request(h, "GET", host, "/", nil); w.Code != 401 {
		t.Fatalf("public site's preview without a token: %d", w.Code)
	}
	if w := request(h, "GET", host, "/", bearer(staff.Sign(staff.Claims(time.Now(), nil)))); w.Code != 200 || w.Body.String() != "preview" {
		t.Fatalf("public site's preview with a token: %d", w.Code)
	}
}

func TestIssuerUnreachable(t *testing.T) {
	staff := idtokentest.New(t)
	staff.SetDown(true)
	c := deploy.New(storage.NewMemory())
	for _, name := range []string{"welcome", "open"} {
		save(t, c, publish(t, c, name, "first", map[string]string{"index.html": name}), nil)
	}
	// The issuer being down stops neither the start nor public sites.
	h := gated(t, c, Access{Issuers: []AccessIssuer{issuerOf("staff", staff, deploy.Rule{Email: "*@example.com"})}, Public: []string{"welcome"}})
	if w := request(h, "GET", "welcome.example.com", "/", nil); w.Code != 200 {
		t.Fatalf("public site while the issuer is down: %d", w.Code)
	}
	w := request(h, "GET", "open.example.com", "/", bearer(staff.Sign(staff.Claims(time.Now(), nil))))
	if w.Code != 503 || w.Body.String() != bodyUnavailable+"\n" {
		t.Fatalf("token of an unreachable issuer: %d %q", w.Code, w.Body.String())
	}
	if w := request(h, "GET", "open.example.com", "/", nil); w.Code != 401 {
		t.Fatalf("no token while the issuer is down: %d", w.Code)
	}
}

func TestNoIssuerConfigured(t *testing.T) {
	c := deploy.New(storage.NewMemory())
	save(t, c, publish(t, c, "plain", "first", map[string]string{"index.html": "plain", "pages.json": askedPublic}), nil)
	save(t, c, publish(t, c, "said", "first", map[string]string{"index.html": "said"}), nil)
	declare(t, c, "said", &deploy.Access{Inherit: true, Allow: []deploy.Rule{{Group: "ops"}}})
	h := gated(t, c, Access{})
	w := request(h, "GET", "plain.example.com", "/", nil)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "public, max-age=600, s-maxage=3600" {
		t.Fatalf("site without access, as today: %d %v", w.Code, w.Header())
	}
	w = request(h, "GET", "said.example.com", "/", bearer("whatever"))
	if w.Code != 503 || w.Body.String() != bodyUnchecked+"\n" {
		t.Fatalf("site with access and no issuer: %d %q", w.Code, w.Body.String())
	}
}

func TestPrivateResponses(t *testing.T) {
	staff := idtokentest.New(t)
	c := deploy.New(storage.NewMemory())
	old := publish(t, c, "app", "old", map[string]string{"index.html": "old", "pages.json": askedPublic, "assets/a1.js": "old javascript"})
	save(t, c, old, nil)
	current := publish(t, c, "app", "current", map[string]string{"index.html": "current", "pages.json": askedPublic, "assets/b2.js": "new"})
	site, err := c.GetSite(context.Background(), "app")
	if err != nil {
		t.Fatal(err)
	}
	site.Production, site.AssetRetention = current.ID, time.Hour
	if err := c.SaveSite(context.Background(), site); err != nil {
		t.Fatal(err)
	}
	declare(t, c, "app", &deploy.Access{Inherit: false, Allow: []deploy.Rule{{Group: "ops"}}})
	save(t, c, publish(t, c, "welcome", "first", map[string]string{"index.html": "welcome", "pages.json": askedPublic}), nil)
	h := gated(t, c, Access{Issuers: []AccessIssuer{issuerOf("staff", staff)}, Public: []string{"welcome"}})
	ops := bearer(staff.Sign(staff.Claims(time.Now(), nil)))
	other := bearer(staff.Sign(staff.Claims(time.Now(), map[string]any{"groups": []string{"dev"}})))

	w := request(h, "GET", "app.example.com", "/", ops)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "private, max-age=600" {
		t.Fatalf("non-public site that asked for public: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
	if w := request(h, "GET", "welcome.example.com", "/", nil); w.Header().Get("Cache-Control") != "public, max-age=600, s-maxage=3600" {
		t.Fatalf("public site's headers changed: %q", w.Header().Get("Cache-Control"))
	}
	if w := request(h, "GET", "app.example.com", "/missing", ops); w.Code != 404 || !strings.HasPrefix(w.Header().Get("Cache-Control"), "private") {
		t.Fatalf("not found of a non-public site: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}

	// HEAD and Range are decided as GET is.
	for _, tc := range []struct {
		method  string
		headers map[string]string
		status  int
	}{
		{"HEAD", nil, 401},
		{"HEAD", other, 403},
		{"HEAD", ops, 200},
		{"GET", map[string]string{"Range": "bytes=0-2"}, 401},
		{"GET", merge(other, map[string]string{"Range": "bytes=0-2"}), 403},
		{"GET", merge(ops, map[string]string{"Range": "bytes=0-2"}), 206},
	} {
		w := request(h, tc.method, "app.example.com", "/", tc.headers)
		if w.Code != tc.status {
			t.Fatalf("%s %v: %d", tc.method, tc.headers, w.Code)
		}
		if w.Code < 300 && w.Header().Get("Cache-Control") != "private, max-age=600" {
			t.Fatalf("%s: %q", tc.method, w.Header().Get("Cache-Control"))
		}
	}

	// The previous production's assets are held to the same decision.
	for _, tc := range []struct {
		headers map[string]string
		status  int
	}{{nil, 401}, {other, 403}, {ops, 200}} {
		w := request(h, "GET", "app.example.com", "/assets/a1.js", tc.headers)
		if w.Code != tc.status || (tc.status == 200 && (w.Body.String() != "old javascript" || w.Header().Get("Cache-Control") != "private, max-age=600")) {
			t.Fatalf("previous asset %v: %d %q %v", tc.headers, w.Code, w.Body.String(), w.Header())
		}
	}
}

func merge(a, b map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range []map[string]string{a, b} {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

func TestPrivateCache(t *testing.T) {
	for in, want := range map[string]string{
		"no-cache":                            "private, no-cache",
		"public, max-age=31536000, immutable": "private, max-age=31536000, immutable",
		"s-maxage=60, Public":                 "private",
		`private="Set-Cookie", no-store`:      "private, no-store",
	} {
		h := http.Header{"Cache-Control": {in}}
		privateCache(h)
		if got := h.Get("Cache-Control"); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestAccessConfiguration(t *testing.T) {
	issuer := func(name, audience string, allow ...deploy.Rule) AccessIssuer {
		return AccessIssuer{Issuer: idtoken.Issuer{Name: name, Issuer: "https://sso.example.com", Audience: audience}, Allow: allow}
	}
	for name, a := range map[string]Access{
		"public not a site name":           {Public: []string{"Not A Site"}},
		"issuer name not a label":          {Issuers: []AccessIssuer{issuer("Staff", "gateway")}},
		"invalid common rule":              {Issuers: []AccessIssuer{issuer("staff", "gateway", deploy.Rule{Email: "a*@example.com"})}},
		"common rule names issuer":         {Issuers: []AccessIssuer{issuer("staff", "gateway", deploy.Rule{Group: "ops", Issuer: "staff"})}},
		"issuer without an audience":       {Issuers: []AccessIssuer{issuer("staff", "")}},
		"common account without a subject": {Issuers: []AccessIssuer{issuer("staff", "gateway", deploy.Rule{Account: "github:"})}},
		"common account and email":         {Issuers: []AccessIssuer{issuer("staff", "gateway", deploy.Rule{Account: "github:12345", Email: "alice@example.com"})}},
	} {
		if err := a.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := (Access{Issuers: []AccessIssuer{issuer("staff", "gateway", deploy.Rule{Email: "*@example.com"}, deploy.Rule{Account: "github:12345"})}, Public: []string{"welcome"}}).Validate(); err != nil {
		t.Fatal(err)
	}
}
