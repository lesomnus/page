package cmd

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/lesomnus/otx/log"
	"github.com/protobuf-orm/ent/dialect"
	entsql "github.com/protobuf-orm/ent/dialect/sql"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/tap"

	"github.com/lesomnus/payday/access"
	"github.com/lesomnus/payday/auth"
	"github.com/lesomnus/payday/config"
	"github.com/lesomnus/payday/gate"
	"github.com/lesomnus/payday/grpcx"
	"github.com/lesomnus/payday/pdpb"
	"github.com/lesomnus/payday/resource"
	"github.com/lesomnus/payday/trail"
	"github.com/lesomnus/payday/watch"
	"github.com/lesomnus/payday/web"

	app "github.com/lesomnus/page"
	"github.com/lesomnus/page/internal/ent"
	"github.com/lesomnus/page/server/bare"
	"github.com/lesomnus/page/server/pd"
)

// Server is a built app: the database it runs on and the two stacks it answers
// through.
type Server struct {
	Db  *sql.DB
	Ent *ent.Client

	// Drv is what the client was built on, kept because a transaction is begun
	// on a driver and a `*ent.Client` does not hand out the one it holds: what
	// a migration runs on, and what an RPC of the app's own that writes several
	// rows as one puts a stack onto (`enttx.Rebind`).
	Drv dialect.Driver

	// Dialect is what that driver speaks, which `Open` worked out and nothing
	// else can. It is kept because the guard below needs it, and re-deriving it
	// from the configuration would be a second answer to a question already
	// answered.
	Dialect string

	// Watch is what a change is published to once the call that made it has
	// answered. The broker is named rather than defaulted: the one that
	// publishes in this process is right for one replica and **silently wrong**
	// for two, since a subscriber on one never hears about a write on another.
	Watch *watch.Watch

	// Walled is what a caller reaches, and Ungated is what the deployment does
	// its own work through -- putting the first tenant there, working out who
	// is calling. Neither is a privilege anybody holds: the second is a server
	// instance somebody was handed, so going around the wall is a line of
	// wiring a reader can find rather than a rule that opens up whenever
	// nobody is asking.
	Walled  app.Server
	Ungated app.Server

	// Auth is how a credential is read, and nothing that faces anybody is
	// [auth.Plain] -- which believes what the caller writes about themselves.
	// Replacing it is the first thing this app has to do that payday cannot do
	// for it.
	//
	// It is set after [Build] rather than being one of its arguments, because
	// what reads a credential is often built from what [Build] made: a session
	// handler needs a store, and a store is a table in this database.
	Auth auth.Handler

	// Policy is what a caller may do and which tenants they may see, and nil is
	// the answer payday gives on its own: their own tenant and nothing more.
	//
	// A field beside [Server.Auth] because they are the pair -- who is calling,
	// and what that means here -- and because the two places it has to be
	// installed are not one place. `gate.Interceptor` covers the calls gRPC
	// dispatches; `c.Server.Guard` covers the rows a Watch sends, each read for
	// its subscriber as the Get of its kind would be, which gRPC never
	// dispatched and would otherwise be authorised as the stream rather than
	// as themselves.
	//
	// It is what a second binary is built from. A deployment that wants an
	// operator's path serves this app again with a policy that answers
	// differently, on an address only an operator can reach, rather than
	// putting a rule in here that says some row is special.
	Policy gate.Policy

	// Access is the access record's writer (payday#111): what a read's row
	// waits in to be written with the others of its second, and what writes a
	// download's at once. Its loop is in [Server.Spin], and each process runs
	// its own, since what it holds is in this one's memory.
	Access *access.Writer

	// Downloads are the methods that hand personal data out to be kept
	// somewhere else -- an export, a file -- which say what for or are
	// refused; see `access.Config.Downloads`. Which they are is the app's to
	// know.
	Downloads []string

	// Spin is whatever this deployment has to run besides answering requests.
	// It is a slice rather than a method because a server with nothing to run
	// should write nothing at all; see `payday/spin`.
	Spin []any
}

// Build opens the database and stacks the servers.
//
// The two hooks are the whole of what payday puts in the write and read paths,
// and both come out of what the schema declared: [pd.Minter] stamps a new row
// with the domain of its entity and refuses one of another, [pd.Wall] narrows
// every read to the tenants the caller may see.
func Build(ctx context.Context, c Config) (*Server, error) {
	db, dialect, err := c.Db.Open(ctx)
	if err != nil {
		return nil, err
	}

	// The ent client is the app's to build, which is why config hands back a
	// *sql.DB and the dialect rather than a client: the client is generated
	// into this app from this app's schema, and payday has no name for it.
	drv := entsql.OpenDB(dialect, db)
	client := ent.NewClient(ent.Driver(drv))

	// The server that talks to the database, twice: once as it is, and once
	// with the wall on it.
	//
	// Two things are said to it rather than to the stack, and for the same
	// reason -- both are about the statement that runs. The trail is kept by
	// the servers that do the writing, since every RPC that changes anything
	// has to report itself from inside the transaction that changes it. The
	// wall is a predicate and a predicate belongs in the WHERE.
	b, err := c.Watch.Build(ctx, c.Db)
	if err != nil {
		db.Close()
		return nil, err
	}

	w := watch.New(b)
	ready := false
	defer func() {
		if !ready {
			_ = w.Close()
		}
	}()

	// The recorders, in the order they are told. The trail is required -- a
	// write it could not account for is undone -- and the rest say for
	// themselves whether they are; see `bare.Recorders`.
	// Every write is told to these, in this order, inside the transaction that
	// makes it. It is one value rather than the option given three times
	// because `WithRecorder` refuses to be given twice: neither losing one nor
	// quietly appending in call order is a thing a framework should decide, so
	// the order is written here where it can be read.
	// What the trail keeps of each kind's writes is the deployment's to say,
	// `audit.content` -- read here, where the trail is wired, so that a
	// setting nobody handed over is not a setting that does nothing.
	content, err := c.Audit.Contents()
	if err != nil {
		db.Close()
		return nil, err
	}
	// The access record's is last: what it writes at the commit is of the
	// data the call's writes wrote, so it is told of each and writes once.
	rec := bare.Recorders{
		pd.Recorder(content),
		pd.ResourceRecorder(w, c.Watch.Outbox, nil, resource.RecorderOptions{}),
		pd.AccessRecorder(),
	}

	opts := []bare.Option{bare.WithMinter(pd.Minter()), bare.WithRecorder(rec)}

	sink, err := pd.NewSink(client, opts...)
	if err != nil {
		db.Close()
		return nil, err
	}

	walled, err := pd.NewSink(client, append(opts, bare.WithScope(pd.Wall()))...)
	if err != nil {
		db.Close()
		return nil, err
	}

	// The stack a caller reaches. `pd.Gate` is outermost, so nothing behind it
	// asks again.
	stacked, err := app.Build(walled.WithWatch(w), pd.AuditBuild(), pd.GateBuild())
	if err != nil {
		db.Close()
		return nil, err
	}

	// And the same servers with no wall and no gate, which is what the
	// deployment does its own work through. It is not a privilege anybody
	// holds: it is an instance somebody was handed, so going around the wall
	// is a line of wiring a reader can find rather than a rule that opens up
	// whenever nobody is asking.
	ungated, err := app.Build(sink.WithWatch(w), pd.AuditBuild())
	if err != nil {
		db.Close()
		return nil, err
	}

	s := &Server{Db: db, Ent: client, Drv: drv, Dialect: dialect, Watch: w, Walled: stacked, Ungated: ungated}

	// The access record's reads are written a second at a time, by a loop of
	// each process's own that writes what it holds once more as it stops.
	s.Access = &access.Writer{Sink: pd.AccessSink(client)}
	s.Spin = append(s.Spin, s.Access)

	if c.Watch.Outbox && b != nil {
		// The loop that makes an event durable. It is not a layer and not a
		// method on any server -- `spin.Run` finds it in whatever is handed
		// over, which is what keeps a server that has no background work from
		// carrying an empty method saying so.
		s.Spin = append(s.Spin, pd.Drain(client, b, c.Watch.Every()))
	}

	// And the trail's retention, which is the one loop here that is a
	// **mechanism** rather than a tidy-up: nothing else applies a window, so an
	// outage of it is a deployment keeping records it said it would not.
	//
	// The policy is resolved and checked **here**, where a refusal stops the
	// process, rather than at the first pass a day later -- a `retain` with
	// nowhere to put what leaves it is a configuration that works and destroys
	// the evidence.
	//
	// Configured nowhere, this does nothing and the trail is kept forever. That
	// is the default because the alternative is a version upgrade deciding how
	// long somebody's evidence lasts; see `audit:` in the configuration file.
	p, err := c.Audit.Policy()
	if err != nil {
		db.Close()

		return nil, err
	}

	// And the turns a pass takes with whatever erases from the trail -- a
	// person forgotten, a tenant leaving -- on the deployment's lease
	// (`trail.Policy.Lease`), so that neither undoes the other. Its own, and
	// not the one the loops are run under: a loop's lease is which process
	// runs it, and the trail's turn is a lock any process takes for a moment.
	// A process that runs no loops (`none`) has nothing to take turns on.
	if c.Spin.Lease != "" && c.Spin.Lease != config.LeaseNone {
		if p.Lease, err = c.Spin.Build(ctx, c.Db); err != nil {
			db.Close()

			return nil, err
		}
	}
	if p.On() {
		log.From(ctx).InfoContext(ctx, "trail: retention", "policy", p.String())

		s.Spin = append(s.Spin, trail.Sweep(pd.TrailStore(client), p))
	}

	ready = true
	return s, nil
}

func (s *Server) Close() error { return errors.Join(s.Watch.Close(), s.Db.Close()) }

// CloseWithin is [Server.Close] for a process on its way out: for [CloseGrace]
// at most, after which what has not been given back is the process's exit to
// take.
func (s *Server) CloseWithin(ctx context.Context) {
	done := make(chan error, 1)
	go func() { done <- s.Close() }()

	// The stop has ended `ctx`, and what is said here is said all the same.
	after := context.WithoutCancel(ctx)
	select {
	case err := <-done:
		if err != nil {
			log.From(after).WarnContext(after, "stopping: what the server was built on was not all given back", slog.Any("err", err))
		}
	case <-time.After(CloseGrace):
		log.From(after).WarnContext(after, "stopping: what the server was built on is not given back yet, and is not waited for", slog.Duration("within", CloseGrace))
	}
}

// Grpc builds the server every call arrives at.
//
// The chain is payday's and the order is this app's to read: what records a
// call is outside everything, then the recovery, then the deadline a call that
// named none is given, then how often one caller may ask, then what is closed
// to callers entirely.
//
// It is separate from [Server.Serve] so that a test can travel exactly this
// and answer on a listener that is a channel; see pdtest.
func (s *Server) Grpc(ctx context.Context, c Config, opts ...grpc.ServerOption) (*grpc.Server, error) {
	// Who is calling comes first, since everything after it reads the frame.
	// `Plain` believes what the caller writes, which is right for a sandbox
	// and for tests and is not something to serve where anyone can reach it.
	//
	// [Server.Auth] replaces it, which is how this app reads something else --
	// a certificate, a token, a session cookie. It is a field rather than a
	// configuration setting for the reason payday suggests two deployments
	// rather than a flag: a mistake in a YAML file must not be able to turn
	// authentication off.
	h := s.Auth
	if h == nil {
		h = auth.Plain()
	}

	chain := grpcx.Serving(ctx, grpcx.WithDeadline(c.Server.CallTimeout())).
		WithUnary(auth.InterceptorUnary(pd.App, h, Resolver(s.Ungated), auth.PublicDefault)).
		WithStream(auth.InterceptorStream(pd.App, h, Resolver(s.Ungated), auth.PublicDefault)).
		WithUnary(grpcx.LimitUnary(c.Server.Limiter(), gate.ByTenant(), pd.Cost)).
		With(s.accessed().Interceptor()).
		With(gate.Interceptor(s.Policy)).
		With(s.Watch.Interceptor()).
		WithUnary(grpcx.ClosedUnary(c.Server.Closed()))

	os := append(opts, chain.ServerOptions()...)
	// A certificate that cannot be read is a server that must not start, which
	// is why this answers with an error: `GrpcOptions` reads the files
	// `server.tls` names.
	vs, err := c.Server.GrpcOptions()
	if err != nil {
		return nil, err
	}

	os = append(os, vs...)

	g := grpc.NewServer(os...)
	app.RegisterServer(g, s.Walled)

	// What changed, as a stream, and each row of it held to what a call to
	// read it would be: the guard is read off the configuration the chain
	// above is built from rather than written out again, which is the
	// only way the two stay in step. The scope, and the relations when the
	// walled sink has a Guard, are the sink's own, for the same reason: the
	// projector is made from the sink Walled is stacked on, found through the
	// stack itself rather than kept beside it, so a sink given a Guard inline
	// where the stack is built is the one the stream asks.
	//
	// Its Watch evaluates a filter because `cli/filter.go` links the language,
	// and not because of anything here: this package is the sandbox's too, and
	// a language named in it is linked into the page.
	walled, ok := app.Find[pd.Sink](s.Walled)
	if !ok {
		// Its rows would be streamed held to nothing this can find, so nothing
		// is served. Either a layer hides what is behind it -- it is not an
		// `app.Middleware` -- or what the stack stands on is not a `pd.Sink`
		// value: a pointer to one is another type, and is not found.
		return nil, errors.New("the resource stream needs the walled sink Walled is stacked on, and found none: every layer must have a Next (embed app.Overlay), and the stack must stand on a pd.Sink value, not a pointer to one")
	}
	if walled.Store.Scope == nil {
		// The stream is narrowed by the sink's scope, and one with none would
		// send every tenant's rows to anybody the method guard lets in. This
		// asks whether there is a scope at all, not whether it is the wall:
		// a sink given relations and never the wall has the relations' scope,
		// and passes -- its own reads are as unwalled as its stream.
		return nil, errors.New("the resource stream needs the walled sink, and Walled stands on a sink with no scope at all: build it with bare.WithScope(pd.Wall())")
	}
	guard := c.Server.Guard(s.Policy)
	resources, err := pd.Resources(s.Watch, walled.ResourceProjector(guard), resource.WithGuard(guard))
	if err != nil {
		return nil, err
	}
	pdpb.RegisterResourceServiceServer(g, resources)

	return g, nil
}

// accessed is what the access record's interceptor is told of this app: whose
// data a message carries, read off what its schema declared `personal`; where a
// call came from; and which of its calls are downloads.
//
// Where a call came from is the connection's here. Behind a proxy that is the
// proxy, and the caller is in a header only the deployment knows whether to
// believe: answer `Address` with that, past the proxies it trusts.
func (s *Server) accessed() access.Config {
	return access.Config{
		Subjects:  pd.Subjects,
		Refs:      pd.SubjectRefs,
		Address:   access.Peer,
		Downloads: s.Downloads,
		Writer:    s.Access,
	}
}

// ShutdownGrace is how long a stop waits, from the moment the server is told
// to, for the calls it is already answering.
//
// There has to be one because a stream never ends on its own: a `Watch` runs
// until its client hangs up, so a server that waited for every call would wait
// on one open page until whoever stopped it killed it, and what it had left to
// do on its way out would not be done.
//
// Five seconds, and a constant rather than a setting, because the number that
// decides it is somebody else's: `docker stop` waits ten and kills, and
// Kubernetes thirty. A longer one is a grace nothing lives to use.
//
// It is the first of five parts, and `docker stop`'s ten are for all of them:
// the four here, and the telemetry's last batch after them (`TelemetryGrace` in
// `cli`). They come to nine and a half. A process that is killed part way does
// not get to say what it lost, so raising one is taking it from another.
const (
	ShutdownGrace = 5 * time.Second

	// CutGrace is how long what was cut has to end. Whatever looks at its
	// context has at once, and puts what a stream last read on the access
	// record as it goes; what does not is not waited for any longer than this.
	CutGrace = time.Second

	// LastWrite is how long the access record's last write may take, which is
	// a statement or two where the database answers, and all of it where the
	// database does not.
	LastWrite = 2 * time.Second

	// ShutdownLimit is the longest [Server.Serve] takes to return once it is
	// told to stop, with everything open that can be and a database that
	// answers nothing. The loops, which are told at the same moment, have as
	// long ([Beside]).
	ShutdownLimit = ShutdownGrace + CutGrace + LastWrite

	// CloseGrace is how long giving back what the server was built on may take
	// ([Server.CloseWithin]): the broker's connections and the pool's. Where
	// the other end answers it is a few round trips; where it does not, the
	// broker alone waits five seconds to say goodbye, and by then there is
	// nothing left to write.
	CloseGrace = 500 * time.Millisecond
)

// Serve answers on `l` until the context is done, and lets what it is
// answering end before it returns, for [ShutdownGrace] and no longer. It has
// returned within [ShutdownLimit] of being told to stop, whatever is open. A
// stop asked for is no failure, and is answered nil.
func (s *Server) Serve(ctx context.Context, c Config, l net.Listener) error {
	// Ended by the stop that was asked for, or below by a listener that failed:
	// both stop the same way.
	serving, end := context.WithCancel(ctx)
	defer end()

	// And what is done once it has begun is done under a context the stop did
	// not end, what is logged too: an exporter that sends a record as it is
	// made, and not in a batch, refuses one it is handed with a done context.
	after := context.WithoutCancel(ctx)

	g, err := s.Grpc(ctx, c,
		// No new call once a stop has begun, on a connection that was open.
		grpc.InTapHandle(refuseOnceStopped(serving)),
		// And a connection that has said nothing yet is waited for by both of
		// gRPC's stops, for two minutes where nothing says otherwise. One
		// accepted before the stop has said something, or is closed, by the
		// time the grace is over. It holds all the while the server is up: a
		// client has this long to finish connecting, its TLS handshake with it.
		grpc.ConnectionTimeout(ShutdownGrace),
	)
	if err != nil {
		return err
	}

	stopHttp, err := s.serveHttp(ctx, c, g)
	if err != nil {
		return err
	}

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-serving.Done()

		// Said before the grace begins, and not inside it: a line that has to
		// wait on its collector, as each does with the telemetry's queue off,
		// takes nothing from what is being answered.
		log.From(after).InfoContext(after, "stopping: what is being answered is waited for", slog.Duration("grace", ShutdownGrace))

		// One grace for everything there is to stop, counted from here.
		grace, cancel := context.WithTimeout(after, ShutdownGrace)
		defer cancel()

		// No new connection on either listener. The HTTP one is drained first,
		// because a page's call is answered by `g` and `GracefulStop` cuts such
		// a call at once, where it lets one made over gRPC finish.
		l.Close()
		answered := stopHttp(grace)
		answered = stopGrpc(grace, g) && answered
		if !answered {
			// No warning yet: it cannot tell a stream that was always going to
			// be cut, which a page's `Watch` is at every stop, from a call that
			// should have been answered, and a warning that is written every
			// time is one nobody reads.
			log.From(after).InfoContext(after, "stopping: the grace ran out, and what was still open was cut", slog.Duration("grace", ShutdownGrace))
		}
	}()

	// Beside this and not in it: once a stop has begun, gRPC's `Serve` returns
	// when its `Stop` has. That closes every connection in turn, and one over
	// TLS is given five seconds to be told so.
	fell := make(chan error, 1)
	go func() { fell <- g.Serve(l) }()
	select {
	case err = <-fell:
	case <-serving.Done():
	}
	asked := ctx.Err() != nil
	end()

	// What was being answered ends first, and what it read is written after
	// it -- the access record's own last write, as its loop stops, is too early
	// for a call that answers while the server drains.
	<-stopped
	last, cancel := context.WithTimeout(after, LastWrite)
	defer cancel()
	if err := s.Access.Flush(last); err != nil {
		log.From(after).ErrorContext(after, "access: the record waiting to be written was lost as the server stopped", "rows", s.Access.Pending(), "err", err)
	}

	if asked {
		// What `g.Serve` said is that its listener was closed, which is the
		// stop itself.
		return nil
	}

	return err
}

// refuseOnceStopped refuses a new call on a gRPC connection once `serving` has
// ended. A connection that is open when the stop begins could go on making them
// until the gRPC server itself is stopped, which is after the HTTP listener has
// drained.
//
// A call an [http.Server] is serving goes through: that listener had taken it
// before it stopped taking any, and answers what it took. gRPC asks a tap of
// such a call since 1.86, and before that asked it only of a call on a
// connection of its own.
func refuseOnceStopped(serving context.Context) tap.ServerInHandle {
	return func(ctx context.Context, _ *tap.Info) (context.Context, error) {
		if serving.Err() != nil && ctx.Value(http.ServerContextKey) == nil {
			return nil, status.Error(codes.Unavailable, "the server is stopping")
		}

		return ctx, nil
	}
}

// Beside runs an app's loops beside what answers its callers, and whichever
// stops first stops the other. A loop that keeps running under a server that is
// going down is a process that will not exit, and a server that goes on
// answering after its outbox drain has died is one that accepts writes it will
// never publish.
//
// A signal tells both at the same moment. A pass of a loop ends with its
// context, and gives its lease back, which a database that does not answer
// holds for seconds; so the loops have [ShutdownLimit] from the stop, as
// [Server.Serve] has. One that has not ended by then does not look at its
// context, and nothing can end it but the process going: it is said and not
// waited for.
func Beside(ctx context.Context, loops, serve func(ctx context.Context) error) error {
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return serve(ctx) })
	g.Go(func() error {
		done := make(chan error, 1)
		go func() { done <- loops(ctx) }()

		select {
		case err := <-done:
			return err
		case <-ctx.Done():
		}
		select {
		case err := <-done:
			return err
		case <-time.After(ShutdownLimit):
			after := context.WithoutCancel(ctx)
			log.From(after).WarnContext(after, "stopping: a loop has not ended, and is not waited for", slog.Duration("within", ShutdownLimit))
			return nil
		}
	})

	return g.Wait()
}

// stopGrpc lets the calls `g` is answering end, and cuts what is still open
// when `grace` is over. It answers whether there was nothing left to cut.
//
// What is cut is waited for [CutGrace] longer, because it has something to say
// on its way out: a stream's last reads are put on the access record as it
// ends. No longer than that, because a handler that does not look at its
// context is one nothing can end, and the process is about to.
func stopGrpc(grace context.Context, g *grpc.Server) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.GracefulStop()
	}()

	select {
	case <-done:
		return true
	case <-grace.Done():
	}

	go g.Stop()
	select {
	case <-done:
	case <-time.After(CutGrace):
	}

	return false
}

// serveHttp is the second listener, for whatever cannot speak gRPC -- which is
// every browser. Nothing is opened unless the configuration named an address.
//
// It is the **same** `g`: a page reaches the handlers a gRPC client reaches,
// through the interceptors a gRPC client goes through, behind the same wall.
// There is no second stack here for a rule to be missing from.
//
// What it answers with stops the listener: no new connection is taken, what it
// is answering is answered, and what is still open when the context it is given
// is done is cut. That answers whether there was nothing left to cut.
func (s *Server) serveHttp(ctx context.Context, c Config, g *grpc.Server) (func(context.Context) bool, error) {
	if !c.Server.Http.Serves() {
		return func(context.Context) bool { return true }, nil
	}

	h, err := web.New(c.Server, g)
	if err != nil {
		return nil, err
	}

	// Whatever this app serves over HTTP goes here, on the same mux and behind
	// the same cross-origin answer. Signing a browser in is the one to expect,
	// and `auth/authsession` is most of it: the endpoint, the cookie and its
	// attributes, the expiry and the store it is kept in. What it takes from
	// this app is a `Verify`, because the people are in this app's schema and
	// what checking their secret means is this app's to say.
	//
	//	h.Handle("GET /session", sessions.Serve(login))     // which session the browser holds
	//	h.Handle("POST /session", sessions.Serve(login))    // sign in
	//	h.Handle("DELETE /session", sessions.Serve(login))  // sign out
	//
	// with `s.Auth = sessions.Handler()` before [Server.Grpc]. `ts/src/session.tsx`
	// is the page's half: it holds no credential, so it asks the GET which
	// session it holds and names its store by the answer.
	//
	// A gRPC path is `/<service>/<method>`, so an ordinary route cannot collide
	// with one -- and `ServeMux` panics rather than shadowing if one somehow
	// does.

	// Resolve before opening the port: a broken certificate must fail startup,
	// and the browser port must enforce the same client CA as the gRPC port.
	tlsConfig, err := c.Server.Tls.Server()
	if err != nil {
		return nil, err
	}

	l, err := net.Listen("tcp", c.Server.Http.Addr)
	if err != nil {
		return nil, err
	}

	srv := &http.Server{Handler: h, TLSConfig: tlsConfig}
	go func() {
		var err error
		if tlsConfig != nil {
			// ServeTLS installs HTTP/2 ALPN as well as wrapping the listener.
			// The pair is already loaded into TLSConfig, so no paths are needed.
			err = srv.ServeTLS(l, "", "")
		} else {
			err = srv.Serve(l)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.From(ctx).ErrorContext(ctx, "http", slog.Any("err", err))
		}
	}()

	log.From(ctx).InfoContext(ctx, "http", slog.String("addr", l.Addr().String()))

	return func(grace context.Context) bool { return drainHttp(grace, srv) }, nil
}

// drainHttp lets the calls `srv` is answering end, and cuts what is still open
// when `grace` is over. It answers whether there was nothing left to cut.
//
// Neither half is waited for past the grace: both close connections one after
// another, looking at no context as they do, and one over TLS is given five
// seconds to be told so. What a cut call was doing is `g`'s to wait for
// ([stopGrpc]).
func drainHttp(grace context.Context, srv *http.Server) bool {
	done := make(chan error, 1)
	go func() { done <- srv.Shutdown(grace) }()

	select {
	case err := <-done:
		if err == nil {
			return true
		}
	case <-grace.Done():
	}

	go srv.Close()

	return false
}
