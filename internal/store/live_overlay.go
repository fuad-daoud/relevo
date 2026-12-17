package store

import (
	"encoding/json"
	"log/slog"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// liveOverlay holds the binding fields that move every tick while a round
// runs: the stream cursor, the progress sampling clocks, the client's copy of
// a served round's live view, and this machine's last word on reaching the
// server. They live in a document of their own in this machine's private file,
// because the binding's row is a fact other machines may read, and a tick that moves
// only these fields changes none: rewriting the whole row for one costs the disk a
// write per binding per tick for nothing. A server's stamp of
// when a client last polled a served binding is the same kind of fact: only the
// server reads it. A save leaves them out of the row, and a load puts them back, so
// callers keep reading store.Binding whole.
type liveOverlay struct {
	// StreamOffset is the round file's render cursor. It pairs with the
	// runner.stream_round of the row, which moves at a round start or a switch.
	StreamOffset int64 `json:"stream_offset,omitempty"`
	// RemoteLive is the whole server-view copy of a running served round,
	// rewritten on every poll with the server's current numbers.
	RemoteLive *LiveFacts `json:"remote_live,omitempty"`
	// RemoteStatus and RemoteUnreachableSince say how this machine's last poll
	// went. One blip on the link flips every served binding at once, and a peer
	// reaches the server itself when it takes a binding over.
	RemoteStatus           string    `json:"remote_status,omitempty"`
	RemoteUnreachableSince time.Time `json:"remote_unreachable_since,omitzero"`
	// RemoteFileFailures is this machine's own count, which moves with every fetch
	// that fails.
	RemoteFileFailures int `json:"remote_file_failures,omitempty"`
	// ViewedAt is when this machine last displayed the binding's newest report.
	// A read stamps only this machine's view, so the stamp stays local and the
	// row is not rewritten for it.
	ViewedAt time.Time `json:"viewed_at,omitzero"`
	// ServeLastSeen is when a client last polled this served binding, which the
	// server stamps at most hourly. Only the server reads it -- the owner census
	// and the abandoned sweep -- so a stamp on every polled binding must not
	// rewrite the row each hour.
	ServeLastSeen time.Time `json:"serve_last_seen,omitzero"`
	// Clocks are the per-sample progress clocks; nil when the binding has
	// no Progress object at all.
	Clocks *overlayClocks `json:"clocks,omitempty"`
}

// overlayClocks mirrors Progress's per-sample fields. Tree, TreeAt and
// ResumedAt stay in the row: the fingerprint moves only on a real edit, and a
// resume is a transition.
type overlayClocks struct {
	SampledAt  time.Time `json:"sampled_at,omitzero"`
	OutputAt   time.Time `json:"output_at,omitzero"`
	CPUTicks   uint64    `json:"cpu_ticks,omitempty"`
	CPUTicksAt time.Time `json:"cpu_ticks_at,omitzero"`
}

// liveDoc is one binding's live document. The row and this document are in two files,
// and no transaction covers both, so a save that changes the two writes this one first
// and keeps in Prev what goes with the row that is still there. A reader takes the half
// whose version the row names: whoever reads between the two writes, or after a process
// died there, reads the old binding whole.
type liveDoc struct {
	liveOverlay
	Version uint64    `json:"version,omitempty"`
	Prev    *livePrev `json:"prev,omitempty"`
}

type livePrev struct {
	liveOverlay
	Version uint64 `json:"version,omitempty"`
}

// liveAt returns what doc holds for a version, and whether it holds that version. No
// document is the first version of one that nothing was ever put in. A document that
// does not decode reads the same way: losing the live fields costs at most a second
// rendering, while failing every read of the binding would cost the daemon its tick.
func liveAt(doc string, version uint64, name string) (liveOverlay, bool) {
	have := decodeLive(doc, name)
	if have.Version == version {
		return have.liveOverlay, true
	}
	if have.Prev != nil && have.Prev.Version == version {
		return have.Prev.liveOverlay, true
	}
	return have.liveOverlay, false
}

func decodeLive(doc, name string) liveDoc {
	var have liveDoc
	if doc == "" {
		return have
	}
	if err := json.Unmarshal([]byte(doc), &have); err != nil {
		slog.Warn("live document malformed, reading the binding without it", "binding", name, "err", err)
		return liveDoc{}
	}
	return have
}

// liveOf returns the live fields of b.
func liveOf(b Binding) liveOverlay {
	ov := liveOverlay{
		StreamOffset: b.Builder.StreamOffset,
		RemoteLive:   b.Builder.RemoteLive,

		RemoteStatus:           b.Builder.RemoteStatus,
		RemoteUnreachableSince: b.RemoteUnreachableSince,
		RemoteFileFailures:     b.RemoteFileFailures,
	}
	if b.ViewedAt != nil {
		ov.ViewedAt = *b.ViewedAt
	}
	if b.Serve != nil {
		ov.ServeLastSeen = b.Serve.LastSeen
	}
	if p := b.Progress; p != nil {
		ov.Clocks = &overlayClocks{
			SampledAt:  p.SampledAt,
			OutputAt:   p.OutputAt,
			CPUTicks:   p.CPUTicks,
			CPUTicksAt: p.CPUTicksAt,
		}
	}
	return ov
}

// mergeLive returns b, which was decoded from a row, with its live fields.
func mergeLive(b Binding, ov liveOverlay) Binding {
	b.Builder.StreamOffset = ov.StreamOffset
	b.Builder.RemoteLive = ov.RemoteLive
	b.Builder.RemoteStatus = ov.RemoteStatus
	b.RemoteUnreachableSince = ov.RemoteUnreachableSince
	b.RemoteFileFailures = ov.RemoteFileFailures
	if !ov.ViewedAt.IsZero() {
		at := ov.ViewedAt
		b.ViewedAt = &at
	}
	if b.Serve != nil {
		b.Serve.LastSeen = ov.ServeLastSeen
	}
	if c := ov.Clocks; c != nil && b.Progress != nil {
		b.Progress.SampledAt, b.Progress.OutputAt = c.SampledAt, c.OutputAt
		b.Progress.CPUTicks, b.Progress.CPUTicksAt = c.CPUTicks, c.CPUTicksAt
	}
	return b
}

// same compares what is stored, so a field that reads back alike is alike.
func (ov liveOverlay) same(other liveOverlay) bool {
	a, errA := json.Marshal(ov)
	b, errB := json.Marshal(other)
	return errA == nil && errB == nil && string(a) == string(b)
}

// putLive writes the live fields of b before its row, and returns the version the row
// must name. cur is the stored binding, nil for a new one, and changes whether the row
// will be written. Fields that are what they were write nothing.
func putLive(d *db.DB, id string, cur *stored, b Binding, changes bool) (uint64, error) {
	if cur == nil {
		cur = &stored{}
	}
	next := liveOf(b)
	// A reader stamps its view without the state lock, so b may not know of it yet.
	if cur.live.ViewedAt.After(next.ViewedAt) {
		next.ViewedAt = cur.live.ViewedAt
	}
	if next.same(cur.live) && !cur.lost {
		return cur.version, nil
	}
	version := cur.version
	if changes {
		version++
	}
	return version, d.LiveUpdate(id, func(old string) (string, error) {
		if seen, _ := liveAt(old, cur.version, b.Name); seen.ViewedAt.After(next.ViewedAt) {
			next.ViewedAt = seen.ViewedAt
		}
		doc := liveDoc{liveOverlay: next, Version: version}
		if changes {
			prev := cur.live
			prev.ViewedAt = next.ViewedAt
			doc.Prev = &livePrev{liveOverlay: prev, Version: cur.version}
		}
		raw, err := json.Marshal(doc)
		return string(raw), err
	})
}

// putViewed stamps only when the binding was looked at, in whichever version of the live
// document a reader may take.
func putViewed(d *db.DB, id, name string, at time.Time) error {
	return d.LiveUpdate(id, func(old string) (string, error) {
		doc := decodeLive(old, name)
		doc.ViewedAt = at
		if doc.Prev != nil {
			doc.Prev.ViewedAt = at
		}
		raw, err := json.Marshal(doc)
		return string(raw), err
	})
}
