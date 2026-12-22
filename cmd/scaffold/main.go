// Command page is a payday app.
//
// What to read first is `cmd/serve.go`: it is the stack, written out, and it is
// the whole of what this app says to stand up a served, migrated, walled
// server. `cli` is the command line over it, and is a package of its own so
// that what only a process needs -- the database engine, the migration engine
// -- is not linked into a sandbox that needs neither.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/lesomnus/page/cli"
	"github.com/lesomnus/page/cmd"
)

func main() {
	// Both of the signals a process is asked to stop with. Ctrl-C is the first;
	// `docker stop` and every orchestrator send the second, and Go ends a
	// process that does not take it on the spot, with status 143: nothing in
	// `Serve` about stopping is run where an app is deployed.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var c cmd.Config
	if err := cli.Cmd(&c).Run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "page:", err)
		os.Exit(1)
	}
}
