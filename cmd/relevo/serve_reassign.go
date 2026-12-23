package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/fuad-daoud/relevo/internal/serve"
)

const serveReassignWants = "serve reassign wants <lost> <other>, a revoked and an active client by label or id [--state <dir>] [--json]"

func serveReassignFlagSet(fs *flag.FlagSet) *bool {
	_ = fs.String("state", "", "state directory")
	return fs.Bool("json", false, "print the document the reassign produced")
}

// ServeReassignDoc is `serve reassign --json`: both clients' ids, the bindings that moved
// by the names they have now, and how many of their rounds wait to be collected. Bindings
// is never nil.
type ServeReassignDoc struct {
	Lost     string   `json:"lost"`
	Other    string   `json:"other"`
	Bindings []string `json:"bindings"`
	Rounds   int      `json:"rounds"`
}

func cmdServeReassign(args []string) error {
	return outcomeError(cmdServeReassignRun(args))
}

func cmdServeReassignRun(args []string) error {
	fs := flag.NewFlagSet("relevo serve reassign", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := serveReassignFlagSet(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return fail(codeUsage, "%s", serveReassignWants)
	}
	root, d, err := adminRoot(fs)
	if err != nil {
		return failNext(codeNotAvailable, "relevo serve init", "%v", err)
	}
	defer func() { _ = d.Close() }()
	srv, err := serve.New(serveAdminConfig(root, d))
	if err != nil {
		return err
	}
	res, err := serve.Reassign(context.Background(), srv, fs.Arg(0), fs.Arg(1))
	switch {
	case errors.Is(err, serve.ErrNotRevoked):
		return failNext(codeRefused, "relevo serve revoke "+string(res.Lost.ID), "%v", err)
	case errors.Is(err, serve.ErrClientRevoked):
		return failNext(codeRefused, "relevo serve clients", "%v", err)
	case errors.Is(err, serve.ErrStillRunning):
		return failWrap(codeConflict, err, "%v", err)
	case err != nil:
		return err
	}
	if *asJSON {
		return printDoc(ServeReassignDoc{
			Lost: string(res.Lost.ID), Other: string(res.Other.ID), Bindings: append([]string{}, res.Bindings...), Rounds: res.Rounds,
		})
	}
	if len(res.Bindings) == 0 {
		fmt.Printf("nothing of %s waits to be collected\n", res.Lost.Label)
		return nil
	}
	for _, name := range res.Bindings {
		fmt.Printf("%s is now %s's\n", name, res.Other.Label)
	}
	fmt.Printf("rounds for %s to collect: %d\n", res.Other.Label, res.Rounds)
	return nil
}
