package relevo

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/store"
)

// HistorySource is a server or a machine that held rounds for its clients before its data
// was converted.
type HistorySource struct {
	Name   string
	Keeper roundKeeper
	// Here says that it is this machine itself.
	Here bool
}

// HistoryCollected is what became of a source's old rounds in one pass.
type HistoryCollected struct {
	// Held is how many the source was told that it may delete.
	Held int
	// Waiting are here and stay there too until the machines of WaitingFor have them.
	Waiting    int
	WaitingFor []string
	// Left are not this machine's to take, by the reason.
	Left map[string]int
	// Problems are those that could not be taken.
	Problems []store.CollectProblem
}

// CollectHistory takes the old rounds of a source that are this machine's to take, and merges
// each with the copy of it here. It can be stopped anywhere and run again. An error says that
// the source could not be asked, or not to the end.
func CollectHistory(ctx context.Context, rt Runtime, from HistorySource) (HistoryCollected, error) {
	res := HistoryCollected{Left: map[string]int{}}
	inst, err := installation.Load(rt.Store.Root())
	if err != nil {
		return res, err
	}
	rounds, err := from.Keeper.Unconfirmed(ctx, from.Name)
	if err != nil || len(rounds) == 0 {
		return res, err
	}
	c := roundCollector{rt: rt, server: from.Name, me: inst.ID, keeper: from.Keeper, old: &oldRounds{here: from.Here, clones: map[string]string{}}}
	if c.old.takers, err = c.takers(); err != nil {
		return res, err
	}
	for _, w := range rounds {
		err := c.collectOld(ctx, w)
		var waits *waitsFor
		var left leftRound
		switch {
		case ctx.Err() != nil:
			return res, ctx.Err()
		case errors.Is(err, client.ErrUnreachable):
			return res, err
		case err == nil:
			res.Held++
		case errors.As(err, &waits):
			res.Waiting++
			res.WaitingFor = append(res.WaitingFor, waits.machines...)
		case errors.As(err, &left):
			res.Left[string(left)]++
		default:
			res.Problems = append(res.Problems, *c.problemWith(w, err))
		}
	}
	slices.Sort(res.WaitingFor)
	res.WaitingFor = slices.Compact(res.WaitingFor)
	return res, nil
}

// oldRounds is what a pass over a source's old rounds goes by.
type oldRounds struct {
	here bool
	takers
	// clones are the repositories that were looked for, "" for one with no clone here.
	clones map[string]string
}

// leftRound is why a round is not this machine's to take.
type leftRound string

func (l leftRound) Error() string { return string(l) }

// collectOld takes one old round, unless it is another machine's.
func (c roundCollector) collectOld(ctx context.Context, w remote.UnconfirmedRound) error {
	if !recordIDRe.MatchString(w.Binding) || w.Round < 1 {
		return fmt.Errorf("%s names a round of no binding", c.server)
	}
	id, err := c.old.takes(w)
	if err != nil {
		return err
	}
	if id == "" {
		if id, err = c.keepOld(ctx, w); err != nil {
			return err
		}
	}
	own, err := c.rt.Store.Copy(id)
	if err != nil {
		return err
	}
	if c.reportOwed(own, w.Round) {
		return leftRound("the round is still open here")
	}
	if own.Binding.Repo == "" {
		// It may have been cloned since the binding was made.
		own.Binding.Repo = c.cloneFor(ctx, w)
	}
	return c.round(ctx, own, w)
}

// keepOld makes this machine's own binding for an old round that none here is linked to. One
// whose repository has no clone here is kept too: most old rounds have no commits. It names a
// clone as its repository only, and not as the tree it works in, which may be somebody's by now.
func (c roundCollector) keepOld(ctx context.Context, w remote.UnconfirmedRound) (id string, err error) {
	b := store.Binding{
		RecordID: store.KeptID(w.Binding, c.me), CWD: c.rt.Store.Root(), Repo: c.cloneFor(ctx, w),
		Builder: store.Endpoint{Mode: store.ModeRemote, Server: c.server, AgentName: w.Name},
	}
	if c.old.here {
		b.Builder = store.Endpoint{Mode: store.ModeHeadless, AgentName: w.Name}
	}
	if err := c.keep(ctx, w, b); err != nil {
		return "", err
	}
	c.old.add(db.OwnBinding{ID: b.RecordID, Machine: c.me, LinkID: w.Binding})
	return b.RecordID, nil
}

// cloneFor returns the working copy here of an old round's repository, "" for none.
func (c roundCollector) cloneFor(ctx context.Context, w remote.UnconfirmedRound) string {
	if w.HandedOver == nil || w.HandedOver.RepoID == "" {
		return ""
	}
	repo, known := c.old.clones[w.HandedOver.RepoID]
	if !known {
		repo, _ = c.cloneOf(ctx, w.HandedOver.RepoID) // the round that has commits says what is missing
		c.old.clones[w.HandedOver.RepoID] = repo
	}
	return repo
}

// takers says which machine takes an old round. Every machine that is asked at the same time
// has to come to the same answer, or a round would get two bindings.
type takers struct {
	me string
	// others are the names of the machines that can still collect, by id.
	others map[string]string
	// notHere is why this machine keeps no round that nobody is linked to, "" when it does.
	notHere string
	// own is whose each own binding is, by its id, and linked are those that are linked to a
	// server's binding, by the id of that one.
	own    map[string]string
	linked map[string][]db.OwnBinding
}

func (t *takers) add(b db.OwnBinding) {
	t.own[b.ID] = b.Machine
	if b.LinkID != "" {
		t.linked[b.LinkID] = append(t.linked[b.LinkID], b)
	}
}

func (c roundCollector) takers() (takers, error) {
	t := takers{me: c.me, others: map[string]string{}, own: map[string]string{}, linked: map[string][]db.OwnBinding{}}
	d, err := c.rt.Store.DB()
	if err != nil {
		return t, err
	}
	bindings, err := d.OwnBindings()
	if err != nil {
		return t, err
	}
	for _, b := range bindings {
		t.add(b)
	}
	known, err := d.KnownMachines()
	if err != nil {
		return t, err
	}
	for _, m := range known {
		if m.ID != c.me && m.PublicKey != "" && !m.Removed {
			t.others[m.ID] = m.Name
		}
	}
	paired, err := pairedMachines(d)
	t.notHere = keepsNone(paired, len(t.others))
	return t, err
}

// keepsNone is why a machine that is paired with these, of so many that it knows, keeps no
// round that nobody is linked to. Only one machine may, so it is the one that invited, and
// only where that is one for all of them and it knows their bindings.
func keepsNone(paired []pairedMachine, known int) string {
	const nobody = "no machine that is known here sent it"
	if len(paired) == 0 {
		return nobody + ", and only one that invited another keeps such a round"
	}
	for _, p := range paired {
		switch {
		case p.Dials:
			return nobody + ", and " + p.name + " keeps such a round, because it invited this machine"
		case p.SyncedAt.IsZero():
			return nobody + ", and this machine did not sync with " + p.name + " yet"
		}
	}
	if len(paired) < known {
		return nobody + ", and only one that is paired with all the others keeps such a round"
	}
	return ""
}

// takes returns this machine's binding that an old round belongs to, "" for one that is still
// to be made, or a leftRound. Only a link says so, from either end: another binding may have
// had the name. What a machine that was taken out has of the round here counts for nothing: it
// may not have been all of the binding, and nobody goes on with it.
func (t takers) takes(w remote.UnconfirmedRound) (id string, err error) {
	sender := w.ClientInstallation
	if sender == "" {
		sender = t.own[w.ClientBindingID] // an older client did not say which machine it is
	}
	if sender == t.me && t.own[w.ClientBindingID] == t.me {
		return w.ClientBindingID, nil
	}
	for _, b := range t.linked[w.Binding] {
		if b.Machine == t.me {
			return b.ID, nil
		}
		if _, known := t.others[b.Machine]; known {
			sender = b.Machine
		}
	}
	name, sent := t.others[sender]
	switch {
	case sent:
		return "", leftRound(name + " takes it")
	case sender != t.me && t.notHere != "":
		return "", leftRound(t.notHere)
	}
	return "", nil
}
