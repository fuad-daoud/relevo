package machinesync

import (
	"slices"

	"github.com/fuad-daoud/relevo/internal/db"
)

// Held returns the ids of the peers that said they have an entry.
func Held(d *db.DB, list string, number int64) (machines []string, err error) {
	heads, err := d.PeerHeads()
	for _, h := range heads {
		if h.List == list && h.Number >= number {
			machines = append(machines, h.Machine)
		}
	}
	return machines, err
}

// Lacks returns how many entries of the lists here each peer has not said it has, by its id. The
// lists that are stopped between the two, and the peer's own, are none it is to get from here.
func Lacks(d *db.DB) (map[string]int64, error) {
	peers, err := d.Peers()
	if err != nil || len(peers) == 0 {
		return nil, err
	}
	notes, err := d.SyncNotes()
	if err != nil {
		return nil, err
	}
	said, err := d.PeerHeads()
	if err != nil {
		return nil, err
	}
	heads, err := d.ListHeads()
	if err != nil {
		return nil, err
	}
	has := map[[2]string]int64{}
	for _, h := range said {
		has[[2]string{h.Machine, h.List}] = h.Number
	}
	out := map[string]int64{}
	for _, p := range peers {
		for _, h := range heads {
			if h.Machine != p.Machine && !slices.Contains(notes.Stopped[p.Machine], h.List) {
				out[p.Machine] += max(0, h.Number-has[[2]string{p.Machine, h.List}])
			}
		}
	}
	return out, nil
}
