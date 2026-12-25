package cli

import (
	"context"
	"log/slog"
	"net"
	"slices"

	"github.com/lesomnus/otx/log"
	"github.com/lesomnus/xli"
	entschema "github.com/protobuf-orm/ent/dialect/sql/schema"

	"github.com/lesomnus/payday/auth"
	"github.com/lesomnus/payday/spin"
	"github.com/lesomnus/payday/valid"

	"github.com/lesomnus/page/cmd"
	entmigrate "github.com/lesomnus/page/internal/ent/migrate"
	"github.com/lesomnus/page/server/pd"
)

// NewCmdServe is `<app> serve`.
//
// It is the app's own and not payday's, for the reason at the top of
// `cmd/config.go`: the body of this command is the stack, and a framework that
// supplied it would be hiding the one thing a reader of an app most needs to
// see.
func NewCmdServe(c *cmd.Config) *xli.Command {
	return &xli.Command{
		Name:  "serve",
		Brief: "answer requests",

		Handler: xli.OnRun(func(ctx context.Context, _ *xli.Command, next xli.Next) error {
			// Telemetry first, because everything after it logs. What
			// `Build` answers with is a context carrying the providers, and
			// what reads them is `grpcx` -- so a server built on a context
			// this did not touch traces and logs into providers that discard.
			ctx, done, err := Telemetry(ctx, c)
			if err != nil {
				return err
			}
			defer done()

			s, err := cmd.Build(ctx, *c)
			if err != nil {
				return err
			}
			defer cmd.Stop.Close(ctx, s.Close)

			// **Development only.** `Plain` believes whatever a caller writes
			// about themselves: anybody who can reach this server is anybody
			// they say they are. It is here because the alternative is an app
			// that cannot be run until there is an identity provider, and it is
			// why `server.addr` is this machine's own address.
			//
			// Put what this app really reads here before anybody else can
			// reach it -- `authsession`, `authoidc`, `auth.Bearer`,
			// `auth.MTls()`. Without this line the server refuses to start.
			s.Auth = auth.Plain()

			// The database, before anything is served on it.
			//
			// payday owns some of this app's schema, so a field added to a
			// holder there arrives in `internal/ent` the next time this app
			// generates -- and nothing about that is loud. It compiles, the
			// tests pass against a database the tests just created, and the
			// first sign of trouble is a column that is not there in the one
			// handler that reads it.
			//
			// So one of the two happens here, and which one is the operator's
			// to say. `db.migrate: true` hands the serving process the right to
			// alter tables, which is right for development and is a thing to
			// decide on purpose; anything else and the shapes have to agree
			// already.
			if c.Db.Migrate {
				if err := Migrate(ctx, s); err != nil {
					return err
				}
			} else if err := valid.Store(ctx, s.Db, s.Dialect, pd.App); err != nil {
				// What the store says of itself, before its shape: whose it is,
				// and which payday migrated it. Of another app's database the
				// shape says only that every table is missing.
				return err
			} else if err := entschema.Check(ctx, s.Db, s.Dialect, entmigrate.Tables); err != nil {
				return err
			} else if err := valid.Indexes(ctx, s.Db, s.Dialect, entmigrate.Tables); err != nil {
				// An index PostgreSQL left invalid is said, and served over.
				// It costs every write and the reads that wanted it, which is
				// a thing to fix and not a reason to stop serving: refused
				// here, the next restart would be an outage until somebody
				// had built it again. Migrating is what refuses it.
				log.From(ctx).WarnContext(ctx, "db: serving over an index PostgreSQL left invalid", slog.Any("err", err))
			}

			l, err := net.Listen("tcp", c.Server.ListenAddr())
			if err != nil {
				return err
			}

			log.From(ctx).InfoContext(ctx, "grpc", slog.String("addr", l.Addr().String()))

			// Which process of the deployment runs the loops only one of them
			// may -- the sweeps, the outbox drain -- named rather than defaulted
			// for the reason the broker is: the default would be right for one
			// replica and silently wrong for two. Built on this command's
			// context, so that what it says later -- a hold lost with its
			// connection -- is in this process's log.
			lease, err := c.Spin.Build(ctx, c.Db)
			if err != nil {
				return err
			}

			// The background work and the server, together: one that fails
			// stops the other, and a signal both, within what `cmd.Stop` says
			// a stop takes.
			return cmd.Stop.Beside(ctx,
				func(ctx context.Context) error {
					return spin.Run(ctx, slices.Values(s.Spin), spin.WithLease(lease))
				},
				func(ctx context.Context) error { return s.Serve(ctx, *c, l) },
			)
		}),
	}
}
