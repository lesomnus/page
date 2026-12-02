package deploy

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/page/internal/storage"
)

// unreachableStore fails what the test names, as storage does when it cannot
// be reached, not as a record does when it is not one.
type unreachableStore struct {
	storage.Store
	list bool
	get  string
}

func (s *unreachableStore) List(ctx context.Context, prefix, cursor string, limit int) (storage.Page, error) {
	if s.list {
		return storage.Page{}, errors.New("storage unreachable")
	}
	return s.Store.List(ctx, prefix, cursor, limit)
}

func (s *unreachableStore) Get(ctx context.Context, key string) (io.ReadCloser, storage.Info, error) {
	if key == s.get {
		return nil, storage.Info{}, errors.New("storage unreachable")
	}
	return s.Store.Get(ctx, key)
}

func putRaw(t *testing.T, store storage.Store, key, body string) {
	t.Helper()
	if _, err := store.Put(context.Background(), key, strings.NewReader(body), int64(len(body)), "application/json"); err != nil {
		t.Fatal(err)
	}
}

// laterRecord is what a newer build may write: a rule of a kind this build
// does not know, which to this build is an empty rule, and a name it holds.
const laterRecord = `{"schemaVersion":1,"name":"bar","owner":"source","repositoryId":"42-bar","production":"","aliases":{},` +
	`"declared":{"revision":"head","access":{"inherit":true,"allow":[{"badge":"gold"}]},"hosts":[{"host":"report.example.io","since":"2026-12-01T09:00:00Z"}]}}`

func TestOneUnreadableRecordIsItsSiteAlone(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, body  string
		claimsKnown bool
	}{
		{"a rule of no known kind", laterRecord, true},
		{"not a record at all", `{"schemaVersion":1,"name":"bar",`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &unreachableStore{Store: storage.NewMemory()}
			c := New(store)
			for _, name := range []string{"alpha", "zeta"} {
				if err := c.SaveSite(ctx, &Site{SchemaVersion: SchemaVersion, Name: name, Owner: "source", RepositoryID: "42-" + name}); err != nil {
					t.Fatal(err)
				}
			}
			putRaw(t, store, SiteKey("bar"), tc.body)

			sites, unreadable, err := c.ListSites(ctx)
			if err != nil {
				t.Fatalf("one record stopped the listing: %v", err)
			}
			if len(sites) != 2 || sites[0].Name != "alpha" || sites[1].Name != "zeta" {
				t.Fatalf("listed: %+v", sites)
			}
			if len(unreadable) != 1 || unreadable[0].Name != "bar" || !errors.Is(unreadable[0].Err, ErrInvalid) {
				t.Fatalf("unreadable: %+v", unreadable)
			}
			bar := unreadable[0]
			if bar.ClaimsKnown != tc.claimsKnown {
				t.Fatalf("claims known: %v", bar.ClaimsKnown)
			}
			if tc.claimsKnown {
				since := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
				if len(bar.Claims) != 1 || bar.Claims[0].Host != "report.example.io" || !bar.Claims[0].Since.Equal(since) || bar.Owner != "source" {
					t.Fatalf("what was read of it: %+v", bar)
				}
			}

			// Storage that cannot be listed or read is not one site's problem.
			store.get = SiteKey("zeta")
			if _, _, err := c.ListSites(ctx); err == nil || errors.Is(err, ErrInvalid) {
				t.Fatalf("a read that failed was taken for a record: %v", err)
			}
			store.get, store.list = "", true
			if _, _, err := c.ListSites(ctx); err == nil {
				t.Fatal("a listing that failed succeeded")
			}
			store.list = false
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if _, _, err := c.ListSites(cancelled); err == nil {
				t.Fatal("a cancelled listing succeeded")
			}
		})
	}
}
