package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/proc"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
)

// goBack is how the owner goes on with the older version. Its release is the last one
// that reads the old databases.
const goBack = "relevo update --to v0.27.3"

type convertFlagValues struct {
	state       *string
	leaveUnsent *bool
	setAside    *bool
	asJSON      *bool
}

func convertFlagSet(fs *flag.FlagSet) *convertFlagValues {
	return &convertFlagValues{
		state:       fs.String("state", "", "the state directory the server of this machine runs with, when it has one of its own"),
		leaveUnsent: fs.Bool("leave-unsent", false, "convert although changes were not exchanged with your other machines yet, and go on without them"),
		setAside:    fs.Bool("set-aside", false, "take the stores out of use, before an older relevo is installed again"),
		asJSON:      fs.Bool("json", false, "print the report as a JSON document"),
	}
}

// cmdConvert converts an older relevo's data now, or takes the stores out of use.
func cmdConvert(args []string) error {
	fs := flag.NewFlagSet("convert", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	v := convertFlagSet(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fail(codeUsage, "relevo convert takes no arguments, got %d", fs.NArg())
	}
	root := machineRoot()
	if root == "" {
		return fail(codeInternal, "no state directory to convert")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	o := convertOptions(root, *v.state, false)
	if *v.setAside {
		return setAside(ctx, o, *v.asJSON)
	}
	// A person asked, so a conversion that failed before is no reason to stop.
	o.Asked, o.LeaveUnsent = true, *v.leaveUnsent
	return runConvert(ctx, o, *v.asJSON)
}

// convertOptions tell a person how far it is, unless quiet.
func convertOptions(root, state string, quiet bool) convert.Options {
	o := convert.Options{Root: root}
	if state != "" {
		o.ServeRoot = filepath.Join(state, "serve")
	}
	if !quiet {
		o.Progress = func(doing string) { fmt.Fprintf(os.Stderr, "relevo: %s\n", doing) }
	}
	return o
}

func runConvert(ctx context.Context, o convert.Options, asJSON bool) error {
	rep, err := convert.Run(ctx, o)
	if err != nil && !errors.Is(err, convert.ErrDifferent) {
		return convertError(err)
	}
	if asJSON {
		if rep == nil {
			rep = convert.NewReport()
		}
		return errors.Join(printDoc(rep), convertError(err))
	}
	if rep == nil {
		fmt.Println("nothing to convert")
		return nil
	}
	if printErr := rep.Write(os.Stdout); printErr != nil || err != nil {
		return errors.Join(printErr, convertError(err))
	}
	fmt.Printf("The converted data is in use, in %s. The old data is as it was.\n", rep.Folder)
	return nil
}

// convertError is one sentence that says what to do. A refusal says so itself; after
// anything else the old data can be converted again or used as before.
func convertError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, db.ErrNotWritable):
		return fail(codeOwnerSandboxDenied, "%v", err)
	case errors.Is(err, convert.ErrNotNow):
		return failWrap(codeUnmigrated, err, "%v", err)
	}
	return failWrap(codeUnmigrated, err, "the data of the older relevo was not converted and is as it was (%v): run relevo convert to try again, or %s to go on with the older version", err, goBack)
}

var errUnseen = errors.New("whether a server or a round still runs could not be seen")

// setAside takes the stores out of use. No daemon can begin to use them meanwhile, because
// its lock is held.
func setAside(ctx context.Context, o convert.Options, asJSON bool) error {
	st := store.New(o.Root)
	if _, err := os.Stat(st.StoresDir()); err == nil {
		lock, err := st.AcquireDaemonLock()
		if errors.Is(err, store.ErrDaemonRunning) {
			return failNext(codeConflict, "relevo daemon stop", "the daemon uses the stores: stop it, and then run this again")
		}
		if err != nil {
			return fail(codeInternal, "%v", err)
		}
		defer func() { _ = lock.Close() }()
		// Stores that cannot be read are the best reason to go back.
		if err := unusedStores(ctx, o.Root); errors.Is(err, errUnseen) {
			o.Progress(fmt.Sprintf("make sure yourself that nothing runs: %v", err))
		} else if err != nil {
			return err
		}
	}
	folder, err := convert.SetAside(ctx, o)
	if errors.Is(err, convert.ErrNotNow) {
		return failWrap(codeRefused, err, "%v", err)
	}
	if err != nil {
		return fail(codeInternal, "%v", err)
	}
	if asJSON {
		rep := convert.NewReport()
		rep.Folder = folder
		return printDoc(rep)
	}
	fmt.Printf(`The stores are out of use, in %s. Nothing removes them.
Next, before any other relevo command, which would convert the old data again: %s
Then start the daemon and the server again, and every agent session that was open: each still has the stores open.
`, folder, goBack)
	return nil
}

// unusedStores refuses while a server or a runner goes on in root's stores and the folders
// beside them, and with errUnseen where that cannot be told.
func unusedStores(ctx context.Context, root string) error {
	pid, names, err := atWork(ctx, root)
	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", errUnseen, err)
	case pid != 0:
		return fail(codeConflict, "the server (process %d) uses the stores: stop it, and then run this again", pid)
	case len(names) > 0:
		return fail(codeConflict, "still running: %s; wait until it is over or end it with relevo stop, and then run this again", strings.Join(names, ", "))
	}
	return nil
}

// atWork is the process of a relevo serve that uses root's stores, 0 when none runs, and
// the rounds of this machine that a process relevo started is alive for.
func atWork(ctx context.Context, root string) (server int, rounds []string, err error) {
	self, _, err := installation.Read(root)
	if err != nil {
		return 0, nil, err
	}
	d, err := openReadOnlyDB(root, self.ID)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = d.Close() }() // it was only read
	if at, ok, err := db.ReadDaemonPointer(d); err != nil {
		return 0, nil, err
	} else if ok && serves(ctx, at) {
		server = at.PID
	}
	bindings, err := liveBindings(ctx, root, d)
	if err != nil {
		return 0, nil, err
	}
	named := map[int]bool{}
	for _, b := range bindings {
		if b.Builder.PID <= 0 {
			continue
		}
		alive, err := processAlive(ctx, b.Builder.PID, b.Builder.StartedAt)
		if err != nil {
			return 0, nil, err
		}
		if alive {
			rounds = append(rounds, fmt.Sprintf("%s round %d", b.Name, b.Round))
			named[b.Builder.PID] = true
		}
	}
	names := map[string]string{}
	if err := d.QueryReadOnly(ctx, `SELECT id, name FROM binding`, func(_ []string, v []any) error {
		names[fmt.Sprint(v[0])] = fmt.Sprint(v[1])
		return nil
	}); err != nil {
		return 0, nil, err
	}
	more, err := startedAlive(ctx, d, names, named)
	return server, append(rounds, more...), err
}

// liveBindings are the live bindings of this machine, its own and those of its clients.
func liveBindings(ctx context.Context, root string, d *db.DB) (all []store.Binding, err error) {
	var owners []string
	if err := d.QueryReadOnly(ctx, `SELECT DISTINCT owner FROM binding WHERE removed_at IS NULL`, func(_ []string, v []any) error {
		owners = append(owners, fmt.Sprint(v[0]))
		return nil
	}); err != nil {
		return nil, err
	}
	for _, owner := range owners {
		some, err := store.NewShared(root, owner, d).List()
		if err != nil {
			return nil, err
		}
		all = append(all, some...)
	}
	return all, nil
}

// serves reports whether the server that wrote at is alive. A killed one leaves its row,
// and its number may be that of another process by now. Where nobody says when the process
// began it counts as the server, because the stores of one at work must stay.
func serves(ctx context.Context, at db.DaemonPointer) bool {
	began, err := proc.StartTime(ctx, at.PID)
	if err != nil {
		return pidAlive(at.PID)
	}
	return !convert.BeganAfter(began, at.StartedAt)
}

// startedAlive names what the rows of started processes know besides the runners: gates,
// checks and consults, and a runner whose binding does not name it yet.
func startedAlive(ctx context.Context, d *db.DB, names map[string]string, named map[int]bool) (out []string, err error) {
	type started struct {
		id, part   string
		round, pid int
		at         int64
	}
	var rows []started
	if err := d.Private().QueryReadOnly(ctx, `SELECT binding_id, part, round, pid, started_at FROM runner WHERE pid > 0 ORDER BY at`, func(_ []string, v []any) error {
		r := started{id: fmt.Sprint(v[0]), part: fmt.Sprint(v[1])}
		r.round, r.pid, r.at = int(asInt(v[2])), int(asInt(v[3])), asInt(v[4])
		rows = append(rows, r)
		return nil
	}); err != nil {
		return nil, err
	}
	for _, r := range rows {
		if named[r.pid] {
			continue
		}
		alive, err := processAlive(ctx, r.pid, r.at)
		if err != nil {
			return nil, err
		}
		if !alive {
			continue
		}
		named[r.pid] = true
		if name, ok := names[r.id]; ok {
			out = append(out, fmt.Sprintf("%s round %d (%s)", name, r.round, r.part))
		} else { // a check is the only part a chain has
			out = append(out, fmt.Sprintf("check %d of chain %s", r.round, r.id))
		}
	}
	return out, nil
}

func processAlive(ctx context.Context, pid int, startedAt int64) (bool, error) {
	return proc.New().Alive(ctx, spawn.ProcHandle{PID: pid, StartedAt: time.Unix(startedAt, 0)})
}

func asInt(v any) int64 {
	n, _ := v.(int64)
	return n
}
