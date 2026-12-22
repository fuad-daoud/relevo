package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/flock"
	"github.com/fuad-daoud/relevo/internal/tmpdir"
)

var ErrNotFound = errors.New("binding not found")

// ErrCWDTaken reports that another active binding already drives that working
// tree: two builders in one tree is the one failure that destroys work.
var ErrCWDTaken = errors.New("working tree already bound")

// ErrAmbiguousCWD reports several reader bindings on one working directory and
// no writer to prefer; the caller must name the binding it means.
var ErrAmbiguousCWD = errors.New("ambiguous working directory")

const (
	// MaxAgentNameLen is the cap ValidName enforces; no name relevo already
	// wrote becomes invalid.
	MaxAgentNameLen = 32
	bindingFileMode = 0o644
	bindingDirMode  = 0o755
	// scratchDirMode is the mode of a binding's .worktrees/.scratch directory,
	// the parent of a reader's throwaway worktree. It is owner-only.
	scratchDirMode = 0o700
	// DefaultRoundCap is the cap a binding gets when it names none. An
	// ordinary binding runs this many rounds; a chain's writer member is
	// built with a cap scaled to its chain and floored here.
	DefaultRoundCap = 20
	// defaultRoundMSecs is the round budget: 24 hours. A builder working a real
	// stage runs for hours, so a short budget flags healthy work as needing a
	// human. A runaway guard, not a progress estimate; `relevo bind --timeout`
	// overrides it per binding.
	defaultRoundMSecs = 86400000
	lockFileName      = ".lock"
	// daemonLockFileName is separate from lockFileName because the daemon
	// holds it for its entire lifetime: sharing one would block every other
	// command forever.
	daemonLockFileName = ".daemon.lock"

	// lockAcquireLimit must exceed the longest possible hold, or a slow
	// external call turns every other caller's wait into a failure. Of the holds
	// with a bound, the longest is Reconcile's critical section on the
	// report-close path: two git calls for round diff capture (10s + 10s) and
	// one deliverer call (30s). 90s is that worst case plus headroom; if client
	// timeouts change, this must change with them.
	//
	// TakeRound has no bound. It hashes, compresses and flushes every file of a
	// collected round under the lock, as the files folder is held from a file's
	// first byte to the commit that names it, and that hold is only ever taken
	// after this lock. At some 250 MB a second, measured in memory, 90s allow a
	// round of about 20 GB, and less on a slow disk. Past that the round is
	// saved all the same, and the commands that waited fail and can be run again.
	lockAcquireLimit = 90 * time.Second
)

// Store is the state directory. All writes are atomic within it.
type Store struct {
	root string

	// owner is the scope every record call is filtered to: "" for the local
	// store, the enrolled client id for a shared one. A Store never writes a
	// row outside it.
	owner string

	// logCap is the binding log's entry cap; 0 means maxLogEntries. Only tests
	// set it.
	logCap int

	// onReadLog, when set, observes every log decode on the read path. It is
	// a test seam: production leaves it nil, and the count is how a test pins
	// "one log read per binding".
	onReadLog func(name string)

	// onLoad, when set, observes every binding load on the read path. It is
	// a test seam: production leaves it nil, and the count is how a test pins
	// which bindings a sweep touched.
	onLoad func(name string)

	// shared is the machine-database handle a NewShared store borrows: the
	// caller owns its lifetime, and the store never closes it. Nil for a New
	// store, which opens <root>/.stores lazily.
	shared *db.DB

	mu sync.Mutex

	// settleRunners is SetRunnerSettler's, under mu.
	settleRunners func(tx *Tx, open []Runner) []Runner
	// badRunner is the runner row last warned about, as every lock reads it again.
	badRunner db.RunnerKey

	// The stores at <root>/.stores hold the bindings, their logs and the
	// small kv records. It opens lazily on the first data-method call: path
	// helpers and WithLock alone never open it, and a shared store borrows
	// shared above.
	dbOnce sync.Once
	dbh    *db.DB
	dbErr  error
	// closeOnce makes Close idempotent without writing dbh, which readers
	// load outside any lock once dbOnce has run.
	closeOnce sync.Once
}

// Tx is a locked view of the store. Its methods assume the state lock is
// already held, and Tx never re-locks.
type Tx struct {
	s *Store

	// saving is the files folder and release ends the hold on it; both are nil until
	// the first file is saved. See files.
	saving  *filestore.Store
	release func()

	// unsettled are the starts that the settler gave back. See Unsettled.
	unsettled []Runner
}

// New returns a Store rooted at root, scoped to the local owner "".
func New(root string) *Store {
	return &Store{root: root}
}

// NewShared returns a Store over root's bindings that reads and writes through
// d, the machine database the caller opened and owns; owner scopes every record
// call.
func NewShared(root, owner string, d *db.DB) *Store {
	return &Store{root: root, owner: owner, shared: d}
}

// Owner is the store's scope: "" for a local store, the enrolled client id for
// a shared one. Callers that write a row the store itself scopes -- a chain row,
// which no prepareSave stamps -- carry it so the row stays readable.
func (s *Store) Owner() string { return s.owner }

// SetReadLogHook installs fn to observe each log decode on the read path,
// with the binding name. It is a test seam: production never sets it.
func (s *Store) SetReadLogHook(fn func(name string)) { s.onReadLog = fn }

// SetLoadHook installs fn to observe each binding load on the read path,
// with the binding name. It is a test seam: production never sets it.
func (s *Store) SetLoadHook(fn func(name string)) { s.onLoad = fn }

// maxLog is the binding log's entry cap: logCap when a test set one, else the
// package default.
func (s *Store) maxLog() int {
	if s.logCap > 0 {
		return s.logCap
	}
	return maxLogEntries
}

// ErrInvalidName is ValidName's class: a name that does not satisfy the
// binding-name rule. A name is the caller's own input, so every error carrying
// it is a usage failure, not an internal one. ValidName wraps this rather than
// returning it bare, so the message the user reads names the offending
// character and stays free of a second "invalid binding name" tail.
var ErrInvalidName = errors.New("invalid binding name")

// invalid is a store validation error carrying the class the CLI classifies
// on while rendering only its own message. errors.Is(err, class) is what the
// CLI maps, so no %w tail rewrites the pinned message the user reads. One type
// covers every store validator, each naming its own class.
type invalid struct {
	msg   string
	class error
}

func (e *invalid) Error() string { return e.msg }

func (e *invalid) Unwrap() error { return e.class }

func invalidOf(class error, format string, args ...any) error {
	return &invalid{msg: fmt.Sprintf(format, args...), class: class}
}

// Root returns the store's root directory.
func (s *Store) Root() string { return s.root }

// ValidName enforces relevo's binding-name rule: a lowercase letter first,
// then up to 31 more of [a-z0-9_-.]. A dot is accepted mid-name, because
// bindings on record carry one ("shop.1"), but never where it would mint a name
// git refuses as a ref: a trailing dot, "..", or a ".lock" suffix.
func ValidName(name string) error {
	if name == "" {
		return invalidOf(ErrInvalidName, "binding name is empty")
	}
	if len(name) > MaxAgentNameLen {
		return invalidOf(ErrInvalidName, "binding name %q exceeds %d characters", name, MaxAgentNameLen)
	}
	if name[0] < 'a' || name[0] > 'z' {
		return invalidOf(ErrInvalidName, "binding name %q must start with a lowercase letter", name)
	}

	for i := 1; i < len(name); i++ {
		c := name[i]
		lower := c >= 'a' && c <= 'z'
		digit := c >= '0' && c <= '9'
		if !lower && !digit && c != '-' && c != '_' && c != '.' {
			return invalidOf(ErrInvalidName, "binding name %q has an invalid character %q", name, string(c))
		}
	}

	// The dot is in the character class above, but these three shapes are exactly
	// the ones git's check-ref-format rejects. Every caller mints a branch from
	// the name, so refusing them here is the one choke point that keeps a binding
	// bindable.
	if strings.HasSuffix(name, ".") {
		return invalidOf(ErrInvalidName, "binding name %q must not end with a dot", name)
	}
	if strings.Contains(name, "..") {
		return invalidOf(ErrInvalidName, "binding name %q must not contain %q", name, "..")
	}
	if strings.HasSuffix(name, ".lock") {
		return invalidOf(ErrInvalidName, "binding name %q must not end with %q", name, ".lock")
	}

	return nil
}

// ownNames are the files and folders relevo itself keeps directly under a state
// root. A binding's directory lies beside them and is removed with the binding,
// so a binding of the same name would take relevo's own data with it.
var ownNames = []string{
	"bugreports", "costs", "daemon.log", "installation.json", "last-error.json", "planners", "serve", "tmp",
}

// NewName is ValidName for a binding that is about to be made, which must also
// not take a name relevo uses. ValidName alone keeps accepting those, so a
// binding that already has one can still be read and ended.
func NewName(name string) error {
	if err := ValidName(name); err != nil {
		return err
	}
	if slices.Contains(ownNames, name) {
		return invalidOf(ErrInvalidName, "binding name %q is the name of a place relevo keeps its own data in; choose another with --name", name)
	}
	return nil
}

// WithLock runs fn while holding an exclusive advisory lock on the state root.
// Every load-modify-save sequence must run inside it.
//
// Acquisition is bounded, so a wedged holder surfaces as an error instead of
// hanging the caller forever. The in-process mutex serialises callers so they
// block on a cheap mutex rather than each queueing for the file.
//
// What a relevo that died in the lock left of a start is settled before fn runs, where
// SetRunnerSettler was called. That is all that opens the stores here.
//
// It is never called inside a database transaction: a writer takes this lock
// first and the database's own write lock second, and the other order lets two
// processes wait for each other.
func (s *Store) WithLock(fn func(tx *Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.root, tmpdir.StateRootMode); err != nil {
		return fmt.Errorf("create state root: %w", err)
	}

	release, err := flock.Acquire(context.Background(), filepath.Join(s.root, lockFileName), lockAcquireLimit)
	if errors.Is(err, flock.ErrTimeout) {
		return fmt.Errorf("state lock still held after %s: %w", lockAcquireLimit, err)
	}
	if err != nil {
		return fmt.Errorf("lock state root: %w", err)
	}
	defer release()

	tx := &Tx{s: s}
	defer tx.letGo()
	if err := tx.settleOpen(); err != nil {
		return err
	}
	return fn(tx)
}
