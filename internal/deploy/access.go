package deploy

import (
	"fmt"
	"strings"
	"time"
	"unicode"
)

// Declared is what the head of a site's production ref says of the site
// itself, as opposed to a release's content. It belongs to the site: a pin,
// promotion or rollback moves what is served and leaves it as it is, and only
// a source pass that reads a new head replaces it.
type Declared struct {
	// Revision is the commit whose manifest this was read from.
	Revision string `json:"revision"`
	// Access is nil when that manifest says nothing of access.
	Access *Access `json:"access,omitempty"`
	// Hosts are the names the head asks to be served at, each with the
	// moment the sync first saw it asked for (see HostClaim).
	Hosts []HostClaim `json:"hosts,omitempty"`
}

// HostClaim is a name a site's head declares and since when, without a break,
// it has declared it. The first claim keeps a name: where two sites declare one,
// the earlier Since has it. A sync pass carries Since over while the head keeps
// the name and forgets it with the name, so a later declaration is a new claim.
type HostClaim struct {
	Host  string    `json:"host"`
	Since time.Time `json:"since"`
}

// Access is a site's own word on who may see it. Rules only allow; a request
// that matches none is refused.
type Access struct {
	// Inherit says whether the deployment's common allow also applies.
	Inherit bool   `json:"inherit"`
	Allow   []Rule `json:"allow"`
}

// Rule names a verified address, any verified address at one domain
// ("*@domain"), a group, or an account at a provider ("<provider>:<subject>",
// matched whole against the token's identities), optionally only for one
// configured issuer. A rule is exactly one of these kinds.
type Rule struct {
	Email   string `json:"email,omitempty" yaml:"email,omitempty"`
	Group   string `json:"group,omitempty" yaml:"group,omitempty"`
	Account string `json:"account,omitempty" yaml:"account,omitempty"`
	Issuer  string `json:"issuer,omitempty" yaml:"issuer,omitempty"`
}

const (
	maxRules     = 1000
	maxRuleValue = 320
	maxAccount   = 256
	// MaxHosts bounds the names one site may declare.
	MaxHosts = 8
)

// ValidateRules checks rules as a manifest or a deployment states them.
// Messages name the rule by position and never quote its value.
func ValidateRules(field string, rules []Rule) error {
	if len(rules) > maxRules {
		return fmt.Errorf("%s: more than %d rules", field, maxRules)
	}
	for i, r := range rules {
		if err := r.validate(); err != nil {
			return fmt.Errorf("%s[%d]: %w", field, i, err)
		}
	}
	return nil
}

func (r Rule) validate() error {
	kinds := 0
	for _, v := range []string{r.Email, r.Group, r.Account} {
		if v != "" {
			kinds++
		}
	}
	switch {
	case kinds == 0:
		return fmt.Errorf("a rule names an email, a group or an account")
	case kinds > 1:
		return fmt.Errorf("a rule names one of an email, a group and an account")
	case r.Email != "":
		if err := validEmailPattern(r.Email); err != nil {
			return err
		}
	case r.Group != "":
		if !plainValue(r.Group) {
			return fmt.Errorf("group must be printable text without spaces")
		}
	default:
		if err := validAccount(r.Account); err != nil {
			return err
		}
	}
	if r.Issuer != "" && !ValidName(r.Issuer) {
		return fmt.Errorf("issuer must be the name of a configured issuer (a DNS label)")
	}
	return nil
}

func validEmailPattern(s string) error {
	if !plainValue(s) {
		return fmt.Errorf("email must be printable text without spaces")
	}
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") {
		return fmt.Errorf("email must be an address or *@domain")
	}
	if strings.Contains(domain, "*") || (strings.Contains(local, "*") && local != "*") {
		return fmt.Errorf("email: * stands only for the whole local part, as in *@domain")
	}
	for _, label := range strings.Split(domain, ".") {
		if label == "" {
			return fmt.Errorf("email: the domain has an empty label")
		}
	}
	return nil
}

// validAccount checks "<provider>:<subject>": the provider is what comes before
// the first colon, and the subject, which may hold colons, all after it.
func validAccount(s string) error {
	if len(s) > maxAccount {
		return fmt.Errorf("account: more than %d bytes", maxAccount)
	}
	if !plainValue(s) {
		return fmt.Errorf("account must be printable text without spaces")
	}
	provider, subject, ok := strings.Cut(s, ":")
	if !ok || provider == "" || subject == "" {
		return fmt.Errorf("account must be <provider>:<subject>, as in github:12345")
	}
	return nil
}

func plainValue(s string) bool {
	if s == "" || len(s) > maxRuleValue {
		return false
	}
	for _, c := range s {
		if !unicode.IsPrint(c) || unicode.IsSpace(c) {
			return false
		}
	}
	return true
}

// ValidateHosts checks hosts as a manifest states them: at most MaxHosts
// whole host names, lowercase, each once. Whether a deployment lets a site take
// a name is its own question (PlanHosts), not the manifest's.
func ValidateHosts(hosts []string) error {
	if len(hosts) > MaxHosts {
		return fmt.Errorf("hosts: more than %d names", MaxHosts)
	}
	seen := make(map[string]bool, len(hosts))
	for i, h := range hosts {
		if !ValidHost(h) {
			return fmt.Errorf("hosts[%d]: a host is a lowercase DNS name such as docs.example.com", i)
		}
		if seen[h] {
			return fmt.Errorf("hosts[%d]: named twice", i)
		}
		seen[h] = true
	}
	return nil
}

func validateDeclared(d *Declared) error {
	if d == nil {
		return nil
	}
	if d.Revision == "" {
		return fmt.Errorf("%w: declaration without its revision", ErrInvalid)
	}
	if d.Access != nil {
		if err := ValidateRules("access.allow", d.Access.Allow); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
	}
	names := make([]string, len(d.Hosts))
	for i, c := range d.Hosts {
		if c.Since.IsZero() {
			return fmt.Errorf("%w: hosts[%d]: claim without its moment", ErrInvalid, i)
		}
		names[i] = c.Host
	}
	if err := ValidateHosts(names); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return nil
}
