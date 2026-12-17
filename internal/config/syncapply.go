package config

import (
	"encoding/json"
	"errors"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// syncedSourcePrefix labels the revision an applied item lands in, followed
// by the writing installation's label.
const syncedSourcePrefix = "sync:"

// Arrival is the edit an arriving item is of: its stamp, the machine it was made on and
// the name of that machine.
type Arrival struct {
	Stamp   hlc.Stamp
	Machine string
	Label   string
}

// ApplyIn writes one key's value, or removes the key when value is nil, in the
// caller's transaction, for an item arriving from another installation. The row keeps the
// stamp and the machine it came with. The change lands through the same write path
// `relevo config set` uses (writeSection, then record), so the version moves and a running
// reader reloads without a restart; the revision it leaves reads sync:<label>.
//
// refusal is non-nil when the item cannot land now: a key this document has
// no shape for, a value leaving the merged config invalid, or a file this
// machine will not take. The refusal itself is not recorded, because an item
// depending on another still on its way refuses here and accepts a moment
// later; the caller records it with SupersedeIn once it knows it never will.
//
// A file can be refused after the section is written, when its target here turns
// out not to be a regular file, for one. The caller must roll back what ApplyIn
// wrote before it records the refusal, or the item is stored as landed and as lost.
//
// err is a store or a disk that failed. It says nothing about the item, so the
// caller rolls back and tries again, and never records the item as lost.
func (d *SharedDoc) ApplyIn(t *db.Tx, key string, value json.RawMessage, from Arrival) (refusal error, err error) {
	sec, name, err := splitKey(key)
	if err != nil {
		return invalidValueOf(err), nil
	}
	return d.store.As(syncedSourcePrefix+from.Label, "").applyKeyIn(t, sec, name, value, from)
}

// SupersedeIn records an item that lost to what this machine holds, and
// changes nothing.
func (d *SharedDoc) SupersedeIn(t *db.Tx, key string, value json.RawMessage, label, why string) error {
	before, err := readSnapshot(t)
	if err != nil {
		return err
	}
	return d.store.recordSuperseded(t, before, key, value, label, errors.New(why))
}
