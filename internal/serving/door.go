package serving

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/lesomnus/page/internal/deploy"
	"github.com/lesomnus/page/internal/door"
	"github.com/lesomnus/page/internal/idtoken"
)

// DoorAccess is optional. A Door assertion authenticates a scoped key on one
// configured production site. Existing browser issuers retain their headers.
type DoorAccess struct {
	Issuer string     `yaml:"issuer"`
	JWKS   string     `yaml:"jwks"`
	Sites  []DoorSite `yaml:"sites"`
}

// DoorSite is a deployment's explicit grant of trust. PolicyIssuer names the
// base-only browser issuer whose rules apply after Door verification. It does
// not select signing keys or make the assertion an OpenID Connect token.
type DoorSite struct {
	Site         string `yaml:"site"`
	Host         string `yaml:"host"`
	Audience     string `yaml:"audience"`
	TenantID     string `yaml:"tenant_id"`
	PolicyIssuer string `yaml:"policy_issuer"`
}

type doorGate struct {
	verifier     *door.Verifier
	sites        map[string]DoorSite
	otherHeaders map[string]bool
}

func (g *gate) newDoor(c DoorAccess, issuers []idtoken.Issuer, baseDomain string) (*doorGate, error) {
	v, err := door.New(c.Issuer, c.JWKS)
	if err != nil {
		return nil, err
	}
	if len(c.Sites) == 0 {
		return nil, errors.New("at least one site is required")
	}
	d := &doorGate{verifier: v, sites: map[string]DoorSite{}, otherHeaders: map[string]bool{idtoken.DefaultHeader: true}}
	for _, is := range issuers {
		if is.Issuer == c.Issuer || is.JWKS == c.JWKS {
			return nil, errors.New("issuer and keys must be separate from browser issuers")
		}
		if strings.EqualFold(is.Header, door.Header) {
			return nil, errors.New("the Door header cannot also carry an ID token")
		}
		if is.Header != "" {
			d.otherHeaders[http.CanonicalHeaderKey(is.Header)] = true
		}
	}
	for i, b := range c.Sites {
		field := fmt.Sprintf("sites[%d]", i)
		if !deploy.ValidName(b.Site) || g.public[b.Site] || d.sites[b.Site].Site != "" {
			return nil, fmt.Errorf("%s.site: expected a unique protected site", field)
		}
		if !deploy.ValidHost(b.Host) || !strings.HasPrefix(b.Host, b.Site+".") ||
			baseDomain != "" && b.Host != deploy.Host(baseDomain, "", b.Site, "") {
			return nil, fmt.Errorf("%s.host: expected the site's production name under base_domain", field)
		}
		if !door.ValidID(b.TenantID) {
			return nil, fmt.Errorf("%s.tenant_id: expected a canonical tenant UUID", field)
		}
		if !door.ValidAudience(b.Audience) {
			return nil, fmt.Errorf("%s.audience: expected one exact audience", field)
		}
		if !g.on[onBase][b.PolicyIssuer] || g.on[onHosts][b.PolicyIssuer] {
			return nil, fmt.Errorf("%s.policy_issuer: must name an issuer with on: [base]", field)
		}
		d.sites[b.Site] = b
	}
	return d, nil
}

func (d *doorGate) identify(r *http.Request, site, host string, production bool, on listener) (*idtoken.Identity, error) {
	b, ok := d.sites[site]
	values := r.Header.Values(door.Header)
	if !ok || !production || on != onBase || host != b.Host || len(values) != 1 {
		return nil, door.ErrInvalid
	}
	// Neither the order of issuers nor the order of headers should choose
	// which identity wins. An invalid assertion never falls back to OIDC.
	for name := range d.otherHeaders {
		if r.Header.Values(name) != nil {
			return nil, door.ErrInvalid
		}
	}
	id, err := d.verifier.Verify(r.Context(), values[0], door.Binding{
		Audience: b.Audience, TenantID: b.TenantID, Host: host, Method: r.Method,
	})
	if err != nil {
		return nil, err
	}
	return &idtoken.Identity{
		Issuer: b.PolicyIssuer, Email: id.Email, EmailVerified: id.Email != "",
		Groups: id.Groups, Identities: id.Identities,
	}, nil
}
