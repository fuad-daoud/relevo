package db

import (
	"context"
	"testing"
)

// TestAKeptStatementAnswersWithWhatIsThereNow pins LiveBinding's statement: it is parsed
// once, every call sees what another process saved since the last one, also after a call
// that found nothing, and between calls it holds no snapshot that would keep the
// write-ahead log from being folded into the file.
func TestAKeptStatementAnswersWithWhatIsThereNow(t *testing.T) {
	d := openTestDB(t)
	other := directOpen(t, d.Dir(), Options{})
	if _, ok, err := d.LiveBinding("", "api"); err != nil || ok {
		t.Fatalf("LiveBinding = %v, %v, want none yet", ok, err)
	}
	kept := d.liveBinding.stmt
	b := newTestBinding("api", repoSeenAt)
	for round := 1; round <= 3; round++ {
		b.Round = round
		saveBinding(t, other, b)
		if got, ok, err := d.LiveBinding("", "api"); err != nil || !ok || got.Round != round {
			t.Errorf("LiveBinding = round %d, %v, %v, want %d", got.Round, ok, err, round)
		}
		var busy, frames, folded int
		if err := other.sqlDB.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &folded); err != nil || busy != 0 {
			t.Errorf("checkpoint after round %d: busy %d, %v, want nobody reading", round, busy, err)
		}
	}
	if kept == nil || d.liveBinding.stmt != kept {
		t.Error("the statement was parsed again")
	}

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, _, err := d.LiveBinding("", "api"); err == nil {
		t.Error("a closed handle still answers")
	}
}

// TestAStatementThatFailedIsParsedAgain pins that one bad moment is not the answer for
// the rest of the handle's life.
func TestAStatementThatFailedIsParsedAgain(t *testing.T) {
	d, ctx := openTestDB(t), context.Background()
	gone, stop := context.WithCancel(ctx)
	stop()
	var k keptStmt
	if _, err := k.on(gone, d.sqlDB, `SELECT 1`); err == nil {
		t.Fatal("a cancelled parse gave no error")
	}
	stmt, err := k.on(ctx, d.sqlDB, `SELECT 1`)
	if err != nil {
		t.Fatalf("on: %v", err)
	}
	var one int
	if err := stmt.QueryRow().Scan(&one); err != nil || one != 1 {
		t.Errorf("the statement gives %d, %v", one, err)
	}
}
