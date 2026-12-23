package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert"
	"github.com/fuad-daoud/relevo/internal/mastermind"
	"github.com/fuad-daoud/relevo/internal/mcp"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/tmpdir"
)

// relevo mcp starts beside the plugin's SessionStart hook, so ErrNoMasterMind is
// retried for up to mcpResolveTimeout before the server falls back to tools-only.
const (
	mcpResolveTimeout = 10 * time.Second
	mcpResolveRetry   = 500 * time.Millisecond
)

type mcpFlagValues struct {
	mastermind *string
	kind       *string
}

func mcpFlagSet(fs *flag.FlagSet) *mcpFlagValues {
	v := &mcpFlagValues{}
	v.mastermind = fs.String("mastermind", "", "mastermind id or name (default: $RELEVO_MASTERMIND, else this session's host)")
	v.kind = fs.String("kind", "", "harness kind this server runs under: opencode resolves the MasterMind per tool call, tools only")
	return v
}

// cmdMCP runs relevo mcp: an MCP server over stdio serving the verbs as tools.
// This server pushes nothing itself.
func cmdMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	v := mcpFlagSet(fs)
	mastermindFlag, kindFlag := v.mastermind, v.kind
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	kind, err := mcpResolveKind(*kindFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "relevo mcp: %v\n", err)
		return exitCodeErr{code: 2}
	}

	tools, err := mcpToolsNow(kind, *mastermindFlag)
	if err != nil {
		return err
	}
	srv := &mcp.Server{
		Verbs:   tools,
		Version: buildVersion(),
		Mode:    mcp.ModeTools,
		Kind:    kind,
		Log:     os.Stderr,
		Notice:  tools.notice,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// A client that went away must fail the write, not the process: without
	// this, an EPIPE on fd 1 kills the server before writeLine can log it.
	// Notify rather than Ignore: an ignored signal stays ignored across exec,
	// so every builder and shell this process starts would inherit it, while a
	// caught one is reset to the default in the child.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	serveErr := srv.Serve(ctx, os.Stdin, os.Stdout)

	if serveErr != nil && !errors.Is(serveErr, context.Canceled) {
		return serveErr
	}
	return nil
}

// mcpToolsNow builds the tools. Where an older relevo's data waits to be converted they
// come with the first call after that: a harness takes a server that does not answer its
// first question at once for a broken one, and that is shown in the session.
func mcpToolsNow(kind, flagVal string) (*lateTools, error) {
	root, err := tmpdir.DefaultRoot()
	if err != nil {
		return nil, err
	}
	needed, err := convert.Needed(root)
	if err != nil {
		return nil, err
	}
	if needed {
		fmt.Fprintln(os.Stderr, "relevo mcp: the data is from an older relevo; the tools work once it is converted")
		return &lateTools{needed: func() (bool, error) { return convert.Needed(root) }, open: func() (openedTools, error) {
			rt, err := newRuntime()
			if err != nil {
				return openedTools{}, err
			}
			// Nobody is waited for here: a call finds its MasterMind by itself.
			return openMCPTools(rt, kind, mastermind.Record{}, flagVal)
		}}, nil
	}
	rt, err := newRuntime()
	if err != nil {
		return nil, err
	}

	// Resolve this mastermind, retrying while the hook may still be running. An
	// opencode server has no identity to resolve here: each tool call resolves
	// then.
	var (
		rec     mastermind.Record
		haveRec bool
	)
	if kind != "opencode" {
		r, ok, rerr := awaitMCPMasterMind(rt, flagVal)
		if rerr != nil {
			return nil, mcpRefusal(rerr)
		}
		rec, haveRec = r, ok
	}
	reportMCPMode(haveRec, kind, rec)
	tools, err := openMCPTools(rt, kind, rec, flagVal)
	if err != nil {
		return nil, mcpRefusal(err)
	}
	return &lateTools{opened: &tools}, nil
}

func mcpRefusal(err error) error {
	fmt.Fprintf(os.Stderr, "relevo mcp: %v\n", err)
	return exitCodeErr{code: 2}
}

func openMCPTools(rt relevo.Runtime, kind string, rec mastermind.Record, flagVal string) (openedTools, error) {
	verbs, err := mcpVerbs(rt, kind, rec.ID, flagVal)
	if err != nil {
		return openedTools{}, err
	}
	version := buildVersion()
	return openedTools{
		verbs: &daemonVerbs{Verbs: verbs, ensure: func() { ensureDaemon(rt.Store.Root(), verbArgs) }},
		// The daemon may re-exec onto a newer relevo mid-session, so every tool
		// result carries the notice; the read is cached and a read error is no
		// notice at all.
		notice: cachedString(mcpNoticeTTL, time.Now, func() string {
			info, ok, err := rt.Store.ReadDaemonInfo()
			if err != nil {
				return ""
			}
			return mcpNotice(version, info, ok)
		}),
	}, nil
}

// awaitMCPMasterMind resolves this session's record, retrying while the hook
// may still be registering it. A refusal to resolve is returned; giving up
// reports no record, and the verbs still serve.
func awaitMCPMasterMind(rt relevo.Runtime, flagVal string) (rec mastermind.Record, ok bool, err error) {
	deadline := time.Now().Add(mcpResolveTimeout)
	for {
		r, _, rerr := resolveMCPMasterMind(rt, flagVal)
		if rerr == nil {
			return r, true, nil
		}
		if !errors.Is(rerr, mastermind.ErrNoMasterMind) {
			return mastermind.Record{}, false, rerr
		}
		if !time.Now().Before(deadline) {
			return mastermind.Record{}, false, nil
		}
		time.Sleep(mcpResolveRetry)
	}
}

// reportMCPMode names on stderr whose mastermind the server resolves for.
func reportMCPMode(haveRec bool, kind string, rec mastermind.Record) {
	switch {
	case haveRec:
		fmt.Fprintf(os.Stderr, "relevo mcp: mastermind %s (%s) tools\n", rec.Name, rec.ID)
	case kind == "opencode":
		fmt.Fprintln(os.Stderr, "relevo mcp: opencode tools server; each tool call resolves its MasterMind")
	default:
		// No registration and no host match: the verbs still serve, so a
		// mastermind whose hook never ran can still use the tools.
		fmt.Fprintln(os.Stderr, `relevo mcp: no relevo mastermind for this session; tools-only (run "relevo mastermind init")`)
	}
}

// resolveMCPMasterMind is mastermind.Resolve as relevo mcp calls it.
func resolveMCPMasterMind(rt relevo.Runtime, flagVal string) (mastermind.Record, mastermind.Resolution, error) {
	var now time.Time
	if rt.Now != nil {
		now = rt.Now()
	}
	return mastermind.Resolve(rt.MasterMinds, mastermind.ResolveInput{
		Flag:      flagVal,
		Env:       os.Getenv,
		PPID:      os.Getppid(),
		ProcStart: rt.ProcStart,
		MuseHost:  rt.MuseHost,
		Now:       now,
		Heal:      true,
	})
}

// mcpResolveKind validates --kind: empty is Claude Code, resolved once at
// startup; opencode resolves each tool call from its session.
func mcpResolveKind(kind string) (string, error) {
	switch kind {
	case "", "opencode":
		return kind, nil
	default:
		return "", fmt.Errorf("--kind must be empty or opencode, got %q", kind)
	}
}

// mcpVerbs builds the tool verbs. An opencode server with no mastermind registry
// is refused rather than served with a resolver that could never resolve. A
// Claude server that started with no identity re-resolves on each call until a
// record appears, then pins it.
func mcpVerbs(rt relevo.Runtime, kind, masterMindID, flagVal string) (*mcp.RelevoVerbs, error) {
	v := &mcp.RelevoVerbs{RT: rt, MasterMind: masterMindID}
	if kind == "opencode" {
		resolve, err := opencodeSessionMasterMind(rt)
		if err != nil {
			return nil, err
		}
		v.ResolveSession = resolve
		return v, nil
	}
	if kind == "" && masterMindID == "" && rt.MasterMinds != nil {
		v.ResolveSession = claudeFallbackMasterMind(rt, flagVal)
	}
	return v, nil
}

// claudeFallbackMasterMind re-resolves this session on each call until a record
// appears, then pins its id. Wait calls run in goroutines, so a mutex guards
// the pin. While resolution is still ErrNoMasterMind the tools-mode init error
// answers; any other resolution error propagates.
func claudeFallbackMasterMind(rt relevo.Runtime, flagVal string) func(string) (string, error) {
	var mu sync.Mutex
	var cached string
	return func(string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if cached != "" {
			return cached, nil
		}
		var now time.Time
		if rt.Now != nil {
			now = rt.Now()
		}
		rec, _, err := mastermind.Resolve(rt.MasterMinds, mastermind.ResolveInput{
			Flag:      flagVal,
			Env:       os.Getenv,
			PPID:      os.Getppid(),
			ProcStart: rt.ProcStart,
			MuseHost:  rt.MuseHost,
			Now:       now,
			Heal:      true,
		})
		if err != nil {
			if errors.Is(err, mastermind.ErrNoMasterMind) {
				return "", errors.New(`no relevo MasterMind for this session; run "relevo mastermind init"`)
			}
			return "", err
		}
		cached = rec.ID
		return cached, nil
	}
}

// opencodeSessionMasterMind maps one tool call's session to the record the
// plugin created for it. A nil registry is an error: the server must not start
// when it cannot resolve any session.
func opencodeSessionMasterMind(rt relevo.Runtime) (func(session string) (string, error), error) {
	if rt.MasterMinds == nil {
		return nil, errors.New("opencode tools server has no mastermind registry; cannot resolve tool-call sessions")
	}
	return func(session string) (string, error) {
		if session == "" {
			return "", errors.New("this call carries no OpenCode session (`_meta ai.opencode/sessionID`); cannot tell which MasterMind it belongs to")
		}
		rec, err := rt.MasterMinds.BySession("opencode", session)
		switch {
		case err == nil:
			return rec.ID, nil
		case errors.Is(err, mastermind.ErrNotFound):
			return "", fmt.Errorf("no relevo MasterMind for opencode session %s: answer relevo's consent question in the repository, then run relevo mastermind enable --repo", session)
		default:
			return "", err
		}
	}, nil
}
