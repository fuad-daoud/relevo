package db

import (
	"testing"
	"time"
)

// putChainMember writes one member row in its own transaction.
func putChainMember(t *testing.T, d *DB, m ChainMemberRow) {
	t.Helper()
	if err := d.Tx(func(tx *Tx) error { return tx.ChainMembersPut(m.ChainID, []ChainMemberRow{m}) }); err != nil {
		t.Fatalf("ChainMembersPut(%+v): %v", m, err)
	}
}

// putChainCheck writes one check row in its own transaction.
func putChainCheck(t *testing.T, d *DB, c ChainCheckRow) {
	t.Helper()
	if err := d.Tx(func(tx *Tx) error { return tx.ChainCheckPut(c) }); err != nil {
		t.Fatalf("ChainCheckPut(%+v): %v", c, err)
	}
}

// TestChainMemberLookupPrefersTable pins the lookup order: a binding the member
// table names resolves to that chain even when another chain's legacy columns
// also name it.
func TestChainMemberLookupPrefersTable(t *testing.T) {
	d := openTestDB(t)
	first := testChain("one")
	first.Reviewer = "shared"
	putChain(t, d, first)
	second := testChain("two")
	putChain(t, d, second)

	putChainMember(t, d, ChainMemberRow{ChainID: second.ID, Binding: "shared", Actor: "reviewer", Seq: 1})

	got, ok, err := d.ChainGetByMember("", "shared")
	if err != nil || !ok {
		t.Fatalf("ChainGetByMember(shared) = (found %v, err %v), want (true, nil)", ok, err)
	}
	if got.ID != second.ID {
		t.Errorf("ChainGetByMember(shared) id = %s, want the table's chain %s", got.ID, second.ID)
	}

	// A binding only the table names is found too.
	putChainMember(t, d, ChainMemberRow{ChainID: second.ID, Binding: "table-only", Actor: "builder", Seq: 0})
	if _, ok, err := d.ChainGetByMember("", "table-only"); err != nil || !ok {
		t.Errorf("ChainGetByMember(table-only) = (found %v, err %v), want (true, nil)", ok, err)
	}
}

// TestChainGetByMemberFallsBackToLegacyColumns pins that a chain written
// without member rows still resolves through any of its four legacy columns.
func TestChainGetByMemberFallsBackToLegacyColumns(t *testing.T) {
	d := openTestDB(t)
	c := testChain("x")
	putChain(t, d, c)

	for _, member := range []string{c.Builder, c.Reviewer, c.Planner, c.Security} {
		got, ok, err := d.ChainGetByMember("", member)
		if err != nil || !ok {
			t.Fatalf("ChainGetByMember(%q) = (found %v, err %v), want (true, nil)", member, ok, err)
		}
		if got.ID != c.ID {
			t.Errorf("ChainGetByMember(%q) id = %s, want %s", member, got.ID, c.ID)
		}
	}

	if _, ok, err := d.ChainGetByMember("", "nobody"); err != nil || ok {
		t.Errorf("ChainGetByMember(nobody) = (found %v, err %v), want (false, nil)", ok, err)
	}
}

// TestADeletedChainKeepsItsHistory pins that ChainDelete removes the
// chain's member and check rows, which carry no foreign key of their own.
func TestADeletedChainKeepsItsHistory(t *testing.T) {
	d := openTestDB(t)
	c := testChain("x")
	putChain(t, d, c)
	putChainMember(t, d, ChainMemberRow{ChainID: c.ID, Binding: "x-rev", Actor: "reviewer", Seq: 1})
	putChainCheck(t, d, ChainCheckRow{ChainID: c.ID, Run: 1, Step: "check", Command: "make check",
		Result: "green", CreatedAt: time.Now().UTC().Truncate(time.Millisecond)})

	if err := d.Tx(func(tx *Tx) error { return tx.ChainDelete("", "x") }); err != nil {
		t.Fatalf("ChainDelete: %v", err)
	}

	if _, ok, err := d.ChainGet("", "x"); err != nil || ok {
		t.Errorf("ChainGet after delete = (found %v, err %v), want (false, nil)", ok, err)
	}
	if list, err := d.ChainList(""); err != nil || len(list) != 0 {
		t.Errorf("ChainList after delete = (%+v, %v), want none", list, err)
	}
	if _, ok, err := d.ChainGetByMember("", "x-rev"); err != nil || ok {
		t.Errorf("ChainGetByMember after delete = (found %v, err %v), want (false, nil)", ok, err)
	}
	members, err := d.ChainMembers(c.ID)
	if err != nil || len(members) != 1 {
		t.Errorf("ChainMembers after delete = (%+v, %v), want the member kept", members, err)
	}
	if _, ok, err := d.ChainCheckGet(c.ID, 1); err != nil || !ok {
		t.Errorf("ChainCheckGet after delete = (found %v, err %v), want the check kept", ok, err)
	}

	again := testChain("x")
	putChain(t, d, again)
	if got, ok, err := d.ChainGet("", "x"); err != nil || !ok || got.ID != again.ID {
		t.Errorf("ChainGet = (%s, %v, %v), want the new chain of the name", got.ID, ok, err)
	}
	if members, err := d.ChainMembers(again.ID); err != nil || len(members) != 0 {
		t.Errorf("the new chain has members %+v, %v, want none of the old one's", members, err)
	}
}

// TestChainCheckNextRunIsMonotonic pins the run allocator: it is one past the
// highest recorded run, so a re-run never reuses a number.
func TestChainCheckNextRunIsMonotonic(t *testing.T) {
	d := openTestDB(t)
	c := testChain("x")
	putChain(t, d, c)

	next := func() int {
		t.Helper()
		var run int
		if err := d.Tx(func(tx *Tx) error {
			var err error
			run, err = tx.ChainCheckNextRun(c.ID)
			return err
		}); err != nil {
			t.Fatalf("ChainCheckNextRun: %v", err)
		}
		return run
	}

	if got := next(); got != 1 {
		t.Fatalf("first next run = %d, want 1", got)
	}
	for _, run := range []int{1, 2, 5} {
		putChainCheck(t, d, ChainCheckRow{ChainID: c.ID, Run: run, Step: "check", Command: "make check",
			CreatedAt: time.Now().UTC().Truncate(time.Millisecond)})
		if got, want := next(), run+1; got != want {
			t.Fatalf("next run after %d = %d, want %d", run, got, want)
		}
	}

	got, ok, err := d.ChainCheckGet(c.ID, 5)
	if err != nil || !ok {
		t.Fatalf("ChainCheckGet(5) = (found %v, err %v), want (true, nil)", ok, err)
	}
	if got.Command != "make check" || got.Step != "check" {
		t.Errorf("ChainCheckGet(5) = %+v, want the stored check", got)
	}
}

// TestChainCustomColumnsRoundTrip pins that the custom-workflow columns survive
// a put and a get on a database that carries them.
func TestChainCustomColumnsRoundTrip(t *testing.T) {
	d := openTestDB(t)
	c := testChain("x")
	c.WorkflowJSON = []byte(`{"name":"default"}`)
	c.StateJSON = []byte(`{"status":"running"}`)
	c.Parent = "super"
	putChain(t, d, c)

	got, ok, err := d.ChainGet("", "x")
	if err != nil || !ok {
		t.Fatalf("ChainGet(x) = (found %v, err %v), want (true, nil)", ok, err)
	}
	if string(got.WorkflowJSON) != `{"name":"default"}` || string(got.StateJSON) != `{"status":"running"}` || got.Parent != "super" {
		t.Errorf("custom columns = %s/%s/%q, want the stored values", got.WorkflowJSON, got.StateJSON, got.Parent)
	}
}
