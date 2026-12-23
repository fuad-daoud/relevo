package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/view"
)

type configConflictsFlagValues struct {
	asJSON *bool
}

func configConflictsFlagSet(fs *flag.FlagSet) *configConflictsFlagValues {
	return &configConflictsFlagValues{asJSON: fs.Bool("json", false, "print the conflicts as one JSON list")}
}

// cmdConfigConflicts lists the settings that two machines edited without knowing of each
// other, and marks them as seen once they are printed. The history keeps every one.
func cmdConfigConflicts(args []string) error {
	fs := flag.NewFlagSet("relevo config conflicts", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	v := configConflictsFlagSet(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) != 0 {
		return fail(codeUsage, "config conflicts takes no arguments, got %v", fs.Args())
	}
	rt, err := newRuntime()
	if err != nil {
		return err
	}
	list, broken := rt.Config.Conflicts()
	if broken != nil && len(list) == 0 {
		return fail(codeInternal, "%v", broken)
	}
	shown := view.SettingConflictsOf(list)
	if *v.asJSON {
		if shown == nil {
			shown = []view.SettingConflict{}
		}
		err = printDoc(shown)
	} else if len(shown) == 0 {
		_, err = fmt.Println("no setting conflicts")
	} else {
		_, err = fmt.Print(view.RenderSettingConflicts(shown))
	}
	if err != nil {
		return err
	}
	if err := errors.Join(rt.Config.ConflictsSeen(list), broken); err != nil {
		return fail(codeInternal, "%v", err)
	}
	return nil
}

type configRestoreFlagValues struct {
	rev    *int64
	asJSON *bool
}

func configRestoreFlagSet(fs *flag.FlagSet) *configRestoreFlagValues {
	return &configRestoreFlagValues{
		rev:    fs.Int64("rev", 0, "the revision that has the value (see relevo config log)"),
		asJSON: fs.Bool("json", false, "print what was restored as one JSON document"),
	}
}

// cmdConfigRestore puts one setting back to what it was at a revision.
func cmdConfigRestore(args []string) error {
	fs := flag.NewFlagSet("relevo config restore", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	v := configRestoreFlagSet(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) != 1 || *v.rev <= 0 {
		return fail(codeUsage, "config restore wants <section>[/<item>] --rev N")
	}
	key, rev := fs.Args()[0], *v.rev
	rt, err := newRuntime()
	if err != nil {
		return err
	}
	switch err := rt.Config.Restore(key, rev); {
	case errors.Is(err, config.ErrNoRevision):
		return fail(codeRevisionNotFound, "no such revision #%d", rev)
	case errors.Is(err, config.ErrNoChange):
		_, err := fmt.Fprintf(noticeWriter(*v.asJSON), "%s is already what it was at #%d\n", key, rev)
		if err != nil || !*v.asJSON {
			return err
		}
	case err != nil:
		return outcomeError(err)
	default:
		writeArrivedAgents(rt.Config)
	}
	if *v.asJSON {
		version, err := rt.Config.Version()
		if err != nil {
			return fail(codeInternal, "%v", err)
		}
		return printDoc(configRestoreDocOf(key, rev, version))
	}
	_, err = fmt.Printf("%s is what it was at #%d, as a new edit\n", key, rev)
	return err
}

// writeArrivedAgents writes the files of the agents whose setting changed without them. What
// cannot be written now is tried again at the next start, so it is told and is no failure.
func writeArrivedAgents(cfg *config.Store) {
	env, err := agentInstallEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "relevo: agent files not written: %v\n", err)
		return
	}
	kept, err := relevo.RenderArrivedAgents(cfg, env)
	for _, path := range kept {
		fmt.Fprintf(os.Stderr, "relevo: %s was edited here and stays as it is\n", path)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "relevo: agent files not written: %v\n", err)
	}
}
