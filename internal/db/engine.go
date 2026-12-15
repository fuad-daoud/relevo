package db

import (
	"database/sql"
	"fmt"
	"net/url"
	"time"

	sqlite "modernc.org/sqlite"
)

// engineName is the engine a log line and `relevo doctor` name.
const engineName = "sqlite"

// journalSizeLimit caps the -wal file after a checkpoint resets it, in bytes;
// without it sqlite keeps a write burst's high-water size for the process's
// life.
const journalSizeLimit = 64 << 20

// The SQLite primary result codes a retry looks for. The driver reports
// extended codes, so a comparison masks the low byte first.
const (
	sqliteBusy  = 5
	sqliteIOErr = 10
)

// maxOpenConns bounds how many connections one pool may have open at once.
//
// Database/sql opens a connection per concurrent caller until this bound, so
// without it a burst of requests is a burst of connects against a database with
// a single write slot: a busy write slot becomes thousands of blocked connects
// rather than one error.
//
// The number is the daemon's own measured fan-out, not a guess: 9 open
// connections at 128 concurrent clients, 15 for the store's own readers and
// writers, and eight times that ceiling. Past it a caller waits on
// database/sql's own semaphore instead of opening a connection, so the failure
// is a bounded wait and then an error.
const maxOpenConns = 128

// maxIdleConns and idleConnTime bound what an idle pool keeps. Every pooled
// connection owns memory the Go heap profile never shows, so keeping all
// maxOpenConns alive would pin a burst's worth of it; the ceiling above stays,
// only the retention after a burst shrinks.
const (
	maxIdleConns = 16
	idleConnTime = 2 * time.Minute
)

// fileDSN builds a `file:` DSN for path with params after the `?`. The path is
// percent-encoded, so a `#`, `?` or `%` in it stays part of the filename
// instead of truncating the DSN to another file; the path must be absolute,
// which every call site satisfies.
func fileDSN(path, params string) string {
	return (&url.URL{Scheme: "file", Path: path}).String() + "?" + params
}

// openPool opens a pool on path. The settings travel in the DSN because they
// hold per connection, and a pragma run once would reach only the connection
// that ran it.
//
// synchronous is FULL because under WAL the weaker NORMAL may lose the last
// commits to a power cut, and a change this machine has acted on or told another
// machine about must not disappear.
func openPool(path string, busy time.Duration, readOnly bool) (*sql.DB, error) {
	params := fmt.Sprintf("_pragma=busy_timeout(%d)", busy.Milliseconds())
	if readOnly {
		params += "&mode=ro"
	} else {
		params += fmt.Sprintf("&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"+
			"&_pragma=foreign_keys(ON)&_pragma=journal_size_limit(%d)", journalSizeLimit)
	}
	// The connector rather than sql.Open, which offers no place to interpose the
	// wrapper that repairs a string argument on the way in.
	connector, err := sqlite.NewConnector(fileDSN(path, params))
	if err != nil {
		return nil, err
	}
	pool := sql.OpenDB(repairConnector{Connector: connector})
	pool.SetMaxOpenConns(maxOpenConns)
	pool.SetMaxIdleConns(maxIdleConns)
	pool.SetConnMaxIdleTime(idleConnTime)
	return pool, nil
}

// engineCode reports no code of its own: the driver's error already carries
// one, so wire.CodeOf reads it directly.
func engineCode(error) (int, int, bool) { return 0, 0, false }

// engineStatus names the engine. It carries no external library, so nothing
// under the state root can be missing or damaged.
func engineStatus(string) EngineState { return EngineState{Name: engineName} }
