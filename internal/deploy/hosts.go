package deploy

import (
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ValidHost reports whether s is a whole host name as page serves one:
// lowercase, at most 253 characters, every label a DNS label, not an address.
func ValidHost(s string) bool {
	if len(s) == 0 || len(s) > 253 || net.ParseIP(s) != nil {
		return false
	}
	for _, part := range strings.Split(s, ".") {
		if !ValidName(part) {
			return false
		}
	}
	return true
}

// HostPatterns are the names a deployment lets a site take: regular
// expressions, each matched against the whole name. None admits nothing.
type HostPatterns []*regexp.Regexp

// CompileHostPatterns anchors each pattern at both ends, so that a pattern
// written without ^ and $ still has to match the whole name.
func CompileHostPatterns(field string, patterns []string) (HostPatterns, error) {
	out := make(HostPatterns, 0, len(patterns))
	for i, p := range patterns {
		if p == "" {
			return nil, fmt.Errorf("%s[%d]: empty pattern", field, i)
		}
		re, err := regexp.Compile(`^(?:` + p + `)$`)
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: %v", field, i, err)
		}
		out = append(out, re)
	}
	return out, nil
}

func (p HostPatterns) admit(host string) bool {
	for _, re := range p {
		if re.MatchString(host) {
			return true
		}
	}
	return false
}

// HeldHost is a name a site holds: its own claim, admitted by the deployment
// and earlier than any other site's.
type HeldHost struct {
	Site  string
	Host  string
	Since time.Time
}

// HostProblem tells why a site does not hold a name it declares.
type HostProblem struct {
	Site    string `json:"site"`
	Host    string `json:"host"`
	Problem string `json:"problem"`
}

type HostPlan struct {
	Held     []HeldHost // by host
	Problems []HostProblem
}

// PlanHosts is shared by HTTP serving and status output. It decides which site
// holds each declared name and never fails: a name a site may not have is a
// problem of that site's name, and every other name and site is planned as if
// it had not been declared. A disabled site keeps its claims, as it keeps its
// production name; serving leaves out what such a site holds.
func PlanHosts(sites []*Site, baseDomain string, allow HostPatterns) HostPlan {
	baseDomain = strings.TrimSuffix(strings.ToLower(baseDomain), ".")
	type claim struct {
		site  string
		since time.Time
	}
	claims := map[string][]claim{}
	plan := HostPlan{}
	problem := func(site, host, why string) {
		plan.Problems = append(plan.Problems, HostProblem{site, host, why})
	}
	for _, s := range sites {
		if s.Declared == nil {
			continue
		}
		for _, c := range s.Declared.Hosts {
			switch {
			case !ValidHost(c.Host):
				problem(s.Name, c.Host, "not a host name")
			case baseDomain != "" && (c.Host == baseDomain || strings.HasSuffix(c.Host, "."+baseDomain)):
				problem(s.Name, c.Host, "under the base domain "+baseDomain+", whose names are this deployment's sites' and previews'")
			case !allow.admit(c.Host):
				problem(s.Name, c.Host, "not a name this deployment lets a site take")
			default:
				claims[c.Host] = append(claims[c.Host], claim{s.Name, c.Since})
			}
		}
	}
	hosts := make([]string, 0, len(claims))
	for host := range claims {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	for _, host := range hosts {
		cs := claims[host]
		// The first claim keeps the name; the site's name decides a tie.
		sort.Slice(cs, func(i, j int) bool {
			if !cs[i].since.Equal(cs[j].since) {
				return cs[i].since.Before(cs[j].since)
			}
			return cs[i].site < cs[j].site
		})
		first := cs[0]
		plan.Held = append(plan.Held, HeldHost{first.site, host, first.since})
		for _, c := range cs[1:] {
			problem(c.site, host, fmt.Sprintf("held by site %s since %s", first.site, first.since.UTC().Format(time.RFC3339)))
		}
	}
	sort.SliceStable(plan.Problems, func(i, j int) bool {
		a, b := plan.Problems[i], plan.Problems[j]
		if a.Site != b.Site {
			return a.Site < b.Site
		}
		return a.Host < b.Host
	})
	return plan
}
