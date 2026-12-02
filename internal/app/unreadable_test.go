package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/page/internal/deploy"
)

func TestStatusShowsARecordItCannotRead(t *testing.T) {
	ctx := context.Background()
	cat := hostsCatalog(t)
	since := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	r, err := cat.Publish(ctx, "baz", "source", deploy.Origin{Kind: "git", RepositoryID: "42-baz", Revision: "r1"}, []deploy.InputFile{{Path: "index.html", Size: 3, Open: func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("baz")), nil
	}}})
	if err != nil {
		t.Fatal(err)
	}
	baz := &deploy.Site{SchemaVersion: deploy.SchemaVersion, Name: "baz", Owner: "source", RepositoryID: "42-baz", Production: r.ID, Declared: &deploy.Declared{Revision: "r1", Hosts: []deploy.HostClaim{{Host: "baz.example.io", Since: since}}}}
	if err := cat.SaveSite(ctx, baz); err != nil {
		t.Fatal(err)
	}
	c, err := Load(configFile(t, hostsConfig))
	if err != nil {
		t.Fatal(err)
	}
	status := func() map[string]json.RawMessage {
		t.Helper()
		var out bytes.Buffer
		if err := Status(ctx, c, cat, &out); err != nil {
			t.Fatalf("status: %v", err)
		}
		var sites []json.RawMessage
		if err := json.Unmarshal(out.Bytes(), &sites); err != nil {
			t.Fatal(err)
		}
		got := map[string]json.RawMessage{}
		for _, s := range sites {
			var named struct{ Name string }
			if err := json.Unmarshal(s, &named); err != nil {
				t.Fatal(err)
			}
			got[named.Name] = s
		}
		return got
	}
	before := status()

	// What a newer build may write: a rule of a kind this build does not know.
	baz.Declared.Access = &deploy.Access{Inherit: true, Allow: []deploy.Rule{{Email: "placeholder@example.com"}}}
	body, err := json.Marshal(baz)
	if err != nil {
		t.Fatal(err)
	}
	later := strings.Replace(string(body), `"email":"placeholder@example.com"`, `"badge":"gold"`, 1)
	if _, err := cat.Store.Put(ctx, deploy.SiteKey("baz"), strings.NewReader(later), int64(len(later)), "application/json"); err != nil {
		t.Fatal(err)
	}
	after := status()
	for _, name := range []string{"foo", "bar"} {
		var a, b any
		json.Unmarshal(before[name], &a)
		json.Unmarshal(after[name], &b)
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("%s changed:\n%s\nwas\n%s", name, after[name], before[name])
		}
	}
	var shown struct {
		Name          string
		URL           string
		RecordProblem string
		Hosts         []struct {
			Host  string
			Since time.Time
		}
	}
	if err := json.Unmarshal(after["baz"], &shown); err != nil {
		t.Fatal(err)
	}
	if shown.URL != "https://baz.example.com" ||
		!strings.HasPrefix(shown.RecordProblem, "its record cannot be read by this build, and it is not served: ") ||
		!strings.Contains(shown.RecordProblem, "access.allow[0]: a rule names an email, a group or an account") ||
		len(shown.Hosts) != 1 || shown.Hosts[0].Host != "baz.example.io" || !shown.Hosts[0].Since.Equal(since) {
		t.Fatalf("baz: %s", after["baz"])
	}
	if strings.Contains(string(after["baz"]), "gold") {
		t.Fatalf("status quotes the record: %s", after["baz"])
	}
}
