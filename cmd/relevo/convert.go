package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert"
	"github.com/fuad-daoud/relevo/internal/db"
)

type convertFlagValues struct {
	state  *string
	asJSON *bool
}

func convertFlagSet(fs *flag.FlagSet) *convertFlagValues {
	return &convertFlagValues{
		state:  fs.String("state", "", "the state directory the server of this machine runs with, when it has one of its own"),
		asJSON: fs.Bool("json", false, "print the report as a JSON document"),
	}
}

// convertDoc is what relevo convert --json prints. Folder is empty when there was
// nothing to convert, or nothing was kept.
type convertDoc struct {
	Folder string `json:"folder"`
	*convert.Report
}

// cmdConvert builds the stores from an older relevo's databases and compares the
// two. It leaves the stores in a folder of their own beside the old files, which it
// never changes, and takes nothing into use.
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
	switch err := db.CheckConverted(db.StoresDir(root)); {
	case err == nil:
		if *v.asJSON {
			return printDoc(convertDoc{Report: convert.NewReport()})
		}
		fmt.Println("nothing to convert")
		return nil
	case !errors.Is(err, db.ErrConvertFirst):
		return fail(codeInternal, "%v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	o := convert.Options{Root: root, Progress: func(doing string) { fmt.Fprintf(os.Stderr, "relevo: %s\n", doing) }}
	if *v.state != "" {
		o.ServeRoot = filepath.Join(*v.state, "serve")
	}
	return runConvert(ctx, o, *v.asJSON)
}

func runConvert(ctx context.Context, o convert.Options, asJSON bool) error {
	dir := filepath.Join(o.Root, ".stores.building-"+rand.Text())
	rep, err := convert.Into(ctx, o, dir)
	if err != nil && !errors.Is(err, convert.ErrDifferent) {
		// Half a conversion shows nothing, and on a full disk its space is needed.
		_ = os.RemoveAll(dir)
		return failWrap(codeUnmigrated, err, "%v", err)
	}
	if err != nil {
		dir = keepFailed(dir, time.Now())
	}
	if asJSON {
		if printErr := printDoc(convertDoc{Folder: dir, Report: rep}); printErr != nil {
			return printErr
		}
	} else if printErr := rep.Write(os.Stdout); printErr != nil {
		return printErr
	}
	if err != nil {
		return failWrap(codeUnmigrated, err, "%v (the folder to look at is %s)", err, dir)
	}
	if !asJSON {
		fmt.Printf("The converted data is whole and is in %s. It is not in use, and the old data is as it was.\n", dir)
	}
	return nil
}

// keepFailed gives stores that differ a name of their own, for a person to look at: a
// folder under the name they were built in is what a killed run leaves, and is nobody's.
// It returns where they are.
func keepFailed(dir string, now time.Time) string {
	failed := filepath.Join(filepath.Dir(dir), ".stores.failed-"+now.UTC().Format("20060102T150405.000Z"))
	if err := os.Rename(dir, failed); err != nil {
		return dir // the difference is what matters, and they can be looked at here too
	}
	return failed
}
