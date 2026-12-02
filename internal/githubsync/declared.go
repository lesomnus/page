package githubsync

import (
	"errors"
	"fmt"
	"time"

	"github.com/lesomnus/page/internal/deploy"
	"gopkg.in/yaml.v3"
)

// declared reads what the production head's manifest says of its site. The
// keys are walked by hand so that each value has the type it is written with
// (YAML would otherwise turn `inherit: "no"` or `email: 1` into something),
// and no message quotes a value from a private repository.
func declared(m manifest, revision string) (*deploy.Declared, error) {
	d := &deploy.Declared{Revision: revision}
	if m.Access.Kind != 0 {
		a, err := accessNode(&m.Access)
		if err != nil {
			return nil, err
		}
		d.Access = a
	}
	if m.Hosts.Kind != 0 {
		hosts, err := hostsNode(&m.Hosts)
		if err != nil {
			return nil, err
		}
		for _, h := range hosts {
			d.Hosts = append(d.Hosts, deploy.HostClaim{Host: h})
		}
	}
	return d, nil
}

// claim gives each name the head declares the moment of its claim: the one
// the site's record keeps while the name stays declared, else now. A name the
// head no longer declares is not carried, so declaring it again is a new
// claim. A head that keeps its names leaves the record as it was, and the
// unchanged site is not written again.
func claim(next, prev *deploy.Declared, now time.Time) {
	since := map[string]time.Time{}
	if prev != nil {
		for _, c := range prev.Hosts {
			since[c.Host] = c.Since
		}
	}
	for i := range next.Hosts {
		if t, ok := since[next.Hosts[i].Host]; ok {
			next.Hosts[i].Since = t
		} else {
			next.Hosts[i].Since = now
		}
	}
}

func resolve(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	return n
}

// fields returns a mapping's values by key, refusing keys outside known and
// keys given twice.
func fields(n *yaml.Node, field string, known ...string) (map[string]*yaml.Node, error) {
	n = resolve(n)
	if n.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s must be a mapping", field)
	}
	out := map[string]*yaml.Node{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := resolve(n.Content[i])
		if k.Kind != yaml.ScalarNode || k.Tag != "!!str" {
			return nil, fmt.Errorf("%s has a key that is not a name", field)
		}
		ok := false
		for _, want := range known {
			ok = ok || k.Value == want
		}
		if !ok {
			return nil, fmt.Errorf("%s has an unknown key", field)
		}
		if _, dup := out[k.Value]; dup {
			return nil, fmt.Errorf("%s.%s is given twice", field, k.Value)
		}
		out[k.Value] = n.Content[i+1]
	}
	return out, nil
}

func stringNode(n *yaml.Node, field string) (string, error) {
	n = resolve(n)
	if n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
		return "", fmt.Errorf("%s must be a string", field)
	}
	return n.Value, nil
}

func accessNode(n *yaml.Node) (*deploy.Access, error) {
	f, err := fields(n, "access", "inherit", "allow")
	if err != nil {
		return nil, err
	}
	a := &deploy.Access{Inherit: true, Allow: []deploy.Rule{}}
	if v, ok := f["inherit"]; ok {
		v = resolve(v)
		if v.Kind != yaml.ScalarNode || v.Tag != "!!bool" {
			return nil, errors.New("access.inherit must be true or false")
		}
		if err := v.Decode(&a.Inherit); err != nil {
			return nil, errors.New("access.inherit must be true or false")
		}
	}
	if v, ok := f["allow"]; ok {
		v = resolve(v)
		if v.Kind != yaml.SequenceNode {
			return nil, errors.New("access.allow must be a list of rules")
		}
		for i, item := range v.Content {
			field := fmt.Sprintf("access.allow[%d]", i)
			rf, err := fields(item, field, "email", "group", "account", "issuer")
			if err != nil {
				return nil, err
			}
			var r deploy.Rule
			for _, kv := range []struct {
				key string
				dst *string
			}{{"email", &r.Email}, {"group", &r.Group}, {"account", &r.Account}, {"issuer", &r.Issuer}} {
				if v, ok := rf[kv.key]; ok {
					if *kv.dst, err = stringNode(v, field+"."+kv.key); err != nil {
						return nil, err
					}
					if *kv.dst == "" {
						return nil, fmt.Errorf("%s.%s is empty", field, kv.key)
					}
				}
			}
			a.Allow = append(a.Allow, r)
		}
	}
	if err := deploy.ValidateRules("access.allow", a.Allow); err != nil {
		return nil, err
	}
	return a, nil
}

func hostsNode(n *yaml.Node) ([]string, error) {
	n = resolve(n)
	if n.Kind != yaml.SequenceNode {
		return nil, errors.New("hosts must be a list of names")
	}
	hosts := []string{}
	for i, item := range n.Content {
		h, err := stringNode(item, fmt.Sprintf("hosts[%d]", i))
		if err != nil {
			return nil, err
		}
		hosts = append(hosts, h)
	}
	if err := deploy.ValidateHosts(hosts); err != nil {
		return nil, err
	}
	return hosts, nil
}
