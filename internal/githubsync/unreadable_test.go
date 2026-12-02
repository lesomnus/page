package githubsync

import (
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/page/internal/deploy"
	"github.com/lesomnus/page/internal/storage"
)

func objectKeys(t *testing.T, store storage.Store, prefix string) []string {
	t.Helper()
	var keys []string
	cursor := ""
	for {
		page, err := store.List(context.Background(), prefix, cursor, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range page.Objects {
			keys = append(keys, o.Key)
		}
		if page.NextCursor == "" {
			return keys
		}
		cursor = page.NextCursor
	}
}

func objectBody(t *testing.T, store storage.Store, key string) string {
	t.Helper()
	r, _, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A record this build cannot read was written by a newer one, which will read
// it: a pass leaves it, its releases and its bodies as they are and syncs the
// other repositories.
func TestSyncLeavesARecordItCannotRead(t *testing.T) {
	ctx := context.Background()
	f, api := fixture(t)
	f.others = []repository{{ID: 43, Name: "bar.app", FullName: "acme/bar.app", DefaultBranch: "main"}}
	store := storage.NewMemory()
	cat := deploy.New(store)
	cfg := config(api.URL)
	s := newSync(t, cat, cfg)
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	mustOnce(t, s)

	// Removing bar would collect every release of it, were it read.
	if _, err := cat.RequestControl(ctx, "bar", cfg.ID, "disabled", ""); err != nil {
		t.Fatal(err)
	}
	bar, err := cat.GetSite(ctx, "bar")
	if err != nil {
		t.Fatal(err)
	}
	bar.Declared = &deploy.Declared{Revision: sha(2), Access: &deploy.Access{Inherit: true, Allow: []deploy.Rule{{Email: "placeholder@example.com"}}}}
	body, err := json.Marshal(bar)
	if err != nil {
		t.Fatal(err)
	}
	later := strings.Replace(string(body), `"email":"placeholder@example.com"`, `"badge":"gold"`, 1)
	if _, err := store.Put(ctx, deploy.SiteKey("bar"), strings.NewReader(later), int64(len(later)), "application/json"); err != nil {
		t.Fatal(err)
	}
	barObjects := objectKeys(t, store, "sources/"+cfg.ID+"/sites/bar/")
	if len(barObjects) == 0 {
		t.Fatal("bar has nothing published")
	}

	// The head moves and every grace runs out: foo is published again.
	f.mu.Lock()
	f.head, f.branches["main"] = sha(3), sha(3)
	f.mu.Unlock()
	// Two passes: a release is retired in one and collected in a later one.
	for pass := range 2 {
		now = now.Add(72 * time.Hour)
		if err := s.Once(ctx); err != nil {
			t.Fatalf("pass %d: one record failed the pass: %v", pass, err)
		}
		if got := objectBody(t, store, deploy.SiteKey("bar")); got != later {
			t.Fatalf("pass %d: the record was written over:\n%s\nwas\n%s", pass, got, later)
		}
		if got := objectKeys(t, store, "sources/"+cfg.ID+"/sites/bar/"); !reflect.DeepEqual(got, barObjects) {
			t.Fatalf("pass %d: bar's releases or bodies were collected:\n%v\nwere\n%v", pass, got, barObjects)
		}
	}
	foo := getSite(t, cat)
	production, err := cat.GetRelease(ctx, foo.Owner, foo.Name, foo.Production)
	if err != nil {
		t.Fatal(err)
	}
	if production.Origin.Revision != sha(3) {
		t.Fatalf("foo was not synced: production at %s", production.Origin.Revision)
	}
}
