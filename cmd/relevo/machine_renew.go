package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/convert"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

type machineRenewFlags struct {
	yes    *bool
	asJSON *bool
}

func machineRenewFlagSet(fs *flag.FlagSet) *machineRenewFlags {
	return &machineRenewFlags{
		asJSON: fs.Bool("json", false, "print what was done and what to run next as one document"),
		yes:    fs.Bool("yes", false, "also when nothing is wrong with this machine"),
	}
}

// cmdMachineRenew makes this machine a new one. A run whose predecessor ended before it told
// what it did tells that, and renews nothing.
func cmdMachineRenew(args []string) error {
	fs := flag.NewFlagSet("relevo machine renew", flag.ContinueOnError)
	v := machineRenewFlagSet(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fail(codeUsage, "machine renew takes no argument")
	}
	root := machineRoot()
	if root == "" || !storesExist(root) {
		return fail(codeRefused, "this machine has no data yet, so there is nothing to renew")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done, err := convert.Unreported(root)
	if err != nil {
		return err
	}
	if done == nil {
		if done, err = renewMachine(ctx, convertOptions(root, "", false), *v.yes); err != nil {
			return renewError(err)
		}
	}
	doc := machineRenewDocOf(done)
	if *v.asJSON {
		if err := printDoc(doc); err != nil {
			return err
		}
	} else {
		printRenewed(doc, filepath.Join(root, ".worktrees"))
	}
	return convert.Reported(root)
}

func renewError(err error) error {
	switch {
	case errors.Is(err, convert.ErrNotNow):
		return failWrap(codeRefused, err, "%v", err)
	case errors.Is(err, errUnseen):
		return failWrap(codeRefused, err, "nothing was changed: %v", err)
	}
	return err
}

func renewMachine(ctx context.Context, o convert.Options, yes bool) (*convert.Renewed, error) {
	r := convert.Renewal{Ready: func(ctx context.Context) error { return readyToRenew(ctx, o, yes) }}
	self, _, err := installation.Read(o.Root)
	if err != nil {
		return nil, err
	}
	d, err := openReadOnlyDB(o.Root, self.ID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }() // it was only read
	loaded, err := config.Open(d).Load()
	if err != nil {
		o.Progress(fmt.Sprintf("the servers in the settings cannot be read, so they are not named below: %v", err))
	}
	r.Servers = slices.Sorted(maps.Keys(loaded.Servers))
	if running, err := store.New(o.Root).DaemonRunning(); err != nil {
		return nil, err
	} else if running {
		// Without a record of it, whoever holds the lock is named in the refusal.
		if info, ok, err := store.NewShared(o.Root, "", d).ReadDaemonInfo(); err == nil && ok {
			r.DaemonPID, r.DaemonStarted = info.PID, info.StartedAt
		}
	}
	return convert.Renew(ctx, o, r)
}

// readyToRenew refuses while something here goes on in the stores, and unless yes on a
// machine that nothing is wrong with.
func readyToRenew(ctx context.Context, o convert.Options, yes bool) error {
	if err := unusedStores(ctx, o.Root); err != nil {
		return err
	}
	self, _, err := installation.Read(o.Root)
	if err != nil {
		return err
	}
	d, err := openReadOnlyDB(o.Root, self.ID)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }() // it was only read
	var waiting []string
	if err := d.QueryReadOnly(ctx, `SELECT machine, name FROM chain WHERE status = 'running' AND removed_at IS NULL AND COALESCE(server, '') = ''`, func(_ []string, v []any) error {
		if fmt.Sprint(v[0]) == self.ID {
			waiting = append(waiting, fmt.Sprintf("chain %s", v[1]))
		}
		return nil
	}); err != nil {
		return err
	}
	bindings, err := liveBindings(ctx, o.Root, d)
	if err != nil {
		return err
	}
	for _, b := range bindings {
		if !b.QueuedAt.IsZero() && !b.Builder.Remote() {
			waiting = append(waiting, fmt.Sprintf("%s round %d", b.Name, b.Round))
		}
	}
	if len(waiting) > 0 {
		return fail(codeConflict, "still running: %s; wait until it is over or end it with relevo stop, and then run this again", strings.Join(waiting, ", "))
	}
	if yes {
		return nil
	}
	if old, err := d.OldCopy(); err != nil || old {
		return err
	}
	return failNext(codeRefused, "relevo machine renew --yes",
		"nothing is wrong with this machine: its data is not an old copy, and it has its key. As a new one it begins without its rounds, chains, pairings and shared settings")
}

// MachineRenewDoc is `machine renew --json`: which machine this is now, and what is only in
// Folder from here on. Uncollected are rounds of the clients of a server here. Enroll is
// what to run on each server so that it knows this machine.
type MachineRenewDoc struct {
	ID          string                 `json:"id"`
	Name        string                 `json:"name"`
	OldID       string                 `json:"old_id"`
	Folder      string                 `json:"folder"`
	Bindings    int                    `json:"bindings"`
	Rounds      int                    `json:"rounds"`
	Uncollected int                    `json:"uncollected"`
	Enroll      []MachineServerCommand `json:"enroll"`
	IfOldIsGone MachineOldGoneDoc      `json:"if_old_is_gone"`
}

// MachineOldGoneDoc is what to run only when no other computer still runs as the old
// machine. This one can be a copy of it, and then each of these shuts out the one that
// lives, for good. Remove is for one of the other machines, and Servers lets this machine
// collect the rounds of the old one.
type MachineOldGoneDoc struct {
	Remove  string                 `json:"remove"`
	Servers []MachineServerCommand `json:"servers"`
}

func machineRenewDocOf(r *convert.Renewed) MachineRenewDoc {
	doc := MachineRenewDoc{
		ID: r.ID, Name: r.Name, OldID: r.OldID, Folder: r.Folder, Bindings: r.Bindings, Rounds: r.Rounds, Uncollected: r.Uncollected,
		Enroll:      serverCommands(r.Servers, fmt.Sprintf("relevo serve enroll --label %s --key %q", r.Name, r.Key)),
		IfOldIsGone: MachineOldGoneDoc{Remove: "relevo machine remove " + r.OldID, Servers: []MachineServerCommand{}},
	}
	now, before := clientOf(r.Key), clientOf(r.OldKey)
	if before == "" {
		return doc
	}
	for _, server := range r.Servers {
		doc.IfOldIsGone.Servers = append(doc.IfOldIsGone.Servers,
			MachineServerCommand{Server: server, Command: "relevo serve revoke " + before},
			MachineServerCommand{Server: server, Command: "relevo serve reassign " + before + " " + now})
	}
	return doc
}

// clientOf is who a key is to a server, "" for one that cannot be read.
func clientOf(line string) string {
	key, err := keys.ParsePublic(line)
	if err != nil {
		return ""
	}
	return string(remote.IDOf(key))
}

func printRenewed(doc MachineRenewDoc, worktrees string) {
	fmt.Printf(`This machine is a new one now: %s (%s). It kept its own settings and secrets.
What it had, %d rounds of %d bindings, is in %s, and nothing removes that. Only there is what no other machine had got yet.
`, doc.Name, doc.ID, doc.Rounds, doc.Bindings, doc.Folder)
	if doc.Uncollected > 0 {
		fmt.Printf("Also only there: %d rounds of clients of the server here, which had not collected them and now cannot.\n", doc.Uncollected)
	}
	fmt.Printf("The worktrees are where they were, in %s.\n", worktrees)
	if len(doc.Enroll) > 0 {
		fmt.Printf("\nTo use its servers again:\n%s", commandLines(doc.Enroll))
	}
	fmt.Printf(`
Only when no other computer still runs as the old machine, which this one could be a copy of:
  on one of the other machines: %s
%sIf one does, run none of these: they shut it out for good. Give this machine another name, if both have the same: relevo machine rename <name>

Then, to pair it again:
  on the machine to pair with: relevo machine invite, and here the command that it prints
`, doc.IfOldIsGone.Remove, commandLines(doc.IfOldIsGone.Servers))
}
