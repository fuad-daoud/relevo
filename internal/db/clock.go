package db

import (
	"encoding/json"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/hlc"
)

// clockKey is the kv row holding the hybrid clock's position. Every stamp in
// config_write_stamp was issued above an earlier value of it, so a new name
// would start below stamps already used.
const clockKey = "sync.hybrid_clock.v1"

// Clock is the hybrid clock's position in this transaction's file. A stamp
// issued from it is spent only when the transaction commits. Every stamp of one
// machine has to come from its machine-local file: a second file would hold a
// second position, and the two would issue the same stamps.
func (t *Tx) Clock() hlc.Position { return txClock{t} }

type txClock struct{ t *Tx }

func (c txClock) Get() (string, bool, error) {
	raw, ok, err := c.t.KVGet(clockKey)
	if err != nil || !ok {
		return "", false, err
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return "", false, fmt.Errorf("db: the clock's position is not text: %w: %w", err, ErrInvalid)
	}
	return text, true, nil
}

func (c txClock) Put(text string) error {
	raw, err := json.Marshal(text)
	if err != nil {
		return fmt.Errorf("db: the clock's position %q: %w", text, err)
	}
	return c.t.KVPut(clockKey, raw)
}
