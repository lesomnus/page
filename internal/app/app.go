// Package app wires the independent data plane and source-owned sync commands.
package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lesomnus/page/internal/api"
	"github.com/lesomnus/page/internal/deploy"
	"github.com/lesomnus/page/internal/githubsync"
	"github.com/lesomnus/page/internal/metacache"
	"github.com/lesomnus/page/internal/serving"
	"github.com/lesomnus/page/internal/storage"
	"github.com/lesomnus/payday/version"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen           string              `yaml:"listen"`
	APIListen        string              `yaml:"api_listen"`
	BaseDomain       string              `yaml:"base_domain"`
	PreviewStyle     string              `yaml:"preview_style"`
	PreviewAliasMode string              `yaml:"preview_alias_mode"`
	RefreshInterval  time.Duration       `yaml:"refresh_interval"`
	MetadataCache    metacache.Config    `yaml:"metadata_cache"`
	WebhookListen    string              `yaml:"webhook_listen"`
	WebhookSecret    string              `yaml:"webhook_secret"`
	Access           serving.Access      `yaml:"access"`
	Hosts            serving.Hosts       `yaml:"hosts"`
	Storage          storage.S3Config    `yaml:"storage"`
	GitHub           []githubsync.Config `yaml:"github"`
}

func Load(name string) (Config, error) {
	c := Config{Listen: ":8080", APIListen: "127.0.0.1:50051", BaseDomain: "example.com", PreviewStyle: "flat", PreviewAliasMode: deploy.PreviewAliasQualified, RefreshInterval: 5 * time.Minute, MetadataCache: metacache.Config{Directory: filepath.Join(os.TempDir(), "page-cache")}}
	f, e := os.Open(name)
	if e != nil {
		return c, e
	}
	defer f.Close()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	if e = d.Decode(&c); e != nil {
		return c, e
	}
	var extra any
	if e = d.Decode(&extra); e != io.EOF {
		return c, errors.New("configuration must contain one YAML document")
	}
	c.MetadataCache, e = c.MetadataCache.Normalize()
	if e != nil {
		return c, fmt.Errorf("metadata_cache: %w", e)
	}
	c.PreviewAliasMode, e = deploy.PreviewAliasMode(c.PreviewAliasMode)
	if e != nil {
		return c, e
	}
	if c.WebhookSecret == "" {
		c.WebhookSecret = os.Getenv("GITHUB_WEBHOOK_SECRET")
	} else {
		c.WebhookSecret = os.ExpandEnv(c.WebhookSecret)
	}
	if c.WebhookListen != "" && c.WebhookSecret == "" {
		return c, errors.New("webhook_secret or GITHUB_WEBHOOK_SECRET is required when webhook_listen is enabled")
	}
	if e = c.Access.ValidateFor(c.BaseDomain); e != nil {
		return c, e
	}
	if e = c.Hosts.Validate(); e != nil {
		return c, e
	}
	seen := map[string]bool{}
	for i := range c.GitHub {
		g := &c.GitHub[i]
		if seen[g.ID] {
			return c, errors.New("duplicate GitHub source id")
		}
		seen[g.ID] = true
		if g.Token == "" {
			g.Token = os.Getenv("GITHUB_TOKEN")
		} else {
			g.Token = os.ExpandEnv(g.Token)
		}
	}
	return c, nil
}

func Run(ctx context.Context, args []string, out, errOut io.Writer) error {
	root := flag.NewFlagSet("page", flag.ContinueOnError)
	root.SetOutput(errOut)
	configPath := root.String("config", "page.yaml", "configuration file")
	root.Usage = func() {
		fmt.Fprintln(out, "Usage: page [--config FILE] <serve|sync|run|status|config|version|routes|releases|promote|rollback|pin|pause|resume|remove> [arguments]")
		fmt.Fprintln(out, "serve: S3-backed HTTP and read-only payday gRPC API; sync: GitHub polling; run: both")
	}
	if e := root.Parse(args); e != nil {
		if errors.Is(e, flag.ErrHelp) {
			return nil
		}
		return e
	}
	args = root.Args()
	if len(args) == 0 {
		root.Usage()
		return nil
	}
	command := args[0]
	if command == "routes" {
		return runRoutes(args[1:], out, errOut)
	}
	if command == "version" {
		fmt.Fprintln(out, "page "+version.Get().String())
		return nil
	}
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.StringVar(configPath, "config", *configPath, "configuration file")
	once := fs.Bool("once", false, "perform one source synchronization pass")
	source := fs.String("source", "", "assert the owning source configuration ID")
	wait := fs.Duration("wait", 0, "wait for the owner sync to apply deployment control")
	ordered, e := orderedFlags(args[1:])
	if e != nil {
		return e
	}
	if e := fs.Parse(ordered); e != nil {
		if errors.Is(e, flag.ErrHelp) {
			return nil
		}
		return e
	}
	if fs.NArg() != 0 && !controlCommand(command) {
		return errors.New("unexpected positional arguments")
	}
	if command != "serve" && command != "sync" && command != "run" && command != "config" && command != "status" && !controlCommand(command) {
		return fmt.Errorf("unknown command %q", command)
	}
	if *once && command != "sync" {
		return errors.New("--once is only valid for sync")
	}
	if !controlCommand(command) && (*source != "" || *wait != 0) {
		return errors.New("source/wait options are only valid for deployment control")
	}
	c, e := Load(*configPath)
	if e != nil {
		return fmt.Errorf("load config: %w", e)
	}
	if command == "config" {
		if c.WebhookSecret != "" {
			c.WebhookSecret = "<redacted>"
		}
		for i := range c.GitHub {
			if c.GitHub[i].Token != "" {
				c.GitHub[i].Token = "<redacted>"
			}
		}
		b, e := yaml.Marshal(c)
		if e != nil {
			return e
		}
		_, e = out.Write(b)
		return e
	}
	store, e := storage.NewS3(ctx, c.Storage)
	if e != nil {
		return e
	}
	catalog := deploy.New(store)
	if controlCommand(command) {
		return runControl(ctx, catalog, command, fs.Args(), *source, *wait, out)
	}
	if command == "status" {
		return Status(ctx, c, catalog, out)
	}
	var syncs []*githubsync.Sync
	if command != "serve" {
		if len(c.GitHub) == 0 {
			return errors.New("configure at least one github source for sync/run")
		}
		for _, g := range c.GitHub {
			s, e := githubsync.New(catalog, g)
			if e != nil {
				return e
			}
			syncs = append(syncs, s)
		}
	}
	if command == "sync" && *once {
		var failures []error
		for _, s := range syncs {
			if e := s.Once(ctx); e != nil {
				failures = append(failures, e)
			}
		}
		return errors.Join(failures...)
	}
	var webhookListener net.Listener
	var webhookServer *http.Server
	if command != "serve" && c.WebhookListen != "" {
		handler, e := githubWebhookHandler(c.WebhookSecret, syncs)
		if e != nil {
			return e
		}
		webhookListener, e = net.Listen("tcp", c.WebhookListen)
		if e != nil {
			return fmt.Errorf("listen for GitHub webhooks: %w", e)
		}
		defer webhookListener.Close()
		webhookServer = &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second}
	}
	g, runCtx := errgroup.WithContext(ctx)
	if webhookListener != nil {
		slog.InfoContext(ctx, "receiving GitHub webhooks", "address", webhookListener.Addr().String())
		g.Go(func() error { return serveHTTP(runCtx, webhookServer, webhookListener) })
	}
	for _, s := range syncs {
		g.Go(func() error { return s.Run(runCtx) })
	}
	if command != "sync" {
		g.Go(func() error { return Serve(runCtx, c, catalog) })
	}
	e = g.Wait()
	if errors.Is(e, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	return e
}

func Serve(ctx context.Context, c Config, catalog *deploy.Catalog) error {
	// Local cache keys must never cross an endpoint/bucket/prefix boundary.
	// S3Config contains no credentials; only its fingerprint is persisted.
	identity, _ := json.Marshal(c.Storage)
	c.MetadataCache.Namespace = fmt.Sprintf("page-serving-v2-%x", sha256.Sum256(identity))
	h, e := serving.New(catalog, serving.Config{BaseDomain: c.BaseDomain, PreviewStyle: c.PreviewStyle, PreviewAliasMode: c.PreviewAliasMode, RefreshInterval: c.RefreshInterval, MetadataCache: c.MetadataCache, Access: c.Access, Hosts: c.Hosts})
	if e != nil {
		return e
	}
	defer h.Close()
	if e = h.Refresh(ctx); e != nil {
		return e
	}
	l, e := net.Listen("tcp", c.Listen)
	if e != nil {
		return e
	}
	defer l.Close()
	var apiListener net.Listener
	if c.APIListen != "" {
		apiListener, e = net.Listen("tcp", c.APIListen)
		if e != nil {
			return e
		}
		defer apiListener.Close()
	}
	var hostsListener net.Listener
	if c.Hosts.Listen != "" {
		hostsListener, e = net.Listen("tcp", c.Hosts.Listen)
		if e != nil {
			return fmt.Errorf("listen for taken hosts: %w", e)
		}
		defer hostsListener.Close()
	}
	g, runCtx := errgroup.WithContext(ctx)
	server := siteServer(h)
	slog.InfoContext(ctx, "serving static sites", "address", l.Addr().String(), "base_domain", c.BaseDomain, "preview_style", c.PreviewStyle, "preview_alias_mode", c.PreviewAliasMode)
	g.Go(func() error { return h.Run(runCtx) })
	g.Go(func() error { return serveHTTP(runCtx, server, l) })
	if hostsListener != nil {
		// The second listener shares the handler's host index and caches.
		taken := siteServer(h.TakenHosts())
		slog.InfoContext(ctx, "serving taken hosts", "address", hostsListener.Addr().String())
		g.Go(func() error { return serveHTTP(runCtx, taken, hostsListener) })
	}
	if apiListener != nil {
		rpc := grpc.NewServer()
		api.Register(rpc, catalog)
		reflection.Register(rpc)
		slog.InfoContext(ctx, "read-only resource API", "address", apiListener.Addr().String())
		g.Go(func() error { return serveGRPC(runCtx, rpc, apiListener) })
	}
	e = g.Wait()
	if errors.Is(e, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	return e
}

// siteServer builds both listeners that serve sites, held to the same limits
// since either may face the internet. A request is read within 30 s: page reads
// no body worth more. Headers are capped at 64 KiB, which a forwarded ID token
// (a few KiB) and a browser's cookies fit with room to spare. There is no
// WriteTimeout: a response may be a large file streamed from storage, and a
// deadline on the whole write would cut it off; ending a slow reader is the
// proxy's job. The webhook listener (Run) and the gRPC API listener are built
// elsewhere and keep their own limits.
func siteServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}

func serveHTTP(ctx context.Context, s *http.Server, l net.Listener) error {
	done := make(chan error, 1)
	go func() { done <- s.Serve(l) }()
	select {
	case e := <-done:
		s.Close()
		return e
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if e := s.Shutdown(shutdown); e != nil {
			s.Close()
		}
		<-done
		return ctx.Err()
	}
}
func serveGRPC(ctx context.Context, s *grpc.Server, l net.Listener) error {
	done := make(chan error, 1)
	go func() { done <- s.Serve(l) }()
	select {
	case e := <-done:
		s.Stop()
		return e
	case <-ctx.Done():
		stopped := make(chan struct{})
		go func() { s.GracefulStop(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			s.Stop()
			<-stopped
		}
		<-done
		return ctx.Err()
	}
}

func Status(ctx context.Context, c Config, cat *deploy.Catalog, out io.Writer) error {
	sites, unreadable, e := cat.ListSites(ctx)
	if e != nil {
		return e
	}
	// A site whose record cannot be read reserves its name, as in serving.
	planned := sites
	for _, u := range unreadable {
		planned = append(planned[:len(planned):len(planned)], &deploy.Site{Name: u.Name})
	}
	plan, e := deploy.PlanPreviews(planned, c.BaseDomain, c.PreviewStyle, c.PreviewAliasMode)
	if e != nil {
		return e
	}
	allowHosts, e := c.Hosts.Patterns()
	if e != nil {
		return e
	}
	hostPlan := deploy.PlanHosts(sites, unreadable, c.BaseDomain, allowHosts)
	// heldHost is a name outside the base domain that the site holds.
	type heldHost struct {
		Host  string    `json:"host"`
		Since time.Time `json:"since"`
	}
	type preview struct {
		Kind     string `json:"kind"`
		Ref      string `json:"ref"`
		Revision string `json:"revision"`
		URL      string `json:"url"`
	}
	// access is who may see a site: as its head declared it, whether the
	// deployment serves it with no sign-in, and why it is not served.
	type access struct {
		Public   bool           `json:"public,omitempty"`
		Revision string         `json:"revision,omitempty"`
		Declared *deploy.Access `json:"declared,omitempty"`
		Problem  string         `json:"problem,omitempty"`
	}
	type site struct {
		Name            string                  `json:"name"`
		Owner           string                  `json:"owner"`
		Production      string                  `json:"productionRelease"`
		URL             string                  `json:"url"`
		Previews        []preview               `json:"previews"`
		History         []string                `json:"history,omitempty"`
		Assets          map[string]time.Time    `json:"assetReleases,omitempty"`
		Control         *controlStatus          `json:"control,omitempty"`
		Access          access                  `json:"access"`
		PreviewProblems []deploy.PreviewProblem `json:"previewProblems,omitempty"`
		Hosts           []heldHost              `json:"hosts,omitempty"`
		HostProblems    []deploy.HostProblem    `json:"hostProblems,omitempty"`
		// RecordProblem is why the site's record is not one this build
		// reads; such a site is shown with what could be read of it.
		RecordProblem string `json:"recordProblem,omitempty"`
	}
	// hostsOf adds what a site holds outside the base domain and why it does
	// not hold the rest.
	hostsOf := func(x *site) {
		for _, held := range hostPlan.Held {
			if held.Site != x.Name {
				continue
			}
			x.Hosts = append(x.Hosts, heldHost{held.Host, held.Since})
			if c.Hosts.Listen == "" {
				x.HostProblems = append(x.HostProblems, deploy.HostProblem{Site: x.Name, Host: held.Host, Problem: "held and not served: this deployment opens no listener for taken hosts (hosts.listen)"})
			}
		}
		for _, problem := range hostPlan.Problems {
			if problem.Site == x.Name {
				x.HostProblems = append(x.HostProblems, problem)
			}
		}
	}
	result := []site{}
	for _, s := range sites {
		x := site{Name: s.Name, Owner: s.Owner, Production: s.Production, URL: "https://" + deploy.Host(c.BaseDomain, c.PreviewStyle, s.Name, ""), Previews: []preview{}}
		x.History = s.History
		x.Assets = s.AssetReleases
		control, e := getControlStatus(ctx, cat, s)
		if e != nil {
			return e
		}
		x.Control = &control
		x.Access.Public = slices.Contains(c.Access.Public, s.Name)
		if s.Declared != nil {
			x.Access.Revision = s.Declared.Revision
			x.Access.Declared = s.Declared.Access
		}
		x.Access.Problem = c.Access.Problem(s)
		for _, route := range plan.Routes {
			if route.Site == s.Name && route.Primary {
				a := route.Alias
				x.Previews = append(x.Previews, preview{a.Kind, a.Name, a.Revision, "https://" + route.Host})
			}
		}
		for _, problem := range plan.Problems {
			if problem.Site == s.Name {
				x.PreviewProblems = append(x.PreviewProblems, problem)
			}
		}
		hostsOf(&x)
		result = append(result, x)
	}
	for _, u := range unreadable {
		x := site{Name: u.Name, Owner: u.Owner, URL: "https://" + deploy.Host(c.BaseDomain, c.PreviewStyle, u.Name, ""), Previews: []preview{}}
		x.RecordProblem = "its record cannot be read by this build, and it is not served: " + u.Err.Error()
		hostsOf(&x)
		result = append(result, x)
	}
	slices.SortStableFunc(result, func(a, b site) int { return strings.Compare(a.Name, b.Name) })
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}
