// Package door verifies a short-lived, request-bound assertion from Roster
// Door. It does not authenticate a browser or decide who may see a site.
package door

import (
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-jose/go-jose/v4"
)

const (
	Header        = "X-Door-Assertion"
	tokenType     = "door-assertion+jwt"
	maxTokenBytes = 8192
)

var (
	ErrInvalid     = errors.New("invalid Door assertion")
	ErrUnavailable = errors.New("Door keys unavailable")
	canonicalID    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	alias          = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
)

func ValidID(id string) bool {
	return id != "00000000-0000-0000-0000-000000000000" && canonicalID.MatchString(id)
}

func ValidAudience(a string) bool {
	return a != "" && len(a) <= 255 && !strings.ContainsFunc(a, func(r rune) bool {
		return r < '!' || r > '~' || r == ',' || r == '*'
	})
}

// Binding contains only deployment settings and facts of the routed request.
// A token never selects its verifier, site, or policy.
type Binding struct {
	Audience, TenantID, Host, Method string
}

// Identity contains only verified values. A missing email grants no email rule.
type Identity struct {
	Subject            string
	Email              string
	Groups, Identities []string
}

type Verifier struct {
	issuer string
	keys   keySet
	now    func() time.Time
}

// New makes no network request. Only the configured URL supplies public keys.
func New(issuer, jwks string) (*Verifier, error) {
	if !trustedURL(issuer) {
		return nil, errors.New("issuer requires an HTTPS URL or HTTP loopback URL")
	}
	if !trustedURL(jwks) {
		return nil, errors.New("jwks requires an HTTPS URL or HTTP loopback URL")
	}
	v := &Verifier{issuer: issuer, now: time.Now}
	v.keys.url = jwks
	v.keys.client = &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return v, nil
}

func trustedURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?# \t\r\n") || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return false
		}
	}
	return u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback())
}

// Verify always checks the signature, destination and times, even when the
// public key is cached. Parse errors may quote personal data. Return only a
// fixed verdict to the caller.
func (v *Verifier) Verify(ctx context.Context, raw string, want Binding) (*Identity, error) {
	if len(raw) > maxTokenBytes || strings.Count(raw, ".") != 2 || strings.ContainsAny(raw, " \r\n\t") {
		return nil, ErrInvalid
	}
	first, _, _ := strings.Cut(raw, ".")
	body, err := base64.RawURLEncoding.Strict().DecodeString(first)
	var h struct {
		Alg  string `json:"alg"`
		Type string `json:"typ"`
		ID   string `json:"kid"`
	}
	if err != nil || json.Unmarshal(body, &h, json.RejectUnknownMembers(true)) != nil ||
		h.Alg != string(jose.ES256) || h.Type != tokenType || !validKeyID(h.ID) {
		return nil, ErrInvalid
	}
	signed, err := jose.ParseSignedCompact(raw, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return nil, ErrInvalid
	}
	key, err := v.keys.get(ctx, h.ID, v.now)
	if err != nil {
		return nil, err
	}
	payload, err := signed.Verify(key)
	if err != nil {
		return nil, ErrInvalid
	}
	return v.claims(payload, want)
}

func (v *Verifier) claims(payload []byte, want Binding) (*Identity, error) {
	var c struct {
		Issuer     string         `json:"iss"`
		Audience   string         `json:"aud"`
		Subject    string         `json:"sub"`
		Tenant     string         `json:"tenant_id"`
		Host       string         `json:"host"`
		Method     string         `json:"method"`
		Issued     int64          `json:"iat"`
		Expires    int64          `json:"exp"`
		Email      jsontext.Value `json:"email"`
		Verified   jsontext.Value `json:"email_verified"`
		Groups     jsontext.Value `json:"groups"`
		Identities jsontext.Value `json:"identities"`
	}
	if json.Unmarshal(payload, &c, json.RejectUnknownMembers(true)) != nil ||
		c.Issuer != v.issuer || c.Audience != want.Audience || c.Tenant != want.TenantID ||
		c.Host != want.Host || c.Method != want.Method || !ValidID(c.Subject) {
		return nil, ErrInvalid
	}
	// Check after any key fetch. No expiry grace or OIDC clock policy here.
	now := v.now().Unix()
	if c.Issued <= 0 || c.Issued > now+5 || c.Expires <= now ||
		c.Expires <= c.Issued || c.Expires-c.Issued > 30 {
		return nil, ErrInvalid
	}
	id := &Identity{Subject: c.Subject}
	if c.Email != nil || c.Verified != nil {
		if string(c.Verified) != "true" || json.Unmarshal(c.Email, &id.Email) != nil || !validMailbox(id.Email) {
			return nil, ErrInvalid
		}
	}
	if !list(c.Groups, &id.Groups, false) || !list(c.Identities, &id.Identities, true) {
		return nil, ErrInvalid
	}
	return id, nil
}

func plain(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !unicode.IsPrint(r) || unicode.IsSpace(r)
	}) < 0
}

func validMailbox(s string) bool {
	local, domain, ok := strings.Cut(s, "@")
	return ok && plain(s) && len(s) <= 254 && local != "" && len(local) <= 64 &&
		domain != "" && !strings.ContainsAny(domain, "@*") && !strings.ContainsAny(s, "<>,;")
}

func list(raw jsontext.Value, out *[]string, accounts bool) bool {
	if raw == nil {
		return true
	}
	if raw.Kind() != '[' || json.Unmarshal(raw, out) != nil {
		return false
	}
	for _, v := range *out {
		if !plain(v) {
			return false
		}
		if accounts {
			provider, subject, _ := strings.Cut(v, ":")
			if provider == "" || subject == "" || len(v) > 256 {
				return false
			}
		} else if len(v) > 63 || !alias.MatchString(v) {
			return false
		}
	}
	return true
}
