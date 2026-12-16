package config

import (
	"bytes"
	"encoding/json"
	"sort"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// stampWrites records a stamp for every syncable item whose value differs
// between two documents, in the transaction of the write. The stamp is per
// item: a section-wide one would let an old edit of one item ride a later
// edit of another. A write that is not a person's edit is not stamped.
func (s *Store) stampWrites(t *db.Tx, before, after Doc) error {
	if s.unstamped {
		return nil
	}
	changed, err := changedItems(before, after)
	if err != nil || len(changed) == 0 {
		return err
	}
	for _, key := range changed {
		stamp, err := hlc.Next(t.Clock(), s.now())
		if err != nil {
			return err
		}
		if err := t.ConfigWriteStampPut(key, stamp.String()); err != nil {
			return err
		}
	}
	return nil
}

// changedItems is the sorted doc keys whose item was added, changed or
// removed between two documents.
func changedItems(before, after Doc) ([]string, error) {
	old, err := itemsOf(before, true)
	if err != nil {
		return nil, err
	}
	cur, err := itemsOf(after, true)
	if err != nil {
		return nil, err
	}
	var keys []string
	for key, item := range cur {
		if prev, held := old[key]; !held || !sameJSON(prev, item) {
			keys = append(keys, key)
		}
	}
	for key := range old {
		if _, held := cur[key]; !held {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y bytes.Buffer
	if json.Compact(&x, a) != nil || json.Compact(&y, b) != nil {
		return bytes.Equal(a, b)
	}
	return bytes.Equal(x.Bytes(), y.Bytes())
}
