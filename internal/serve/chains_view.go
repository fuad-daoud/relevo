package serve

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/housekeep"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
)

// formBundlePart returns the create's bundle file part, or nil when the request
// carries none. It mirrors the round form's reader: a zero-length part is
// treated as absent.
func formBundlePart(r *http.Request) (io.Reader, func()) {
	file, _, err := r.FormFile("bundle")
	if err != nil {
		return nil, func() {}
	}
	size, seekErr := file.Seek(0, io.SeekEnd)
	if seekErr == nil && size > 0 {
		if _, err := file.Seek(0, io.SeekStart); err == nil {
			return file, func() { _ = file.Close() }
		}
	}
	_ = file.Close()
	return nil, func() {}
}

// validSubdir is the subdirectory rule a binding and a chain create share:
// the wire value must normalize, so any prefix that could move the served
// round outside the owner's worktree is refused at this one boundary.
func validSubdir(raw string) string {
	if _, err := housekeep.NormalizeSubdir(raw); err != nil {
		return err.Error()
	}
	return ""
}

// servedChainRequestOf builds the relevo request from the wire create and the
// server's own facts.
func servedChainRequestOf(caller remote.ClientID, bare string, req remote.CreateChainRequest) relevo.ServedChainRequest {
	out := relevo.ServedChainRequest{
		Name: req.Name, Plans: req.Plans, Settings: req.Settings, Named: req.Named,
		Feature: req.Feature, Ticket: req.Ticket, Subdir: req.Subdir,
		Trimpath: req.Trimpath,
		Owner:    string(caller), Bare: bare, RepoID: req.RepoID, Base: req.BaseCommit,
		ClientInstallation: req.ClientInstallation, ClientActorIDs: req.ClientActorIDs,
		Workflow: []byte(req.Workflow),
	}
	if req.Author != nil {
		out.AuthorName, out.AuthorEmail = req.Author.Name, req.Author.Email
	}
	return out
}

// writeChainRetry answers a create whose name already names a chain: an
// identical request returns 200 with the chain's current view and creates
// nothing; any difference is 409.
func (s *Server) writeChainRetry(w http.ResponseWriter, rt relevo.Runtime, req remote.CreateChainRequest) {
	view, err := s.servedChainView(rt, req.Name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "", err.Error())
		return
	}
	if chainRequestMatches(rt, view, req) {
		writeJSON(w, http.StatusOK, view)
		return
	}
	writeErr(w, http.StatusConflict, remote.CodeInvalid, "chain exists")
}

// canonicalJSON decodes JSON data into an arbitrary value and re-encodes it
// with sorted keys, so semantically identical JSON with different key order
// produces byte-identical results.
func canonicalJSON(data []byte) ([]byte, error) {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// chainRequestMatches reports whether an existing chain is byte-for-byte the
// request: its base, workflow, settings, labels, subdirectory, plan copies and
// the candidates a person named. The name and owner are already the same, and the
// repo id is not part of the comparison. The subdirectory is read from the
// chain's builder member binding -- the row does not carry it -- so a differing
// prefix is a conflict, never an identical retry.
func chainRequestMatches(rt relevo.Runtime, view remote.ChainView, req remote.CreateChainRequest) bool {
	if view.Base != req.BaseCommit || view.Feature != req.Feature || view.Ticket != req.Ticket {
		return false
	}
	for _, m := range view.Members {
		if m.Part != chain.MemberBuilder {
			continue
		}
		b, err := rt.Store.Load(m.Name)
		if err != nil || b.Subdir != req.Subdir {
			return false
		}
	}
	canonStored, err1 := canonicalJSON(view.Workflow)
	canonReq, err2 := canonicalJSON(req.Workflow)
	if err1 != nil || err2 != nil || !bytes.Equal(canonStored, canonReq) {
		return false
	}
	if !chainSettingsMatch(rt, req) {
		return false
	}
	if view.Plans != len(req.Plans) {
		return false
	}
	for i, plan := range req.Plans {
		body, err := rt.Store.ReadFile(rt.Store.ChainPlanPath(req.Name, i+1))
		if err != nil || string(body) != plan {
			return false
		}
	}
	return chainNamedMatch(view, req)
}

// chainSettingsMatch reports whether the stored chain runs with what req sent.
func chainSettingsMatch(rt relevo.Runtime, req remote.CreateChainRequest) bool {
	c, err := rt.Store.Chain(req.Name)
	if err != nil {
		return false
	}
	stored, err := relevo.ChainRounds(c)
	if err != nil {
		return false
	}
	have, err1 := json.Marshal(stored)
	sent, err2 := json.Marshal(req.Settings)
	return err1 == nil && err2 == nil && bytes.Equal(have, sent)
}

// chainNamedMatch reports whether every actor a person named a candidate for has
// a member on it. One that differs names a different chain, so the retry is a
// conflict rather than a silently dropped name.
func chainNamedMatch(view remote.ChainView, req remote.CreateChainRequest) bool {
	for _, actor := range req.Named {
		i := slices.IndexFunc(view.Members, func(m remote.ChainMemberView) bool { return chain.FlowActorName(m.Actor) == actor })
		sent := req.Settings[actor].Candidates
		if i < 0 || len(sent) == 0 || view.Members[i].View.Candidate != sent[0].Ref().String() {
			return false
		}
	}
	return true
}

// writeChainPreflightError maps a refused chain preflight to its status: a tier
// above max is 422 tier_above_max, an unknown actor is 400 unknown_actor (the
// wire twin of resolve.ErrUnknownRole, so the client can classify it like its
// local refusal), a name already taken is 409, and any other pick refusal is
// 422 invalid.
func writeChainPreflightError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, resolve.ErrTierAboveMax):
		writeErr(w, http.StatusUnprocessableEntity, remote.CodeTierAboveMax, err.Error())
	case errors.Is(err, resolve.ErrUnknownRole):
		writeErr(w, http.StatusBadRequest, remote.CodeUnknownActor, err.Error())
	case strings.Contains(err.Error(), "already exists"):
		writeErr(w, http.StatusConflict, remote.CodeInvalid, err.Error())
	case errors.Is(err, refusal.ErrRefused) || strings.Contains(err.Error(), "must be a"):
		writeErr(w, http.StatusBadRequest, remote.CodeInvalid, err.Error())
	default:
		writeErr(w, http.StatusUnprocessableEntity, remote.CodeInvalid, err.Error())
	}
}

// servedChainView is relevo.ServedChainView with the server's own facts.
func (s *Server) servedChainView(rt relevo.Runtime, name string) (remote.ChainView, error) {
	recordID := func(member string) string {
		id, err := rt.Store.RecordID(member)
		if err != nil {
			slog.Warn("served chain view record id", "member", member, "err", err)
		}
		return id
	}
	view, err := relevo.ServedChainView(rt, name, recordID, s.cfg.Installation.ID)
	if err != nil {
		return view, err
	}
	owner := ""
	if c, err := rt.Store.Chain(name); err == nil {
		owner = c.Owner
	}
	for i := range view.Members {
		s.tellLimits(&view.Members[i].View, owner)
	}
	return view, nil
}

// chainRuntime resolves the caller's runtime and the path's chain name for a
// chain route. A name no chain can carry is answered as
// not-found, exactly as loadBinding does for a binding.
func (s *Server) chainRuntime(w http.ResponseWriter, r *http.Request) (relevo.Runtime, string, bool) {
	rt, err := s.runtime(callerOf(r))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, remote.CodeInvalid, "malformed client id")
		return relevo.Runtime{}, "", false
	}
	name := r.PathValue("name")
	if err := store.ValidName(name); err != nil {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
		return relevo.Runtime{}, "", false
	}
	return rt, name, true
}

// writeChainReadError maps a chain read or verb failure.
func (s *Server) writeChainReadError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
		return
	}
	writeErr(w, http.StatusInternalServerError, "", err.Error())
}

func (s *Server) handleDoneChain(w http.ResponseWriter, r *http.Request) {
	rt, name, ok := s.chainRuntime(w, r)
	if !ok {
		return
	}
	res, err := relevo.ChainDone(r.Context(), rt, name)
	if err != nil {
		var open *relevo.RoundOpenError
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
		case errors.As(err, &open):
			writeErr(w, http.StatusConflict, remote.CodeRoundOpen, err.Error())
		case errors.Is(err, relevo.ErrChainRunning):
			writeErr(w, http.StatusConflict, remote.CodeChainRunning, err.Error())
		case relevo.IsUnsettled(err):
			writeErr(w, http.StatusConflict, remote.CodeStartUnsettled, err.Error())
		default:
			writeErr(w, http.StatusInternalServerError, "", err.Error())
		}
		return
	}

	// Settle every member's entries up to its closed round, the way handleDone
	// settles a lone binding's.
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		c, err := tx.Chain(name)
		if err != nil {
			return err
		}
		for _, member := range []string{c.Builder, c.Reviewer, c.Planner, c.Security} {
			if member == "" {
				continue
			}
			b, err := tx.Load(member)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if b.Serve == nil {
				continue
			}
			if _, err := settleServed(tx, member, b.Serve.ClosedRound); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		slog.Warn("settle chain members", "chain", name, "err", err)
	}

	view, err := s.servedChainView(rt, name)
	if err != nil {
		s.writeChainReadError(w, err)
		return
	}
	view.WorktreeKept = res.WorktreeKept
	view.KeptReason = res.KeptReason
	writeJSON(w, http.StatusOK, view)
}

// writeChainBodyError answers a create or resume whose JSON does not read.
// Settings this server cannot read are its answer about them, with the sentence
// that says which side to upgrade.
func writeChainBodyError(w http.ResponseWriter, err error) {
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &large):
		writeErr(w, http.StatusRequestEntityTooLarge, remote.CodeTooLarge, err.Error())
	case errors.Is(err, remote.ErrBadSettings):
		writeErr(w, http.StatusUnprocessableEntity, remote.CodeInvalid, err.Error())
	default:
		writeErr(w, http.StatusBadRequest, remote.CodeInvalid, "chain: "+err.Error())
	}
}
