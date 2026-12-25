package githubsync

import (
	"sort"
	"strings"

	"golang.org/x/mod/semver"
)

// TagRetention narrows the tags that Config.Tags matched to the ones that stay
// published. Without it every matched tag is published for as long as it exists.
type TagRetention struct {
	Semver *SemverRetention `yaml:"semver,omitempty"`
}

// SemverRetention keeps the newest release lines and the newest versions of
// each. A line is a major.minor pair, counted across majors. Zero is no limit.
//
// Only a tag that is a whole MAJOR.MINOR.PATCH version, with or without a
// leading "v", is a version here. Any other matched tag, such as "nightly" or a
// hand-moved "v2", has no order to be counted in and stays published.
//
// A prerelease is kept only while its line has no release: until then the
// prereleases are the line's versions, and after it they are withdrawn.
type SemverRetention struct {
	Minors  int `yaml:"minors"`
	Patches int `yaml:"patches"`
	// LineAliases also publishes each kept line under its major.minor name,
	// as the tag "v2.0" would be, at the line's newest release. The name moves
	// when a newer patch is tagged. A real tag of that name is left as it is.
	LineAliases bool `yaml:"line_aliases"`
}

type taggedVersion struct {
	tag namedCommit
	// version is the tag in the form semver compares, without build metadata.
	version string
	// prefix is the "v" the tag was written with, or nothing.
	prefix string
}

func parseVersion(tag namedCommit) (taggedVersion, bool) {
	prefix, rest := "", tag.Name
	if strings.HasPrefix(rest, "v") {
		prefix, rest = "v", rest[1:]
	}
	v := "v" + rest
	if !semver.IsValid(v) {
		return taggedVersion{}, false
	}
	// Canonical completes a shorthand such as v2 or v2.0; those are not versions here.
	core := strings.TrimSuffix(v, semver.Build(v))
	if semver.Canonical(v) != core {
		return taggedVersion{}, false
	}
	return taggedVersion{tag: tag, version: core, prefix: prefix}, true
}

// retainTags returns the matched tags that stay published and, when the policy
// asks for them, the line names to publish as tags. names holds every tag of the
// repository, matched or not, so that a line name never stands in for a real tag.
// The result depends only on the tags listed, not on their order.
func retainTags(matched []namedCommit, names map[string]bool, policy SemverRetention) (kept, lines []namedCommit) {
	byLine := map[string][]taggedVersion{}
	for _, tag := range matched {
		v, ok := parseVersion(tag)
		if !ok {
			kept = append(kept, tag)
			continue
		}
		line := semver.MajorMinor(v.version)
		byLine[line] = append(byLine[line], v)
	}
	order := make([]string, 0, len(byLine))
	for line := range byLine {
		order = append(order, line)
	}
	sort.Slice(order, func(i, j int) bool { return semver.Compare(order[i], order[j]) > 0 })
	if policy.Minors > 0 && len(order) > policy.Minors {
		order = order[:policy.Minors]
	}
	aliased := map[string]bool{}
	for _, line := range order {
		versions := byLine[line]
		released := versions[:0:0]
		for _, v := range versions {
			if semver.Prerelease(v.version) == "" {
				released = append(released, v)
			}
		}
		stable := len(released) > 0
		if stable {
			versions = released
		}
		// Newest first; tags of one version (v1.0.0 and 1.0.0) stay together by name.
		sort.Slice(versions, func(i, j int) bool {
			if c := semver.Compare(versions[i].version, versions[j].version); c != 0 {
				return c > 0
			}
			return versions[i].tag.Name < versions[j].tag.Name
		})
		distinct := 0
		for i, v := range versions {
			if i == 0 || v.version != versions[i-1].version {
				distinct++
			}
			if policy.Patches > 0 && distinct > policy.Patches {
				break
			}
			kept = append(kept, v.tag)
			if !policy.LineAliases || !stable || distinct != 1 {
				continue
			}
			name := v.prefix + strings.TrimPrefix(line, "v")
			if names[name] || aliased[name] {
				continue
			}
			aliased[name] = true
			lines = append(lines, namedCommit{Name: name, Commit: v.tag.Commit})
		}
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].Name < kept[j].Name })
	sort.Slice(lines, func(i, j int) bool { return lines[i].Name < lines[j].Name })
	return kept, lines
}
