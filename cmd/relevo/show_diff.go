package main

import (
	"fmt"
	"os"
	"time"

	"github.com/fuad-daoud/relevo/internal/capture"
	diffpatch "github.com/fuad-daoud/relevo/internal/patch"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/store"
)

// diffTargetRound resolves diff's round default: the newest completed round,
// or the open round with drift.
func diffTargetRound(round, current int, drift bool) int {
	if round != 0 {
		return round
	}
	if drift {
		return current
	}
	return current - 1
}

// printDiffStat prints the summary line the log recorded for the round, for
// --stat. The stamp is best-effort and never fails a read.
func printDiffStat(rt relevo.Runtime, name string, targetRound int, drift bool) error {
	entries, err := rt.Store.ReadLog(name)
	if err != nil {
		return err
	}
	targetKind := store.KindDiff
	if drift {
		targetKind = store.KindDrift
	}
	var found *store.LogEntry
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Round == targetRound && entries[i].Kind == targetKind {
			found = &entries[i]
			break
		}
	}
	if found == nil || found.Note == "" {
		if drift {
			return fmt.Errorf("no drift recorded for round %d of %q (--drift): %w", targetRound, name, relevo.ErrNoArtifact)
		}
		return fmt.Errorf("no diff recorded for round %d of %q: %w", targetRound, name, relevo.ErrNoArtifact)
	}
	fmt.Println(found.Note)
	_ = rt.Store.MarkViewed(name, time.Now())
	return nil
}

// readDiffPatch reads the recorded patch and prefixes each hunk and line with
// its path:line when anchors is set.
func readDiffPatch(rt relevo.Runtime, name string, targetRound int, drift, anchors bool) ([]byte, error) {
	var patch []byte
	var ok bool
	var err error
	if drift {
		patch, ok, err = capture.ReadDrift(rt.Store, name, targetRound)
	} else {
		patch, ok, err = capture.ReadDiff(rt.Store, name, targetRound)
	}
	if err != nil {
		return nil, err
	}
	if !ok {
		if drift {
			return nil, fmt.Errorf("no drift recorded for round %d of %q (--drift): %w", targetRound, name, relevo.ErrNoArtifact)
		}
		return nil, fmt.Errorf("no diff recorded for round %d of %q: %w", targetRound, name, relevo.ErrNoArtifact)
	}

	if anchors {
		return diffpatch.Annotate(patch)
	}
	return patch, nil
}

// printDiff is diff's body, shared by `show --diff` and `show --drift`: the
// output is byte-identical to the removed diff verb for the same arguments,
// including the .viewed stamp.
// round 0 means diff's default: the newest completed round, or the open round
// with drift.
func printDiff(rt relevo.Runtime, name string, round int, stat, drift, anchors bool) error {
	b, err := rt.Store.Load(name)
	if err != nil {
		return err
	}

	targetRound := diffTargetRound(round, b.Round, drift)
	if targetRound < 1 {
		return fmt.Errorf("binding %q has no completed round yet: %w", name, relevo.ErrNoCompletedRound)
	}
	// A --round past the binding's counter is a missing round, not a missing
	// diff; without this the lookup below falls through to ErrNoArtifact.
	if targetRound > b.Round {
		return refusal.RoundOutOfRange(name, targetRound, b.Round, drift)
	}

	if stat {
		return printDiffStat(rt, name, targetRound, drift)
	}

	patch, err := readDiffPatch(rt, name, targetRound, drift, anchors)
	if err != nil {
		return err
	}

	if _, err := os.Stdout.Write(patch); err != nil {
		return err
	}
	// A successful print is what "viewed" means; the stamp is best-effort
	// and never fails a read.
	_ = rt.Store.MarkViewed(name, time.Now())
	return nil
}
