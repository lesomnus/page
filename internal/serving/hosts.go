package serving

import (
	"net/http"

	"github.com/lesomnus/page/internal/deploy"
)

// Hosts is the deployment's side of names a site takes outside the base
// domain: where they are served and which names a site may take.
type Hosts struct {
	// Listen is the second listener's address, which serves taken hosts and
	// nothing else. Unset, no taken host is served anywhere.
	Listen string `yaml:"listen,omitempty"`
	// Allow holds regular expressions over the whole name; a name none of them
	// matches is not served. Empty admits none.
	Allow []string `yaml:"allow,omitempty"`
}

// Validate checks the configuration.
func (c Hosts) Validate() error {
	_, err := c.Patterns()
	return err
}

// Patterns compiles Allow for deploy.PlanHosts.
func (c Hosts) Patterns() (deploy.HostPatterns, error) {
	return deploy.CompileHostPatterns("hosts.allow", c.Allow)
}

// listener is where a request arrived: the base domain's, or the second one
// that serves taken hosts.
type listener int

const (
	onBase listener = iota
	onHosts
	listeners
)

var listenerNames = [listeners]string{onBase: "base", onHosts: "hosts"}

// TakenHosts is the second listener's handler. It shares the host index and
// every metadata cache with h, and answers only for hosts sites have taken:
// any other name, the base domain's included, is 404 there.
func (h *Handler) TakenHosts() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.serve(w, r, onHosts) })
}
