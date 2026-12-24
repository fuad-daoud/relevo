package relevo

import (
	"context"
	"errors"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// adopt makes this machine's own binding for a round that the server's admin gave it
// after the machine that asked for it was lost. It lies off the live list, and
// holds what is collected, in this machine's clone of the repository.
func (c roundCollector) adopt(ctx context.Context, w remote.UnconfirmedRound) error {
	if w.HandedOver == nil || w.ClientBindingID != w.Binding || !recordIDRe.MatchString(w.Binding) {
		return nil
	}
	if _, err := c.rt.Store.Copy(store.KeptID(w.Binding, c.me)); !errors.Is(err, store.ErrNotFound) {
		return err
	}
	repo, err := c.cloneOf(ctx, w.HandedOver.RepoID)
	if err != nil {
		return fmt.Errorf("%q was given to this machine: %w", w.Name, err)
	}
	return c.keep(ctx, w, store.Binding{
		RecordID: store.KeptID(w.Binding, c.me), CWD: repo, Repo: repo,
		Builder: store.Endpoint{Mode: store.ModeRemote, Server: c.server, AgentName: w.Name},
	})
}

// keep stores b as this machine's own binding for what w describes.
func (c roundCollector) keep(ctx context.Context, w remote.UnconfirmedRound, b store.Binding) error {
	b.Name, b.Round, b.State, b.CreatedAt, b.Link = w.Name, w.Round, store.StateDone, w.ClosedAt, &store.RemoteLink{ID: w.Binding}
	if h := w.HandedOver; h != nil {
		b.Role, b.Shape, b.Feature, b.Ticket = h.Role, h.Shape, h.Feature, h.Ticket
	}
	if b.Repo != "" {
		b.RepoRef = captureRepo(ctx, c.rt, b.Repo)
	}
	return c.rt.Store.WithLock(func(tx *store.Tx) error { return tx.SaveRemoved(b, c.server) })
}

// cloneOf finds the working copy of a repository among those relevo knows here.
func (c roundCollector) cloneOf(ctx context.Context, repoID string) (string, error) {
	clones, err := c.rt.Store.Clones()
	if err != nil {
		return "", err
	}
	for _, dir := range clones {
		if id, ok, err := RepoKey(ctx, c.rt.Git, dir); err == nil && ok && id == repoID {
			return dir, nil
		}
	}
	return "", errors.New("relevo knows no clone of its repository here; bind something in one, and it is collected")
}
