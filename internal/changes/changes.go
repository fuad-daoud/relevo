// Package changes is this machine's list of changes as the code that sends and receives
// lists sees it: the entries, their hashes and the ends of every list here.
//
// The entry of a change to a shared row is no caller's business. The database adds it in
// the transaction of the change (see internal/db, news.go).
//
// Whoever talks to another machine holds a handle from db.DB.SharedOnly, which cannot read
// this machine's secrets.
package changes

import (
	"math"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
)

type (
	Kind  = entry.Kind
	Entry = entry.Entry
	Head  = entry.Head
)

// Append adds an entry to this machine's list in the caller's transaction, for a change
// that is no row's.
func Append(t *db.Tx, now time.Time, kind Kind, key string, value any, files []string) (Entry, error) {
	return t.EntryAppend(now, kind, key, value, files)
}

// Open makes this machine's list in a store that was filled without one, and reports
// whether it did. The list begins with the machine, then has the projects, the settings
// and the limits, then the bindings, rounds and chains in the order they were made. What
// another machine wrote, or a client of this server, is left out.
//
// The first change opens the list too. This is for whoever wants it there before. Whoever
// filled the store row by row calls NoteOrders of the config store first, or no machine
// learns of an order that is not the one by name.
func Open(d *db.DB, now time.Time) (bool, error) { return d.ListOpen(now) }

// Hash is the hash of e after an entry with the hash prev.
func Hash(prev [32]byte, e Entry) [32]byte { return entry.Hash(prev, e) }

// Verify checks that e follows the entry with the hash prev and that the machine with
// publicKey made it.
func Verify(publicKey string, prev [32]byte, e Entry) error { return entry.Verify(publicKey, prev, e) }

// Heads returns the last entry of every list here.
func Heads(d *db.DB) ([]Head, error) { return d.ListHeads() }

// Read returns the entries of a list after a number, as many as fit in maxBytes and at
// least one when there is one.
func Read(d *db.DB, list string, after int64, maxBytes int) ([]Entry, error) {
	return d.ListRead(list, after, math.MaxInt, maxBytes)
}

const (
	// batchEntries and batchBytes bound what one message holds. Whoever gets it stores each entry
	// in a transaction of its own, before the one who sent it stops to wait.
	batchEntries = 256
	batchBytes   = 4 << 20
	// MaxMessage bounds every message. One entry is sent whatever its size, and base64 makes it
	// larger by a third; the largest that relevo writes is the settings of a chain.
	MaxMessage = 32 << 20
)

// SyncVersion is the version of the messages that two paired machines send each other. Two that
// speak different ones are not paired, and exchange nothing.
const SyncVersion = 1

// Batch is Read for one message.
func Batch(d *db.DB, list string, after int64) ([]Entry, error) {
	return d.ListRead(list, after, batchEntries, batchBytes)
}
