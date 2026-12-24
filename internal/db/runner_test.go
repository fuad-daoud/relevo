package db

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func starting(binding string, round int, part, owner string) Runner {
	return Runner{
		Key: RunnerKey{Binding: binding, Round: round, Part: part}, Owner: owner,
		Token: "token-" + binding + part, Unit: "unit", Site: "site", Log: "/log",
		At: time.Date(2026, 10, 1, 12, 0, round, 0, time.UTC), Intent: `{"x":1}`,
	}
}

func TestRunnerRows(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	r := starting("b1", 1, "round", "")
	if err := d.RunnerStart(r); err != nil {
		t.Fatal(err)
	}
	if got, err := d.RunnersOf("b1"); err != nil || !reflect.DeepEqual(got, []Runner{r}) {
		t.Fatalf("RunnersOf = %+v, %v, want %+v", got, err, r)
	}

	// The same part of another round is refused as long as the first may run.
	if err := d.RunnerStart(starting("b1", 2, "round", "")); !errors.Is(err, ErrRunnerOpen) {
		t.Errorf("a second start = %v, want ErrRunnerOpen", err)
	}
	for _, other := range []Runner{starting("b1", 1, "gate", ""), starting("b2", 1, "round", "tenant")} {
		if err := d.RunnerStart(other); err != nil {
			t.Errorf("RunnerStart(%+v) = %v", other.Key, err)
		}
	}
	if err := d.RunnerRunning(r.Key, 7, 70); err != nil {
		t.Fatal(err)
	}
	if err := d.RunnerStart(starting("b1", 1, "round", "")); !errors.Is(err, ErrRunnerOpen) {
		t.Errorf("a start over one that runs and is not saved = %v, want ErrRunnerOpen", err)
	}
	open, err := d.RunnersOpen("")
	if err != nil || len(open) != 2 || open[1].Key != r.Key || !open[1].Running || open[1].PID != 7 || open[1].StartedAt != 70 {
		t.Errorf("RunnersOpen = %+v, %v, want the gate and then the round of this owner", open, err)
	}

	if err := d.RunnerSettled(r.Key, 8, 80); err != nil {
		t.Fatal(err)
	}
	if err := d.RunnersDeleteSettled("b1"); err != nil {
		t.Fatal(err)
	}
	if got, err := d.RunnersOf("b1"); err != nil || len(got) != 1 || got[0].Key.Part != "gate" {
		t.Errorf("rows = %+v, %v, want the open gate alone", got, err)
	}
	if err := d.RunnerDelete(RunnerKey{Binding: "b1", Round: 1, Part: "gate"}); err != nil {
		t.Fatal(err)
	}
	if got, err := d.RunnersOf("b1"); err != nil || len(got) != 0 {
		t.Errorf("rows = %+v, %v, want none", got, err)
	}
}

// TestASettledRunnerIsReplaced: a gate that is run again keeps its round and its part.
func TestASettledRunnerIsReplaced(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	r := starting("b1", 1, "gate", "")
	if err := errors.Join(d.RunnerStart(r), d.RunnerSettled(r.Key, 7, 70)); err != nil {
		t.Fatal(err)
	}
	r.Token = "second"
	if err := d.RunnerStart(r); err != nil {
		t.Fatal(err)
	}
	if got, err := d.RunnersOf("b1"); err != nil || !reflect.DeepEqual(got, []Runner{r}) {
		t.Errorf("RunnersOf = %+v, %v, want only the second start", got, err)
	}
}

// TestNoRunnerColumnIsShared pins that the rows stay off the file other machines see.
func TestNoRunnerColumnIsShared(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	var n int
	if err := d.sqlDB.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name LIKE 'runner%' OR sql LIKE '%log_path%'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d runner objects in the shared file, %v", n, err)
	}
}

func TestRunnerErrorsNameTheRowAndNotItsToken(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	r := starting("b1", 1, "round", "")
	if _, err := d.Private().sqlDB.Exec(`DROP TABLE runner`); err != nil {
		t.Fatal(err)
	}
	_, open := d.RunnersOpen("")
	_, of := d.RunnersOf("b1")
	for what, err := range map[string]error{
		"start": d.RunnerStart(r), "running": d.RunnerRunning(r.Key, 1, 1), "settled": d.RunnerSettled(r.Key, 1, 1),
		"delete": d.RunnerDelete(r.Key), "delete all": d.RunnersDeleteSettled("b1"), "open": open, "of": of,
	} {
		if err == nil || strings.Contains(err.Error(), r.Token) {
			t.Errorf("%s without a table = %v, want an error without the token", what, err)
		}
	}
}
