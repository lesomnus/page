package deploy

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func claiming(name string, claims ...HostClaim) *Site {
	s := previewSite(name)
	s.Declared = &Declared{Revision: "head", Hosts: claims}
	return s
}

func allowing(t *testing.T, patterns ...string) HostPatterns {
	t.Helper()
	p, err := CompileHostPatterns("hosts.allow", patterns)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFirstClaimKeepsAHost(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	allow := allowing(t, `[a-z0-9-]+[.]example[.]io`)
	for _, tt := range []struct {
		name          string
		sites         []*Site
		holder, loser string
	}{
		{"the earlier is later by name", []*Site{claiming("alpha", HostClaim{"report.example.io", t2}), claiming("zeta", HostClaim{"report.example.io", t1})}, "zeta", "alpha"},
		{"the earlier is first by name", []*Site{claiming("zeta", HostClaim{"report.example.io", t2}), claiming("alpha", HostClaim{"report.example.io", t1})}, "alpha", "zeta"},
		{"a tie goes by name", []*Site{claiming("zeta", HostClaim{"report.example.io", t1}), claiming("alpha", HostClaim{"report.example.io", t1})}, "alpha", "zeta"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan := PlanHosts(tt.sites, nil, "example.com", allow)
			if len(plan.Held) != 1 || plan.Held[0].Site != tt.holder || plan.Held[0].Host != "report.example.io" {
				t.Fatalf("held: %+v", plan.Held)
			}
			since := plan.Held[0].Since
			want := []HostProblem{{tt.loser, "report.example.io", "held by site " + tt.holder + " since " + since.Format(time.RFC3339)}}
			if !reflect.DeepEqual(plan.Problems, want) {
				t.Fatalf("problems %+v, want %+v", plan.Problems, want)
			}
		})
	}
}

func TestHostProblemsAreTheirSitesOnly(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	sites := []*Site{
		claiming("foo", HostClaim{"report.example.io", t1}, HostClaim{"docs.example.com", t1}, HostClaim{"example.com", t1}, HostClaim{"report.example.net", t1}),
		claiming("bar", HostClaim{"report.example.io", t1.Add(time.Second)}, HostClaim{"bar.example.io", t1}),
		previewSite("plain"),
	}
	plan := PlanHosts(sites, nil, "Example.com.", allowing(t, `[a-z0-9-]+[.]example[.]io`))
	held := map[string]string{}
	for _, h := range plan.Held {
		held[h.Host] = h.Site
	}
	if !reflect.DeepEqual(held, map[string]string{"report.example.io": "foo", "bar.example.io": "bar"}) {
		t.Fatalf("held: %+v", plan.Held)
	}
	why := map[string]string{}
	for _, p := range plan.Problems {
		why[p.Site+" "+p.Host] = p.Problem
	}
	if len(why) != 4 ||
		!strings.HasPrefix(why["foo docs.example.com"], "under the base domain example.com") ||
		!strings.HasPrefix(why["foo example.com"], "under the base domain") ||
		why["foo report.example.net"] != "not a name this deployment lets a site take" ||
		!strings.HasPrefix(why["bar report.example.io"], "held by site foo since ") {
		t.Fatalf("problems: %+v", plan.Problems)
	}

	// With nothing allowed every name is a problem, and none is held.
	plan = PlanHosts(sites, nil, "example.com", nil)
	if len(plan.Held) != 0 || len(plan.Problems) != 6 {
		t.Fatalf("nothing allowed: %+v", plan)
	}
}

func TestHostPatternsMatchTheWholeName(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	plan := PlanHosts([]*Site{claiming("foo", HostClaim{"docs.example.io", t1}, HostClaim{"example.io", t1}, HostClaim{"example.io.evil.example", t1})}, nil, "example.com", allowing(t, `example[.]io`))
	if len(plan.Held) != 1 || plan.Held[0].Host != "example.io" || len(plan.Problems) != 2 {
		t.Fatalf("a pattern matched part of a name: %+v", plan)
	}
	if _, err := CompileHostPatterns("hosts.allow", []string{"("}); err == nil {
		t.Fatal("invalid pattern accepted")
	}
	if _, err := CompileHostPatterns("hosts.allow", []string{""}); err == nil {
		t.Fatal("empty pattern accepted")
	}
}

func TestAnUnreadableRecordKeepsItsHosts(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	allow := allowing(t, `[a-z0-9-]+[.]example[.]io`)
	sites := []*Site{claiming("alpha", HostClaim{"report.example.io", t1.Add(time.Hour)}, HostClaim{"alpha.example.io", t1})}

	// What can be read of it, it keeps: a later claim does not take the name.
	known := []UnreadableSite{{Name: "bar", Claims: []HostClaim{{"report.example.io", t1}}, ClaimsKnown: true}}
	plan := PlanHosts(sites, known, "example.com", allow)
	want := []HeldHost{{"alpha", "alpha.example.io", t1}, {"bar", "report.example.io", t1}}
	if !reflect.DeepEqual(plan.Held, want) {
		t.Fatalf("held %+v, want %+v", plan.Held, want)
	}
	if len(plan.Problems) != 1 || plan.Problems[0].Site != "alpha" || !strings.HasPrefix(plan.Problems[0].Problem, "held by site bar since ") {
		t.Fatalf("problems: %+v", plan.Problems)
	}

	// Nothing can be read of it: it may hold any name, so nobody holds one.
	unknown := append(known, UnreadableSite{Name: "baz"})
	plan = PlanHosts(sites, unknown, "example.com", allow)
	if len(plan.Held) != 0 {
		t.Fatalf("held while a record says nothing: %+v", plan.Held)
	}
	why := map[string]string{}
	for _, p := range plan.Problems {
		why[p.Site+" "+p.Host] = p.Problem
	}
	const held = "held by no site while the record of site baz cannot be read by this build: it may hold the name"
	if len(why) != 3 || why["alpha report.example.io"] != held || why["alpha alpha.example.io"] != held || why["bar report.example.io"] != held {
		t.Fatalf("problems: %+v", plan.Problems)
	}
}
