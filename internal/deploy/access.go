package deploy

import (
	"fmt"
	"strings"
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
	// Hosts is kept for a later change and read by nothing yet.
	Hosts []string `json:"hosts,omitempty"`
}

// Access is a site's own word on who may see it. Rules only allow; a request
// that matches none is refused.
type Access struct {
	// Inherit says whether the deployment's common allow also applies.
	Inherit bool   `json:"inherit"`
	Allow   []Rule `json:"allow"`
}

// Rule names a verified address, any verified address at one domain
// ("*@domain"), or a group, optionally only for one configured issuer.
type Rule struct {
	Email  string `json:"email,omitempty" yaml:"email,omitempty"`
	Group  string `json:"group,omitempty" yaml:"group,omitempty"`
	Issuer string `json:"issuer,omitempty" yaml:"issuer,omitempty"`
}

const (
	maxRules     = 1000
	maxRuleValue = 320
	maxHosts     = 100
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
	switch {
	case r.Email == "" && r.Group == "":
		return fmt.Errorf("a rule names an email or a group")
	case r.Email != "" && r.Group != "":
		return fmt.Errorf("a rule names an email or a group, not both")
	case r.Email != "":
		if err := validEmailPattern(r.Email); err != nil {
			return err
		}
	default:
		if !plainValue(r.Group) {
			return fmt.Errorf("group must be printable text without spaces")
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

// ValidateHosts checks only the shape of hosts: a list of names.
func ValidateHosts(hosts []string) error {
	if len(hosts) > maxHosts {
		return fmt.Errorf("hosts: more than %d names", maxHosts)
	}
	for i, h := range hosts {
		if !plainValue(h) {
			return fmt.Errorf("hosts[%d]: a host is a name without spaces", i)
		}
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
	if err := ValidateHosts(d.Hosts); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return nil
}
