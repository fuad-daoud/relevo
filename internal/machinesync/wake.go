package machinesync

import (
	"context"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
)

// news returns once the lists here are not those with the digest since any more, or with the
// error of ctx. It looks when this process added an entry, and otherwise once every so often for
// the commits of others: only a machine that is connected to another one does.
func (d Deps) news(ctx context.Context, since string, every time.Duration) error {
	commits, err := d.DB.Commits(ctx)
	if err != nil {
		return err
	}
	defer commits.Close()
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		// Before the look, so that an entry which comes after it is not missed.
		added := d.DB.EntryAdded()
		heads, err := changes.Heads(d.DB)
		if err != nil || digest(heads) != since {
			return err
		}
		for look := false; !look; {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-added:
				look = true
			case <-tick.C:
				if look, err = commits.Any(ctx); err != nil {
					return err
				}
			}
		}
	}
}
