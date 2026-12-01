package serving

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/lesomnus/page/internal/deploy"
	"github.com/lesomnus/page/internal/idtoken/idtokentest"
	"github.com/lesomnus/page/internal/storage"
)

var claimedAt = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// claimHosts stores names the production head declares, keeping its access.
func claimHosts(t *testing.T, c *deploy.Catalog, name string, claims ...deploy.HostClaim) {
	t.Helper()
	site, err := c.GetSite(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	if site.Declared == nil {
		site.Declared = &deploy.Declared{Revision: "head"}
	}
	site.Declared.Hosts = claims
	if err := c.SaveSite(context.Background(), site); err != nil {
		t.Fatal(err)
	}
}

func hostsHandler(t *testing.T, c *deploy.Catalog, config Config) *Handler {
	t.Helper()
	config.BaseDomain = "example.com"
	if config.Hosts.Allow == nil {
		config.Hosts.Allow = []string{`[a-z0-9-]+[.]example[.]io`}
	}
	h, err := New(c, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	// A clash, a name under the base domain and one not admitted are problems
	// of their sites: the index is built all the same.
	if err := h.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestTakenHostsServeProductionOnTheSecondListener(t *testing.T) {
	store := storage.NewMemory()
	c := deploy.New(store)
	const immutable = `{"schemaVersion":1,"assets":{"immutable":["/assets/*"]}}`
	old := publish(t, c, "foo", "old", map[string]string{"index.html": "old", "pages.json": immutable, "assets/a1.js": "old javascript"})
	save(t, c, old, nil)
	current := publish(t, c, "foo", "current", map[string]string{"index.html": "current production", "pages.json": immutable})
	preview := publish(t, c, "foo", "preview", map[string]string{"index.html": "preview"})
	token := deploy.AliasToken("branch", "feature/x")
	site, err := c.GetSite(context.Background(), "foo")
	if err != nil {
		t.Fatal(err)
	}
	site.Production, site.AssetRetention = current.ID, time.Hour
	site.Aliases = map[string]deploy.Alias{token: {Kind: "branch", Name: "feature/x", Revision: "preview", Release: preview.ID}}
	if err := c.SaveSite(context.Background(), site); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bar", "baz"} {
		save(t, c, publish(t, c, name, "first", map[string]string{"index.html": name}), nil)
	}
	// bar was named first and claimed later: foo keeps the name.
	claimHosts(t, c, "foo", deploy.HostClaim{Host: "report.example.io", Since: claimedAt.Add(time.Minute)})
	claimHosts(t, c, "bar", deploy.HostClaim{Host: "report.example.io", Since: claimedAt.Add(time.Hour)}, deploy.HostClaim{Host: "bar.example.io", Since: claimedAt})
	claimHosts(t, c, "baz", deploy.HostClaim{Host: "docs.example.com", Since: claimedAt}, deploy.HostClaim{Host: "baz.example.net", Since: claimedAt})
	h := hostsHandler(t, c, Config{})
	taken := h.TakenHosts()
	previewHost := deploy.Host("example.com", "flat", "foo", token)

	for _, tc := range []struct {
		name    string
		handler http.Handler
		method  string
		host    string
		path    string
		headers map[string]string
		status  int
		body    string
	}{
		{"taken host: production", taken, "GET", "report.example.io", "/", nil, 200, "current production"},
		{"taken host: HEAD", taken, "HEAD", "report.example.io", "/", nil, 200, ""},
		{"taken host: Range", taken, "GET", "Report.Example.io:8082", "/", map[string]string{"Range": "bytes=0-6"}, 206, "current"},
		{"taken host: previous production's asset under its lease", taken, "GET", "report.example.io", "/assets/a1.js", nil, 200, "old javascript"},
		{"another site's taken host", taken, "GET", "bar.example.io", "/", nil, 200, "bar"},
		{"base name at the second listener", taken, "GET", "foo.example.com", "/", nil, 404, ""},
		{"preview name at the second listener", taken, "GET", previewHost, "/", nil, 404, ""},
		{"name under the base domain is not taken", taken, "GET", "docs.example.com", "/", nil, 404, ""},
		{"name not admitted is not taken", taken, "GET", "baz.example.net", "/", nil, 404, ""},
		{"unknown name at the second listener", taken, "GET", "other.example.io", "/", nil, 404, ""},
		{"taken host at the first listener", h, "GET", "report.example.io", "/", nil, 404, ""},
		{"production at the first listener", h, "GET", "foo.example.com", "/", nil, 200, "current production"},
		{"previous asset at the first listener", h, "GET", "foo.example.com", "/assets/a1.js", nil, 200, "old javascript"},
		{"preview at the first listener", h, "GET", previewHost, "/", nil, 200, "preview"},
		{"the site that lost the clash", h, "GET", "bar.example.com", "/", nil, 200, "bar"},
		{"the site with refused names", h, "GET", "baz.example.com", "/", nil, 200, "baz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := request(tc.handler, tc.method, tc.host, tc.path, tc.headers)
			if w.Code != tc.status || (tc.status < 300 && w.Body.String() != tc.body) {
				t.Fatalf("got %d %q", w.Code, w.Body.String())
			}
			if tc.method == "HEAD" && w.Header().Get("Content-Length") != "18" {
				t.Fatalf("HEAD: %v", w.Header())
			}
		})
	}

	// The second listener shares the first one's caches and index: a new
	// claim is served after a refresh, and a name let go is no longer served.
	claimHosts(t, c, "foo")
	if err := h.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := request(taken, "GET", "report.example.io", "/", nil); w.Code != 200 || w.Body.String() != "bar" {
		t.Fatalf("name let go by foo: %d %q", w.Code, w.Body.String())
	}

	// A disabled site keeps its claim and serves nothing by it.
	site, err = c.GetSite(context.Background(), "bar")
	if err != nil {
		t.Fatal(err)
	}
	site.Disabled = true
	rawSite(t, store, site)
	claimHosts(t, c, "baz", deploy.HostClaim{Host: "report.example.io", Since: claimedAt.Add(2 * time.Hour)})
	if err := h.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := request(taken, "GET", "report.example.io", "/", nil); w.Code != 404 {
		t.Fatalf("disabled holder's name: %d %q", w.Code, w.Body.String())
	}
}

func TestTakenHostsAccess(t *testing.T) {
	staff, guests, both := idtokentest.New(t), idtokentest.New(t), idtokentest.New(t)
	c := deploy.New(storage.NewMemory())
	for _, name := range []string{"app", "welcome"} {
		save(t, c, publish(t, c, name, "first", map[string]string{"index.html": name}), nil)
	}
	declare(t, c, "app", &deploy.Access{Inherit: false, Allow: []deploy.Rule{{Group: "ops"}}})
	claimHosts(t, c, "app", deploy.HostClaim{Host: "app.example.io", Since: claimedAt})
	claimHosts(t, c, "welcome", deploy.HostClaim{Host: "welcome.example.io", Since: claimedAt})
	onBase, onHosts := issuerOf("staff", staff), issuerOf("guests", guests)
	onBase.On, onHosts.On = []string{"base"}, []string{"hosts"}
	h := hostsHandler(t, c, Config{Access: Access{Issuers: []AccessIssuer{onBase, onHosts, issuerOf("both", both)}, Public: []string{"welcome"}}})
	taken := h.TakenHosts()
	now := time.Now()
	staffToken, guestToken, bothToken := bearer(staff.Sign(staff.Claims(now, nil))), bearer(guests.Sign(guests.Claims(now, nil))), bearer(both.Sign(both.Claims(now, nil)))

	// A token of an issuer that is not on this listener costs no request to it.
	if w := request(taken, "GET", "app.example.io", "/", staffToken); w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Bearer" || w.Body.String() != bodySignIn+"\n" {
		t.Fatalf("issuer on base at the second listener: %d %q", w.Code, w.Body.String())
	}
	if n := staff.Requests(); n != 0 {
		t.Fatalf("an issuer not on the listener was asked %d times", n)
	}
	for _, tc := range []struct {
		name    string
		handler http.Handler
		host    string
		headers map[string]string
		status  int
	}{
		{"issuer on hosts, matching rule", taken, "app.example.io", guestToken, 200},
		{"the same token at the first listener", h, "app.example.com", guestToken, 401},
		{"issuer on base, at the first listener", h, "app.example.com", staffToken, 200},
		{"issuer on base, at the second listener", taken, "app.example.io", staffToken, 401},
		{"issuer on both, second listener", taken, "app.example.io", bothToken, 200},
		{"issuer on both, first listener", h, "app.example.com", bothToken, 200},
		{"no token at the second listener", taken, "app.example.io", nil, 401},
		{"public site's taken host", taken, "welcome.example.io", nil, 200},
		{"public site's production host", h, "welcome.example.com", nil, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := request(tc.handler, "GET", tc.host, "/", tc.headers)
			if w.Code != tc.status {
				t.Fatalf("got %d %q", w.Code, w.Body.String())
			}
			if tc.status == 200 && w.Header().Get("Cache-Control") != map[bool]string{true: "no-cache", false: "private, no-cache"}[tc.host[:7] == "welcome"] {
				t.Fatalf("Cache-Control %q", w.Header().Get("Cache-Control"))
			}
		})
	}
}

func TestHostsConfiguration(t *testing.T) {
	if err := (Hosts{Allow: []string{"("}}).Validate(); err == nil {
		t.Fatal("invalid pattern accepted")
	}
	for name, on := range map[string][]string{"unknown listener": {"public"}, "named twice": {"base", "base"}} {
		is := AccessIssuer{On: on}
		is.Name, is.Issuer.Issuer, is.Audience = "staff", "https://sso.example.com", "gateway"
		if err := (Access{Issuers: []AccessIssuer{is}}).Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := New(deploy.New(storage.NewMemory()), Config{BaseDomain: "example.com", Hosts: Hosts{Allow: []string{"(a"}}}); err == nil {
		t.Fatal("handler with an invalid pattern")
	}
}
