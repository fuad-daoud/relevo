package availability

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/sanitize"
	"github.com/fuad-daoud/relevo/internal/store"
)

// ErrNoGates is what a gate write reports when the runtime carries no gates
// store: a nil Gates means gates read as empty and writes are dropped with
// this error.
var ErrNoGates = errors.New("no gates store configured")

// ProviderOf resolves a candidate token to its provider, or "" if the token
// does not parse. It is the one place the gates and the history agree on what a
// token's provider is.
func ProviderOf(tok string) string {
	r, err := candidate.ParseRef(tok)
	if err != nil {
		return ""
	}
	return r.Provider
}

// SpawnFailedCooldown is how long a spawn failure gates its candidate. A
// constant, not config: a failed start is nearly always a binary mid-upgrade,
// and ten minutes outlasts that.
const SpawnFailedCooldown = 10 * time.Minute

// AppendEntryLocked commits one observation with its line in the history; the
// caller holds the store lock.
func AppendEntryLocked(d Deps, e Entry) error { return appendEntries(d, e) }

func appendEntries(d Deps, entries ...Entry) error {
	if d.Gates == nil {
		return ErrNoGates
	}
	for i, e := range entries {
		if e.Kind == RateLimited {
			entries[i].Note = LimitNote(d, e.Note)
		}
	}
	return d.Gates.Record(entries...)
}

// LimitNote is the reason of a rate limit as it is stored. Every machine that uses
// the provider reads it, and it is often a line a harness printed, so an account's
// directory becomes the account's name and a secret goes.
func LimitNote(d Deps, reason string) string {
	out := sanitize.Text(reason)
	for _, dir := range accountDirs(d.Accounts) {
		out = strings.ReplaceAll(out, dir.path, "<account "+dir.account+">")
	}
	return sanitize.Secrets(out)
}

type accountDir struct{ path, account string }

// accountDirs is every spelling of the accounts' directories, the longest first: one
// can begin with the whole of another.
func accountDirs(accounts account.Set) []accountDir {
	user, _ := os.UserHomeDir() // with no home there is no short spelling either
	var out []accountDir
	for _, a := range accounts {
		dir, ok := harness.AccountHome(a)
		if !ok {
			continue
		}
		dir = filepath.Clean(dir)
		out = append(out, accountDir{dir, a.Name})
		if rest, ok := strings.CutPrefix(dir, user+string(filepath.Separator)); ok && user != "" {
			out = append(out, accountDir{filepath.Join("~", rest), a.Name})
		}
	}
	slices.SortStableFunc(out, func(a, b accountDir) int { return len(b.path) - len(a.path) })
	return out
}

// recordSpawnFailureWith notes that relevo failed to start token's process for
// binding, committing the record through AppendEntryLocked -- taking the state
// lock itself when !locked, or running directly when the caller already holds
// it. RecordSpawnFailure and RecordSpawnFailureLocked are this function with
// locked threaded through, so the two never drift on what a spawn failure looks
// like or on the never-returns-an-error rule.
//
// It never returns an error: a failed bookkeeping write must not mask the spawn
// error the caller is about to return, so a write failure is printed to stderr
// and dropped instead.
func recordSpawnFailureWith(d Deps, locked bool, token, binding string, cause error) {
	now := d.Now()
	entry := Entry{
		Kind:    SpawnFailed,
		Subject: token,
		At:      now,
		Until:   now.Add(SpawnFailedCooldown),
		Note:    cause.Error(),
		Source:  "relevo",
		Binding: binding,
	}
	commit := func() error { return AppendEntryLocked(d, entry) }

	var err error
	if locked {
		err = commit()
	} else {
		err = d.Store.WithLock(func(*store.Tx) error { return commit() })
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "relevo: could not record spawn failure: %v\n", err)
	}
}

// RecordSpawnFailure notes that relevo failed to start token's process for
// binding. It takes the state lock itself; a caller that already holds it must
// use RecordSpawnFailureLocked instead, or this function deadlocks re-entering
// the lock.
func RecordSpawnFailure(d Deps, token, binding string, cause error) {
	recordSpawnFailureWith(d, false, token, binding, cause)
}

// RecordSpawnFailureLocked is RecordSpawnFailure for a caller that already
// holds the state lock.
func RecordSpawnFailureLocked(d Deps, token, binding string, cause error) {
	recordSpawnFailureWith(d, true, token, binding, cause)
}

// GateProvider resolves what `relevo gate <subject>` gates: a configured
// candidate's provider, else the provider or group subject names, known when
// the set configures it or the ledger already gates it. It shares
// ResolveClearSubject's rule rather than stating a second one, so gate and
// gate --clear accept one set of subjects. keys overrides the ledger subjects
// recorded, as an account pool needs.
func GateProvider(set *candidate.Set, l Ledger, subject string, keys []string) (provider string, subjects []string, err error) {
	if c, rerr := set.Resolve(subject); rerr == nil {
		if len(keys) > 0 {
			return c.Ref().Provider, keys, nil
		}
		return c.Ref().Provider, []string{c.Ref().Provider}, nil
	} else if errors.Is(rerr, candidate.ErrBadRef) {
		// A subject carrying a slash is a token that does not parse. A provider
		// is a single segment, so this is a typo and never a provider: the
		// refusal the parse already produced is the right one.
		return "", nil, rerr
	}

	provider, cerr := ResolveClearSubject(set, l, subject)
	if cerr != nil {
		return "", nil, cerr
	}
	if len(keys) > 0 {
		return provider, keys, nil
	}
	if _, accountName, ok := account.ParseGateKey(subject); ok && accountName != "" {
		return provider, []string{account.GateKey(provider, accountName)}, nil
	}
	return provider, []string{provider}, nil
}

// Unavailable records that subject's provider is rate-limited, so every
// candidate sharing that provider shows as gated -- a quota is enforced per
// subscription or key, not per model. subject may be a candidate name or a
// canonical token (a trailing #effort suffix is ignored), a bare provider or
// group, or a group@account key: the same subjects `gate --clear` takes, and
// the ones the halt texts tell a reader to type. A subject relevo knows
// nothing about is refused rather than recorded.
//
// keys names the account gates to record instead of the bare group, one
// group@account entry each; it is empty on every host with no accounts, when
// the bare group gates every candidate of the provider exactly as before.
func Unavailable(d Deps, subject string, until time.Time, reason string, keys ...string) (provider string, err error) {
	// The pruned ledger is what decides whether a provider no configured
	// candidate uses is still known: a gate left by a candidate since removed
	// must stay clearable and re-gateable.
	l := Ledger{}
	if loaded, lerr := LoadLedger(d.Gates); lerr == nil {
		l = loaded.Prune(d.Now())
	}

	provider, subjects, err := GateProvider(d.Candidates, l, subject, keys)
	if err != nil {
		return "", err
	}

	now := d.Now()
	// A reset the parser read as lifting now can arrive a hair before this
	// write's At -- the scan that parsed it ran first. decode refuses
	// "until precedes at" and the whole ledger reads as an error with it, so
	// such an until is clamped to At: the gate then expires immediately,
	// which is what a reset at now means.
	if !until.IsZero() && until.Before(now) {
		until = now
	}
	entries := make([]Entry, 0, len(subjects))
	for _, s := range subjects {
		entries = append(entries, Entry{
			Kind:    RateLimited,
			Subject: s,
			At:      now,
			Until:   until,
			Note:    reason,
			Source:  "planner", // why: ClearedByMasterMind's value is state already written
		})
	}
	err = d.Store.WithLock(func(*store.Tx) error { return appendEntries(d, entries...) })
	if err != nil {
		return "", err
	}

	return provider, nil
}

// Available clears every rate-limit gate on subject's provider. subject may be
// a candidate token or a bare provider name; ResolveClearSubject decides what
// it names and refuses one relevo knows nothing about. A clear that removed
// anything is recorded in the availability history as a Cleared event whose
// Source is source. Zero removed is not an error and records nothing -- the
// caller reports that nothing was gating.
//
// source must be ClearedByMasterMind or ClearedByServer; anything else is a
// programming error and returns an error before any write.
func Available(d Deps, subject, source string) (provider string, removed int, err error) {
	if source != ClearedByMasterMind && source != ClearedByServer {
		return "", 0, fmt.Errorf("available: unknown clear source %q", source)
	}
	if d.Gates == nil {
		return "", 0, ErrNoGates
	}

	err = d.Store.WithLock(func(*store.Tx) error {
		l, lerr := LoadLedger(d.Gates)
		if lerr != nil {
			return lerr
		}

		provider, err = ResolveClearSubject(d.Candidates, l.Prune(d.Now()), subject)
		if err != nil {
			return err
		}
		// The account half of a group@account subject, empty for a bare group:
		// a group clear lifts the bare entry and every account entry, an
		// account clear lifts only that key.
		_, accountName, _ := account.ParseGateKey(subject)
		removed, err = d.Gates.Clear(clearedBy(provider, accountName), Event{
			At:       d.Now(),
			Kind:     Cleared,
			Provider: provider,
			Account:  accountName,
			Source:   source,
		})
		return err
	})
	if err != nil {
		return provider, 0, err
	}

	return provider, removed, nil
}

// rolesMissingGates synthesises an in-memory RolesMissing gate for every
// (candidate, role) pair whose role's resolved definitions are not all on disk,
// per d.Roles, the same way ExitedNoReport is synthesised from
// Binding.RoundExcluded rather than read from a ledger. Each gate
// carries the role it belongs to, so resolveRole can ignore the gates of every
// other role. nil when d.Roles is nil: no checker configured (every test that
// does not set one, and every caller before cmd/relevo wires
// harness.OSRoleChecker()).
//
// When a candidate's provider is served by an account pool, the definitions are
// checked in each account's own home -- the builder reads them under that
// account, not the default home -- and a missing account gates as
// group@account, so one broken home gates only that account and the rest of the
// pool stays usable.
func rolesMissingGates(d Deps) []Gate {
	if d.Roles == nil || d.Candidates == nil {
		return nil
	}

	reg := d.RoleRegistry()

	// Missing is called once per distinct (kind, definition list), not once per
	// candidate or role: several candidates commonly share a kind, and a role's
	// definition list is usually the shipped one. The same cache keyed by home
	// serves the account path.
	cache := map[string][]string{}

	var out []Gate
	for _, ref := range d.Candidates.Refs() {
		r, err := candidate.ParseRef(ref)
		if err != nil {
			continue
		}
		pool := d.Accounts.Pool(account.Kind(r.Harness), r.Provider)
		for _, role := range reg.Names() {
			spec, ok := servedRoleSpec(reg, role, r)
			if !ok {
				continue
			}
			out = append(out, roleMissingGates(d, ref, r, role, spec, pool, cache)...)
		}
	}
	return out
}

// servedRoleSpec is role's resolved spec when the role serves r, and false when
// it does not or its spec cannot be built.
func servedRoleSpec(reg *roles.Registry, role string, r candidate.Ref) (harness.RoleSpec, bool) {
	if !reg.Serves(role, r) {
		return harness.RoleSpec{}, false
	}
	spec, err := reg.Spec(role, r.Harness)
	if err != nil {
		return harness.RoleSpec{}, false
	}
	return spec, true
}

// roleMissingGates is every RolesMissing gate for one role of one candidate:
// the default-home gate when no account serves the provider, else one
// group@account gate per account home that lacks the definitions.
func roleMissingGates(d Deps, ref string, r candidate.Ref, role string, spec harness.RoleSpec, pool []account.Account, cache map[string][]string) []Gate {
	defsKey := strings.Join(spec.Definitions, ",")
	if len(pool) == 0 {
		key := r.Harness + "\x00" + defsKey
		paths := cachedMissing(cache, key, func() []string {
			return d.Roles.Missing(r.Harness, spec.Definitions)
		})
		if len(paths) == 0 {
			return nil
		}
		return []Gate{{
			Token:  ref,
			Kind:   RolesMissing,
			Role:   role,
			Since:  d.Now(),
			Note:   rolesMissingNote(role, r.Harness, spec.Definitions, paths, ""),
			Source: "relevo",
		}}
	}

	var out []Gate
	for _, a := range pool {
		home, ok := harness.AccountHome(a)
		if !ok {
			continue
		}
		key := home + "\x00" + r.Harness + "\x00" + defsKey
		paths := cachedMissing(cache, key, func() []string {
			return missingInHome(d.Roles, home, r.Harness, spec.Definitions)
		})
		if len(paths) == 0 {
			continue
		}
		out = append(out, Gate{
			Token:  account.GateKey(r.Provider, a.Name),
			Kind:   RolesMissing,
			Role:   role,
			Since:  d.Now(),
			Note:   rolesMissingNote(role, r.Harness, spec.Definitions, paths, " in account "+a.Name+" ("+home+")"),
			Source: "relevo",
		})
	}
	return out
}

// cachedMissing is a missing-definitions lookup memoised under key, so one
// (kind or home, definition list) pair is checked once per Gates call.
func cachedMissing(cache map[string][]string, key string, load func() []string) []string {
	if paths, ok := cache[key]; ok {
		return paths
	}
	paths := load()
	cache[key] = paths
	return paths
}

// homeChecker is the account-aware half of harness.RoleChecker: the same
// missing-definitions check rooted at one per-process home. A checker that does
// not implement it (a test double, or a caller that predates accounts) falls
// back to the default-home check, so a gate still appears rather than silently
// vanishing.
type homeChecker interface {
	MissingIn(home, kind string, definitions []string) []string
}

// missingInHome asks c which definitions are missing from one account home;
// c's default check answers when it is not account-aware.
func missingInHome(c harness.RoleChecker, home, kind string, definitions []string) []string {
	if hc, ok := c.(homeChecker); ok {
		return hc.MissingIn(home, kind, definitions)
	}
	return c.Missing(kind, definitions)
}

// rolesMissingNote is one roles-missing gate's note: which of role's
// definitions are missing on kind, and how to fix each class of them. where
// names the account home when the check was per account, and is empty for the
// default home. A shipped path is installed by `relevo config agents`; a custom
// one may be rendered from a source agent by that same command, or be the
// user's own native definition, so its fix names both.
func rolesMissingNote(role, kind string, defs, paths []string, where string) string {
	var shipped, custom []string
	for _, path := range paths {
		if definitionIsShipped(kind, defs, path) {
			shipped = append(shipped, path)
			continue
		}
		custom = append(custom, path)
	}

	var fixes []string
	if len(shipped) > 0 {
		fixes = append(fixes, "run relevo config agents --kind "+kind)
	}
	if len(custom) > 0 {
		fixes = append(fixes, "run relevo config agents --kind "+kind+" for a custom agent relevo renders, or install "+strings.Join(custom, ", ")+" yourself")
	}
	return "agent definitions missing for " + role + where + ": " + strings.Join(paths, ", ") + "; " + strings.Join(fixes, "; ")
}

// definitionIsShipped reports whether path is one of defs' shipped paths for
// kind: it resolves every name through DefinitionPath and asks IsShipped about
// the one that lands on path.
func definitionIsShipped(kind string, defs []string, path string) bool {
	for _, name := range defs {
		p, ok := harness.DefinitionPath(kind, name)
		if !ok || p != path {
			continue
		}
		return harness.IsShipped(kind, name)
	}
	return false
}

// cannotRunGates gates every candidate this host has no way to run.
func cannotRunGates(d Deps) []Gate {
	if d.CannotRun == nil {
		return nil
	}
	var out []Gate
	for _, ref := range d.Candidates.Refs() {
		c, err := d.Candidates.ResolveToken(ref)
		if err != nil {
			continue
		}
		if why := d.CannotRun(c); why != "" {
			out = append(out, Gate{Token: ref, Kind: CannotRun, Since: d.Now(), Note: why, Source: "relevo"})
		}
	}
	return out
}

// GateKindText is the human wording for a gate kind in status, candidates and
// doctor, so the three never drift: "spawn failed", "rate-limited".
func GateKindText(k Kind) string {
	switch k {
	case SpawnFailed:
		return "spawn failed"
	case RateLimited:
		return "rate-limited"
	case ExitedNoReport:
		return "exited without a report"
	case RolesMissing:
		return "agents missing"
	case SkillMissing:
		return "skill missing"
	case Scheduled:
		return "outside window"
	case ConcurrencyLimit:
		return "at concurrency limit"
	case AllowanceExhausted:
		return "allowance exhausted"
	case CannotRun:
		return "cannot run here"
	default:
		return string(k)
	}
}

// gateClock is the "now" GateTimeText compares a gate time against. Tests
// override it and restore it with t.Cleanup.
var gateClock = time.Now

// SetGateClock replaces the clock gate times are formatted against and returns
// a func that restores the previous one. For tests that render at a fixed time,
// in this package and others; production never calls it. Not safe to use from
// parallel tests.
func SetGateClock(now func() time.Time) (restore func()) {
	prev := gateClock
	gateClock = now
	return func() { gateClock = prev }
}

// GateTimeText renders a gate time in local time, with the date when it is not
// today, so a gate hours or days out never reads as later today.
func GateTimeText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	lt, ln := t.Local(), gateClock().Local()
	if lt.Year() == ln.Year() && lt.Month() == ln.Month() && lt.Day() == ln.Day() {
		return lt.Format("15:04")
	}
	if lt.Year() == ln.Year() {
		return lt.Format("Jan 2 15:04")
	}
	return lt.Format("2006-01-02 15:04")
}

// GateUntilText renders Until, or "until cleared" for a zero Until.
func GateUntilText(until time.Time) string {
	if until.IsZero() {
		return "until cleared"
	}
	return "until " + GateTimeText(until)
}

// noteIsReason reports a kind whose Note already states why it gates.
func noteIsReason(k Kind) bool {
	return k == Scheduled || k == ConcurrencyLimit || k == SkillMissing || k == AllowanceExhausted || k == CannotRun
}

// GateText renders a gate's reason: a Scheduled note verbatim, else kind and
// Until.
func GateText(k Kind, until time.Time, note string) string {
	if noteIsReason(k) {
		return note
	}
	return GateKindText(k) + " " + GateUntilText(until)
}

// UntilText is the gate's "until ..." wording, empty when the note already says
// when it lifts.
func (g Gate) UntilText() string {
	if noteIsReason(g.Kind) {
		return ""
	}
	return GateUntilText(g.Until)
}

// gatedNote is the advisory line printed after spawning a gated candidate: the
// agent is already running.
func gatedNote(d Deps, token string) string {
	var parts []string
	for _, g := range append(append(LedgerGates(d, []string{token}), rolesMissingGates(d)...), windowGates(d)...) {
		if g.Token != token {
			continue
		}
		parts = append(parts, gatePart(g))
	}
	if len(parts) == 0 {
		return ""
	}

	// The note names the candidate by its short name; a token no longer
	// configured reads as itself (NameOf returns it unchanged).
	return fmt.Sprintf("note: %s is gated: %s; proceeding", d.Candidates.NameOf(token), strings.Join(parts, "; "))
}

// gatePart is one gate's clause in the advisory line.
func gatePart(g Gate) string {
	if noteIsReason(g.Kind) {
		return g.Note
	}
	part := fmt.Sprintf("%s since %s %s", GateKindText(g.Kind), GateTimeText(g.Since), g.UntilText())
	if g.Note != "" {
		part += ": " + sanitize.Text(g.Note)
	}
	return part
}

// GatedNote is gatedNote for cmd/relevo.
func GatedNote(d Deps, token string) string {
	return gatedNote(d, token)
}
