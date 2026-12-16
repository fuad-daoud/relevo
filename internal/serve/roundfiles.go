package serve

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strconv"

	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

func roundFilePath(rt relevo.Runtime, name string, n int, kind string) (string, bool) {
	switch kind {
	case "report":
		return rt.Store.ReportPath(name, n), true
	case "diff":
		return rt.Store.DiffPath(name, n), true
	case "log":
		return rt.Store.BuilderLogPath(name, n), true
	case "stream":
		return rt.Store.StreamPath(name, n), true
	case "plan":
		return rt.Store.PromptPath(name, n), true
	case "drift":
		return rt.Store.DriftPath(name, n), true
	case "gate":
		return gatePath(rt, name, n), true
	}
	return "", false
}

// gatePath is the round file a round-file request for the acceptance check
// serves. A served chain runs its check as a chain step rather than as the
// binding's own gate, and that step seals the log into a round_file row and
// removes it from the directory, so a member round with no gate log of its own
// has nothing at the gate log path. Such a round serves the sealed row of the
// latest chain check run keyed to it: the check does reach the client, as the
// round's log rather than as a name the client has to know. A plain binding,
// and a member round that has a gate log of its own, keep the gate log --
// wherever that log lives, on disk or sealed.
func gatePath(rt relevo.Runtime, name string, n int) string {
	gate := rt.Store.GateLogPath(name, n)
	if _, _, found, _ := rt.Store.StatFile(gate); found {
		return gate
	}
	if sealed, ok := chainGateLogPath(rt, name, n); ok {
		return sealed
	}
	return gate
}

// chainGateLogPath is the sealed check log to serve as a chain member round's
// gate: the latest run of that chain whose check log was keyed to this member
// and round and whose log still resolves, on disk or as a row. ok is false for
// a binding in no chain, a chain with no check run keyed to this round, and a
// run whose log was never written -- in every case the caller keeps the gate
// log path and answers a miss the way it always has.
func chainGateLogPath(rt relevo.Runtime, name string, n int) (string, bool) {
	c, err := rt.Store.ChainByMember(name)
	if err != nil {
		return "", false
	}
	next, err := rt.Store.ChainCheckNextRun(c.Name)
	if err != nil {
		return "", false
	}
	for run := next - 1; run >= 1; run-- {
		row, err := rt.Store.ChainCheck(c.Name, run)
		if err != nil {
			continue
		}
		member, round, ok := rt.Store.CheckLogTarget(row.Log)
		if !ok || member != name || round != n {
			continue
		}
		if _, _, found, serr := rt.Store.StatFile(row.Log); serr != nil || !found {
			continue
		}
		return row.Log, true
	}
	return "", false
}

// parseLogFrom reads the log's ?from offset, writing the 400 itself on a bad
// value; ok is false then.
func parseLogFrom(r *http.Request, kind string, w http.ResponseWriter) (fromOffset int64, hasFrom, ok bool) {
	if kind != "log" {
		return 0, false, true
	}
	q := r.URL.Query()
	if q.Get("from") == "" && !q.Has("from") {
		return 0, false, true
	}
	parsed, err := strconv.ParseInt(q.Get("from"), 10, 64)
	if err != nil || parsed < 0 {
		writeErr(w, http.StatusBadRequest, remote.CodeInvalid, "invalid from")
		return 0, false, false
	}
	return parsed, true, true
}

// readRoundBytes reads a round file: the log is its NNN-builder.log when one
// exists, otherwise its rendered stream; every other kind comes from disk or the
// sealed row. found is false where the round has no such file, or where its runner left
// something in its place that will never read: the client then halts on the missing
// report. Any other failure is an error, which the client tries again, because it acks
// a round without the file that it was told is missing.
func readRoundBytes(rt relevo.Runtime, name string, n int, kind, path string, b store.Binding) (data []byte, found bool, err error) {
	read := func(p string) ([]byte, bool, error) {
		d, err := rt.Store.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, store.ErrUnreadableOutput) {
			return nil, false, nil
		}
		return d, err == nil, err
	}
	if kind != "log" {
		return read(path)
	}
	data, _, found, err = relevo.RoundTranscript(rt.Store, name, n, b.Builder, read)
	return data, found, err
}

func writeLogHeaders(w http.ResponseWriter, data []byte, fromOffset int64, hasFrom bool) {
	size := int64(len(data))
	w.Header().Set(remote.HeaderFileSize, strconv.FormatInt(size, 10))
	w.Header().Set(remote.HeaderFileFrom, strconv.FormatInt(fromOffset, 10))
	if hasFrom {
		if fromOffset <= size {
			data = data[fromOffset:]
		} else {
			data = nil
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleRoundFile(w http.ResponseWriter, r *http.Request) {
	caller := callerOf(r)
	name := r.PathValue("name")
	b, rt, err := s.loadBinding(caller, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, remote.CodeInvalid, "malformed client id")
		return
	}
	if !Allowed(caller, "files", b) {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
		return
	}

	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 || n > b.Round {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
		return
	}

	kind := r.PathValue("kind")
	path, known := roundFilePath(rt, name, n, kind)
	if !known {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "unknown file kind")
		return
	}

	fromOffset, hasFrom, ok := parseLogFrom(r, kind, w)
	if !ok {
		return
	}

	if kind != "log" && kind != "drift" {
		if b.Serve == nil || n > b.Serve.ClosedRound {
			writeErr(w, http.StatusNotFound, remote.CodeNotFound, fmt.Sprintf("round %d is not closed", n))
			return
		}
	}

	data, found, err := readRoundBytes(rt, name, n, kind, path, b)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "", err.Error())
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "file not found")
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if kind == "log" {
		writeLogHeaders(w, data, fromOffset, hasFrom)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleRoundBundle(w http.ResponseWriter, r *http.Request) {
	caller := callerOf(r)
	name := r.PathValue("name")
	b, rt, err := s.loadBinding(caller, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, remote.CodeInvalid, "malformed client id")
		return
	}
	if !Allowed(caller, "bundle", b) {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
		return
	}

	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || b.Serve == nil || n != b.Serve.ClosedRound {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "round not closed")
		return
	}
	if b.Branch == "" {
		// A branchless member -- a chain reader sharing the builder's tree --
		// has no branch to bundle.
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "no branch")
		return
	}

	bare := b.Serve.BareRepo
	refs := []string{"refs/heads/" + b.Branch}
	if b.Serve.DirtyCommit != "" {
		refs = append(refs, fmt.Sprintf("refs/relevo/%s/round-%d", name, n))
	}
	since := r.URL.Query().Get("since")

	snap, err := rt.Transport.Snapshot(r.Context(), bare, refs, since)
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

func (s *Server) handleAckRound(w http.ResponseWriter, r *http.Request) {
	caller := callerOf(r)
	name := r.PathValue("name")
	b, rt, err := s.loadBinding(caller, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, remote.CodeInvalid, "malformed client id")
		return
	}
	if !Allowed(caller, "ack", b) {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
		return
	}

	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || b.Serve == nil || n > b.Serve.ClosedRound {
		writeErr(w, http.StatusConflict, remote.CodeRoundOpen, fmt.Sprintf("round %d is not closed", n))
		return
	}

	err = rt.Store.WithLock(func(tx *store.Tx) error {
		b2, err := tx.Load(name)
		if err != nil {
			return err
		}
		if b2.Serve != nil && n > b2.Serve.AckedRound {
			b2.Serve.AckedRound = n
		}
		if err := tx.Save(b2); err != nil {
			return err
		}
		_, err = settleServed(tx, name, n)
		return err
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "", err.Error())
		return
	}

	if reloaded, err := rt.Store.Load(name); err == nil {
		b = reloaded
	}
	entries, _ := rt.Store.ReadLog(name)
	writeJSON(w, http.StatusOK, s.servedView(rt, b, entries))
}
