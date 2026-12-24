package serve

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// handleRoundBundle ships a closed round's commits. The round that closed last comes
// under the binding's name, as the branch the client follows. Any other that is still
// kept, and every round asked for by the binding's record id, comes as the refs that
// keep it.
func (s *Server) handleRoundBundle(w http.ResponseWriter, r *http.Request) {
	recordID, n, rt, ok := s.heldRound(w, r)
	if !ok {
		return
	}
	held, err := rt.Store.Copy(recordID)
	if err != nil {
		writeCollectErr(w, err)
		return
	}
	b := held.Binding
	if b.Serve == nil {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "round not closed")
		return
	}
	if name := r.PathValue("name"); name == recordID || n != b.Serve.ClosedRound {
		s.sendKeptBundle(w, r, rt, b, recordID, n)
		return
	}
	if b.Branch == "" {
		// A branchless member -- a chain reader sharing the builder's tree --
		// has no branch to bundle.
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "no branch")
		return
	}
	refs := []string{"refs/heads/" + b.Branch}
	if b.Serve.DirtyCommit != "" {
		refs = append(refs, namedWorkRef(b.Name, n))
	}
	sendBundle(w, r, rt, b.Serve.BareRepo, refs)
}

// sendKeptBundle ships the refs that keep one round, which are there until the round is
// collected, whatever became of its branch. A round that left no commits has none.
func (s *Server) sendKeptBundle(w http.ResponseWriter, r *http.Request, rt relevo.Runtime, b store.Binding, recordID string, round int) {
	rounds, err := rt.Store.ServedRounds(recordID)
	if err != nil {
		writeCollectErr(w, err)
		return
	}
	kept := slices.ContainsFunc(rounds, func(held db.ServedRound) bool { return held.Number == round })
	if !kept {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "round not closed")
		return
	}
	refs, err := roundRefs(r.Context(), rt, b, recordID, round)
	if err != nil {
		writeCollectErr(w, err)
		return
	}
	if len(refs) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	sendBundle(w, r, rt, b.Serve.BareRepo, refs)
}

// roundRefs are the refs that keep one round's commits.
func roundRefs(ctx context.Context, rt relevo.Runtime, b store.Binding, recordID string, round int) (refs []string, err error) {
	if b.Serve == nil || b.Serve.BareRepo == "" {
		return nil, nil
	}
	for _, ref := range []string{remote.RoundHeadRef(recordID, round), remote.RoundWorkRef(recordID, round)} {
		_, ok, err := rt.Git.RefSHA(ctx, b.Serve.BareRepo, ref)
		if err != nil {
			return nil, err
		}
		if ok {
			refs = append(refs, ref)
		}
	}
	return refs, nil
}

func sendBundle(w http.ResponseWriter, r *http.Request, rt relevo.Runtime, bare string, refs []string) {
	snap, err := rt.Transport.Snapshot(r.Context(), bare, refs, r.URL.Query().Get("since"))
	if err != nil {
		if errors.Is(err, remote.ErrSinceUnknown) {
			writeErr(w, http.StatusUnprocessableEntity, remote.CodeNotFastForward, "since is not an ancestor of the result")
			return
		}
		writeErr(w, http.StatusInternalServerError, "", err.Error())
		return
	}
	if snap.Empty {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	defer func() { _ = snap.Body.Close() }()
	w.Header().Set("Content-Type", snap.ContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, snap.Body)
}
