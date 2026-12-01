package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/page/internal/deploy"
	"github.com/lesomnus/page/internal/storage"
)

const hostsConfig = `base_domain: example.com
hosts:
  listen: "127.0.0.1:0"
  allow: ['^[a-z0-9-]+[.]example[.]io$']
access:
  issuers:
    - name: staff
      issuer: https://sso.example.com
      audience: gateway
      on: [base]
    - name: guests
      issuer: https://guests.example.io
      audience: gateway
      on: [hosts]
`

func TestHostsConfiguration(t *testing.T) {
	c, e := Load(configFile(t, hostsConfig))
	if e != nil {
		t.Fatal(e)
	}
	if c.Hosts.Listen != "127.0.0.1:0" || !reflect.DeepEqual(c.Hosts.Allow, []string{`^[a-z0-9-]+[.]example[.]io$`}) || !reflect.DeepEqual(c.Access.Issuers[0].On, []string{"base"}) || !reflect.DeepEqual(c.Access.Issuers[1].On, []string{"hosts"}) {
		t.Fatalf("hosts: %+v, issuers %+v", c.Hosts, c.Access.Issuers)
	}
	for _, bad := range []string{
		"hosts:\n  allow: ['(']\n",
		"hosts:\n  names: [a.example.io]\n",
		"access:\n  issuers:\n    - name: staff\n      issuer: https://sso.example.com\n      audience: gateway\n      on: [public]\n",
	} {
		if _, e := Load(configFile(t, bad)); e == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestHostsExampleLoads(t *testing.T) {
	c, e := Load("../../examples/hosts.yaml")
	if e != nil || c.Hosts.Listen == "" || len(c.Hosts.Allow) == 0 || len(c.Access.Issuers) != 2 || len(c.Access.Issuers[1].On) != 1 {
		t.Fatalf("examples/hosts.yaml: %+v %+v %v", c.Hosts, c.Access, e)
	}
}

func hostsCatalog(t *testing.T) *deploy.Catalog {
	t.Helper()
	ctx := context.Background()
	cat := deploy.New(storage.NewMemory())
	since := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	claims := map[string][]deploy.HostClaim{
		"foo": {{Host: "report.example.io", Since: since}, {Host: "docs.example.com", Since: since}, {Host: "report.example.net", Since: since}},
		"bar": {{Host: "report.example.io", Since: since.Add(time.Hour)}},
	}
	for _, name := range []string{"bar", "foo"} {
		r, err := cat.Publish(ctx, name, "source", deploy.Origin{Kind: "git", RepositoryID: "42-" + name, Revision: "r1"}, []deploy.InputFile{{Path: "index.html", Size: int64(len(name)), Open: func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(name)), nil
		}}})
		if err != nil {
			t.Fatal(err)
		}
		s := &deploy.Site{SchemaVersion: deploy.SchemaVersion, Name: name, Owner: "source", RepositoryID: "42-" + name, Production: r.ID, Declared: &deploy.Declared{Revision: "r1", Hosts: claims[name]}}
		if err := cat.SaveSite(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	return cat
}

func TestStatusShowsHostsHeldAndWhyNot(t *testing.T) {
	cat := hostsCatalog(t)
	type held struct {
		Host  string
		Since time.Time
	}
	type site struct {
		Name         string
		Hosts        []held
		HostProblems []deploy.HostProblem
	}
	status := func(file string) map[string]site {
		t.Helper()
		c, e := Load(configFile(t, file))
		if e != nil {
			t.Fatal(e)
		}
		var out bytes.Buffer
		if err := Status(context.Background(), c, cat, &out); err != nil {
			t.Fatal(err)
		}
		var sites []site
		if err := json.Unmarshal(out.Bytes(), &sites); err != nil {
			t.Fatal(err)
		}
		got := map[string]site{}
		for _, s := range sites {
			got[s.Name] = s
		}
		return got
	}
	since := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	got := status(hostsConfig)
	if !reflect.DeepEqual(got["foo"].Hosts, []held{{"report.example.io", since}}) || len(got["bar"].Hosts) != 0 {
		t.Fatalf("held: %+v", got)
	}
	why := map[string]string{}
	for _, s := range got {
		for _, p := range s.HostProblems {
			why[p.Site+" "+p.Host] = p.Problem
		}
	}
	if len(why) != 3 ||
		!strings.HasPrefix(why["foo docs.example.com"], "under the base domain") ||
		why["foo report.example.net"] != "not a name this deployment lets a site take" ||
		why["bar report.example.io"] != "held by site foo since 2026-12-01T09:00:00Z" {
		t.Fatalf("problems: %+v", why)
	}

	// Without the second listener the claims are kept and shown, and said
	// to be served nowhere.
	got = status(strings.Replace(hostsConfig, "  listen: \"127.0.0.1:0\"\n", "", 1))
	if !reflect.DeepEqual(got["foo"].Hosts, []held{{"report.example.io", since}}) {
		t.Fatalf("held without a listener: %+v", got["foo"])
	}
	found := false
	for _, p := range got["foo"].HostProblems {
		found = found || (p.Host == "report.example.io" && strings.Contains(p.Problem, "not served") && strings.Contains(p.Problem, "hosts.listen"))
	}
	if !found {
		t.Fatalf("no listener not told: %+v", got["foo"].HostProblems)
	}
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func get(t *testing.T, address, host string) (int, string) {
	t.Helper()
	var last error
	for range 100 {
		r, err := http.NewRequest("GET", "http://"+address+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Host = host
		w, err := http.DefaultClient.Do(r)
		if err != nil {
			last = err
			time.Sleep(20 * time.Millisecond)
			continue
		}
		b, _ := io.ReadAll(w.Body)
		w.Body.Close()
		return w.StatusCode, string(b)
	}
	t.Fatal(last)
	return 0, ""
}

func TestServeOpensTheSecondListener(t *testing.T) {
	cat := hostsCatalog(t)
	run := func(c Config) func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- Serve(ctx, c, cat) }()
		return func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	}
	base, hosts := freeAddress(t), freeAddress(t)
	c := Config{Listen: base, BaseDomain: "example.com", RefreshInterval: time.Minute}
	c.Hosts.Listen, c.Hosts.Allow = hosts, []string{`[a-z0-9-]+[.]example[.]io`}
	stop := run(c)
	for _, tc := range []struct {
		address, host string
		status        int
		body          string
	}{
		{hosts, "report.example.io", 200, "foo"},
		{hosts, "foo.example.com", 404, ""},
		{base, "report.example.io", 404, ""},
		{base, "foo.example.com", 200, "foo"},
		{base, "bar.example.com", 200, "bar"},
	} {
		if status, body := get(t, tc.address, tc.host); status != tc.status || (status == 200 && body != tc.body) {
			t.Errorf("%s at %s: %d %q", tc.host, tc.address, status, body)
		}
	}
	stop()

	// Unset, no listener serves a taken host.
	c.Hosts.Listen, c.Listen = "", freeAddress(t)
	stop = run(c)
	defer stop()
	if status, _ := get(t, c.Listen, "report.example.io"); status != 404 {
		t.Fatalf("taken host at the only listener: %d", status)
	}
	if _, err := net.DialTimeout("tcp", hosts, 100*time.Millisecond); err == nil {
		t.Fatal("a second listener is open")
	}
}

func TestSiteServersAreHeldToLimits(t *testing.T) {
	s := siteServer(http.NotFoundHandler())
	if s.ReadHeaderTimeout != 5*time.Second || s.ReadTimeout != 30*time.Second || s.IdleTimeout != 2*time.Minute || s.MaxHeaderBytes != 64<<10 || s.WriteTimeout != 0 {
		t.Fatalf("limits: header %v read %v idle %v write %v max header %d", s.ReadHeaderTimeout, s.ReadTimeout, s.IdleTimeout, s.WriteTimeout, s.MaxHeaderBytes)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveHTTP(ctx, s, l) }()
	defer func() { cancel(); <-done }()
	send := func(size int) int {
		t.Helper()
		r, err := http.NewRequest("GET", "http://"+l.Addr().String()+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+strings.Repeat("a", size))
		w, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		w.Body.Close()
		return w.StatusCode
	}
	if code := send(8 << 10); code != http.StatusNotFound {
		t.Fatalf("a token-sized header: %d", code)
	}
	if code := send(80 << 10); code != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("headers over the limit: %d", code)
	}
}
