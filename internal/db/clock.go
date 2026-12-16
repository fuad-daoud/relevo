package db

import "github.com/fuad-daoud/relevo/internal/hlc"

// clockKey is the store_meta row holding the hybrid clock's position.
const clockKey = "clock"

// Clock is the hybrid clock's position in this transaction's file. A stamp
// issued from it is spent only when the transaction commits. Every stamp of one
// machine has to come from one position: two would issue the same stamps, which
// is why the private database has no table to keep a second one in.
func (t *Tx) Clock() hlc.Position { return txClock{t} }

type txClock struct{ t *Tx }

func (c txClock) Get() (string, bool, error) { return c.t.MetaGet(clockKey) }

func (c txClock) Put(text string) error { return c.t.MetaPut(clockKey, text) }
