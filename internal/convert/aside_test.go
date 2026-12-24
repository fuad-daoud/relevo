package convert

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
)

// addRound has a machine's binding run round n in the stores in dir.
func addRound(t *testing.T, dir, machine, name string, n int, started string) {
	t.Helper()
	change(t, db.SharedPath(dir), `INSERT INTO round (binding_id, number, machine, binding_name, started_at, outcome)
		SELECT id, ?, machine, name, ?, 'done' FROM binding WHERE machine = ? AND name = ? AND EXISTS (SELECT 1 FROM round WHERE binding_id = id)
		ORDER BY id LIMIT 1`, n, started, machine, name)
}

// TestUpgradeAgainListsRoundsOnlyInTheSetAsideStore upgrades, goes back and upgrades again,
// with a round of each version in between.
func TestUpgradeAgainListsRoundsOnlyInTheSetAsideStore(t *testing.T) {
	root := stateRoot(t, everything(t))
	before := oldFiles(t, root)
	if rep := requireRuns(t, quick(root)); len(rep.Aside) != 0 {
		t.Errorf("without a folder that was set aside there are rounds in one: %v", rep.Aside)
	}
	stores := filepath.Join(root, ".stores")
	addRound(t, stores, oldfixture.Self, "older", 8, "2026-11-20T10:00:00.000Z")
	addRound(t, stores, oldfixture.Self, "older", 9, "2026-11-21T10:00:00.000Z")
	addRound(t, stores, oldfixture.Other, "api", 9, "2026-11-21T10:00:00.000Z")

	aside, err := SetAside(context.Background(), quick(root))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, asidePrefix+clock().UTC().Format(folderTime)); aside != want {
		t.Errorf("set aside in %s, want %s", aside, want)
	}
	if needed, err := Needed(root); err != nil || !needed {
		t.Fatalf("after setting the stores aside: needed %v, %v", needed, err)
	}
	requireUntouched(t, root, before)

	// The old version goes on, and gives its next round a number the new one had used.
	write(t, filepath.Join(root, oldSharedFile), `INSERT INTO round (id, binding_id, number, started_at, outcome, switches)
		VALUES ('his-older-r8', 'his-older', 8, '2026-11-25T10:00:00.000Z', 'done', 0)`)

	second := filepath.Join(root, asidePrefix+"20261205T000000.000Z")
	o := quick(root)
	o.Now = func() time.Time { return clock().AddDate(0, 0, 9) }
	if err := os.Mkdir(second, 0o700); err != nil { // one that cannot be read is no reason to stop
		t.Fatal(err)
	}
	if err := os.WriteFile(db.SharedPath(second), []byte("no database"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := requireRuns(t, o)
	want := []AsideRound{{aside, "older", 8, "2026-11-20T10:00:00.000Z"}, {aside, "older", 9, "2026-11-21T10:00:00.000Z"}}
	if !slices.Equal(rep.Aside, want) {
		t.Errorf("only set aside: %v\nwant %v", rep.Aside, want)
	}
	if !slices.ContainsFunc(rep.Notes, func(note string) bool { return strings.Contains(note, second) }) {
		t.Errorf("no note about the folder that cannot be read: %q", rep.Notes)
	}
	text, err := os.ReadFile(ReportPath(root))
	if err != nil || !strings.Contains(string(text), "older round 9 of 2026-11-21T10:00:00.000Z, in "+aside) {
		t.Errorf("the report in the stores: %v\n%s", err, text)
	}
	if _, err := os.Stat(db.SharedPath(aside)); err != nil {
		t.Errorf("the folder that was set aside: %v", err)
	}
}

func TestSettingAsideNeedsSomethingToGoBackTo(t *testing.T) {
	empty := t.TempDir()
	if _, err := SetAside(context.Background(), quick(empty)); !errors.Is(err, ErrNotNow) {
		t.Errorf("without stores: %v", err)
	}
	root := stateRoot(t, oldfixture.Spec{})
	if _, err := SetAside(context.Background(), quick(root)); !errors.Is(err, ErrNotNow) {
		t.Errorf("before a conversion: %v", err)
	}
	if rep, err := Run(context.Background(), quick(root)); err != nil || rep == nil {
		t.Fatal(rep, err)
	}
	if err := os.Remove(filepath.Join(root, oldSharedFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := SetAside(context.Background(), quick(root)); !errors.Is(err, ErrNotNow) {
		t.Errorf("without the old databases: %v", err)
	}
	if _, err := os.Stat(db.SharedPath(filepath.Join(root, ".stores"))); err != nil {
		t.Errorf("the stores are not in their place: %v", err)
	}
}

func TestSettingAsideWaitsForAConversion(t *testing.T) {
	root := stateRoot(t, oldfixture.Spec{})
	done := make(chan error, 1)
	o := quick(root)
	o.Step = func(step string) error {
		if step != StepHeld {
			return nil
		}
		waits := make(chan struct{})
		other := quick(root)
		other.Progress = func(string) { close(waits) }
		go func() {
			_, err := SetAside(context.Background(), other)
			done <- err
		}()
		<-waits
		return nil
	}
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Errorf("SetAside after the conversion it waited for: %v", err)
	}
	if needed, err := Needed(root); err != nil || !needed {
		t.Errorf("needed = %v, %v", needed, err)
	}
}

func TestAnOldVersionThatRanAfterwardsIsNoticed(t *testing.T) {
	later := time.Date(2026, 12, 1, 9, 30, 0, 0, time.Local)
	for name, tc := range map[string]struct {
		do   func(t *testing.T, root string)
		want string
	}{
		"nobody": {func(*testing.T, string) {}, ""},
		"a copy has another time": {func(t *testing.T, root string) {
			if err := os.Chtimes(filepath.Join(root, oldSharedFile), later, later); err != nil {
				t.Fatal(err)
			}
		}, ""},
		"somebody looked": {func(t *testing.T, root string) {
			for _, side := range []string{"-shm"} {
				if err := os.WriteFile(filepath.Join(root, oldLocalFile+side), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}, ""},
		"a longer log": {func(t *testing.T, root string) {
			path := filepath.Join(root, oldSharedFile+"-wal")
			appendTo(t, path, "more")
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
		}, "relevo.db-wal was written on 2026-12-01 09:30:00"},
		"other bytes of one size": {func(t *testing.T, root string) {
			path := filepath.Join(root, oldLocalFile)
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			body[len(body)-1]++
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
		}, "relevo-local.db was written on "},
		"a log that is gone": {func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, oldLocalFile+"-wal")); err != nil {
				t.Fatal(err)
			}
		}, "relevo-local.db-wal is gone"},
		"the old databases were deleted": {func(t *testing.T, root string) {
			for _, name := range []string{oldSharedFile, oldLocalFile} {
				if err := os.Remove(filepath.Join(root, name)); err != nil {
					t.Fatal(err)
				}
			}
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			root := stateRoot(t, oldfixture.Spec{Shared: boundAs(t, "rec-a", "a")})
			if got, err := OldChange(root); got != "" || err != nil {
				t.Errorf("before a conversion: %q, %v", got, err)
			}
			if rep, err := Run(context.Background(), quick(root)); err != nil || rep == nil {
				t.Fatal(rep, err)
			}
			tc.do(t, root)
			got, err := OldChange(root)
			if err != nil || !strings.HasPrefix(got, tc.want) || (got == "") != (tc.want == "") {
				t.Errorf("OldChange = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

// TestWhatTheStoresWereMadeFromIsRead has old files without logs, which stay without, and
// then a record of them that cannot be read: that says so, and nothing is taken for a change.
func TestWhatTheStoresWereMadeFromIsRead(t *testing.T) {
	root := fixture(t, oldfixture.Spec{Shared: boundAs(t, "rec-a", "a")})
	if rep, err := Run(context.Background(), quick(root)); err != nil || rep == nil {
		t.Fatal(rep, err)
	}
	for _, name := range []string{oldSharedFile + "-wal", oldLocalFile + "-wal"} {
		if _, err := os.Stat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if got, err := OldChange(root); got != "" || err != nil {
		t.Errorf("OldChange = %q, %v", got, err)
	}
	change(t, db.SharedPath(db.StoresDir(root)), `UPDATE store_meta SET value = '{' WHERE key = ?`, convertedFromKey)
	if got, err := OldChange(root); got != "" || err == nil || !strings.Contains(err.Error(), "made from") {
		t.Errorf("OldChange = %q, %v", got, err)
	}
}

func TestANewLogBesideTheOldDatabaseIsNoticed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db-wal")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := changeOf(path, fingerprint{}, false); got != "" || err != nil {
		t.Errorf("an empty one: %q, %v", got, err)
	}
	appendTo(t, path, "x")
	if got, err := changeOf(path, fingerprint{}, false); !strings.Contains(got, "was written") || err != nil {
		t.Errorf("one with data: %q, %v", got, err)
	}
}
