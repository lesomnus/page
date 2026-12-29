package serving

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/lesomnus/page/internal/deploy"
	"github.com/lesomnus/page/internal/door"
	"github.com/lesomnus/page/internal/idtoken"
)

// Access is the deployment's side of who may see a site: how a request shows
// who it is (issuers), what each issuer's people may see everywhere (allow),
// and the sites served with no sign-in at all (public).
type Access struct {
	Issuers []AccessIssuer `yaml:"issuers,omitempty"`
	Public  []string       `yaml:"public,omitempty"`
	Door    *DoorAccess    `yaml:"door,omitempty"`
}

type AccessIssuer struct {
	idtoken.Issuer `yaml:",inline"`
	// Allow is the common allow for whoever this issuer signed in; a site
	// keeps it out with `inherit: false`.
	Allow []deploy.Rule `yaml:"allow,omitempty"`
	// On names the listeners that take this issuer's tokens: `base`, `hosts`
	// or both, the default. Elsewhere its tokens are as no issuer's.
	On []string `yaml:"on,omitempty"`
}

// Validate checks the configuration without any request to an issuer.
func (a Access) Validate() error {
	return a.ValidateFor("")
}

// ValidateFor also checks that each Door site names its production host.
func (a Access) ValidateFor(baseDomain string) error {
	_, err := newGate(a, baseDomain)
	return err
}

// gate decides, per request, whether a site may be shown to whoever asks.
type gate struct {
	verifier *idtoken.Verifier // nil: no issuer configured
	door     *doorGate
	common   map[string][]deploy.Rule
	public   map[string]bool
	on       [listeners]map[string]bool // the issuers each listener takes
}

func newGate(a Access, baseDomain string) (*gate, error) {
	g := &gate{common: map[string][]deploy.Rule{}, public: map[string]bool{}}
	for l := range g.on {
		g.on[l] = map[string]bool{}
	}
	for i, name := range a.Public {
		if !deploy.ValidName(name) {
			return nil, fmt.Errorf("access.public[%d]: not a site name", i)
		}
		g.public[name] = true
	}
	if len(a.Issuers) == 0 {
		if a.Door != nil {
			return nil, errors.New("access.door: requires an existing base policy issuer")
		}
		return g, nil
	}
	issuers := make([]idtoken.Issuer, 0, len(a.Issuers))
	for i, is := range a.Issuers {
		if !deploy.ValidName(is.Name) {
			return nil, fmt.Errorf("access.issuers[%d]: name must be a DNS label", i)
		}
		field := fmt.Sprintf("access.issuers[%d].allow", i)
		if err := deploy.ValidateRules(field, is.Allow); err != nil {
			return nil, err
		}
		for j, r := range is.Allow {
			if r.Issuer != "" {
				return nil, fmt.Errorf("%s[%d]: a common allow is its issuer's already; it names no issuer", field, j)
			}
		}
		on, err := issuerListeners(is.On)
		if err != nil {
			return nil, fmt.Errorf("access.issuers[%d].on: %w", i, err)
		}
		for _, l := range on {
			g.on[l][is.Name] = true
		}
		issuers = append(issuers, is.Issuer)
		g.common[is.Name] = is.Allow
	}
	v, err := idtoken.New(issuers, idtoken.Options{})
	if err != nil {
		return nil, fmt.Errorf("access: %w", err)
	}
	g.verifier = v
	if a.Door != nil {
		g.door, err = g.newDoor(*a.Door, issuers, baseDomain)
		if err != nil {
			return nil, fmt.Errorf("access.door: %w", err)
		}
	}
	return g, nil
}

func issuerListeners(names []string) ([]listener, error) {
	if len(names) == 0 {
		return []listener{onBase, onHosts}, nil
	}
	var out []listener
	for _, name := range names {
		i := slices.Index(listenerNames[:], name)
		if i < 0 {
			return nil, errors.New("a listener is base or hosts")
		}
		if slices.Contains(out, listener(i)) {
			return nil, errors.New("a listener is named twice")
		}
		out = append(out, listener(i))
	}
	return out, nil
}

// Answers of the gate. 401 asks for a sign-in; 403 is page's own refusal of
// a person it knows.
const (
	bodySignIn      = "sign-in required"
	bodyNotAllowed  = "not allowed to see this site"
	bodyUnavailable = "identity provider unavailable"
	bodyUnchecked   = "site access cannot be checked"
)

// Problem tells why a site is not served for want of the deployment's part,
// or "" when nothing is wrong.
func (a Access) Problem(site *deploy.Site) string {
	if len(a.Issuers) == 0 && declaresAccess(site) {
		return "the site says who may see it and this deployment configures no issuer to tell who asks: not served"
	}
	return ""
}

func declaresAccess(site *deploy.Site) bool {
	return site.Declared != nil && site.Declared.Access != nil
}

// admit answers the request itself when the site may not be shown. When it
// may, private says whether the response must stay out of shared caches.
// A token of an issuer that is not on the listener the request arrived at is
// refused as one of an issuer nobody configured.
func (g *gate) admit(w http.ResponseWriter, r *http.Request, site *deploy.Site, host string, production bool, on listener) (private, ok bool) {
	if production && g.public[site.Name] {
		return false, true
	}
	if g.verifier == nil {
		// Without an issuer, page serves as it did before it knew of access,
		// except a site that said who may see it: that word cannot be kept.
		if declaresAccess(site) {
			refuse(w, http.StatusServiceUnavailable, bodyUnchecked, false)
			return false, false
		}
		return false, true
	}
	var id *idtoken.Identity
	var err error
	if g.door != nil && r.Header.Values(door.Header) != nil {
		id, err = g.door.identify(r, site.Name, host, production, on)
	} else {
		taken := g.on[on]
		id, err = g.verifier.IdentifyAmong(r.Context(), r.Header, func(name string) bool { return taken[name] })
	}
	switch {
	case errors.Is(err, idtoken.ErrUnavailable), errors.Is(err, door.ErrUnavailable):
		refuse(w, http.StatusServiceUnavailable, bodyUnavailable, false)
		return false, false
	case err != nil:
		refuse(w, http.StatusUnauthorized, bodySignIn, true)
		return false, false
	}
	if g.allowed(site, id) {
		return true, true
	}
	refuse(w, http.StatusForbidden, bodyNotAllowed, false)
	return false, false
}

func (g *gate) allowed(site *deploy.Site, id *idtoken.Identity) bool {
	inherit := true
	if declaresAccess(site) {
		if matches(site.Declared.Access.Allow, id) {
			return true
		}
		inherit = site.Declared.Access.Inherit
	}
	return inherit && matches(g.common[id.Issuer], id)
}

func matches(rules []deploy.Rule, id *idtoken.Identity) bool {
	for _, r := range rules {
		if r.Issuer != "" && r.Issuer != id.Issuer {
			continue
		}
		if r.Account != "" {
			// Whole and exact: an account is the issuer's word, not a pattern.
			if slices.Contains(id.Identities, r.Account) {
				return true
			}
			continue
		}
		if r.Group != "" {
			if slices.Contains(id.Groups, r.Group) {
				return true
			}
			continue
		}
		if !id.EmailVerified || id.Email == "" {
			continue
		}
		if domain, ok := strings.CutPrefix(r.Email, "*@"); ok {
			at := strings.LastIndexByte(id.Email, '@')
			if at > 0 && strings.EqualFold(id.Email[at+1:], domain) {
				return true
			}
		} else if strings.EqualFold(id.Email, r.Email) {
			return true
		}
	}
	return false
}

func refuse(w http.ResponseWriter, status int, body string, challenge bool) {
	if challenge {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, body, status)
}

// privateWriter keeps every response of a site that is not public out of
// shared caches, whatever the site's pages.json asked for.
type privateWriter struct {
	http.ResponseWriter
	sent bool
}

func (p *privateWriter) WriteHeader(status int) {
	if !p.sent {
		p.sent = true
		privateCache(p.Header())
	}
	p.ResponseWriter.WriteHeader(status)
}

func (p *privateWriter) Write(b []byte) (int, error) {
	if !p.sent {
		p.WriteHeader(http.StatusOK)
	}
	return p.ResponseWriter.Write(b)
}

func (p *privateWriter) Unwrap() http.ResponseWriter { return p.ResponseWriter }

// privateCache makes Cache-Control private: `public` and `s-maxage` are
// dropped, every other directive is kept.
func privateCache(h http.Header) {
	directives := []string{"private"}
	for _, value := range h.Values("Cache-Control") {
		for _, d := range strings.Split(value, ",") {
			d = strings.TrimSpace(d)
			name, _, _ := strings.Cut(d, "=")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "", "public", "private", "s-maxage":
				continue
			}
			directives = append(directives, d)
		}
	}
	h.Set("Cache-Control", strings.Join(directives, ", "))
}
