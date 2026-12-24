package relevo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/housekeep"
	"github.com/fuad-daoud/relevo/internal/store"
)

// ErrNotQueued reports that Admit was asked to start a round that is not
// waiting in the queue: QueuedAt is zero, or the binding is not active.
var ErrNotQueued = errors.New("round is not queued")

// Admit starts a queued round's builder: the counterpart to Send(Defer),
// called by serve.admit once a slot under serve.max_builders frees up.
// It spawns the process (switching candidate first if the queued
// one is now gated), stamps RoundStartedAt, zeroes QueuedAt, and logs the
// wait as a KindQueue entry -- the audit trail for how long the round sat.
//
// The stamp and the note are written only for a start that actually produced a
// process; the admission itself always happens. A switch whose replacement
// could not be resolved leaves the binding broken with nothing running, and
// recording that as a started round hides the fault.
func Admit(ctx context.Context, rt Runtime, name string) error {
	return rt.Store.WithLock(func(tx *store.Tx) error {
		b, started, startErr, lerr := loadAndPickAdmitStart(ctx, rt, tx, name)
		if lerr != nil {
			return lerr
		}
		if startErr != nil {
			return haltFailedAdmit(ctx, rt, tx, b, startErr)
		}
		return saveQueueStart(tx, b, started)
	})
}

func loadAndPickAdmitStart(ctx context.Context, rt Runtime, tx *store.Tx, name string) (store.Binding, store.LogEntry, error, error) {
	loaded, err := tx.Load(name)
	if err != nil {
		return store.Binding{}, store.LogEntry{}, nil, err
	}
	if loaded.QueuedAt.IsZero() || loaded.State != store.StateActive {
		return store.Binding{}, store.LogEntry{}, nil, ErrNotQueued
	}
	if err := refuseUnsettled(tx, name); err != nil {
		return store.Binding{}, store.LogEntry{}, nil, err
	}
	b := loaded
	rt = rt.forRound(b)

	prompt := roundPrompt(rt, tx, b, rt.Store.PromptPath(name, b.Round), rt.Store.ReportPath(name, b.Round), rt.Store.DonePath(name, b.Round))

	// Add the oom note because the worktree may hold partial work.
	if b.OOMRequeue != nil {
		prompt += "\n\n" + housekeep.OOMNote(b.OOMRequeue.At)
		b.OOMRequeue = nil
	}

	reason := ""
	if _, gated := gatedBuilder(rt, b); gated {
		reason = "gated while queued"
	} else {
		reason = builderGone(rt, b)
	}

	started := queueStartEntry(rt, b, reason)
	var startErr error
	// A queued reader round runs in its scratch worktree: create it
	// before the admit spawns anything, from the baseline the deferred Send
	// captured. A failure leaves the binding NEEDS YOU below, like any
	// other admit failure, and never falls back to b.CWD.
	if b.Shape == store.ShapeReader {
		if _, err := housekeep.CreateScratchFrom(ctx, HousekeepDeps(rt), b, b.Round, b.RoundBaselineHead, b.RoundBaselineTree); err != nil {
			startErr = err
		}
	}
	if startErr == nil {
		// The process must never run beside a record that still says "queued": the
		// next admit would start a second one.
		open := b
		open.QueuedAt = time.Time{}
		var next store.Binding
		if reason != "" {
			next, startErr = switchBuilder(ctx, rt, tx, open, reason, false /*closeOld*/, false /*counted*/, started)
		} else {
			open.RoundStartedAt = rt.Now()
			next, startErr = startRound(ctx, rt, tx, open, prompt, false, started)
		}
		if startErr != nil {
			next.RoundStartedAt = b.RoundStartedAt
		}
		b = next
	}
	return b, started, startErr, nil
}

// queueStartEntry is the note of how long the round waited. reason is why another
// candidate than the queued one starts it, empty when none does.
func queueStartEntry(rt Runtime, b store.Binding, reason string) store.LogEntry {
	note := fmt.Sprintf("started after %s queued", rt.Now().Sub(b.QueuedAt).Round(time.Second))
	if reason != "" {
		note += fmt.Sprintf(" (switched: %s)", reason)
	}
	return store.LogEntry{
		TS: rt.Now().UTC(), Round: b.Round, Direction: store.DirToMasterMind, Kind: store.KindQueue, Confirmed: true,
		Note: note,
	}
}

func haltFailedAdmit(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, startErr error) error {
	// Mirror Send's own spawn-failure handling -- the round stays open
	// (the plan was already staged when it was deferred), nothing
	// started, so a human has to act -- but halt through the shared
	// path rather than by hand, so the failure owes its MasterMind the
	// one halt entry every other NEEDS YOU owes. Send can return the
	// error to a caller that reports it; Admit runs in the daemon, and
	// a MasterMind with no push route heard nothing at all before.
	// haltAndSettle also attempts the delivery, in this same critical
	// section, exactly as a reconcile halt does.
	//
	// A binding that came back already halted keeps its reason: the
	// switch paths halt with a fuller text than "spawn failed", and
	// the entry carrying it is already queued. What says so is the
	// notification, not the presence of a reason -- a halt whose entry
	// the log refused reads as carrying a reason with nothing behind
	// it, and saving that leaves the round active with nothing running
	// and no halt anyone was told about. A binding the switch never
	// finished keeps State Active and falls through to the halt below.
	// Broken counts here for the same reason NeedsYou does, and is the
	// case that actually reaches here: switchBuilder's resolve-failure
	// path leaves a notified binding in StateBroken (queueBrokenHalt
	// stamps the key, then deliverAndSettle can error), so a check on
	// NeedsYou alone falls through to haltAndSettle, which dedupes,
	// fails the delivery again and returns without saving -- leaving the
	// round queued and queueing the same broken entry once per tick.
	if b.HaltNotifiedRound == b.Round && (b.State == store.StateNeedsYou || b.State == store.StateBroken) {
		b.QueuedAt = time.Time{}
		if saveErr := tx.Save(b); saveErr != nil {
			return fmt.Errorf("%w; and saving NEEDS YOU failed: %w", startErr, saveErr)
		}
		return startErr
	}
	halted, herr := haltAndSettle(ctx, rt, tx, b, spawnHaltText(startErr))
	if herr != nil {
		return fmt.Errorf("%w; and halting the round failed: %w", startErr, herr)
	}
	// QueuedAt is zeroed so the round is never re-admitted.
	halted.QueuedAt = time.Time{}
	if saveErr := tx.Save(halted); saveErr != nil {
		return fmt.Errorf("%w; and saving NEEDS YOU failed: %w", startErr, saveErr)
	}
	return startErr
}

// saveQueueStart saves an admitted round. A switch can come back with no error and no
// process: when the replacement's own resolve failed it queued this binding's halt
// entry, delivered it and returned. Such a start gets no note, which would tell the
// MasterMind that a round began when none did, and no RoundStartedAt, which both
// view.WaitingOn and queueBrokenHalt read to mean "the daemon will fix this itself".
// The round leaves the queue either way, or the same failed switch would be tried on
// every tick.
func saveQueueStart(tx *store.Tx, b store.Binding, started store.LogEntry) error {
	if b.Builder.PID == 0 {
		return tx.Save(b)
	}
	return tx.SaveWithLog(b, started)
}
