package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	relevosync "github.com/fuad-daoud/relevo/internal/sync"
	syncverb "github.com/fuad-daoud/relevo/internal/sync/verb"
)

// cmdDBSyncPush sends this machine's local change set. Push and pull share the
// body below so the next flag cannot land in one and not the other.
func cmdDBSyncPush(args []string) error {
	return dbSyncOneShot("db sync push", args, dbSyncPushFlagSet, syncverb.SyncVerbPush)
}

// cmdDBSyncPull fetches the remote's changes and rebases the local ones on top.
func cmdDBSyncPull(args []string) error {
	return dbSyncOneShot("db sync pull", args, dbSyncPullFlagSet, syncverb.SyncVerbPull)
}

// dbSyncOneShot is the body push and pull share: send one verb and
// print what it says.
func dbSyncOneShot(name string, args []string, set func(*flag.FlagSet) *dbSyncCallFlagValues, verb string) error {
	fs := flag.NewFlagSet("relevo "+name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	v := set(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fail(codeUsage, "relevo %s takes no arguments, got %d", name, fs.NArg())
	}

	shared, err := dialSyncVerb()
	if err != nil {
		return err
	}
	defer func() { _ = shared.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), *v.timeout)
	defer cancel()

	res, err := sendSyncVerb(ctx, shared, verb, dbSyncVerbOptions{Timeout: *v.timeout})
	if err != nil {
		return err
	}
	if *v.asJSON {
		return printDoc(syncCallDoc(res))
	}
	fmt.Print(syncCallText(name, res))
	return nil
}

// syncCallDoc is the --json answer of a push or pull: the applied flag, each
// hold a pull found, and the command that reads them again.
func syncCallDoc(res *syncverb.SyncResult) dbSyncCallDoc {
	doc := dbSyncCallDoc{Applied: res.Applied, Holds: res.Holds}
	if len(res.Holds) > 0 {
		doc.Next = dbSyncHoldNext
	}
	return doc
}

// dbSyncHoldNext is where a reader goes to see a hold a pull reported.
const dbSyncHoldNext = "relevo db sync status"

// syncCallText is the text answer of a push or pull. A pull that held an origin
// names each hold, so a run that stopped short does not read as one that finished.
func syncCallText(name string, res *syncverb.SyncResult) string {
	var b strings.Builder
	if res.Applied {
		fmt.Fprintf(&b, "relevo %s applied\n", name)
	} else {
		fmt.Fprintf(&b, "relevo %s: nothing to apply\n", name)
	}
	for _, hold := range res.Holds {
		fmt.Fprintf(&b, "held: %s\n", hold)
	}
	if len(res.Holds) > 0 {
		fmt.Fprintf(&b, "next: %s\n", dbSyncHoldNext)
	}
	return b.String()
}

// cloudSyncRemoved is what every sync verb answers: the daemon carries no sync.
func cloudSyncRemoved() error { return fail(codeRefused, "cloud sync was removed") }

// dialSyncVerb refuses: no process runs a sync verb.
func dialSyncVerb() (*db.DB, error) { return nil, cloudSyncRemoved() }

// runSyncVerb refuses for the same reason, behind a handle from dialSyncVerb.
func runSyncVerb(context.Context, *db.DB, *syncverb.SyncVerb, []byte) (*syncverb.SyncResult, error) {
	return nil, cloudSyncRemoved()
}

// dbSyncVerbOptions is what a verb request carries beyond its name: the flags
// the caller parsed, and nothing the daemon can read for itself.
type dbSyncVerbOptions struct {
	// RemoteURL is `--url`, empty when the flag was not passed.
	RemoteURL string
	// Timeout bounds the verb's network work. Zero selects the daemon's own.
	Timeout time.Duration
	// R2Endpoint, R2Bucket and R2KeyID are enable's bucket flags, and
	// R2SecretLen the length of the bucket secret at the end of the tail.
	R2Endpoint  string
	R2Bucket    string
	R2KeyID     string
	R2SecretLen int
	// PassphraseLen is the length of the passphrase in the tail, and Join says
	// the enable carries a code rather than a hand-entered remote: the code names
	// the remote and the token, which leaves the tail's middle to the passphrase.
	PassphraseLen int
	// NewPassphraseLen is the length of the new passphrase behind it, which a
	// rekey's tail carries.
	NewPassphraseLen int
	Join             bool
	// Yes is enable's --yes.
	Yes bool
	// AdoptAs is enable's --as.
	AdoptAs string
	// DryRun is reconcile's --dry-run.
	DryRun bool
	// New is unlock's --new.
	New bool
	// Rebuild is retry's --rebuild: it asks the retry to move the replica
	// aside before the next attempt, ignoring the window an automatic
	// rebuild waits out.
	Rebuild bool
}

// sendSyncVerb sends one verb and classifies the answer.
//
// The refusal arrives as a result rather than as an error, so the mapping from
// the refusal's code onto this CLI's exit codes happens here, on the closed set of
// codes. The token is not an argument: the daemon reads the stored one with its
// own handle, so no credential crosses this call.
func sendSyncVerb(ctx context.Context, shared *db.DB, verb string, opts dbSyncVerbOptions) (*syncverb.SyncResult, error) {
	return sendSyncVerbToken(ctx, shared, verb, nil, opts)
}

// sendSyncVerbToken is sendSyncVerb for the one verb that carries a credential.
//
// The token is an argument of its own, so no error or log line that formats the
// request can carry it.
func sendSyncVerbToken(ctx context.Context, shared *db.DB, verb string, token []byte, opts dbSyncVerbOptions) (*syncverb.SyncResult, error) {
	req := &syncverb.SyncVerb{
		Verb:             verb,
		RemoteURL:        opts.RemoteURL,
		TimeoutMS:        opts.Timeout.Milliseconds(),
		R2Endpoint:       opts.R2Endpoint,
		R2Bucket:         opts.R2Bucket,
		R2KeyID:          opts.R2KeyID,
		R2SecretLen:      opts.R2SecretLen,
		PassphraseLen:    opts.PassphraseLen,
		NewPassphraseLen: opts.NewPassphraseLen,
		Join:             opts.Join,
		Yes:              opts.Yes,
		AdoptAs:          opts.AdoptAs,
		DryRun:           opts.DryRun,
		New:              opts.New,
		Rebuild:          opts.Rebuild,
	}
	res, err := runSyncVerb(ctx, shared, req, token)
	if err != nil {
		return nil, err
	}
	if verr := syncverb.VerbError(res); verr != nil {
		return nil, dbSyncVerbRefusalFor(verb, opts.RemoteURL, verr)
	}
	return res, nil
}

// dbSyncVerbRefusal maps a refusal code onto this CLI's exit codes,
// total over the closed set of codes: an unknown code is an internal
// failure rather than a silent success. The messages pass through untouched:
// fixed text, and every one of them names the fix.
func dbSyncVerbRefusal(verb string, err error) error {
	return dbSyncVerbRefusalFor(verb, "", err)
}

// remoteConflictNext is the command that points this machine at the remote
// --url named, the way out of a remote conflict: enable has no flag that
// re-points, and the sync section is machine-local, so no --local.
func remoteConflictNext(conflict *relevosync.RemoteConflictError) string {
	url := "<url>"
	if conflict != nil && conflict.URL != "" {
		url = conflict.URL
	}
	return "relevo config set sync.remote_url " + url
}

// dbSyncVerbRefusalFor is dbSyncVerbRefusal for a caller whose --url a
// remote-conflict refusal's next command repeats.
func dbSyncVerbRefusalFor(verb, url string, err error) error {
	var refusal *syncverb.VerbRefusal
	if !errors.As(err, &refusal) {
		return dbSyncClassify(err)
	}
	name := "relevo db sync " + verb
	switch refusal.Code {
	case syncverb.SyncCodeNoToken, syncverb.SyncCodeNoRemote, syncverb.SyncCodeNoR2, syncverb.SyncCodeOverQuota:
		return fail(codeUsage, "%s", refusal.Message)
	case syncverb.SyncCodeAlreadyEnabled:
		return failNext(codeRefused, "relevo db sync status", "%s", refusal.Message)
	case syncverb.SyncCodeAuthRefused:
		return fail(codeRemoteAuth, "%s", refusal.Message)
	case syncverb.SyncCodeBucketRefused:
		return failNext(codeRemoteAuth, name,
			"%s; check the R2 key, and a key seconds old can need a minute to work", refusal.Message)
	case syncverb.SyncCodeRemoteConflict:
		return failNext(codeRefused, remoteConflictNext(&relevosync.RemoteConflictError{URL: url}), "%s", refusal.Message)
	case syncverb.SyncCodePreflightRefused,
		syncverb.SyncCodeRemoteUnreachable, syncverb.SyncCodeInvalid:
		return fail(codeRefused, "%s", refusal.Message)
	case syncverb.SyncCodeContended:
		// Nothing was written and the verb is idempotent over that, so the next
		// hint is the verb itself rather than a report.
		return failNext(codeRefused, "relevo db sync "+verb, "%s", refusal.Message)
	case syncverb.SyncCodeNoKDF:
		return failNext(codeRefused, "relevo db sync unlock --new", "%s", refusal.Message)
	case syncverb.SyncCodeWrongPassphrase:
		return fail(codeRefused, "%s", refusal.Message)
	case syncverb.SyncCodeMachineLocked, syncverb.SyncCodeEpochRace:
		// Both refusals name the act that fixes them in their own words, and
		// nothing was written either way.
		return fail(codeRefused, "%s", refusal.Message)
	case syncverb.SyncCodeBackingOff:
		// Nothing was written and the delay ends on its own, so the reader is
		// told that and given the verb that clears it now.
		return failNext(codeRefused, "relevo db sync retry",
			"%s; it ends on its own, or run `relevo db sync retry` now", refusal.Message)
	case syncverb.SyncCodeRemoteRefused, syncverb.SyncCodeRemoteSchemaMissing:
		// The remote refused the statement this machine's change set carried: the
		// reader is told the constraint rather than sent to `relevo bugreport`.
		return failNext(codeRefused, "relevo db sync status", "%s", refusal.Message)
	}
	_ = name
	return failWrap(codeInternal, err, "relevo db sync %s", verb)
}

// openDBSyncStatus refuses for the verbs that read the machine's own sync rows.
func openDBSyncStatus() (shared *db.DB, local *db.DB, err error) {
	return nil, nil, cloudSyncRemoved()
}
