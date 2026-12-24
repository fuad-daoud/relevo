package store

import (
	"encoding/json"
	"fmt"
)

// OldDocuments is one binding of v0.27.3, which kept a record as one document with
// an overlay of what moves on every tick beside it, as the documents it is stored as
// now. Binding is what they say together.
type OldDocuments struct {
	Binding Binding
	// Doc, Local and Live are the shared, the local and the live document. Live is
	// empty for a binding with nothing to say there.
	Doc, Local, Live string
}

// FromOldRecord converts a record and its overlay, nil when there is none.
// archived is when the old version took the binding off its list to keep it, which
// the shared document says since.
func FromOldRecord(record, overlay []byte, archived bool) (OldDocuments, error) {
	var b Binding
	if err := json.Unmarshal(record, &b); err != nil {
		return OldDocuments{}, fmt.Errorf("decode a binding's record: %w", err)
	}
	if overlay != nil {
		var ov liveOverlay
		if err := json.Unmarshal(overlay, &ov); err != nil {
			return OldDocuments{}, fmt.Errorf("decode the live fields of %q: %w", b.Name, err)
		}
		b = layOldOverlay(b, ov)
	}
	b.Archived = archived
	doc, local, err := splitBinding(b)
	if err != nil {
		return OldDocuments{}, err
	}
	out := OldDocuments{Binding: b, Doc: string(doc), Local: string(local)}
	if live := liveOf(b); !live.same(liveOverlay{}) {
		raw, err := json.Marshal(liveDoc{liveOverlay: live})
		if err != nil {
			return OldDocuments{}, fmt.Errorf("encode the live fields of %q: %w", b.Name, err)
		}
		out.Live = string(raw)
	}
	return out, nil
}

// layOldOverlay lays an overlay over the record it belongs to as v0.27.3 did. That
// version moved fields into the overlay one release after another, so one that is
// silent about a field leaves the record's own value standing, and the cursor is the
// only field every overlay has.
func layOldOverlay(b Binding, ov liveOverlay) Binding {
	b.Builder.StreamOffset = ov.StreamOffset
	if ov.RemoteLive != nil {
		b.Builder.RemoteLive = ov.RemoteLive
	}
	if ov.RemoteStatus != "" {
		b.Builder.RemoteStatus = ov.RemoteStatus
	}
	if !ov.RemoteUnreachableSince.IsZero() {
		b.RemoteUnreachableSince = ov.RemoteUnreachableSince
	}
	if !ov.ViewedAt.IsZero() {
		b.ViewedAt = &ov.ViewedAt
	}
	if !ov.ServeLastSeen.IsZero() {
		if b.Serve == nil {
			b.Serve = &ServeFacts{}
		}
		b.Serve.LastSeen = ov.ServeLastSeen
	}
	if c := ov.Clocks; c != nil {
		if b.Progress == nil {
			b.Progress = &Progress{}
		}
		b.Progress.SampledAt, b.Progress.OutputAt = c.SampledAt, c.OutputAt
		b.Progress.CPUTicks, b.Progress.CPUTicksAt = c.CPUTicks, c.CPUTicksAt
	}
	return b
}
