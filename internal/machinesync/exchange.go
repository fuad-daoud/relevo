package machinesync

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
)

const (
	// holdTime is how long a request waits for news. A connection that is silent for longer is
	// closed by some networks.
	holdTime = 25 * time.Second
	// lookEvery is how often a machine that is connected looks for what other processes stored.
	lookEvery = time.Second
	// syncedEvery is how often it is saved that two machines still have the same.
	syncedEvery = time.Minute
	// MaxWanted bounds the lost files that are remembered, and asked for in one exchange.
	MaxWanted = 256
	// maxTried is room for what both machines look for, and as much again for what they lose
	// while they stay connected.
	maxTried = 4 * MaxWanted
	// maxAsked is how many files a peer may leave out that it was asked for, before the exchange
	// has to begin again.
	maxAsked = 1 << 14
	// maxTold and toldSize bound what is remembered and logged of the reasons why entries were
	// not taken: a peer chooses the ids in them.
	maxTold  = 1000
	toldSize = 500
)

// Exchange keeps the lists of this machine and its peers the same. Answer is for the peers that
// connect to this machine, and Keep connects to one.
type Exchange struct {
	deps Deps
	// arrived runs after what came was applied.
	arrived func()

	version                        int
	holdTime, lookEvery, turnEvery time.Duration

	mu sync.Mutex
	// peers are the machines that connect to this one.
	peers map[string]*peer
	// told has each reason why an entry was not taken, so that it is logged once.
	told map[string]bool
	// settling lets one at a time apply what came, as arrived is not made to run twice at once.
	settling sync.Mutex
}

// peer is what is remembered of a machine for as long as the daemon runs, or this one stays
// connected to it.
type peer struct {
	// mu is held while a request of that machine is worked on, never while one waits.
	mu sync.Mutex
	// compared is whether an exchange has begun: Compare allowed it.
	compared bool
	// stopped are the lists it left out, theirs the ones that the machine said it has.
	stopped []string
	theirs  []changes.Head
	// asked are the files it may put here.
	asked map[string]bool
	// endWait ends the request of that machine that waited last, nil before the first. Each one
	// that waits holds a connection to the database, so a machine has one of them.
	endWait func()
	// unsettled is whether entries can have come since Settle last ran. It begins as true, for a
	// daemon that ended in between.
	unsettled bool

	// heads are the ones that were saved last.
	heads []changes.Head
}

// New takes Deps without a Peer and without Files. The files folder is opened with the first peer,
// as nothing needs it before. arrived may be nil.
func New(d Deps, arrived func()) *Exchange {
	return &Exchange{
		deps: d, arrived: arrived, version: changes.SyncVersion,
		holdTime: holdTime, lookEvery: lookEvery, turnEvery: 100 * time.Millisecond,
		peers: map[string]*peer{}, told: map[string]bool{},
	}
}

// with is what an exchange with one machine needs.
func (x *Exchange) with(machine string) (Deps, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.deps.Files == nil {
		files, err := filestore.Open(db.FilesDir(x.deps.DB.Dir()))
		if err != nil {
			return Deps{}, err
		}
		x.deps.Files = files
	}
	d := x.deps
	d.Peer = machine
	return d, nil
}

// peerOf is a machine that connects to this one.
func (x *Exchange) peerOf(machine string) *peer {
	x.mu.Lock()
	defer x.mu.Unlock()
	p := x.peers[machine]
	if p == nil {
		p = &peer{unsettled: true}
		x.peers[machine] = p
	}
	return p
}

// trusted returns errRefused for a machine that was taken out, by whomever.
func (d Deps) trusted() error {
	m, _, err := d.DB.KnownMachine(d.Peer)
	if err == nil && (m.Removed || m.PublicKey == "") {
		return errRefused
	}
	return err
}

// begin decides whether anything may be sent or taken. own asks the peer for the entry of this
// machine that it says it has, with the hash before it.
func (d Deps) begin(theirs []changes.Head, theirsAt func(string, int64) ([32]byte, bool, error),
	own func(changes.Head) (changes.Entry, [32]byte, error)) (stopped []string, err error) {
	if err := d.claims(theirs, own); err != nil {
		return nil, err
	}
	stopped, news, err := Compare(d, theirs, theirsAt)
	for _, sentence := range news {
		slog.Warn(sentence)
	}
	return stopped, err
}

// claims has the peer show each entry of this machine that it says it has and that is not here.
// Compare makes this data an old copy for that, which nobody's word alone may do.
func (d Deps) claims(theirs []changes.Head, own func(changes.Head) (changes.Entry, [32]byte, error)) error {
	me, _, err := d.DB.KnownMachine(d.DB.Machine())
	if err != nil {
		return err
	}
	for _, h := range theirs {
		if h.Machine != me.ID {
			continue
		}
		hash, ok, err := d.DB.EntryHash(h.List, h.Number)
		if err != nil {
			return err
		}
		if ok && hash == h.Hash {
			continue
		}
		e, prev, err := own(h)
		if err != nil {
			return err
		}
		if e.List != h.List || e.Number != h.Number || e.Hash != h.Hash || changes.Verify(me.PublicKey, prev, e) != nil {
			return errUnshown
		}
	}
	return nil
}

// take is ReceiveWithout, and remembers which files are still to be found.
func (x *Exchange) take(d Deps, e changes.Entry, gone []string) (Outcome, error) {
	out, err := ReceiveWithout(d, e, gone)
	if err != nil {
		return out, err
	}
	if out.Reason != "" {
		x.tell(out.Reason, "entry", e.List, "number", e.Number, "state", out.State)
	}
	if out.State != Applied && out.State != Kept {
		return out, nil
	}
	return out, Want(d.Peers, slices.DeleteFunc(slices.Clone(gone), func(hash string) bool { return !slices.Contains(e.Files, hash) })...)
}

// tell logs a reason the first time it is one.
func (x *Exchange) tell(reason string, more ...any) {
	reason = fmt.Sprintf("%.*s", toldSize, reason)
	x.mu.Lock()
	known := x.told[reason] || len(x.told) == maxTold
	if !known {
		x.told[reason] = true
	}
	x.mu.Unlock()
	if !known {
		slog.Warn("a change of another machine: "+reason, more...)
	}
}

// settle applies what came since it last ran.
func (x *Exchange) settle(d Deps, p *peer) error {
	if !p.unsettled {
		return nil
	}
	x.settling.Lock()
	defer x.settling.Unlock()
	if err := Settle(d); err != nil {
		return err
	}
	if x.arrived != nil {
		x.arrived()
	}
	p.unsettled = false
	return nil
}

// save keeps what an exchange left, for whoever shows it. An exchange that left nothing new writes
// nothing, but for the time once every syncedEvery. heads may be nil.
func (d Deps) save(p *peer, change func(*db.PeerSync), heads []changes.Head) error {
	// Read each time, as a machine that joins again gets a new row while this daemon runs.
	rows, err := d.Peers.Peers()
	if err != nil {
		return err
	}
	var saved db.PeerSync
	for _, r := range rows {
		if r.Machine == d.Peer {
			saved = r.PeerSync
		}
	}
	s := saved
	change(&s)
	if moved := s.Skew - saved.Skew; moved.Abs() < 5*time.Second {
		s.Skew = saved.Skew // the time on the way differs each time
	}
	if s.SyncedAt.Sub(saved.SyncedAt).Abs() < syncedEvery {
		s.SyncedAt = saved.SyncedAt
	}
	if heads == nil || slices.Equal(heads, p.heads) {
		if s == saved {
			return nil
		}
		heads = nil
	}
	if err := d.Peers.PeerSynced(d.Peer, s, heads); err != nil {
		return err
	}
	if heads != nil {
		p.heads = heads
	}
	return nil
}

// behind is how many entries of theirs are not here, but for the lists that are stopped.
func (d Deps) behind(theirs []changes.Head, stopped []string) (n int64, err error) {
	for _, h := range theirs {
		here, _, err := d.DB.ListOf(h.List)
		if err != nil {
			return 0, err
		}
		if !slices.Contains(stopped, h.List) {
			n += max(0, h.Number-here.Number)
		}
	}
	return n, nil
}

// notFound says that a file is missing or damaged here.
func notFound(err error) bool {
	return errors.Is(err, filestore.ErrMissing) || errors.Is(err, filestore.ErrDamaged)
}
