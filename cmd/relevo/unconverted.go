package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/fuad-daoud/relevo/internal/convert"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/view"
)

// convertFirst converts an older relevo's data before a command that needs the stores.
// Every command comes by here before it does anything: some write files under the state
// root, or take a lock there, long before they open a database.
//
// What a harness starts by itself never converts and never complains. It has a few seconds
// or a person waits behind it, it runs again at once, and what it prints ends up in a
// session. answered reports that such a command is done.
func convertFirst(args []string) (answered bool, err error) {
	root := machineRoot()
	if root == "" || answersWithoutData(args) {
		return false, nil
	}
	needed, err := convert.Needed(root)
	quiet := isStatuslineArgs(args) || isHookArgs(args)
	if err != nil && quiet {
		return false, nil // each has its own way to say nothing
	}
	if err != nil || !needed {
		return false, err
	}
	switch {
	case quiet || isGuideArgs(args):
		drainStdin()
		if isStatuslineArgs(args) && !jsonRequested(args) && convert.Converting(root) {
			fmt.Println("relevo is converting its data")
		}
		return true, nil
	case args[0] == "mcp":
		return false, nil // it answers the harness first, and each call by itself
	case args[0] == "push":
		// Whoever asked has to ask again, above all after --ack.
		return true, exitCodeErr{code: 1}
	case args[0] == "daemon" && hasArg(args[1:], "--preflight", "-preflight"):
		return true, preflightConversion(root)
	case args[0] == "daemon" && hasArg(args[1:], "--check", "-check"):
		return true, checkOldDaemon(root)
	case args[0] == "daemon" && hasArg(args[1:], "stop"):
		return true, stopOldDaemon(root)
	}
	if args[0] == "daemon" {
		closeOldListener()
	}
	return false, convertNow(root, args)
}

// convertNow converts with the state directory the command names, and tells how far it is
// unless the caller reads stderr as a document.
func convertNow(root string, args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	quiet := jsonRequested(args)
	rep, err := convert.Run(ctx, convertOptions(root, stateArg(args), quiet))
	if err != nil {
		return convertError(err)
	}
	if rep == nil || quiet {
		return nil
	}
	fmt.Fprintf(os.Stderr, "relevo: converted %d bindings and %d rounds; the old data is as it was, and the report is in %s\n",
		rep.Counts["bindings"], rep.Counts["rounds"], convert.ReportPath(root))
	if n := len(rep.Aside); n > 0 {
		fmt.Fprintf(os.Stderr, "relevo: %d rounds are only in stores that were set aside; the report names them\n", n)
	}
	for _, note := range rep.Notes {
		fmt.Fprintf(os.Stderr, "relevo: %s\n", note)
	}
	return nil
}

// answersWithoutData reports a command that needs no stores: one that describes the program
// or a command, converts by itself, or replaces the program, as going back to the older one
// does. What is no command must not convert anything either.
func answersWithoutData(args []string) bool {
	switch args[0] {
	case "help", "version", "-v", "--version", "convert", "update":
		return true
	}
	return hasArg(args, "-h", "--help", "-help") || !isVerb(args[0])
}

func isVerb(name string) bool {
	for _, e := range registry {
		if first, _, _ := strings.Cut(e.Name, " "); first == name {
			return true
		}
	}
	return false
}

// isGuideArgs reports the question opencode's plugin asks for every session, and again and
// again.
func isGuideArgs(args []string) bool {
	return len(args) > 1 && args[0] == "mastermind" && args[1] == "guide"
}

// stateArg is the state directory of the server that the command names, "" when none.
// The command reads its flags itself, later and better.
func stateArg(args []string) string {
	switch args[0] {
	case "serve", "gate", "show":
	default:
		return ""
	}
	for i, arg := range args {
		name, value, joined := strings.Cut(arg, "=")
		if name != "--state" && name != "-state" {
			continue
		}
		if joined {
			return value
		}
		if i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// drainStdin reads what a harness writes to a command that does not want it, so the harness
// does not see its pipe break.
func drainStdin() {
	if fi, err := os.Stdin.Stat(); err != nil || view.ShouldDrainStdin(fi.Mode()) {
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
}

// preflightConversion answers an older relevo that asks whether it may become this one:
// only when the conversion could begin now, because the older one ends with its answer.
//
// It asks before an update puts this version in its place, and shows the first line. So a
// line that names relevo convert has to say how to come to that command.
func preflightConversion(root string) error {
	if err := convert.Check(context.Background(), convert.Options{Root: root}); err != nil {
		how := ""
		if errors.Is(err, convert.ErrTypeConvert) {
			how = "; relevo v0.27.3 has no such command: put this version in its place by hand first, as the README says under Install"
		}
		_, _ = fmt.Fprintf(os.Stderr, "relevo: %v%s\n", err, how)
		return exitCodeErr{code: 1}
	}
	printPreflightOK()
	return nil
}

// checkOldDaemon is daemon --check for the older daemon, which holds the same lock.
func checkOldDaemon(root string) error {
	running, err := store.New(root).DaemonRunning()
	if err == nil && !running {
		return exitCodeErr{code: 1}
	}
	return err
}

// stopOldDaemon stops none: only a conversion proves first that a process is that daemon.
func stopOldDaemon(root string) error {
	running, err := store.New(root).DaemonRunning()
	if err != nil {
		return err
	}
	if running {
		return failNext(codeUnmigrated, "relevo convert",
			"the data is from an older relevo, whose daemon relevo convert finds and stops by itself")
	}
	fmt.Println("no daemon is running")
	return nil
}

// oldListenerEnv names the socket that a daemon of relevo 0.27 passes on when it becomes
// this one.
const oldListenerEnv = "RELEVO_LISTEN_FD"

// closeOldListener closes that socket. Nobody answers on it any more, and a process of the
// older version would wait there instead of failing.
func closeOldListener() {
	fd, err := strconv.Atoi(os.Getenv(oldListenerEnv))
	_ = os.Unsetenv(oldListenerEnv)
	if err == nil && fd > 2 {
		_ = os.NewFile(uintptr(fd), "listener").Close()
	}
}
