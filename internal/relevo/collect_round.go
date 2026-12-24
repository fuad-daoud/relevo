package relevo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/store"
)

var (
	recordIDRe = regexp.MustCompile(`^[0-9A-Za-z]{1,64}$`)
	commitRe   = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// roundKeeper gives out the rounds it holds, and is told when it need not hold one any
// longer. A server is one, and so is a machine that was one before its data was converted.
type roundKeeper interface {
	Unconfirmed(ctx context.Context, server string) ([]remote.UnconfirmedRound, error)
	RoundManifest(ctx context.Context, server, binding string, round int) (remote.Manifest, error)
	RoundContent(ctx context.Context, server, binding string, round int, hash string, from int64) (io.ReadCloser, error)
	RoundBundle(ctx context.Context, server, binding string, round int, since string) (io.ReadCloser, error)
	ConfirmRound(ctx context.Context, server, binding string, round int, req remote.ConfirmRequest) error
}

// roundCollector brings home everything a server still keeps for this machine.
type roundCollector struct {
	rt     Runtime
	server string
	// me is this machine's installation id.
	me string
	// keeper is who has the rounds.
	keeper roundKeeper
	// old is set for the rounds from before the conversion.
	old *oldRounds
	// step, when set, runs after each step of a round, and its error ends the round
	// there, as a crash would.
	step func(name string) error
}

// CollectServer collects every round that server keeps for this machine, the oldest
// first, and returns how many it confirmed. One that cannot be collected does not keep
// the others waiting. Whatever goes wrong, the server goes on keeping what it was not
// told of, and the problem is recorded for `relevo status`.
func CollectServer(ctx context.Context, rt Runtime, server string) (int, error) {
	inst, err := installation.Load(rt.Store.Root())
	if err != nil {
		return 0, err
	}
	return roundCollector{rt: rt, server: server, me: inst.ID, keeper: rt.Remote}.run(ctx)
}

func (c roundCollector) run(ctx context.Context) (collected int, err error) {
	if c.rt.Remote == nil {
		return 0, ErrRemoteUnavailable
	}
	waiting, err := c.keeper.Unconfirmed(ctx, c.server)
	if errors.Is(err, client.ErrUnknownServer) {
		// It was taken out of the config, so nobody expects anything of it.
		return 0, errors.Join(c.rt.Store.SetCollectProblem(c.server, nil), c.rt.Store.SetCollectUnsettled(c.server, nil))
	}
	if err != nil {
		return 0, c.problem(ctx, remote.UnconfirmedRound{}, err)
	}
	var failed remote.UnconfirmedRound
	var unsettled *store.CollectProblem
	for _, w := range waiting {
		if ctx.Err() != nil {
			return collected, ctx.Err()
		}
		done, cerr := c.collect(ctx, w)
		switch {
		case done:
			collected++
		case cerr == nil:
		case errors.As(cerr, new(*waitsFor)):
			// Nothing is wrong, and `relevo status` shows how the machines stand.
		case notSettled(cerr):
			if unsettled == nil {
				unsettled = c.problemWith(w, cerr)
			}
		default:
			slog.Warn("collect round failed", "server", c.server, "binding", w.Name, "round", w.Round, "err", cerr)
			if err == nil {
				failed, err = w, cerr
			}
		}
	}
	if ctx.Err() == nil {
		if serr := c.rt.Store.SetCollectUnsettled(c.server, unsettled); serr != nil {
			slog.Warn("record the round that has not settled", "server", c.server, "err", serr)
		}
	}
	return collected, c.problem(ctx, failed, err)
}

// problem records why the server still keeps w, or that nothing is wrong, and returns
// err. A pass that was told to stop says nothing about the server.
func (c roundCollector) problem(ctx context.Context, w remote.UnconfirmedRound, err error) error {
	if ctx.Err() != nil {
		return err
	}
	var p *store.CollectProblem
	if err != nil {
		p = c.problemWith(w, err)
	}
	if serr := c.rt.Store.SetCollectProblem(c.server, p); serr != nil {
		slog.Warn("record the collection problem", "server", c.server, "err", serr)
	}
	return err
}

func (c roundCollector) problemWith(w remote.UnconfirmedRound, err error) *store.CollectProblem {
	return &store.CollectProblem{Binding: w.Name, Round: w.Round, Reason: err.Error(), Since: c.rt.Now().UTC()}
}

// notSettled reports whether err says that something of the round is still written, here
// or there. The next pass asks again.
func notSettled(err error) bool {
	return refusedWith(err, remote.CodeRoundNotSettled) || refusedWith(err, remote.CodeManifestChanged) ||
		errors.Is(err, store.ErrRoundNotSettled)
}

// collect takes in one round and confirms it. done is false without an error for a round
// that another machine collects, or whose report this machine has not delivered: the
// report comes before everything else. A round that is whole here and waits for another
// machine is a waitsFor, and is not asked for again until that machine has it.
func (c roundCollector) collect(ctx context.Context, w remote.UnconfirmedRound) (done bool, err error) {
	if w.ClientInstallation != "" && w.ClientInstallation != c.me {
		return false, nil
	}
	if err := c.adopt(ctx, w); err != nil {
		return false, err
	}
	own, err := c.ownCopy(w)
	if err != nil {
		return false, err
	}
	if c.reportOwed(own, w.Round) {
		return false, nil
	}
	err = c.round(ctx, own, w)
	return err == nil, err
}

func refusedWith(err error, code remote.Code) bool {
	var refused *client.HTTPError
	return errors.As(err, &refused) && refused.Body.Code == code
}

// ownCopy finds this machine's binding that the server's round belongs to, live or not.
// The server names it, so it is checked that the binding really is the other end.
func (c roundCollector) ownCopy(w remote.UnconfirmedRound) (store.ArchivedBinding, error) {
	if !recordIDRe.MatchString(w.Binding) || w.Round < 1 {
		return store.ArchivedBinding{}, fmt.Errorf("%s names a round of no binding", c.server)
	}
	id := w.ClientBindingID
	if id == w.Binding {
		id = store.KeptID(id, c.me) // it was handed over, see adopt
	}
	if id == "" {
		// An older client did not say which binding asked, and learned the server's id only.
		d, err := c.rt.Store.DB()
		if err != nil {
			return store.ArchivedBinding{}, err
		}
		all, err := d.OwnBindings()
		if err != nil {
			return store.ArchivedBinding{}, err
		}
		if i := slices.IndexFunc(all, func(b db.OwnBinding) bool { return b.LinkID == w.Binding && b.Machine == d.Machine() }); i >= 0 {
			id = all[i].ID
		}
	}
	own, err := c.rt.Store.Copy(id)
	if err != nil {
		return store.ArchivedBinding{}, fmt.Errorf("this machine has no binding for the rounds of %q that %s keeps: %w", w.Name, c.server, err)
	}
	other := own.Binding.Builder.Server != c.server
	if own.Binding.Link != nil && own.Binding.Link.ID != "" {
		other = own.Binding.Link.ID != w.Binding
	}
	if other || own.Binding.Owner != "" {
		return store.ArchivedBinding{}, fmt.Errorf("%s names binding %q here, which is not a copy of its %q", c.server, own.Binding.Name, w.Name)
	}
	return own, nil
}

// reportOwed reports whether the round is one this machine's live binding has not closed
// itself yet.
func (c roundCollector) reportOwed(own store.ArchivedBinding, round int) bool {
	b := own.Binding
	id, err := c.rt.Store.RecordID(b.Name)
	return err == nil && id == own.RecordID && b.State != store.StateDone && round >= b.Round
}

// round does every step of one round. A step leaves the machine able to do it again,
// and the server is told only after the last of the others. Nothing is asked for a round
// that is whole here and only waits for another machine.
func (c roundCollector) round(ctx context.Context, own store.ArchivedBinding, w remote.UnconfirmedRound) error {
	take := store.CollectedRound{RecordID: own.RecordID, Round: w.Round}
	if c.old != nil {
		take.Old = &store.OldRound{Server: c.server, RecordID: w.Binding}
	}
	if here, err := c.rt.Store.HasCollected(take); err != nil {
		return err
	} else if here {
		if err := c.heldByAll(own.RecordID, w.Round); err != nil {
			return err
		}
	}
	m, err := c.manifest(ctx, w)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	take.ClosedAt, take.Events, take.Manifest = m.ClosedAt, m.Events, raw
	for _, f := range m.Files {
		take.Files = append(take.Files, db.RoundFile{Name: f.Name, Round: m.Round, Hash: f.Hash, Bytes: f.Bytes, MTime: f.MTime})
	}
	if len(m.Row) > 0 {
		take.Row = &db.Round{}
		if err := json.Unmarshal(m.Row, take.Row); err != nil {
			return fmt.Errorf("%s: the round's row: %w", c.server, err)
		}
		if c.old == nil || !c.old.here {
			// It ran on the server, and this is what says so of a row.
			take.Row.StartKind = nil
		}
	}
	for _, s := range []struct {
		name string
		do   func() error
	}{
		{"manifest", func() error { return nil }},
		{"files", func() error { return c.files(ctx, w, take.Files) }},
		{"commits", func() error { return c.commits(ctx, own.Binding, m) }},
		{"rows", func() error { return c.rt.Store.WithLock(func(tx *store.Tx) error { return tx.TakeRound(take) }) }},
		{"confirm", func() error {
			if err := c.heldByAll(own.RecordID, m.Round); err != nil {
				return err
			}
			return c.keeper.ConfirmRound(ctx, c.server, m.Binding, m.Round, remote.ConfirmRequest{Manifest: m.Hash()})
		}},
	} {
		if err := s.do(); err != nil {
			return err
		}
		if c.step == nil {
			continue
		}
		if err := c.step(s.name); err != nil {
			return err
		}
	}
	return nil
}

// manifest asks for the round's manifest and refuses one that could write anywhere but
// in the round.
func (c roundCollector) manifest(ctx context.Context, w remote.UnconfirmedRound) (remote.Manifest, error) {
	m, err := c.keeper.RoundManifest(ctx, c.server, w.Binding, w.Round)
	if err != nil {
		return remote.Manifest{}, err
	}
	if m.Binding != w.Binding || m.Round != w.Round || m.Hash() == "" {
		return remote.Manifest{}, fmt.Errorf("%s answered with another round's manifest", c.server)
	}
	seen := make(map[string]bool, len(m.Files))
	for _, f := range m.Files {
		if err := store.CheckRoundFile(db.RoundFile{Name: f.Name, Round: m.Round, Hash: f.Hash, Bytes: f.Bytes}); err != nil {
			return remote.Manifest{}, fmt.Errorf("%s: %w", c.server, err)
		}
		if seen[f.Name] {
			return remote.Manifest{}, fmt.Errorf("%s names %q twice", c.server, f.Name)
		}
		seen[f.Name] = true
	}
	for _, commit := range append(slices.Clone(m.Commits), m.DirtyCommit) {
		if commit != "" && !commitRe.MatchString(commit) {
			return remote.Manifest{}, fmt.Errorf("%s names %q as a commit", c.server, commit)
		}
	}
	return m, nil
}

// files fetches every file that is not saved here yet.
func (c roundCollector) files(ctx context.Context, w remote.UnconfirmedRound, files []db.RoundFile) error {
	a, err := c.arriving(files)
	if err != nil {
		return err
	}
	for i, f := range a.files {
		if err := c.fetch(ctx, w, f, a.after(i)+a.largest); err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
	}
	return nil
}

// fetch brings one file here from wherever an earlier attempt stopped. A transfer that
// breaks is taken up again for as long as each attempt brings something. beside is what
// the rest of the round takes of the disk.
func (c roundCollector) fetch(ctx context.Context, w remote.UnconfirmedRound, f db.RoundFile, beside float64) error {
	p, err := c.rt.Store.Arriving(f.Hash, f.Bytes)
	if err != nil {
		return err
	}
	defer func() { _ = p.Close() }() // what has arrived is checked when it is stored
	dst := &roomyWriter{dst: p, room: func() error { return c.room(float64(f.Bytes) - float64(p.Offset()) + beside) }}
	if err := dst.room(); err != nil {
		return err
	}
	for p.Offset() < f.Bytes {
		from := p.Offset()
		err := c.fetchFrom(ctx, w, f.Hash, dst, from)
		if p.Offset() == f.Bytes {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			err = fmt.Errorf("the transfer ended at %d of %d bytes: %w", p.Offset(), f.Bytes, io.ErrUnexpectedEOF)
		}
		if p.Offset() == from || !errors.Is(err, client.ErrUnreachable) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return err
		}
	}
	return nil
}

func (c roundCollector) fetchFrom(ctx context.Context, w remote.UnconfirmedRound, hash string, p io.Writer, from int64) error {
	body, err := c.keeper.RoundContent(ctx, c.server, w.Binding, w.Round, hash, from)
	if err != nil {
		return err
	}
	_, err = io.Copy(p, body)
	_ = body.Close() // what arrived is counted
	return err
}

// commits makes sure that the round's repository here has every commit of the round, and
// that a ref holds them.
func (c roundCollector) commits(ctx context.Context, b store.Binding, m remote.Manifest) error {
	want := slices.Clone(m.Commits)
	if m.DirtyCommit != "" {
		want = append(want, m.DirtyCommit)
	}
	if len(want) == 0 {
		return nil
	}
	if b.Repo == "" || c.rt.Git == nil {
		return fmt.Errorf("binding %q names no repository here to put the round's commits in", b.Name)
	}
	missing, err := c.missing(ctx, b.Repo, want)
	if err != nil {
		return fmt.Errorf("repository %s: %w", b.Repo, err)
	}
	if missing != "" {
		if err := c.absorb(ctx, b, m); err != nil {
			return err
		}
		if missing, err = c.missing(ctx, b.Repo, want); err != nil {
			return err
		}
	}
	if missing != "" {
		return fmt.Errorf("commit %s of the round did not arrive in %s", missing, b.Repo)
	}
	for ref, sha := range keptRefs(m) {
		there, err := c.makeRoom(ctx, b.Repo, ref, sha)
		if err != nil {
			return err
		}
		if there {
			continue
		}
		if err := c.rt.Git.UpdateRef(ctx, b.Repo, ref, sha, ""); err != nil {
			return err
		}
	}
	return nil
}

// makeRoom reports whether ref is at sha. One that is elsewhere is from a pass that saw
// the round before more was written to it: what it holds is kept under another name, as
// a fetch would refuse to move it.
func (c roundCollector) makeRoom(ctx context.Context, repo, ref, sha string) (there bool, err error) {
	was, ok, err := c.rt.Git.RefSHA(ctx, repo, ref)
	if err != nil || !ok || was == sha {
		return ok && err == nil, err
	}
	if err := c.rt.Git.UpdateRef(ctx, repo, ref+"-was-"+was[:min(12, len(was))], was, ""); err != nil {
		return false, err
	}
	return false, c.rt.Git.DeleteRef(ctx, repo, ref)
}

// keptRefs are the refs that hold the round's commits here. The round's last commit and
// its uncommitted work reach all the others.
func keptRefs(m remote.Manifest) map[string]string {
	refs := map[string]string{}
	if n := len(m.Commits); n > 0 {
		refs[remote.RoundHeadRef(m.Binding, m.Round)] = m.Commits[n-1]
	}
	if m.DirtyCommit != "" {
		refs[remote.RoundWorkRef(m.Binding, m.Round)] = m.DirtyCommit
	}
	return refs
}

// missing returns the first of the commits that the repository does not have, "" for
// none.
func (c roundCollector) missing(ctx context.Context, repo string, commits []string) (string, error) {
	for _, sha := range commits {
		if _, ok, err := c.rt.Git.RefSHA(ctx, repo, sha); err != nil || !ok {
			return sha, err
		}
	}
	return "", nil
}

// absorb fetches the round's commits, only what is new when the server still knows a
// commit this machine has.
func (c roundCollector) absorb(ctx context.Context, b store.Binding, m remote.Manifest) error {
	bases, err := c.bases(ctx, b, m)
	if err != nil {
		return err
	}
	for ref, sha := range keptRefs(m) {
		if _, err := c.makeRoom(ctx, b.Repo, ref, sha); err != nil {
			return err
		}
	}
	var body io.ReadCloser
	for _, since := range append(bases, "") {
		body, err = c.keeper.RoundBundle(ctx, c.server, m.Binding, m.Round, since)
		if !sinceStale(err) {
			break
		}
	}
	if err != nil || body == nil {
		return err
	}
	defer func() { _ = body.Close() }()
	refs := []string{remote.RoundHeadRef(m.Binding, m.Round), remote.RoundWorkRef(m.Binding, m.Round)}
	if _, err := c.rt.Transport.Absorb(ctx, b.Repo, remote.ContentTypeGitBundle, body, refs); err != nil {
		return fmt.Errorf("repository %s: %w", b.Repo, err)
	}
	return nil
}

// bases are the commits a bundle may start from: where the newest collected round before
// this one ended, and what this machine's branch last had of the server's. Only those
// that are in the repository.
func (c roundCollector) bases(ctx context.Context, b store.Binding, m remote.Manifest) ([]string, error) {
	heads := remote.RoundRefs(m.Binding) + "head-"
	refs, err := c.rt.Git.ListRefs(ctx, b.Repo, remote.RoundRefs(m.Binding))
	if err != nil {
		return nil, fmt.Errorf("repository %s: %w", b.Repo, err)
	}
	before, newest := "", 0
	for _, ref := range refs {
		n, err := strconv.Atoi(strings.TrimPrefix(ref, heads))
		if err == nil && n < m.Round && n > newest {
			before, newest = ref, n
		}
	}
	var out []string
	if before != "" {
		if sha, ok, err := c.rt.Git.RefSHA(ctx, b.Repo, before); err == nil && ok {
			out = append(out, sha)
		}
	}
	if b.Builder.LastKnown != "" {
		// A repository that was cloned again may not have it, and a bundle that starts
		// there could never be taken in.
		if _, ok, err := c.rt.Git.RefSHA(ctx, b.Repo, b.Builder.LastKnown); err == nil && ok {
			out = append(out, b.Builder.LastKnown)
		}
	}
	return out, nil
}
