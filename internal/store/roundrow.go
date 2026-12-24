package store

import (
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/usage"
)

// Queue note prefixes, repeated from the entries the serve-side writers
// append: the accept census (`internal/serve`) and the admit stamp
// (`internal/relevo`). This package is below both, so it scans for the
// spellings instead of importing them, and the copies must agree.
const (
	queueAcceptPrefix = "queued ("
	queueAdmitPrefix  = "started after "
)

// RoundRow is round n of b as the history shows it, computed from the log and from
// which files the round has. members names those files; only a done marker among
// them says anything the log does not.
//
// It needs the entries of round n and every pick and switch of the binding, so log
// may leave out the rest. A round whose entries name no login has none in its row:
// that is unknown, and never the binding's login of today. A round waits for its owner
// only while the binding does.
func RoundRow(b Binding, log []LogEntry, n int, members map[string]bool) db.Round {
	r := roundFacts(log, n, b.Builder.Mode == ModeRemote)
	r.Number = n
	r.Outcome = deriveOutcome(log, n, b, members)
	r.Switches = switchesForRound(log, n)
	r.Actor = b.WriterRole()
	if b.State == StateNeedsYou && n == b.Round {
		r.NeedsOwner = ownersReason(b)
	}
	if acct, ok := accountForRound(log, n, b); ok {
		r.Account = &acct
	}
	if tok, ref, ok := candidateForRound(log, n, b); ok {
		mode := roundModeOf(b)
		r.Candidate, r.Mode = &tok, &mode
		r.Harness, r.Provider, r.Model = nonEmpty(ref.Harness), nonEmpty(ref.Provider), nonEmpty(ref.Model)
	}
	return r
}

// ownersReason is why b waits for its owner. One that gives none still says that it does.
func ownersReason(b Binding) *string {
	why := b.Halt
	if why == "" {
		why = string(StateNeedsYou)
	}
	return &why
}

// roundModeOf defaults a missing mode to "pane", which is what a binding without
// one ran in.
func roundModeOf(b Binding) string {
	if b.Builder.Mode != "" {
		return string(b.Builder.Mode)
	}
	return "pane"
}

// nonEmpty is s, or nil when there is none.
func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// roundFacts derives round n's plain facts from its events; RoundRow sets Number,
// Outcome, the builder fields and Switches. remote reports
// whether the round's builder runs on a server: a remote round ran elsewhere,
// so its row claims no start kind while keeping its wait and rusage.
func roundFacts(events []LogEntry, n int, remote bool) db.Round {
	var r db.Round
	var earliest, planTS time.Time
	var haveEarliest, havePlanTS bool
	// The round's earlier segments, computed once, which the report entry's own
	// usage folds with.
	prior := PriorUsageOf(events, n)
	var haveReport bool
	var lastRusage *Rusage

	for _, e := range events {
		if e.Round != n {
			continue
		}
		if !haveEarliest || e.TS.Before(earliest) {
			earliest, haveEarliest = e.TS, true
		}
		if IsPromptKind(e.Kind) {
			if !havePlanTS || e.TS.Before(planTS) {
				planTS, havePlanTS = e.TS, true
			}
			applyPlanTier(&r, e)
			continue
		}
		switch e.Kind {
		case KindDiff:
			applyDiff(&r, e)
		case KindReport:
			applyReport(&r, e, prior)
			haveReport = true
			lastRusage = e.Rusage
		case KindExit, KindSwitch, KindStop:
			if r.ClosedAt == nil {
				ts := e.TS
				r.ClosedAt = &ts
			}
		}
	}

	if havePlanTS {
		r.StartedAt = planTS
	} else if haveEarliest {
		r.StartedAt = earliest
	}
	if haveReport {
		applyRoundMeasurements(&r, events, n, remote, lastRusage)
	}
	return r
}

// applyRoundMeasurements fills the measurement columns from the round's own
// log: the wait between the accept queue entry and the admit that ended it,
// the local kind of a round that ran here, and the last report entry's
// rusage. Only a reported round claims any of them: a report entry is the
// evidence the round ran to completion on this host, so an open or abandoned
// round keeps all four NULL, as do old rounds whose log predates the entries.
func applyRoundMeasurements(r *db.Round, events []LogEntry, n int, remote bool, rusage *Rusage) {
	if wait, ok := queueStart(events, n); ok {
		r.QueueWaitMS = &wait
	}
	if !remote {
		k := "local"
		r.StartKind = &k
	}
	if rusage != nil {
		cpu, peak := rusage.CPUMS, rusage.PeakMemBytes
		r.RusageCPUMS = &cpu
		r.RusagePeakMemBytes = &peak
		r.RusageBaseBytes = rusage.BaseBytes
		r.RusageBurstBytes = rusage.BurstBytes
		r.RusageBurstSecs = rusage.BurstSecs
		r.RusageCPUSomeUsec = rusage.CPUSomeUsec
		r.RusageCPUFullUsec = rusage.CPUFullUsec
		r.RusageMemSomeUsec = rusage.MemSomeUsec
		r.RusageMemFullUsec = rusage.MemFullUsec
		r.RusageIOSomeUsec = rusage.IOSomeUsec
		r.RusageIOFullUsec = rusage.IOFullUsec
		r.RusageEvHigh = rusage.EvHigh
		r.RusageEvMax = rusage.EvMax
		r.RusageEvOOMKill = rusage.EvOOMKill
	}
}

// queueStart is the round's admit-ended wait: the wait from the earliest
// accept entry to the first admit at or after it. A missing end leaves no
// wait: a zero is a measured sub-millisecond wait, and a round that never
// queued must not pollute the wait averages with one. The first admit wins:
// a re-queued round measures its first wait only.
func queueStart(events []LogEntry, n int) (int64, bool) {
	queuedTS, haveQueued := earliestAccept(events, n)
	if !haveQueued {
		return 0, false
	}
	if admitTS, ok := firstAdmit(events, n, queuedTS); ok {
		return admitTS.Sub(queuedTS).Milliseconds(), true
	}
	return 0, false
}

// earliestAccept is the timestamp of round n's earliest accept entry.
func earliestAccept(events []LogEntry, n int) (time.Time, bool) {
	var queuedTS time.Time
	for _, e := range events {
		if e.Round != n || e.Kind != KindQueue || !strings.HasPrefix(e.Note, queueAcceptPrefix) {
			continue
		}
		if queuedTS.IsZero() || e.TS.Before(queuedTS) {
			queuedTS = e.TS
		}
	}
	return queuedTS, !queuedTS.IsZero()
}

// firstAdmit is round n's first admit entry at or after the accept, in log
// order, the same scan the admit-only wait used.
func firstAdmit(events []LogEntry, n int, queuedTS time.Time) (time.Time, bool) {
	for _, e := range events {
		if e.Round != n || e.Kind != KindQueue || !strings.HasPrefix(e.Note, queueAdmitPrefix) {
			continue
		}
		if e.TS.Before(queuedTS) {
			continue
		}
		return e.TS, true
	}
	return time.Time{}, false
}

func applyPlanTier(r *db.Round, e LogEntry) {
	if e.Tier == "" {
		return
	}
	tier := e.Tier
	r.Tier = &tier
}

func applyDiff(r *db.Round, e LogEntry) {
	if e.Tree == "" {
		return
	}
	commits, tree := e.Commits, e.Tree
	r.Commits = &commits
	r.Tree = &tree
}

func applyReport(r *db.Round, e LogEntry, prior usage.Usage) {
	ts := e.TS
	r.ClosedAt = &ts
	applyGate(r, e.Gate)
	applyUsage(r, totalUsage(prior, e.Usage))
	outcome := e.Outcome
	if outcome == "" {
		outcome = "unstructured"
	}
	r.ReportOutcome = &outcome
}

// totalUsage folds a round's earlier segments into the report entry's own usage,
// so the row counts every session the round ran. A report entry with no usage
// keeps the row figureless, never a partial total in place of an absent segment.
func totalUsage(prior usage.Usage, u *usage.Usage) *usage.Usage {
	if u == nil {
		return nil
	}
	total := usage.Add(*u, prior)
	return &total
}

func applyGate(r *db.Round, g *GateRecord) {
	if g == nil {
		return
	}
	result, exitCode, durationMS := g.Result, g.ExitCode, g.DurationMS
	r.GateResult = &result
	r.GateExit = &exitCode
	r.GateDurationMS = &durationMS
}

func applyUsage(r *db.Round, u *usage.Usage) {
	if u == nil {
		return
	}
	in, cache, write, out := u.Tokens.In, u.Tokens.CacheRead, u.Tokens.CacheWrite, u.Tokens.Out
	cost, basis := u.Cost.USD, string(u.Cost.Basis)
	r.InTokens = &in
	r.CacheTokens = &cache
	r.WriteTokens = &write
	r.OutTokens = &out
	r.CostUSD = &cost
	r.CostBasis = &basis
}
