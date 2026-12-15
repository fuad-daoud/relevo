package syncworker

import (
	"context"
	"database/sql"
	"errors"
)

// errNoSyncEngine is what every replica call answers: this build carries no
// engine that can speak to a remote.
var errNoSyncEngine = errors.New("cloud sync is not available in this build")

// EngineStats is a replica engine's own reading of its counters: the bytes its
// network calls have moved since the replica was written, and the size its WAL
// has grown to.
type EngineStats struct {
	NetworkSentBytes     int64
	NetworkReceivedBytes int64
	MainWalSize          int64
}

// noEngine refuses every replica call, so a hello fails with one clear reason
// and nothing is written beside the database.
type noEngine struct{}

func (noEngine) Open(context.Context, Spec) (*sql.DB, error) { return nil, errNoSyncEngine }
func (noEngine) Bootstrapped() int64                         { return 0 }
func (noEngine) Push(context.Context) error                  { return errNoSyncEngine }
func (noEngine) Pull(context.Context) error                  { return errNoSyncEngine }
func (noEngine) Checkpoint(context.Context) error            { return errNoSyncEngine }
func (noEngine) Stats(context.Context) (EngineStats, error)  { return EngineStats{}, errNoSyncEngine }

// bytesDelta returns what one push or pull moved, from the engine's own totals
// before and after it. The counters reset when the engine re-creates them
// after a long disconnect or a re-bootstrap, so a negative difference reads as
// a reset and counts `after` alone. A zero difference is a transfer that moved
// nothing: an empty outbox and a pull with no remote changes both report it.
func bytesDelta(before, after EngineStats) (sent, recv int64) {
	sent, recv = after.NetworkSentBytes-before.NetworkSentBytes,
		after.NetworkReceivedBytes-before.NetworkReceivedBytes
	if sent < 0 {
		sent = after.NetworkSentBytes
	}
	if recv < 0 {
		recv = after.NetworkReceivedBytes
	}
	return sent, recv
}
