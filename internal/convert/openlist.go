package convert

import (
	"errors"
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
)

// openList begins this machine's list of changes in stores that were compared, so no
// store in use is ever without one. It makes the machine's key where the old version had
// none.
func openList(dir, machine string, now time.Time) (err error) {
	d, err := db.Open(dir, db.Options{Machine: machine})
	if err != nil {
		return fmt.Errorf("open the list of changes: %w", err)
	}
	defer func() { err = errors.Join(err, d.Close()) }()
	// The stores were filled row by row, so nothing wrote the order of a list yet, and an
	// order that is written after the list was opened reaches no other machine.
	if err := config.Open(d).NoteOrders(); err != nil {
		return fmt.Errorf("open the list of changes: %w", err)
	}
	if _, err := changes.Open(d, now); err != nil {
		return fmt.Errorf("open the list of changes: %w", err)
	}
	return nil
}
