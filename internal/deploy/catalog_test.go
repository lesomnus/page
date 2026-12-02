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

func input(p, body string) InputFile {
	return InputFile{Path: p, Size: int64(len(body)), Open: func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }}
}
func origin(rev string) Origin {
	return Origin{Kind: "git", RepositoryID: "42", Repository: "team/foo.app", Revision: rev, Directory: "public"}
}
func siteFor(r *Release) *Site {
	return &Site{SchemaVersion: SchemaVersion, Name: r.Site, Owner: r.Owner, RepositoryID: r.Origin.RepositoryID, Repository: r.Origin.Repository, Production: r.ID, Aliases: map[string]Alias{}, Retired: map[string]time.Time{}}
}

func TestPublicationVisibilityOwnershipAndDeletion(t *testing.T) {
	ctx := context.Background()
	c := New(storage.NewMemory())
	r, err := c.Publish(ctx, "foo", "source-foo", origin("commit-1"), []InputFile{input("index.html", "old")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.GetSite(ctx, "foo"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("unpublished site visible: %v", err)
	}
	s := siteFor(r)
	if err = c.SaveSite(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err = c.DeleteRelease(ctx, s, r.ID); !errors.Is(err, ErrReferenced) {
		t.Fatalf("deleted live release: %v", err)
	}
	foreign := *s
	foreign.Owner = "another-source"
	if err = c.SaveSite(ctx, &foreign); !errors.Is(err, ErrOwnership) {
		t.Fatalf("ownership takeover: %v", err)
	}
	if _, err = c.Publish(ctx, "foo", "another-source", origin("commit-2"), []InputFile{input("index.html", "new")}); !errors.Is(err, ErrOwnership) {
		t.Fatalf("foreign publication: %v", err)
	}
	r2, err := c.Publish(ctx, "foo", "source-foo", origin("commit-2"), []InputFile{input("index.html", "new")})
	if err != nil {
		t.Fatal(err)
	}
	s.Production = r2.ID
	if err = c.SaveSite(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err = c.DeleteRelease(ctx, s, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = c.GetRelease(ctx, s.Owner, s.Name, r.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("old release remains: %v", err)
	}
	if _, err = c.GetRelease(ctx, s.Owner, s.Name, r2.ID); err != nil {
		t.Fatal(err)
	}
}

type brokenStore struct {
	storage.Store
	fail bool
}

func (b *brokenStore) Put(ctx context.Context, key string, r io.Reader, n int64, typ string) (storage.Info, error) {
	if b.fail && strings.Contains(key, "/blobs/") {
		return storage.Info{}, errors.New("upload interrupted")
	}
	return b.Store.Put(ctx, key, r, n, typ)
}

func TestInterruptedUploadKeepsPreviousPublication(t *testing.T) {
	ctx := context.Background()
	s := &brokenStore{Store: storage.NewMemory()}
	c := New(s)
	r, err := c.Publish(ctx, "foo", "source-foo", origin("good"), []InputFile{input("index.html", "old")})
	if err != nil {
		t.Fatal(err)
	}
	published := siteFor(r)
	if err = c.SaveSite(ctx, published); err != nil {
		t.Fatal(err)
	}
	s.fail = true
	if _, err = c.Publish(ctx, "foo", "source-foo", origin("broken"), []InputFile{input("index.html", "new")}); err == nil {
		t.Fatal("failed upload succeeded")
	}
	id := ReleaseID("source-foo", "foo", origin("broken"))
	if _, err = c.GetRelease(ctx, "source-foo", "foo", id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("incomplete manifest published: %v", err)
	}
	current, err := c.GetSite(ctx, "foo")
	if err != nil || current.Production != r.ID {
		t.Fatalf("old production changed: %#v %v", current, err)
	}
	all, err := c.ListReleases(ctx, "source-foo", "foo")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("pending marker not recoverable: %d", len(all))
	}
	for _, x := range all {
		if x.ID == id && x.Complete {
			t.Fatal("pending release marked complete")
		}
	}
}

func TestInvalidMetadataAndInput(t *testing.T) {
	ctx := context.Background()
	c := New(storage.NewMemory())
	for _, p := range []string{"../x", "/x", "a/../x", "a//x", "a\\x"} {
		if _, e := c.Publish(ctx, "foo", "owner", origin("rev"), []InputFile{input(p, "data")}); !errors.Is(e, ErrInvalid) {
			t.Fatalf("accepted %q: %v", p, e)
		}
	}
	bad := input("index.html", "data")
	bad.Size = 3
	if _, e := c.Publish(ctx, "foo", "owner", origin("short"), []InputFile{bad}); e == nil {
		t.Fatal("accepted changed size")
	}
	if err := c.write(ctx, SiteKey("foo"), &Site{SchemaVersion: 2, Name: "foo", Owner: "owner", RepositoryID: "42"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetSite(ctx, "foo"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown schema accepted: %v", err)
	}
}

// putCounter counts writes per key so tests can assert that a no-op pass is free.
type putCounter struct {
	storage.Store
	puts map[string]int
}

func (p *putCounter) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (storage.Info, error) {
	p.puts[key]++
	return p.Store.Put(ctx, key, r, size, contentType)
}

func TestSaveSiteSkipsUnchangedSite(t *testing.T) {
	ctx := context.Background()
	store := &putCounter{Store: storage.NewMemory(), puts: map[string]int{}}
	c := New(store)
	r, err := c.Publish(ctx, "foo", "source-foo", origin("commit-1"), []InputFile{input("index.html", "old")})
	if err != nil {
		t.Fatal(err)
	}
	s := siteFor(r)
	if err = c.SaveSite(ctx, s); err != nil {
		t.Fatal(err)
	}
	first := s.UpdatedAt
	again := siteFor(r)
	if err = c.SaveSite(ctx, again); err != nil {
		t.Fatal(err)
	}
	if n := store.puts[SiteKey("foo")]; n != 1 {
		t.Fatalf("unchanged site written %d times", n)
	}
	if !again.UpdatedAt.Equal(first) {
		t.Fatalf("no-op save moved UpdatedAt %v→%v", first, again.UpdatedAt)
	}
	r2, err := c.Publish(ctx, "foo", "source-foo", origin("commit-2"), []InputFile{input("index.html", "new")})
	if err != nil {
		t.Fatal(err)
	}
	changed := siteFor(r2)
	if err = c.SaveSite(ctx, changed); err != nil {
		t.Fatal(err)
	}
	if n := store.puts[SiteKey("foo")]; n != 2 {
		t.Fatalf("changed site written %d times in total, want 2", n)
	}
	got, err := c.GetSite(ctx, "foo")
	if err != nil || got.Production != r2.ID || !got.UpdatedAt.After(first) {
		t.Fatalf("changed site not stored: %+v %v", got, err)
	}
}

func TestCollectBlobsKeepsBodiesOfRemainingReleases(t *testing.T) {
	ctx := context.Background()
	store := storage.NewMemory()
	c := New(store)
	old, err := c.Publish(ctx, "foo", "source-foo", origin("old"), []InputFile{input("index.html", "old"), input("shared.js", "same")})
	if err != nil {
		t.Fatal(err)
	}
	cur, err := c.Publish(ctx, "foo", "source-foo", origin("new"), []InputFile{input("index.html", "new"), input("shared.js", "same")})
	if err != nil {
		t.Fatal(err)
	}
	s := siteFor(cur)
	if err = c.SaveSite(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err = c.DeleteRelease(ctx, s, old.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := c.CollectBlobs(ctx, s); err != nil || n != 0 {
		t.Fatalf("collected bodies inside the grace period: %d %v", n, err)
	}
	c.clock = func() time.Time { return time.Now().Add(BlobGrace + time.Minute) }
	if n, err := c.CollectBlobs(ctx, s); err != nil || n != 1 {
		t.Fatalf("collected %d bodies, want only the old index.html: %v", n, err)
	}
	if _, err := store.Stat(ctx, BlobKey(old.Owner, old.Site, old.Files["index.html"].SHA256)); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("unreferenced body kept: %v", err)
	}
	for _, f := range cur.Files {
		if _, err := store.Stat(ctx, BlobKey(cur.Owner, cur.Site, f.SHA256)); err != nil {
			t.Fatalf("body of the remaining release collected: %s %v", f.Path, err)
		}
	}
	foreign := *s
	foreign.Owner = "another-source"
	if _, err := c.CollectBlobs(ctx, &foreign); !errors.Is(err, ErrOwnership) {
		t.Fatalf("collected another source's bodies: %v", err)
	}
}

func TestSiteKeepsItsDeclaration(t *testing.T) {
	ctx := context.Background()
	c := New(storage.NewMemory())
	r, err := c.Publish(ctx, "foo", "source-foo", origin("commit-1"), []InputFile{input("index.html", "old")})
	if err != nil {
		t.Fatal(err)
	}
	s := siteFor(r)
	s.Declared = &Declared{Revision: "commit-1", Access: &Access{Allow: []Rule{{Email: "*@example.com"}, {Group: "ops", Issuer: "staff"}, {Account: "github:12345"}}}, Hosts: []HostClaim{{Host: "docs.example.io", Since: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}}}
	if err = c.SaveSite(ctx, s); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetSite(ctx, "foo")
	if err != nil || got.Declared == nil || got.Declared.Revision != "commit-1" || len(got.Declared.Access.Allow) != 3 || got.Declared.Access.Allow[2].Account != "github:12345" || got.Declared.Access.Inherit {
		t.Fatalf("declaration not kept: %+v %v", got.Declared, err)
	}
	for _, bad := range []*Declared{
		{Access: &Access{Allow: []Rule{}}},
		{Revision: "commit-1", Access: &Access{Allow: []Rule{{Email: "a@example.com", Group: "ops"}}}},
		{Revision: "commit-1", Access: &Access{Allow: []Rule{{Email: "a*@example.com"}}}},
		{Revision: "commit-1", Access: &Access{Allow: []Rule{{Account: "github:"}}}},
		{Revision: "commit-1", Access: &Access{Allow: []Rule{{Account: "github:12345", Group: "ops"}}}},
		{Revision: "commit-1", Hosts: []HostClaim{{Host: "docs example", Since: time.Now()}}},
		{Revision: "commit-1", Hosts: []HostClaim{{Host: "Docs.example.io", Since: time.Now()}}},
		{Revision: "commit-1", Hosts: []HostClaim{{Host: "docs.example.io"}}},
		{Revision: "commit-1", Hosts: []HostClaim{{Host: "docs.example.io", Since: time.Now()}, {Host: "docs.example.io", Since: time.Now()}}},
	} {
		s := siteFor(r)
		s.Declared = bad
		if err := c.SaveSite(ctx, s); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid declaration %+v saved: %v", bad, err)
		}
	}
}
