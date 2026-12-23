package doctor

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
)

// TestMachinesThatComeAndGoWhileDoctorLooks has a machine join and be taken out all the while, as
// commands of another process do. Doctor speaks of the machines it read, whichever those are.
func TestMachinesThatComeAndGoWhileDoctorLooks(t *testing.T) {
	t.Parallel()
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01LAPTOP", Label: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	do := func(d *db.DB, fn func(*db.Tx) error) {
		if err := d.Tx(fn); err != nil {
			t.Error(err)
		}
	}
	joins := func(id string) {
		do(d.Private(), func(tx *db.Tx) error { return tx.PeerPut(db.Peer{Machine: id, PairedAt: time.Now()}) })
	}
	for _, id := range []string{"01TOWER", "01ZEN"} {
		other, err := keys.Generate()
		if err != nil {
			t.Fatal(err)
		}
		do(d, func(tx *db.Tx) error {
			return tx.MachinePair(time.Now(), id, id, keys.MarshalPublic(other.Public, ""))
		})
	}
	joins("01TOWER")
	stop, over := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(over)
		for {
			select {
			case <-stop:
				return
			default:
				joins("01ZEN")
				do(d.Private(), func(tx *db.Tx) error { return tx.PeerDelete("01ZEN") })
			}
		}
	}()
	defer func() { close(stop); <-over }()
	for range 500 {
		if news, err := machineNews(d); err != nil || len(news) > 0 {
			t.Fatalf("news = %q, %v", news, err)
		}
	}
}
