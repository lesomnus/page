package serving

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/page/internal/deploy"
	"github.com/lesomnus/page/internal/storage"
)

// laterRecord stores site as a newer build would write it: holding a rule of
// a kind this build does not know, which this build reads as an empty rule.
func laterRecord(t *testing.T, store storage.Store, site *deploy.Site) {
	t.Helper()
	later := *site
	later.Declared = &deploy.Declared{Revision: "head", Hosts: site.Declared.Hosts, Access: &deploy.Access{Inherit: true, Allow: []deploy.Rule{{Email: "placeholder@example.com"}}}}
	body, err := json.Marshal(&later)
	if err != nil {
		t.Fatal(err)
	}
	raw := strings.Replace(string(body), `"email":"placeholder@example.com"`, `"badge":"gold"`, 1)
	putSiteBody(t, store, site.Name, raw)
}

func putSiteBody(t *testing.T, store storage.Store, name, body string) {
	t.Helper()
	if _, err := store.Put(context.Background(), deploy.SiteKey(name), strings.NewReader(body), int64(len(body)), "application/json"); err != nil {
		t.Fatal(err)
	}
}

func TestAnUnreadableRecordIsItsSiteAlone(t *testing.T) {
	ctx := context.Background()
	store := storage.NewMemory()
	c := deploy.New(store)
	for _, name := range []string{"foo", "bar", "baz"} {
		save(t, c, publish(t, c, name, "first", map[string]string{"index.html": name + " first"}), nil)
	}
	barPreview := publish(t, c, "bar", "preview", map[string]string{"index.html": "bar preview"})
	token := deploy.AliasToken("branch", "feature/x")
	bar, err := c.GetSite(ctx, "bar")
	if err != nil {
		t.Fatal(err)
	}
	bar.Aliases = map[string]deploy.Alias{token: {Kind: "branch", Name: "feature/x", Revision: "preview", Release: barPreview.ID}}
	if err := c.SaveSite(ctx, bar); err != nil {
		t.Fatal(err)
	}
	claimHosts(t, c, "bar", deploy.HostClaim{Host: "report.example.io", Since: claimedAt})
	claimHosts(t, c, "baz", deploy.HostClaim{Host: "report.example.io", Since: claimedAt.Add(time.Hour)}, deploy.HostClaim{Host: "baz.example.io", Since: claimedAt})
	bar, err = c.GetSite(ctx, "bar")
	if err != nil {
		t.Fatal(err)
	}
	h := hostsHandler(t, c, Config{})
	taken := h.TakenHosts()
	barPreviewHost := deploy.Host("example.com", "flat", "bar", token)

	type want struct {
		taken  bool
		host   string
		status int
		body   string
	}
	check := func(t *testing.T, wants ...want) {
		t.Helper()
		for _, w := range wants {
			handler := h.ServeHTTP
			if w.taken {
				handler = taken.ServeHTTP
			}
			r := request(http.HandlerFunc(handler), "GET", w.host, "/", nil)
			if r.Code != w.status || (w.body != "" && r.Body.String() != w.body) {
				t.Errorf("%s (taken %v): got %d %q, want %d %q", w.host, w.taken, r.Code, r.Body.String(), w.status, w.body)
			}
		}
	}
	// Cached while readable: what is cached must not outlive the record.
	check(t,
		want{false, "bar.example.com", 200, "bar first"},
		want{false, barPreviewHost, 200, "bar preview"},
		want{true, "report.example.io", 200, "bar first"},
	)

	laterRecord(t, store, bar)
	// Another site publishes after the record became unreadable.
	foo, err := c.GetSite(ctx, "foo")
	if err != nil {
		t.Fatal(err)
	}
	foo.Production = publish(t, c, "foo", "second", map[string]string{"index.html": "foo second"}).ID
	if err := c.SaveSite(ctx, foo); err != nil {
		t.Fatal(err)
	}
	if err := h.Refresh(ctx); err != nil {
		t.Fatalf("one site's record failed the index: %v", err)
	}
	unavailable := "publication metadata unavailable\n"
	check(t,
		want{false, "foo.example.com", 200, "foo second"},
		want{false, "baz.example.com", 200, "baz first"},
		want{true, "baz.example.io", 200, "baz first"},
		want{false, "bar.example.com", 503, unavailable},
		want{false, barPreviewHost, 503, unavailable},
		// bar keeps the name it held: it is not given to baz, which claimed it later.
		want{true, "report.example.io", 503, unavailable},
	)

	// A server that starts with the record unreadable starts, and answers alike.
	cold := hostsHandler(t, c, Config{})
	if r := request(cold, "GET", "bar.example.com", "/", nil); r.Code != 503 {
		t.Fatalf("cold start, bar: %d", r.Code)
	}
	if r := request(cold.TakenHosts(), "GET", "report.example.io", "/", nil); r.Code != 503 {
		t.Fatalf("cold start, bar's name: %d", r.Code)
	}
	if r := request(cold, "GET", "foo.example.com", "/", nil); r.Code != 200 || r.Body.String() != "foo second" {
		t.Fatalf("cold start, foo: %d %q", r.Code, r.Body.String())
	}

	// A record not even JSON says nothing of the names it holds: no name
	// outside the base domain is given to any site while it stays so.
	putSiteBody(t, store, "bar", `{"schemaVersion":1,"name":"bar",`)
	if err := h.Refresh(ctx); err != nil {
		t.Fatalf("a damaged record failed the index: %v", err)
	}
	check(t,
		want{false, "foo.example.com", 200, "foo second"},
		want{false, "baz.example.com", 200, "baz first"},
		want{false, "bar.example.com", 503, unavailable},
		want{true, "report.example.io", 404, ""},
		want{true, "baz.example.io", 404, ""},
	)

	// Readable again, it is served at the next refresh.
	rawSite(t, store, bar)
	if err := h.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	check(t,
		want{false, "bar.example.com", 200, "bar first"},
		want{false, barPreviewHost, 200, "bar preview"},
		want{true, "report.example.io", 200, "bar first"},
		want{true, "baz.example.io", 200, "baz first"},
	)
}
