package githubsync

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/lesomnus/page/internal/deploy"
	"github.com/lesomnus/page/internal/storage"
)

const plainManifest = "schemaVersion: 1\npublish:\n  directory: public\n"

func TestDeclaredForms(t *testing.T) {
	yes, no := true, false
	for _, tt := range []struct {
		name    string
		body    string
		inherit *bool // nil: no access key
		allow   []deploy.Rule
		hosts   []string
	}{
		{name: "nothing declared", body: ""},
		{name: "exact address", body: "access:\n  allow:\n    - email: alice@example.com\n", inherit: &yes, allow: []deploy.Rule{{Email: "alice@example.com"}}},
		{name: "domain wildcard", body: "access:\n  allow:\n    - email: \"*@partner.example\"\n", inherit: &yes, allow: []deploy.Rule{{Email: "*@partner.example"}}},
		{name: "group", body: "access:\n  allow:\n    - group: acme-partners\n", inherit: &yes, allow: []deploy.Rule{{Group: "acme-partners"}}},
		{name: "rule bound to an issuer", body: "access:\n  allow:\n    - email: bob@example.com\n      issuer: guests\n    - group: ops\n      issuer: staff\n", inherit: &yes, allow: []deploy.Rule{{Email: "bob@example.com", Issuer: "guests"}, {Group: "ops", Issuer: "staff"}}},
		{name: "inherit false", body: "access:\n  inherit: false\n  allow:\n    - group: ops\n", inherit: &no, allow: []deploy.Rule{{Group: "ops"}}},
		{name: "inherit false without rules admits nobody", body: "access:\n  inherit: false\n", inherit: &no, allow: []deploy.Rule{}},
		{name: "empty access", body: "access: {}\n", inherit: &yes, allow: []deploy.Rule{}},
		{name: "empty allow", body: "access:\n  allow: []\n", inherit: &yes, allow: []deploy.Rule{}},
		{name: "hosts", body: "hosts: [docs.example.io, report.example.io]\n", hosts: []string{"docs.example.io", "report.example.io"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, err := parseManifest("page.yaml", []byte(plainManifest+tt.body))
			if err != nil {
				t.Fatal(err)
			}
			d, err := declared(m, sha(2))
			if err != nil {
				t.Fatal(err)
			}
			if d.Revision != sha(2) {
				t.Fatalf("revision %q", d.Revision)
			}
			if tt.inherit == nil {
				if d.Access != nil {
					t.Fatalf("access declared: %+v", d.Access)
				}
			} else if d.Access == nil || d.Access.Inherit != *tt.inherit || !reflect.DeepEqual(d.Access.Allow, tt.allow) {
				t.Fatalf("got %+v, want inherit %v allow %+v", d.Access, *tt.inherit, tt.allow)
			}
			if !reflect.DeepEqual(d.Hosts, tt.hosts) {
				t.Fatalf("hosts %v, want %v", d.Hosts, tt.hosts)
			}
		})
	}
}

var invalidDeclarations = []struct{ name, body string }{
	{"email and group in one rule", "access:\n  allow:\n    - email: alice@example.com\n      group: ops\n"},
	{"rule naming nothing", "access:\n  allow:\n    - issuer: staff\n"},
	{"wildcard inside the local part", "access:\n  allow:\n    - email: \"a*@example.com\"\n"},
	{"wildcard in the domain", "access:\n  allow:\n    - email: \"*@*.example.com\"\n"},
	{"bare wildcard", "access:\n  allow:\n    - email: \"*\"\n"},
	{"address without a domain", "access:\n  allow:\n    - email: alice\n"},
	{"unknown key in access", "access:\n  deny:\n    - email: alice@example.com\n"},
	{"unknown key in a rule", "access:\n  allow:\n    - email: alice@example.com\n      role: admin\n"},
	{"allow not a list", "access:\n  allow:\n    email: alice@example.com\n"},
	{"access not a mapping", "access: [alice@example.com]\n"},
	{"access null", "access:\n"},
	{"inherit not a boolean", "access:\n  inherit: \"no\"\n"},
	{"email not a string", "access:\n  allow:\n    - email: 12\n"},
	{"issuer not a name", "access:\n  allow:\n    - group: ops\n      issuer: Staff Team\n"},
	{"key given twice", "access:\n  allow:\n    - group: ops\n      group: dev\n"},
	{"hosts not a list", "hosts: docs.example.io\n"},
	{"host not a string", "hosts: [docs.example.io, 3]\n"},
}

func TestInvalidDeclarationsAreRefused(t *testing.T) {
	for _, tt := range invalidDeclarations {
		t.Run(tt.name, func(t *testing.T) {
			m, err := parseManifest("page.yaml", []byte(plainManifest+tt.body))
			if err != nil {
				// Some shapes are refused by the decoder itself; either way the head fails.
				return
			}
			if _, err := declared(m, sha(2)); err == nil {
				t.Fatal("invalid declaration accepted")
			}
		})
	}
}

func TestDeclarationErrorsDoNotQuoteValues(t *testing.T) {
	m, err := parseManifest("page.yaml", []byte(plainManifest+"access:\n  allow:\n    - email: \"secret*@private.example\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = declared(m, sha(2))
	if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "private.example") {
		t.Fatalf("error %v", err)
	}
}

func declaredOf(t *testing.T, cat *deploy.Catalog) *deploy.Declared {
	t.Helper()
	d := getSite(t, cat).Declared
	if d == nil {
		t.Fatal("site keeps no declaration")
	}
	return d
}

func TestHeadDeclarationIsTheSitesAndOnlyTheHeadIsRead(t *testing.T) {
	ctx := context.Background()
	f, api := fixture(t)
	f.mu.Lock()
	f.manifests[sha(2)] = plainManifest + "access:\n  inherit: false\n  allow:\n    - email: alice@example.com\nhosts: [docs.example.io]\n"
	// A preview commit with an invalid access neither fails the pass nor counts.
	f.manifests[sha(4)] = plainManifest + "access:\n  allow:\n    - email: alice@example.com\n      group: ops\n  deny: [everybody]\nhosts: 7\n"
	f.mu.Unlock()
	cat := deploy.New(storage.NewMemory())
	cfg := config(api.URL)
	mustOnce(t, newSync(t, cat, cfg))
	site := getSite(t, cat)
	if site.Aliases[deploy.AliasToken("branch", "refs/heads/feature/login")].Revision != sha(4) {
		t.Fatal("preview with an uninterpreted access was not published")
	}
	want := &deploy.Declared{Revision: sha(2), Access: &deploy.Access{Inherit: false, Allow: []deploy.Rule{{Email: "alice@example.com"}}}, Hosts: []string{"docs.example.io"}}
	if got := declaredOf(t, cat); !reflect.DeepEqual(got, want) {
		t.Fatalf("declared %+v, want %+v", got, want)
	}

	// A pin to an older release moves what is served, not who may see it.
	older := site.Aliases[deploy.AliasToken("commit", sha(1))].Release
	operatorIntent(t, cat, "pinned", older)
	mustOnce(t, newSync(t, cat, cfg))
	if site := getSite(t, cat); site.Production != older || !reflect.DeepEqual(site.Declared, want) {
		t.Fatalf("pin changed the declaration or did not apply: %s %+v", site.Production, site.Declared)
	}
	operatorIntent(t, cat, "auto", "")
	mustOnce(t, newSync(t, cat, cfg))
	if _, err := cat.RequestRollback(ctx, "foo", cfg.ID, ""); err != nil {
		t.Fatal(err)
	}
	mustOnce(t, newSync(t, cat, cfg))
	if site := getSite(t, cat); site.Production == site.Aliases[deploy.AliasToken("commit", sha(2))].Release || !reflect.DeepEqual(site.Declared, want) {
		t.Fatalf("rollback changed the declaration or did not apply: %s %+v", site.Production, site.Declared)
	}
	pinned := getSite(t, cat).Production

	// A new head is read while production stays pinned.
	f.mu.Lock()
	f.head = sha(3)
	f.branches["main"] = sha(3)
	f.manifests[sha(3)] = plainManifest + "access:\n  allow:\n    - group: ops\n"
	f.mu.Unlock()
	mustOnce(t, newSync(t, cat, cfg))
	site = getSite(t, cat)
	moved := &deploy.Declared{Revision: sha(3), Access: &deploy.Access{Inherit: true, Allow: []deploy.Rule{{Group: "ops"}}}}
	if site.Production != pinned || !reflect.DeepEqual(site.Declared, moved) {
		t.Fatalf("new head: production %s declared %+v", site.Production, site.Declared)
	}

	// An invalid access at the head fails the pass and keeps the last word.
	for _, tt := range invalidDeclarations {
		t.Run(tt.name, func(t *testing.T) {
			f.mu.Lock()
			f.manifests[sha(3)] = plainManifest + tt.body
			f.mu.Unlock()
			if err := newSync(t, cat, cfg).Once(ctx); err == nil {
				t.Fatal("invalid head declaration did not fail the pass")
			}
			if got := getSite(t, cat); got.Production != pinned || !reflect.DeepEqual(got.Declared, moved) {
				t.Fatalf("failed pass changed the site: %s %+v", got.Production, got.Declared)
			}
		})
	}

	// A head without a manifest says nothing: the last word stands.
	f.mu.Lock()
	delete(f.manifests, sha(3))
	f.mu.Unlock()
	mustOnce(t, newSync(t, cat, cfg))
	if got := declaredOf(t, cat); !reflect.DeepEqual(got, moved) {
		t.Fatalf("head without a manifest changed the declaration: %+v", got)
	}

	// A head that says nothing of access withdraws its earlier word.
	f.mu.Lock()
	f.manifests[sha(3)] = plainManifest
	f.mu.Unlock()
	mustOnce(t, newSync(t, cat, cfg))
	if got := declaredOf(t, cat); got.Revision != sha(3) || got.Access != nil || got.Hosts != nil {
		t.Fatalf("plain head kept an access: %+v", got)
	}
}

func TestManifestExampleParses(t *testing.T) {
	data, err := os.ReadFile("../../examples/manifest.yaml")
	if err != nil {
		t.Fatal(err)
	}
	m, err := parseManifest("page.yaml", data)
	if err != nil {
		t.Fatal(err)
	}
	d, err := declared(m, sha(1))
	if err != nil || d.Access == nil || d.Access.Inherit || len(d.Access.Allow) != 4 || m.Publish.Directory != "dist" {
		t.Fatalf("examples/manifest.yaml: %+v %v", d, err)
	}
}
