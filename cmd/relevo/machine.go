package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/fuad-daoud/relevo/internal/pairing"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/relevo"
)

// pairingIsPower is said before anything is paired, on both machines.
const pairingIsPower = "A paired machine can decide what runs here: the settings it shares hold commands and the instructions of the agents."

const machineWants = "relevo machine wants list, invite, join, collect, rename, remove or renew"

// cmdMachine dispatches the verbs about the owner's other machines.
func cmdMachine(args []string) error {
	if len(args) == 0 {
		return fail(codeUsage, machineWants)
	}
	switch args[0] {
	case "list":
		return machineError(cmdMachineList(args[1:]))
	case "invite":
		return machineError(cmdMachineInvite(args[1:]))
	case "join":
		return machineError(cmdMachineJoin(args[1:]))
	case "collect":
		return machineError(cmdMachineCollect(args[1:]))
	case "rename":
		return machineError(cmdMachineRename(args[1:]))
	case "remove":
		return machineError(cmdMachineRemove(args[1:]))
	case "renew":
		return machineError(cmdMachineRenew(args[1:]))
	case "help", "-h", "--help":
		fmt.Println(machineWants)
		return nil
	default:
		// The word is not repeated: a join command that lost its verb has the code in it.
		return fail(codeUsage, machineWants)
	}
}

// machineError gives a failure its code. A refusal is a whole sentence that names what to
// run, so it gets no other next command.
func machineError(err error) error {
	var coded *cliError
	var exit exitCodeErr
	var unreachable *url.Error
	switch {
	case err == nil || errors.As(err, &coded) || errors.As(err, &exit):
		return err
	case errors.Is(err, refusal.ErrRefused):
		return failWrap(codeRefused, err, "%v", err)
	case errors.As(err, &unreachable):
		return failWrap(codeRemoteUnreachable, err, "%v", err)
	case errors.Is(err, pairing.ErrFailedThere):
		return failWrap(codeNotAvailable, err, "%v", err)
	}
	return outcomeError(err)
}

// openMachines opens the stores for a machine verb, which starts the daemon the other
// machines connect to.
func openMachines() (*pairing.Pairing, relevo.Runtime, error) {
	rt, err := newRuntime()
	if err != nil {
		return nil, rt, err
	}
	d, err := rt.Store.DB()
	if err != nil {
		return nil, rt, err
	}
	return pairing.New(d, rt.Store.Root(), rt.Config), rt, nil
}

// machineFlags holds the flag that every machine verb has.
type machineFlags struct {
	asJSON *bool
}

func machineFlagSet(*flag.FlagSet) {}

func machineListFlagSet(fs *flag.FlagSet) *machineFlags {
	return &machineFlags{asJSON: fs.Bool("json", false, "print the machines as one document")}
}

func cmdMachineList(args []string) error {
	fs := flag.NewFlagSet("relevo machine list", flag.ContinueOnError)
	v := machineListFlagSet(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fail(codeUsage, "machine list takes no argument")
	}
	p, rt, err := openMachines()
	if err != nil {
		return err
	}
	machines, err := p.Machines()
	if err != nil {
		return err
	}
	d, err := rt.Store.DB()
	if err != nil {
		return err
	}
	syncs, err := relevo.MachineStatuses(d, time.Now())
	if err != nil {
		return err
	}
	servers, key, err := p.ToEnroll()
	if err != nil {
		return err
	}
	doc := machineListDocOf(machines, syncs, servers, key)
	if *v.asJSON {
		return printDoc(doc)
	}
	return printMachines(os.Stdout, doc)
}

func printMachines(w io.Writer, doc MachineListDoc) error {
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "NAME\tID\tADDRESS\tSTATE\tSYNC") // Flush returns its error
	for _, m := range doc.Machines {
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", orDash(m.Name), m.ID, orDash(m.Address), m.State, orDash(m.Sync))
	}
	if err := table.Flush(); err != nil || len(doc.Enroll) == 0 {
		return err
	}
	_, err := fmt.Fprintf(w, "\nThis machine has a new key, because another one had the same. Enroll it again on each server:\n%s", commandLines(doc.Enroll))
	return err
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func commandLines(on []MachineServerCommand) string {
	var b strings.Builder
	for _, s := range on {
		fmt.Fprintf(&b, "  on %s: %s\n", s.Server, s.Command)
	}
	return b.String()
}

type machineInviteFlags struct {
	address *string
	listen  *string
	asJSON  *bool
}

func machineInviteFlagSet(fs *flag.FlagSet) *machineInviteFlags {
	return &machineInviteFlags{
		address: fs.String("address", "", "where the other machine reaches this one, <host>[:<port>] (default: the first private address, port 7433)"),
		listen:  fs.String("listen", "", "what this machine listens on, <address>:<port> (default: the address it prints, and no other)"),
		asJSON:  fs.Bool("json", false, "print the invite as one document"),
	}
}

// machineReachable is replaced by tests, where no daemon listens.
var machineReachable = pairing.Reachable

// listenWait is how long an invite waits for the daemon to listen, and inviteLooksEvery how often
// it looks meanwhile whether there is one.
const (
	listenWait       = 10 * time.Second
	inviteLooksEvery = 200 * time.Millisecond
)

func cmdMachineInvite(args []string) error {
	fs := flag.NewFlagSet("relevo machine invite", flag.ContinueOnError)
	v := machineInviteFlagSet(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fail(codeUsage, "machine invite takes no argument")
	}
	p, rt, err := openMachines()
	if err != nil {
		return err
	}
	offered, err := p.Offer(pairing.OfferOptions{Address: *v.address, Listen: *v.listen})
	if err != nil {
		return err
	}
	// An idle daemon may have left before the invite was there to keep it, or be about to: then it
	// still counts as one that runs.
	ensure := func() { ensureDaemonFor(rt.Store.Root()) }
	ensure()
	ctx, cancel := context.WithTimeout(context.Background(), listenWait)
	defer cancel()
	defer keepDaemon(ctx, ensure, inviteLooksEvery)()
	// The invite is made and stays good, so this is no failure.
	unreachable := machineReachable(ctx, offered.Invitation)
	if *v.asJSON {
		return printDoc(machineInviteDocOf(offered, unreachable == nil))
	}
	printInvite(offered)
	if unreachable != nil {
		fmt.Fprintf(os.Stderr, "relevo: nothing of this machine answers at %s yet (%v); the log of the daemon says why\n", offered.Address, unreachable)
	}
	return nil
}

func printInvite(o pairing.Offered) {
	fmt.Printf("Run this on the other machine. It works once, for %d minutes:\n\n  %s\n\n", int(pairing.Life.Minutes()), o.Command())
	fmt.Println(pairingIsPower)
	fmt.Println("Left out, the last word is asked for, which keeps it out of the list of running programs.")
	if len(o.Moved) > 0 {
		fmt.Printf("This machine moves to another address. Invite again, one at a time, what still looks for it at the old one: %s\n", strings.Join(o.Moved, ", "))
	}
}

type machineJoinFlags struct {
	yes    *bool
	asJSON *bool
}

func machineJoinFlagSet(fs *flag.FlagSet) *machineJoinFlags {
	return &machineJoinFlags{
		asJSON: fs.Bool("json", false, "print the machine that was joined as one document"),
		yes:    fs.Bool("yes", false, "do not ask"),
	}
}

func cmdMachineJoin(args []string) error {
	fs := flag.NewFlagSet("relevo machine join", flag.ContinueOnError)
	v := machineJoinFlagSet(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 2 && fs.NArg() != 3 {
		return fail(codeUsage, "machine join wants <address>:<port> <fingerprint> [<code>], as `relevo machine invite` prints it on the other machine")
	}
	if !*v.yes && !stdinIsTerminal() {
		return fail(codeUsage, "machine join needs a terminal to ask; pass --yes. %s", pairingIsPower)
	}
	in := bufio.NewReader(os.Stdin)
	code := fs.Arg(2)
	if code == "" {
		if stdinIsTerminal() {
			fmt.Fprint(os.Stderr, "The code, the last word of the join command: ")
		}
		code = readLine(in)
	}
	to, err := pairing.ParseInvitation(fs.Arg(0), fs.Arg(1), code)
	if err != nil {
		return err
	}
	if !*v.yes {
		// On stderr, because stdout is the document under --json.
		fmt.Fprintf(os.Stderr, "%s\nPair with the machine at %s? [y/N] ", pairingIsPower, to.Address)
		if answer := strings.ToLower(readLine(in)); answer != "y" && answer != "yes" {
			return fail(codeRefused, "nothing was changed")
		}
	}
	p, _, err := openMachines()
	if err != nil {
		return err
	}
	peer, err := p.Join(context.Background(), to)
	if err != nil {
		return err
	}
	if *v.asJSON {
		return printDoc(machineJoinDocOf(peer))
	}
	fmt.Printf("paired with %s (%s)\n", peer.Name, peer.ID)
	return nil
}

// readLine returns what was typed, and nothing at the end of the input.
func readLine(in *bufio.Reader) string {
	line, _ := in.ReadString('\n')
	return strings.TrimSpace(line)
}

func machineRenameFlagSet(fs *flag.FlagSet) *machineFlags {
	return &machineFlags{asJSON: fs.Bool("json", false, "print the new name as one document")}
}

func cmdMachineRename(args []string) error {
	fs := flag.NewFlagSet("relevo machine rename", flag.ContinueOnError)
	v := machineRenameFlagSet(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fail(codeUsage, "machine rename wants the new name of this machine")
	}
	p, _, err := openMachines()
	if err != nil {
		return err
	}
	before, err := p.Self()
	if err != nil {
		return err
	}
	if err := p.Rename(fs.Arg(0)); err != nil {
		return err
	}
	if *v.asJSON {
		return printDoc(MachineRenameDoc{ID: before.ID, Name: fs.Arg(0), OldName: before.Name})
	}
	fmt.Printf("this machine is called %s now\n", fs.Arg(0))
	return nil
}

func machineRemoveFlagSet(fs *flag.FlagSet) *machineFlags {
	return &machineFlags{asJSON: fs.Bool("json", false, "print what was removed as one document")}
}

func cmdMachineRemove(args []string) error {
	fs := flag.NewFlagSet("relevo machine remove", flag.ContinueOnError)
	v := machineRemoveFlagSet(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fail(codeUsage, "machine remove wants the name or the id of one machine")
	}
	p, _, err := openMachines()
	if err != nil {
		return err
	}
	gone, err := p.Remove(fs.Arg(0))
	if err != nil {
		return err
	}
	doc := machineRemoveDocOf(gone)
	if *v.asJSON {
		return printDoc(doc)
	}
	fmt.Printf("removed %s (%s); what it wrote stays here\n", orDash(gone.Name), gone.ID)
	if len(doc.Revoke) > 0 {
		fmt.Printf("It can still send work to the servers that know it. Take it off each:\n%s", commandLines(doc.Revoke))
	}
	return nil
}
