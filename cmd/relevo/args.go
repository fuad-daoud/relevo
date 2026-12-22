package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/delivery"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/mastermind"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/tmpdir"
)

// explicitBinding takes the binding from --name or a single positional, and
// never from the current directory. done is destructive and not undoable
// except through `relevo bind --resume`, so a bare invocation must fail rather
// than guess.
func explicitBinding(nameFlag string, positional []string) (string, bool) {
	switch {
	case nameFlag != "" && len(positional) == 0:
		return nameFlag, true
	case nameFlag == "" && len(positional) == 1:
		return positional[0], true
	default:
		return "", false
	}
}

// bindingHint names the binding for the current directory, if there is one, so
// a usage line can say what the caller probably meant. verb is the command
// being refused, so the suggestion is the one they actually wanted.
func bindingHint(verb string) string {
	rt, err := newRuntime()
	if err != nil {
		return ""
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	b, found, err := rt.Store.FindByCWD(cwd)
	if err != nil || !found {
		return ""
	}

	return fmt.Sprintf("\nthis directory is bound as %q, so you probably want: relevo %s %s", b.Name, verb, b.Name)
}

// withEnv sets key=val in env, replacing every existing KEY= entry (collapsing
// duplicates) or appending when none is present. It is how the re-exec passes
// the previous version on without duplicating an inherited value. Pure.
func withEnv(env []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	set := false
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			if !set {
				out = append(out, prefix+val)
				set = true
			}
			continue
		}
		out = append(out, e)
	}
	if !set {
		out = append(out, prefix+val)
	}
	return out
}

// bindingArg picks the binding name out of --name and leftover positionals;
// empty means no name was given. It refuses even agreeing spellings:
// accepting one hides a mistaken model of the command.
func bindingArg(nameFlag string, positional []string) (string, error) {
	switch {
	case nameFlag != "" && len(positional) > 0:
		return "", fail(codeUsage, "binding named twice: --name %s and %q; pass it once", nameFlag, positional[0])
	case len(positional) > 1:
		return "", fail(codeUsage, "too many binding names: %v; pass one", positional)
	case nameFlag != "":
		return nameFlag, nil
	case len(positional) == 1:
		return positional[0], nil
	default:
		return "", nil
	}
}

// resolveBinding names the binding a command acts on: --name, a positional,
// or the binding owning the current directory. The positional form is not
// decoration: dropping it would act on the directory's binding instead.
func resolveBinding(rt relevo.Runtime, nameFlag string, positional []string) (string, error) {
	name, err := bindingArg(nameFlag, positional)
	if err != nil {
		return "", err
	}
	if name != "" {
		return name, nil
	}

	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve working directory: %w", err)
	}

	b, found, err := rt.Store.FindByCWD(cwd)
	if err != nil {
		return "", err
	}
	if !found {
		return "", failNext(codeBindingNotFound, "relevo bind",
			"no binding for %s; name one with `relevo <command> NAME` or run relevo bind first", cwd)
	}

	return b.Name, nil
}

// warnWaitingOnYou prints one stderr line per other binding waiting on a
// human. It never changes the caller's return: WaitingOnYou is itself only
// a stderr warning.
func warnWaitingOnYou(rt relevo.Runtime, except string) {
	lines, err := relevo.WaitingOnYou(rt, except)
	if err != nil {
		fmt.Fprintf(os.Stderr, "relevo: waiting-on-you check: %v\n", err)
		return
	}
	for _, l := range lines {
		fmt.Fprintln(os.Stderr, l)
	}
}

// parseFlags parses one subcommand's flags iteratively, since flag.Parse stops
// at the first non-flag argument; letting Parse do the work keeps this correct
// without knowing any flag's arity (`-h` is a clean exit; no `--` passthrough).
func parseFlags(fs *flag.FlagSet, args []string) error {
	var positional []string

	rest := args
	for {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return errHelpShown
			}
			return fail(codeUsage, "%v", err)
		}

		rest = fs.Args()
		if len(rest) == 0 {
			break
		}
		positional = append(positional, rest[0])
		rest = rest[1:]
	}

	// Re-parse the positionals so fs.Args() reports them; Parse does not
	// reset already-set flag values.
	if err := fs.Parse(positional); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return errHelpShown
		}
		return fail(codeUsage, "%v", err)
	}
	return nil
}

// regateFlag turns --regate into the *int the relevo package takes: the -1
// default means not given and becomes nil, so the policy default or the
// existing binding value stands; a typed value must be >= 0, and a bad one
// exits 2 before any runtime is built.
func regateFlag(fs *flag.FlagSet, regate *int) (*int, error) {
	given := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "regate" {
			given = true
		}
	})
	if !given {
		return nil, nil
	}
	if *regate < 0 {
		return nil, fail(codeUsage, "--regate must be >= 0, got %d", *regate)
	}
	return regate, nil
}

// noteRegateNoGate says when a repair budget landed on a binding with no
// gate to fail: accepted and inert. w is stdout by default, stderr under
// --json.
func noteRegateNoGate(w io.Writer, b store.Binding) {
	if b.Regate > 0 && b.Gate == "" {
		_, _ = fmt.Fprintf(w, "  regate %d (no gate configured)\n", b.Regate)
	}
}

// noticeWriter is where a write verb's supplementary lines go: stdout for the
// human default, unchanged; stderr under --json, where stdout carries the
// result document and nothing else.
func noticeWriter(jsonMode bool) io.Writer {
	if jsonMode {
		return os.Stderr
	}
	return os.Stdout
}

// writeErrorBusy classifies the busy family: each sentinel also unwraps to
// refusal.ErrRefused, so they are checked before the bare refusal case, and
// only the named reason picks the next hint.
func writeErrorBusy(err error) (error, bool) {
	switch {
	case errors.Is(err, relevo.ErrBuilderBusy):
		return failNext(codeRefused, "relevo done", "%v", err), true
	case errors.Is(err, relevo.ErrReportPending):
		return failNext(codeRefused, "relevo wait", "%v", err), true
	case errors.Is(err, relevo.ErrScopeActive):
		return failNext(codeRefused, "relevo stop", "%v", err), true
	case errors.Is(err, relevo.ErrStartUnsettled):
		return failNext(codeRefused, "relevo unbind", "%v", err), true
	case errors.Is(err, relevo.ErrChainUnsettled):
		return failNext(codeRefused, "relevo chain --resume", "%v", err), true
	case errors.Is(err, refusal.ErrRefused):
		return fail(codeRefused, "%v", err), true
	default:
		return nil, false
	}
}

// writeErrorUsage classifies the caller's-own-argument family: a bad flag
// value is usage (exit 2), never internal.
func writeErrorUsage(err error) (error, bool) {
	switch {
	case errors.Is(err, store.ErrInvalidName):
		return fail(codeUsage, "%v", err), true
	case errors.Is(err, store.ErrInvalidFeature), errors.Is(err, store.ErrInvalidTicket):
		return fail(codeUsage, "%v", err), true
	case errors.Is(err, refusal.ErrBadInput):
		return fail(codeUsage, "%v", err), true
	case errors.Is(err, relevo.ErrSeedOverCap):
		return failNext(codeUsage, "trim the seed or pass --force", "%v", err), true
	case errors.Is(err, candidate.ErrUnknownCandidate),
		errors.Is(err, candidate.ErrBadRef),
		errors.Is(err, availability.ErrUnknownProvider):
		// The message names the accepted forms.
		return fail(codeUsage, "%s", availability.UsageText(err)), true
	default:
		return nil, false
	}
}

// writeErrorMissing classifies the not-found family: the named thing is gone.
// An unknown mastermind ref names the unset when it came from the
// environment, and the record listing when it came from --mastermind.
func writeErrorMissing(err error) (error, bool) {
	var unknownEnv mastermind.ErrUnknownMasterMindEnv
	var unknown mastermind.ErrUnknownMasterMind
	switch {
	case errors.As(err, &unknownEnv):
		return failNext(codeMastermindNotFound, "unset "+unknownEnv.Var+" or relevo mastermind list", "%v", err), true
	case errors.As(err, &unknown):
		return fail(codeMastermindNotFound, "%v", err), true
	case errors.Is(err, refusal.ErrRoundNotFound):
		return fail(codeRoundNotFound, "%v", err), true
	case errors.Is(err, store.ErrNotFound):
		return fail(codeBindingNotFound, "%v", err), true
	case errors.Is(err, delivery.ErrAckUnknownSeq):
		return fail(codePushSeqNotFound, "%v", err), true
	case errors.Is(err, delivery.ErrAckNoClaim):
		return fail(codePushNoClaim, "%v", err), true
	default:
		return nil, false
	}
}

// writeErrorChainCreate classifies the chain create's own failures: a
// deadline on either side of the wire is transient, and a taken branch is a
// conflict with a way out. Both arrive as the classifier's sentinels, so
// this stays beside the other families instead of growing writeError.
func writeErrorChainCreate(err error) (error, bool) {
	switch {
	case errors.Is(err, relevo.ErrChainCreateTimeout):
		return failNext(codeNotAvailable, "run the same relevo chain command again", "%v", err), true
	case errors.Is(err, git.ErrBranchExists):
		return failNext(codeConflict, "delete the branch or pick another name", "%v", err), true
	default:
		return nil, false
	}
}

// writeError classifies a failure out of the relevo write paths into the
// frame's catalog code: the sentinels relevo and store export are the only
// distinctions, and anything else is internal. Coded errors pass through.
func writeError(err error) error {
	if err == nil {
		return nil
	}
	var ce *cliError
	if errors.As(err, &ce) {
		return err
	}
	// Each family classifies its own sentinels first, so the switch below
	// stays about the write paths' own errors.
	for _, family := range []func(error) (error, bool){
		writeErrorBusy, writeErrorUsage, writeErrorMissing, writeErrorChainCreate,
	} {
		if out, ok := family(err); ok {
			return out
		}
	}
	var openMember *relevo.RoundOpenError
	var candOpen *relevo.CandidateRoundOpenError
	var envErr *relevo.EnvironmentError
	var remoteOpen *relevo.RemoteRoundOpenError
	switch {
	case errors.Is(err, store.ErrOtherMachine):
		return fail(codeRefused, "%v", err)
	case errors.Is(err, delivery.ErrAckForeignBinding):
		return fail(codeMastermindMismatch, "%v", err)
	case errors.Is(err, delivery.ErrAckAlreadyConfirmed):
		return fail(codePushAlreadyConfirm, "%v", err)
	case errors.Is(err, delivery.ErrAckNotAdmitted):
		return fail(codePushNotAdmitted, "%v", err)
	case errors.Is(err, relevo.ErrRoundCap):
		// A binding that used every round its cap allows needs a fresh
		// builder; the cap is not an internal failure.
		return failWrap(codeRoundCap, err, "%v", err)
	case errors.Is(err, store.ErrCWDTaken), errors.Is(err, chain.ErrRunningMember), errors.Is(err, relevo.ErrChainRunning), errors.Is(err, relevo.ErrChainDone), errors.Is(err, chain.ErrChainHalted):
		// A halted chain's stop answer is about the chain's own state, so it
		// is the conflict family like its running and done siblings. The
		// message already names `relevo done`, so the catalog adds no hint.
		return fail(codeConflict, "%v", err)
	case errors.As(err, &openMember):
		return failNext(codeConflict, "relevo stop "+openMember.Member, "%v", err)
	case errors.As(err, &candOpen):
		return failNext(codeConflict, "relevo stop "+candOpen.Name, "%v", err)
	case errors.As(err, &remoteOpen) && remoteOpen.Halted:
		return failNext(codeConflict, "relevo status --name "+remoteOpen.Name, "%v", err)
	case errors.As(err, &remoteOpen):
		return failNext(codeConflict, "relevo wait --name "+remoteOpen.Name, "%v", err)
	case errors.Is(err, resolve.ErrNoViablePlacement):
		return failNext(codePolicyRefused, "relevo config", "%v", err)
	case errors.Is(err, relevo.ErrNoMasterMindSession):
		return failNext(codeUsage, "relevo mastermind init", "%v", err)
	case errors.Is(err, resolve.ErrTierAboveMax), errors.Is(err, harness.ErrTierUnsupported):
		return fail(codeTierCap, "%v", err)
	case errors.Is(err, resolve.ErrAllGated):
		return fail(codeGateActive, "%v", err)
	case errors.Is(err, resolve.ErrCandidateCannotRun):
		return failNext(codePolicyRefused, "relevo doctor", "%v", err)
	case errors.Is(err, resolve.ErrNoCandidates), errors.Is(err, resolve.ErrRoleNotServed):
		// `relevo config` shows each actor's candidate list and the pick, which
		// is where a refused candidate gets added.
		return failNext(codePolicyRefused, "relevo config", "%v", err)
	case errors.Is(err, resolve.ErrAmbiguousCandidate),
		errors.Is(err, resolve.ErrUnknownRole),
		errors.Is(err, roles.ErrBadActors),
		errors.Is(err, roles.ErrBadRoles):
		return failNext(codePolicyRefused, "relevo config", "%v", err)
	case errors.Is(err, client.ErrUnreachable):
		return fail(codeRemoteUnreachable, "%v", err)
	case errors.Is(err, db.ErrNotWritable):
		// The verb and the database are fine and only this shell is not, so the
		// catalog names the unsandboxed shell rather than `relevo bugreport`.
		return fail(codeOwnerSandboxDenied, "%v", err)
	case errors.Is(err, relevo.ErrRemoteUnavailable):
		return fail(codeNotAvailable, "%v", err)
	case errors.As(err, &envErr):
		// A machine short of disk is the host's state, not a relevo bug:
		// doctor shows where the space went.
		return failNext(codeNotAvailable, "relevo doctor", "%v", err)
	default:
		return fail(codeInternal, "%v", err)
	}
}

// isTerminal reports whether f is a character device.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// isPeekArgs reports the read-only verbs, which never start the daemon: the
// daemon's --check/--preflight probes, bugreport and db query, which open the
// files read-only themselves, and convert, which runs before there are stores. A peek verb also skips captureAgyEnv, which would
// write to the very database the verb promises not to touch.
func isPeekArgs(args []string) bool {
	if len(args) == 0 {
		return false
	}
	// db rename-repo and db relabel write.
	if args[0] == "db" && len(args) > 1 && (args[1] == "rename-repo" || args[1] == "relabel") {
		return false
	}
	if args[0] == "bugreport" || args[0] == "db" || args[0] == "convert" {
		return true
	}
	return args[0] == "daemon" && hasArg(args[1:], "--check", "--preflight")
}

func isStatuslineArgs(args []string) bool {
	return len(args) > 0 && args[0] == "status" && hasArg(args[1:], "--line")
}

// isHookArgs reports a hook invocation, which an editor is blocked on.
func isHookArgs(args []string) bool {
	return hasArg(args, "--hook")
}

func hasArg(args []string, names ...string) bool {
	for _, a := range args {
		for _, name := range names {
			if a == name {
				return true
			}
		}
	}
	return false
}

// machineRoot is the state root whose stores every verb and the daemon open, or
// "" when there is none.
func machineRoot() string {
	root, err := tmpdir.DefaultRoot()
	if err != nil {
		return ""
	}
	return root
}

// sandboxBannerVerb returns the sandbox name to print above a command's
// output, or "" for a command that gets no banner. It is empty outside a
// sandbox (RELEVO_SANDBOX unset), for the peek verbs, for the read-only verbs
// a caller runs constantly -- status --line runs on every prompt keystroke and
// would otherwise fill the screen -- and for the read-only config subcommands,
// so a `config get` in a pipeline stays pipelineable.
func sandboxBannerVerb(args []string) string {
	name := os.Getenv("RELEVO_SANDBOX")
	if name == "" || len(args) == 0 || isPeekArgs(args) {
		return ""
	}
	switch args[0] {
	case "status", "show", "history", "doctor", "version", "help":
		return ""
	case "config":
		switch {
		case len(args) == 1:
			return ""
		case args[1] == "get", args[1] == "export", args[1] == "help":
			return ""
		}
	}
	return name
}
