package dbtest

import (
	"fmt"
	"slices"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
)

// Entries returns this machine's whole list in d, checked as another machine would: the
// numbers run from 1 without a gap and each entry follows the one before it.
func Entries(t testing.TB, d *db.DB) []entry.Entry {
	t.Helper()
	list, err := entries(d)
	if err != nil {
		t.Fatalf("this machine's list: %v", err)
	}
	return list
}

func entries(d *db.DB) (out []entry.Entry, err error) {
	own, ok, err := ownList(d)
	if err != nil || !ok {
		return nil, err
	}
	var prev [32]byte
	for {
		// A small bound, so that every test reads in several parts.
		part, err := d.ListRead(own.List, int64(len(out)), 1<<30, 4096)
		if err != nil || len(part) == 0 {
			return out, err
		}
		for _, e := range part {
			if want := int64(len(out)) + 1; e.Number != want {
				return nil, fmt.Errorf("entry %d follows entry %d", e.Number, len(out))
			}
			if err := entry.Verify(own.PublicKey, prev, e); err != nil {
				return nil, err
			}
			prev, out = e.Hash, append(out, e)
		}
	}
}

// said is the entries of each machine, in the order it made them.
func said(d *db.DB) (map[string][]entry.Entry, error) {
	heads, err := d.ListHeads()
	if err != nil {
		return nil, err
	}
	out := map[string][]entry.Entry{}
	for _, h := range heads {
		list, err := d.ListRead(h.List, 0, 1<<30, 1<<30)
		if err != nil {
			return nil, err
		}
		out[h.Machine] = list
	}
	return out, nil
}

// ownList is this machine's list, ok false before the first entry opened it.
func ownList(d *db.DB) (own entry.Head, ok bool, err error) {
	heads, err := d.ListHeads()
	i := slices.IndexFunc(heads, func(h entry.Head) bool { return h.Machine == d.Machine() })
	if err != nil || i < 0 {
		return own, false, err
	}
	return heads[i], true, nil
}
