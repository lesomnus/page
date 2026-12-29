package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/lesomnus/page/internal/deploy"
	"github.com/lesomnus/page/internal/storage"
)

const accessConfig = `base_domain: example.com
access:
  issuers:
    - name: staff
      issuer: https://sso.example.com
      audience: gateway
      header: Authorization
      allow:
        - email: "*@example.com"
    - name: guests
      issuer: https://guests.example.io
      audience: gateway
  public: [welcome]
`

func TestAccessConfiguration(t *testing.T) {
	c, e := Load(configFile(t, accessConfig))
	if e != nil {
		t.Fatal(e)
	}
	a := c.Access
	if len(a.Issuers) != 2 || a.Issuers[0].Name != "staff" || a.Issuers[0].Issuer.Issuer != "https://sso.example.com" || a.Issuers[0].Audience != "gateway" || a.Issuers[0].Allow[0].Email != "*@example.com" || a.Issuers[1].Header != "" || !reflect.DeepEqual(a.Public, []string{"welcome"}) {
		t.Fatalf("access: %+v", a)
	}
	for _, bad := range []string{
		"access:\n  issuers:\n    - name: staff\n      issuer: https://sso.example.com\n",
		"access:\n  issuers:\n    - name: staff\n      issuer: https://sso.example.com\n      audience: gateway\n      allow:\n        - email: a*@example.com\n",
		"access:\n  issuers:\n    - name: staff\n      issuer: https://sso.example.com\n      audience: gateway\n      scopes: [groups]\n",
		"access:\n  public: [Welcome Page]\n",
		"access:\n  issuers:\n    - name: staff\n      issuer: https://sso.example.com\n      audience: gateway\n      allow:\n        - account: github\n",
	} {
		if _, e := Load(configFile(t, bad)); e == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestStatusShowsWhoMaySee(t *testing.T) {
	ctx := context.Background()
	cat := deploy.New(storage.NewMemory())
	for _, name := range []string{"plain", "said", "welcome"} {
		r, err := cat.Publish(ctx, name, "source", deploy.Origin{Kind: "git", RepositoryID: "42-" + name, Revision: "r1"}, []deploy.InputFile{{Path: "index.html", Size: 2, Open: func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("hi")), nil
		}}})
		if err != nil {
			t.Fatal(err)
		}
		s := &deploy.Site{SchemaVersion: deploy.SchemaVersion, Name: name, Owner: "source", RepositoryID: "42-" + name, Production: r.ID}
		if name == "said" {
			s.Declared = &deploy.Declared{Revision: "r1", Access: &deploy.Access{Inherit: false, Allow: []deploy.Rule{{Email: "alice@example.com"}, {Group: "ops", Issuer: "staff"}, {Account: "github:12345", Issuer: "guests"}}}}
		}
		if err := cat.SaveSite(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	type access struct {
		Public   bool
		Revision string
		Declared *struct {
			Inherit bool
			Allow   []deploy.Rule
		}
		Problem string
	}
	status := func(file string) map[string]access {
		t.Helper()
		c, e := Load(configFile(t, file))
		if e != nil {
			t.Fatal(e)
		}
		var out bytes.Buffer
		if err := Status(ctx, c, cat, &out); err != nil {
			t.Fatal(err)
		}
		var sites []struct {
			Name   string
			Access access
		}
		if err := json.Unmarshal(out.Bytes(), &sites); err != nil {
			t.Fatal(err)
		}
		got := map[string]access{}
		for _, s := range sites {
			got[s.Name] = s.Access
		}
		return got
	}
	got := status(accessConfig)
	said := got["said"]
	if said.Revision != "r1" || said.Declared == nil || said.Declared.Inherit || len(said.Declared.Allow) != 3 || said.Declared.Allow[1].Issuer != "staff" || said.Public || said.Problem != "" {
		t.Fatalf("declared site: %+v", said)
	}
	// An account rule is shown as the other kinds are: by its key.
	c, e := Load(configFile(t, accessConfig))
	if e != nil {
		t.Fatal(e)
	}
	var out bytes.Buffer
	if err := Status(ctx, c, cat, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"account": "github:12345",`) {
		t.Fatalf("account rule not shown: %s", out.String())
	}
	if !got["welcome"].Public || got["plain"].Public || got["plain"].Declared != nil {
		t.Fatalf("public by the deployment's word: %+v", got)
	}
	got = status("base_domain: example.com\n")
	if got["said"].Problem == "" || got["plain"].Problem != "" {
		t.Fatalf("no issuer configured: %+v", got)
	}
}

func TestCommonAllowTakesAnAccount(t *testing.T) {
	c, e := Load(configFile(t, "access:\n  issuers:\n    - name: staff\n      issuer: https://sso.example.com\n      audience: gateway\n      allow:\n        - account: github:12345\n"))
	if e != nil || !reflect.DeepEqual(c.Access.Issuers[0].Allow, []deploy.Rule{{Account: "github:12345"}}) {
		t.Fatalf("common account: %+v %v", c.Access.Issuers, e)
	}
}

func TestAccessExampleLoads(t *testing.T) {
	c, e := Load("../../examples/access.yaml")
	if e != nil || len(c.Access.Issuers) != 2 || len(c.Access.Public) != 1 || c.Access.Door != nil {
		t.Fatalf("examples/access.yaml: %+v %v", c.Access, e)
	}
}

func TestDoorExampleLoads(t *testing.T) {
	c, err := Load("../../examples/door.yaml")
	if err != nil {
		t.Fatal(err)
	}
	d := c.Access.Door
	if d == nil || d.Issuer != "https://door.example.com" || len(d.Sites) != 1 ||
		d.Sites[0].PolicyIssuer != "staff" || d.Sites[0].Host != "app.example.com" {
		t.Fatal("Door example lost its site binding")
	}
}

func TestIssuerKeysFromANamedAddress(t *testing.T) {
	c, e := Load(configFile(t, "access:\n  issuers:\n    - name: guests\n      issuer: https://guests.example.io\n      audience: gateway\n      jwks: http://issuer.internal:4444/.well-known/jwks.json\n"))
	if e != nil || c.Access.Issuers[0].JWKS != "http://issuer.internal:4444/.well-known/jwks.json" {
		t.Fatalf("jwks: %+v %v", c.Access.Issuers, e)
	}
	_, e = Load(configFile(t, "access:\n  issuers:\n    - name: guests\n      issuer: https://guests.example.io\n      audience: gateway\n      jwks: issuer.internal:4444/keys\n"))
	if e == nil || !strings.Contains(e.Error(), "issuers[0]: jwks") {
		t.Fatalf("jwks not a URL: %v", e)
	}
}
