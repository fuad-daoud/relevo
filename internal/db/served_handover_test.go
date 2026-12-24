package db

import (
	"errors"
	"testing"
)

// TestOnlyARemovedBindingThatWaitsIsHandedOver pins the condition of the write itself,
// which holds also when something changed after the caller looked, and that all rounds
// follow their binding, also one that the old client has.
func TestOnlyARemovedBindingThatWaitsIsHandedOver(t *testing.T) {
	d := openTestDB(t)
	b := newTestBinding("api", repoSeenAt)
	b.Owner, b.Round, b.ServedClosed = "c1", 3, 2
	id := saveBinding(t, d, b)
	saveRounds(t, d, newTestRound(id, 1, OutcomeReported), newTestRound(id, 2, OutcomeReported))
	next := liveBinding(t, d, "c1", "api")
	next.Owner, next.Name, next.LinkID = "c2", "api-lost", id
	give := func(from string) error {
		return d.Tx(func(tx *Tx) error { return tx.ServedHandOver(next, from) })
	}
	refused := func(what, from string) {
		t.Helper()
		if err := give(from); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s = %v, want ErrInvalid", what, err)
		}
	}
	refused("a live one", "c1")
	inTx(t, d, func(tx *Tx) error { return tx.BindingRemove(id, repoSeenAt) })
	refused("another client's", "c3")
	confirmRound(t, d, id, 1)
	confirmRound(t, d, id, 2)
	refused("one its client has", "c1")
	inTx(t, d, func(tx *Tx) error { return tx.ServedUnconfirm(id, 2) })
	if err := give("c1"); err != nil {
		t.Fatal(err)
	}
	handed, err := d.HandedOver()
	if err != nil || len(handed) != 1 || handed[0].Owner != "c2" || handed[0].Name != "api-lost" {
		t.Errorf("HandedOver = %+v, %v", handed, err)
	}
	var moved int
	if err := d.sqlDB.QueryRow(`SELECT COUNT(*) FROM round WHERE binding_id = ? AND owner = 'c2' AND binding_name = 'api-lost'`, id).Scan(&moved); err != nil || moved != 2 {
		t.Errorf("%d rounds went with the binding, %v, want both", moved, err)
	}
}
