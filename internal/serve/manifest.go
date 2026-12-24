package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// maxConfirmBody bounds a confirmation, which is a hash.
const maxConfirmBody = 64 << 10

// heldBinding finds a binding the caller owns by its name or by its record id. Under
// its id a binding is found after it left the live list too.
func (s *Server) heldBinding(caller remote.ClientID, name string) (recordID string, rt relevo.Runtime, err error) {
	if caller == "" {
		return "", relevo.Runtime{}, store.ErrNotFound
	}
	if rt, err = s.runtime(caller); err != nil {
		return "", relevo.Runtime{}, err
	}
	// No record id is a valid name, so neither can stand for the other.
	if store.ValidName(name) == nil {
		recordID, err = rt.Store.RecordID(name)
		return recordID, rt, err
	}
	held, err := rt.Store.Copy(name)
	if err != nil {
		return "", relevo.Runtime{}, err
	}
	if held.Binding.Owner != string(caller) {
		return "", relevo.Runtime{}, store.ErrNotFound
	}
	return held.RecordID, rt, nil
}

// heldRound reads the binding and the round a collection route names, and writes the
// refusal itself when there is none.
func (s *Server) heldRound(w http.ResponseWriter, r *http.Request) (recordID string, round int, rt relevo.Runtime, ok bool) {
	recordID, rt, err := s.heldBinding(callerOf(r), r.PathValue("name"))
	if err != nil {
		writeCollectErr(w, err)
		return "", 0, rt, false
	}
	round, err = strconv.Atoi(r.PathValue("n"))
	if err != nil || round < 1 {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
		return "", 0, rt, false
	}
	return recordID, round, rt, true
}

func writeCollectErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errManifestChanged):
		writeErr(w, http.StatusConflict, remote.CodeManifestChanged, err.Error())
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
	case errors.Is(err, store.ErrRoundNotSettled):
		writeErr(w, http.StatusConflict, remote.CodeRoundNotSettled, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, "", err.Error())
	}
}

// liveCopy is the binding as it is now when it is still on the live list, and as it was
// removed when it is not.
func liveCopy(tx *store.Tx, rt relevo.Runtime, held store.ArchivedBinding) (b store.Binding, live bool, err error) {
	switch id, err := rt.Store.RecordID(held.Binding.Name); {
	case errors.Is(err, store.ErrNotFound) || err == nil && id != held.RecordID:
		return held.Binding, false, nil
	case err != nil:
		return store.Binding{}, false, err
	}
	b, err = tx.Load(held.Binding.Name)
	return b, err == nil, err
}

// roundManifest names everything the server holds of one round. The caller holds the
// store lock, so nothing is added to the round between its parts.
func roundManifest(ctx context.Context, rt relevo.Runtime, tx *store.Tx, recordID string, round int) (remote.Manifest, error) {
	held, err := tx.SettledRound(recordID, round)
	if err != nil {
		return remote.Manifest{}, err
	}
	b, live, err := liveCopy(tx, rt, held.Binding)
	if err != nil {
		return remote.Manifest{}, err
	}
	if held.Served.Needs == db.HistoryNeeds && b.Serve != nil {
		if _, err := os.Stat(b.Serve.BareRepo); errors.Is(err, os.ErrNotExist) {
			// An older relevo deleted it with the commits. The repository of a round since
			// then is only out of reach, and the round must not be told as one without any.
			live, b.Serve = false, nil
		}
	}
	if live {
		rounds, err := rt.Store.ServedRounds(recordID)
		if err != nil {
			return remote.Manifest{}, err
		}
		last := len(rounds) > 0 && rounds[len(rounds)-1].Number == round
		if err := keepHeld(ctx, rt, b, recordID, round, last); err != nil {
			return remote.Manifest{}, err
		}
	}
	m := remote.Manifest{Binding: recordID, Round: round, ClosedAt: held.Served.ClosedAt, Old: held.Old}
	if held.Row != nil {
		row := *held.Row
		// The id is the server's, and the manifest has it already.
		row.BindingID = ""
		if m.Row, err = json.Marshal(row); err != nil {
			return remote.Manifest{}, err
		}
	}
	for _, e := range held.Events {
		m.Events = append(m.Events, json.RawMessage(e.Entry))
	}
	for _, f := range held.Files {
		m.Files = append(m.Files, remote.ManifestFile{Name: f.Name, Hash: f.Hash, Bytes: f.Bytes, MTime: f.MTime})
	}
	if b.Serve != nil {
		if m.Commits, m.DirtyCommit, err = roundCommits(ctx, rt, b, recordID, round); err != nil {
			return remote.Manifest{}, err
		}
	}
	return m, nil
}

func (s *Server) handleRoundManifest(w http.ResponseWriter, r *http.Request) {
	recordID, round, rt, ok := s.heldRound(w, r)
	if !ok {
		return
	}
	var m remote.Manifest
	err := rt.Store.WithLock(func(tx *store.Tx) (err error) {
		m, err = roundManifest(r.Context(), rt, tx, recordID, round)
		return err
	})
	if err != nil {
		writeCollectErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// handleRoundContent streams one file of a round by its hash, from an offset on. Only
// the files that this round of this binding names are opened, so a hash learned
// elsewhere opens nothing.
func (s *Server) handleRoundContent(w http.ResponseWriter, r *http.Request) {
	recordID, round, rt, ok := s.heldRound(w, r)
	if ok {
		sendContent(w, r, rt.Store, recordID, round)
	}
}

func sendContent(w http.ResponseWriter, r *http.Request, st *store.Store, recordID string, round int) {
	files, err := st.SavedFiles(recordID)
	if err != nil {
		writeCollectErr(w, err)
		return
	}
	i := slices.IndexFunc(files, func(f db.RoundFile) bool { return f.Round == round && f.Hash == r.PathValue("hash") })
	if i < 0 {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "the round names no file with that hash")
		return
	}
	file := files[i]
	var from int64
	if v := r.URL.Query().Get("from"); v != "" {
		if from, err = strconv.ParseInt(v, 10, 64); err != nil || from < 0 || from > file.Bytes {
			writeErr(w, http.StatusBadRequest, remote.CodeInvalid, "invalid from")
			return
		}
	}
	body, err := st.OpenSaved(file.Hash)
	if err == nil {
		defer func() { _ = body.Close() }()
		_, err = io.CopyN(io.Discard, body, from)
	}
	if err != nil {
		// Not a 404: the round has this file, and a client that took it for absent
		// would go on without it.
		writeErr(w, http.StatusInternalServerError, "", fmt.Sprintf("the server cannot read its saved copy of %s: %v", file.Name, err))
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	// The length tells a client a transfer that broke from one that ended.
	w.Header().Set("Content-Length", strconv.FormatInt(file.Bytes-from, 10))
	w.Header().Set(remote.HeaderFileSize, strconv.FormatInt(file.Bytes, 10))
	w.Header().Set(remote.HeaderFileFrom, strconv.FormatInt(from, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, body)
}

func (s *Server) handleUnconfirmed(w http.ResponseWriter, r *http.Request) {
	rt, err := s.runtime(callerOf(r))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, remote.CodeInvalid, "malformed client id")
		return
	}
	waiting, err := rt.Store.WaitingRounds()
	if err != nil {
		writeCollectErr(w, err)
		return
	}
	out := remote.UnconfirmedRounds{Rounds: make([]remote.UnconfirmedRound, 0, len(waiting))}
	for _, round := range waiting {
		one := unconfirmedOf(round)
		if handedOver(round) {
			one.HandedOver, err = described(rt.Store, round.BindingID)
			if err != nil {
				writeCollectErr(w, err)
				return
			}
		} else if round.Needs == db.HistoryNeeds {
			continue // /v1/history has it
		}
		out.Rounds = append(out.Rounds, one)
	}
	writeJSON(w, http.StatusOK, out)
}

func unconfirmedOf(round db.WaitingRound) remote.UnconfirmedRound {
	return remote.UnconfirmedRound{
		Binding: round.BindingID, Name: round.Name, Round: round.Number, ClosedAt: round.ClosedAt,
		ClientInstallation: round.LinkMachine, ClientBindingID: round.LinkID,
	}
}

// handedOver reports whether the round came from a lost client: its binding is linked to
// itself then.
func handedOver(round db.WaitingRound) bool { return round.LinkID == round.BindingID }

// described is what a machine without a copy of the binding needs to make its own.
func described(st *store.Store, recordID string) (*remote.HandedOver, error) {
	held, err := st.Copy(recordID)
	if err != nil {
		return nil, err
	}
	b := held.Binding
	out := &remote.HandedOver{Role: b.Role, Shape: b.Shape, Feature: b.Feature, Ticket: b.Ticket}
	if b.Serve != nil {
		out.RepoID = b.Serve.RepoID
	}
	return out, nil
}

var (
	errNotClosed  = errors.New("the round is not closed")
	errNoManifest = errors.New("a confirmation names the manifest")
)

var errManifestChanged = fmt.Errorf("%w: it is not the one that was confirmed any more", store.ErrRoundNotSettled)

// readConfirm reads a confirmation. A body without one is from a client that only says
// it has the report, and confirms nothing.
func readConfirm(w http.ResponseWriter, r *http.Request) (req remote.ConfirmRequest, confirms bool, err error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxConfirmBody))
	if err != nil || len(raw) == 0 {
		return req, false, err
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, false, err
	}
	if req.Manifest == "" {
		return req, false, errNoManifest
	}
	return req, true, nil
}

func (s *Server) handleAckRound(w http.ResponseWriter, r *http.Request) {
	recordID, round, rt, ok := s.heldRound(w, r)
	if !ok {
		return
	}
	req, confirms, err := readConfirm(w, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, remote.CodeInvalid, err.Error())
		return
	}
	var b store.Binding
	live := false
	err = rt.Store.WithLock(func(tx *store.Tx) error {
		held, err := rt.Store.Copy(recordID)
		if err != nil {
			return err
		}
		if b, live, err = liveCopy(tx, rt, held); err != nil {
			return err
		}
		if confirms {
			if err := confirmRound(r.Context(), rt, tx, recordID, round, req, s.cfg.Now()); err != nil {
				return err
			}
		} else if b.Serve == nil || round > b.Serve.ClosedRound {
			return errNotClosed
		}
		if live {
			_, err = settleServed(tx, b.Name, round)
		}
		return err
	})
	if errors.Is(err, errNotClosed) {
		writeErr(w, http.StatusConflict, remote.CodeRoundOpen, err.Error())
		return
	}
	if err != nil {
		writeCollectErr(w, err)
		return
	}
	if !live {
		writeJSON(w, http.StatusOK, remote.BindingView{Name: b.Name, ID: recordID})
		return
	}
	if reloaded, err := rt.Store.Load(b.Name); err == nil {
		b = reloaded
	}
	entries, _ := rt.Store.ReadLog(b.Name)
	writeJSON(w, http.StatusOK, s.servedView(rt, b, entries))
}

// confirmRound records the confirmation when it is of what the round is now. The
// manifest is made again under the lock that records it, so nothing can be added to the
// round in between.
func confirmRound(ctx context.Context, rt relevo.Runtime, tx *store.Tx, recordID string, round int, req remote.ConfirmRequest, now time.Time) error {
	m, err := roundManifest(ctx, rt, tx, recordID, round)
	if err != nil {
		return err
	}
	if hash := m.Hash(); hash == "" || hash != req.Manifest {
		return errManifestChanged
	}
	return tx.ConfirmRound(recordID, round, req.Manifest, now)
}
