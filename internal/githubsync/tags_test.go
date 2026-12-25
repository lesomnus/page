package githubsync

import (
	"archive/tar"
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/page/internal/deploy"
	"github.com/lesomnus/page/internal/storage"
	"gopkg.in/yaml.v3"
)

func TestRetainTags(t *testing.T) {
	all := []string{
		"v1.0.0", "v1.0.1", "v1.1.0", "v1.2.0", "v1.2.1",
		"v2.0.0", "v2.0.1", "v2.1.0-rc.1", "v2.1.0-rc.2",
		"nightly", "v2",
	}
	cases := []struct {
		name   string
		tags   []string
		policy SemverRetention
		kept   []string
		lines  map[string]string // line name -> tag it stands at
	}{
		{
			name:   "newest lines and newest patch of each",
			tags:   all,
			policy: SemverRetention{Minors: 3, Patches: 1},
			// 2.1 has no release yet, so its newest prerelease is its version.
			kept: []string{"nightly", "v1.2.1", "v2", "v2.0.1", "v2.1.0-rc.2"},
		},
		{
			name:   "zero is no limit, and a released line drops its prereleases",
			tags:   append([]string{"v2.1.0"}, all...),
			policy: SemverRetention{},
			kept:   []string{"nightly", "v1.0.0", "v1.0.1", "v1.1.0", "v1.2.0", "v1.2.1", "v2", "v2.0.0", "v2.0.1", "v2.1.0"},
		},
		{
			name:   "several patches of one line",
			tags:   []string{"v1.0.0", "v1.0.1", "v1.0.2", "v0.9.0"},
			policy: SemverRetention{Minors: 1, Patches: 2},
			kept:   []string{"v1.0.1", "v1.0.2"},
		},
		{
			name:   "versions compare as numbers and lines count across majors",
			tags:   []string{"v1.9.0", "v1.10.0", "v2.0.0", "v10.0.0"},
			policy: SemverRetention{Minors: 2},
			kept:   []string{"v10.0.0", "v2.0.0"},
		},
		{
			name:   "one version under two names fills one place",
			tags:   []string{"1.0.0", "v1.0.0", "v1.0.0+build.5", "v0.9.9"},
			policy: SemverRetention{Minors: 1, Patches: 1},
			kept:   []string{"1.0.0", "v1.0.0", "v1.0.0+build.5"},
		},
		{
			name:   "tags that are not whole versions are left alone",
			tags:   []string{"v1", "v1.2", "v01.2.3", "release-1.0.0", "V1.0.0", "v1.0.0"},
			policy: SemverRetention{Minors: 1, Patches: 1},
			kept:   []string{"V1.0.0", "release-1.0.0", "v01.2.3", "v1", "v1.0.0", "v1.2"},
		},
		{
			name:   "line names stand at the newest release and never at a prerelease",
			tags:   all,
			policy: SemverRetention{Minors: 3, Patches: 1, LineAliases: true},
			kept:   []string{"nightly", "v1.2.1", "v2", "v2.0.1", "v2.1.0-rc.2"},
			lines:  map[string]string{"v1.2": "v1.2.1", "v2.0": "v2.0.1"},
		},
		{
			name:   "a line name follows the tag's own prefix and yields to a real tag",
			tags:   []string{"1.4.2", "v1.4.2", "v1.3.0", "v1.3"},
			policy: SemverRetention{LineAliases: true},
			kept:   []string{"1.4.2", "v1.3", "v1.3.0", "v1.4.2"},
			lines:  map[string]string{"1.4": "1.4.2", "v1.4": "v1.4.2"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Reversed input must give the same answer: GitHub's order is not ours.
			for _, reverse := range []bool{false, true} {
				names := map[string]bool{}
				var tags []namedCommit
				for i, name := range c.tags {
					names[name] = true
					tags = append(tags, namedCommit{Name: name, Commit: commitID{sha(100 + i)}})
				}
				at := map[string]string{}
				for _, tag := range tags {
					at[tag.Commit.SHA] = tag.Name
				}
				if reverse {
					sort.SliceStable(tags, func(i, j int) bool { return i > j })
				}
				kept, lines := retainTags(tags, names, c.policy)
				var got []string
				for _, k := range kept {
					got = append(got, k.Name)
				}
				if !reflect.DeepEqual(got, c.kept) {
					t.Fatalf("kept %v, want %v", got, c.kept)
				}
				gotLines := map[string]string{}
				for _, l := range lines {
					gotLines[l.Name] = at[l.Commit.SHA]
				}
				if len(gotLines) != len(c.lines) || (len(c.lines) > 0 && !reflect.DeepEqual(gotLines, c.lines)) {
					t.Fatalf("lines %v, want %v", gotLines, c.lines)
				}
			}
		})
	}
}

func TestTagRetentionConfigurationKeys(t *testing.T) {
	d := yaml.NewDecoder(strings.NewReader("tags: ['v*']\ntag_retention:\n  semver:\n    minors: 3\n    patches: 1\n    line_aliases: true\n"))
	d.KnownFields(true)
	var cfg Config
	if err := d.Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.TagRetention == nil || cfg.TagRetention.Semver == nil || *cfg.TagRetention.Semver != (SemverRetention{Minors: 3, Patches: 1, LineAliases: true}) {
		t.Fatalf("decoded %+v", cfg.TagRetention)
	}
}

func TestTagRetentionRejectsNegativeLimits(t *testing.T) {
	for _, policy := range []SemverRetention{{Minors: -1}, {Patches: -1}} {
		cfg := config("https://api.github.com")
		cfg.TagRetention = &TagRetention{Semver: &policy}
		if _, err := New(deploy.New(storage.NewMemory()), cfg); err == nil {
			t.Fatalf("accepted %+v", policy)
		}
	}
}

// tagged adds a tagged commit that is on no branch, so only its tag publishes it.
func (f *fakeGitHub) tagged(t *testing.T, name string, n int) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	id := sha(n)
	f.tags[name] = id
	f.parents[id] = []string{}
	f.manifests[id] = "schemaVersion: 1\npublish:\n  directory: public\n"
	f.archives[id] = tarball(t, []tarEntry{{"public/index.html", "snapshot-" + id, tar.TypeReg}})
}

func tagAliases(site *deploy.Site) map[string]string {
	out := map[string]string{}
	for _, a := range site.Aliases {
		if a.Kind == "tag" {
			out[a.Name] = a.Revision
		}
	}
	return out
}

func TestTagRetentionPublishesOnlyKeptTagsAndCollectsTheRest(t *testing.T) {
	ctx := context.Background()
	f, api := fixture(t)
	f.tagged(t, "v1.0.0", 20)
	f.tagged(t, "v1.0.1", 21)
	f.tagged(t, "v1.1.0", 22)
	cat := deploy.New(storage.NewMemory())
	cfg := config(api.URL)
	cfg.TagRetention = &TagRetention{Semver: &SemverRetention{Minors: 2, Patches: 1, LineAliases: true}}
	s := newSync(t, cat, cfg)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	mustOnce(t, s)

	site := getSite(t, cat)
	want := map[string]string{
		"refs/tags/v1.0":   sha(1), // the fixture's own tag: not a whole version, left alone
		"refs/tags/v1.0.1": sha(21),
		"refs/tags/v1.1.0": sha(22),
		"refs/tags/v1.1":   sha(22), // line name; v1.0 is a real tag and keeps its commit
	}
	if got := tagAliases(site); !reflect.DeepEqual(got, want) {
		t.Fatalf("tag aliases %v, want %v", got, want)
	}
	if _, exists := site.Aliases[deploy.AliasToken("commit", sha(20))]; exists {
		t.Fatal("a tag outside the policy was published")
	}
	f.mu.Lock()
	reads := f.archiveReads
	f.mu.Unlock()
	// main (2), its parent (1), feature/login (4) and the two kept tags.
	if reads != 5 {
		t.Fatalf("archive reads %d, want 5: a tag outside the policy must not be downloaded", reads)
	}
	withdrawn := site.Aliases[deploy.AliasToken("tag", "refs/tags/v1.1.0")].Release

	// A newer patch takes the line: the tag before it is withdrawn at once and
	// the line name moves, while the bytes wait out the grace period.
	f.tagged(t, "v1.1.1", 23)
	mustOnce(t, s)
	site = getSite(t, cat)
	want["refs/tags/v1.1.1"], want["refs/tags/v1.1"] = sha(23), sha(23)
	delete(want, "refs/tags/v1.1.0")
	if got := tagAliases(site); !reflect.DeepEqual(got, want) {
		t.Fatalf("after a new patch: tag aliases %v, want %v", got, want)
	}
	if _, exists := site.Aliases[deploy.AliasToken("commit", sha(22))]; exists {
		t.Fatal("the withdrawn tag kept its commit alias")
	}
	if _, err := cat.GetRelease(ctx, site.Owner, site.Name, withdrawn); err != nil {
		t.Fatalf("withdrawn release deleted before the grace period: %v", err)
	}
	now = now.Add(2 * time.Second)
	mustOnce(t, s)
	if _, err := cat.GetRelease(ctx, site.Owner, site.Name, withdrawn); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("withdrawn release not collected after the grace period: %v", err)
	}

	// Without the policy every matched tag is published again, from GitHub.
	cfg.TagRetention = nil
	s = newSync(t, cat, cfg)
	s.now = func() time.Time { return now }
	mustOnce(t, s)
	got := tagAliases(getSite(t, cat))
	for _, name := range []string{"refs/tags/v1.0.0", "refs/tags/v1.0.1", "refs/tags/v1.1.0", "refs/tags/v1.1.1"} {
		if got[name] == "" {
			t.Fatalf("%s not published without the policy: %v", name, got)
		}
	}
	if _, exists := got["refs/tags/v1.1"]; exists {
		t.Fatal("line name outlived the policy")
	}
}
