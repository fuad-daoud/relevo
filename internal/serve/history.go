package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// historyPage is how many rounds one answer lists at most.
const historyPage = 500

// History gives out the rounds that a server on this machine held for its clients before
// its data was converted. Whoever may ask at all may have each of them, and nothing else: no
// round that came after, and none that was handed over to one client.
//
// It is also what the machine collects its own server's rounds from. The name of a server
// that its methods take is not read then.
type History struct {
	db      *db.DB
	now     func() time.Time
	runtime func(owner remote.ClientID) (relevo.Runtime, error)
}

// NewHistory is the history of the server whose state is in root, whether that server runs
// or not.
func NewHistory(d *db.DB, root string, g *git.Client, now func() time.Time) *History {
	return &History{db: d, now: now, runtime: func(owner remote.ClientID) (relevo.Runtime, error) {
		dir, ok := owner.Dir()
		if !ok {
			return relevo.Runtime{}, errors.New("malformed client id")
		}
		st := store.NewShared(filepath.Join(root, "bindings", dir), string(owner), d)
		return relevo.Runtime{Store: st, Git: g, Transport: remote.NewBundleTransport(g, ""), Now: now}, nil
	}}
}

// Handler answers the routes below remote.HistoryPath. Its caller has checked who asks.
func (h *History) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+remote.HistoryPath, h.handleList)
	round := remote.HistoryPath + "/{binding}/{n}/"
	mux.HandleFunc("GET "+round+"manifest", h.handleManifest)
	mux.HandleFunc("GET "+round+"content/{hash}", h.handleContent)
	mux.HandleFunc("POST "+round+"held", h.handleHeld)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
	})
	return mux
}

// round finds the runtime of the client that a round of the history was held for.
func (h *History) round(recordID string, number int) (relevo.Runtime, error) {
	none := fmt.Errorf("round %d of %s: %w", number, recordID, store.ErrNotFound)
	b, ok, err := h.db.BindingByID(recordID)
	if err != nil {
		return relevo.Runtime{}, err
	}
	if !ok || b.Owner == "" || b.LinkID == b.ID {
		return relevo.Runtime{}, none
	}
	rounds, err := h.db.ServedRounds(recordID)
	if err != nil {
		return relevo.Runtime{}, err
	}
	if !slices.ContainsFunc(rounds, func(r db.ServedRound) bool { return r.Number == number && r.Needs == db.HistoryNeeds }) {
		return relevo.Runtime{}, none
	}
	return h.runtime(remote.ClientID(b.Owner))
}

// page lists the rounds that follow the one of that binding and number.
func (h *History) page(recordID string, number int) ([]remote.UnconfirmedRound, error) {
	waiting, err := h.db.HistoryRounds(recordID, number, historyPage)
	if err != nil {
		return nil, err
	}
	out := make([]remote.UnconfirmedRound, 0, len(waiting))
	for _, w := range waiting {
		one := unconfirmedOf(w)
		if one.HandedOver, err = described(store.NewShared("", "", h.db), w.BindingID); err != nil {
			return nil, err
		}
		out = append(out, one)
	}
	return out, nil
}

// Unconfirmed lists every round of the history that nobody has confirmed.
func (h *History) Unconfirmed(context.Context, string) ([]remote.UnconfirmedRound, error) {
	return remote.AllHistory(func(after remote.UnconfirmedRound) ([]remote.UnconfirmedRound, error) {
		return h.page(after.Binding, after.Round)
	})
}

// RoundManifest names everything that is held of one round.
func (h *History) RoundManifest(ctx context.Context, _, binding string, round int) (m remote.Manifest, err error) {
	rt, err := h.round(binding, round)
	if err != nil {
		return m, err
	}
	err = rt.Store.WithLock(func(tx *store.Tx) (err error) {
		m, err = roundManifest(ctx, rt, tx, binding, round)
		return err
	})
	return m, err
}

// RoundContent opens one file of a round from an offset on.
func (h *History) RoundContent(_ context.Context, _, binding string, round int, hash string, from int64) (io.ReadCloser, error) {
	rt, err := h.round(binding, round)
	if err != nil {
		return nil, err
	}
	body, err := rt.Store.OpenSaved(hash)
	if err != nil {
		return nil, err
	}
	if _, err := io.CopyN(io.Discard, body, from); err != nil {
		_ = body.Close() // it was only read
		return nil, err
	}
	return body, nil
}

// RoundBundle is the commits of a round, nil for one that kept none.
func (h *History) RoundBundle(ctx context.Context, _, binding string, round int, since string) (io.ReadCloser, error) {
	rt, err := h.round(binding, round)
	if err != nil {
		return nil, err
	}
	held, err := rt.Store.Copy(binding)
	if err != nil {
		return nil, err
	}
	refs, err := roundRefs(ctx, rt, held.Binding, binding, round)
	if err != nil || len(refs) == 0 {
		return nil, err
	}
	snap, err := rt.Transport.Snapshot(ctx, held.Binding.Serve.BareRepo, refs, since)
	return snap.Body, err
}

// ConfirmRound records that all the machines that are to have a round have it, so that the
// server deletes it.
func (h *History) ConfirmRound(ctx context.Context, _, binding string, round int, req remote.ConfirmRequest) error {
	rt, err := h.round(binding, round)
	if err != nil {
		return err
	}
	return rt.Store.WithLock(func(tx *store.Tx) error { return confirmRound(ctx, rt, tx, binding, round, req, h.now()) })
}

func (h *History) handleList(w http.ResponseWriter, r *http.Request) {
	binding, number := "", 0
	if after := r.URL.Query().Get("after"); after != "" {
		id, n, _ := strings.Cut(after, "/")
		var err error
		if number, err = strconv.Atoi(n); err != nil {
			writeErr(w, http.StatusBadRequest, remote.CodeInvalid, "after is not <binding>/<round>")
			return
		}
		binding = id
	}
	rounds, err := h.page(binding, number)
	if err != nil {
		writeCollectErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, remote.UnconfirmedRounds{Rounds: rounds})
}

func roundInPath(r *http.Request) (binding string, round int) {
	round, _ = strconv.Atoi(r.PathValue("n")) // there is no round 0
	return r.PathValue("binding"), round
}

func (h *History) handleManifest(w http.ResponseWriter, r *http.Request) {
	binding, round := roundInPath(r)
	m, err := h.RoundManifest(r.Context(), "", binding, round)
	if err != nil {
		writeCollectErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (h *History) handleContent(w http.ResponseWriter, r *http.Request) {
	binding, round := roundInPath(r)
	rt, err := h.round(binding, round)
	if err != nil {
		writeCollectErr(w, err)
		return
	}
	sendContent(w, r, rt.Store, binding, round)
}

func (h *History) handleHeld(w http.ResponseWriter, r *http.Request) {
	req, _, err := readConfirm(w, r)
	if err == nil && req.Manifest == "" {
		err = errNoManifest
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, remote.CodeInvalid, err.Error())
		return
	}
	binding, round := roundInPath(r)
	if err := h.ConfirmRound(r.Context(), "", binding, round, req); err != nil {
		writeCollectErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}
