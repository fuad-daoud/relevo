package availability

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/hlc"
	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// baseTime is the instant every moved test's fixed clock reports.
var baseTime = time.Unix(1757000000, 0).UTC()

const (
	testOpencodeRef = "opencode/test/m"
	testClaudeRef   = "claude/test/m"
	testAgyRef      = "agy/test/m"
)

// testCandidatesJSON mirrors the shape of the three aliases DefaultTable used
// to ship, plus a reviewer on claude, so migrated tests keep their meaning:
// opencode and agy serve builder only; claude serves both.
const testCandidatesJSON = `[
  {"harness":"opencode","provider":"test","model":"m","roles":["builder"]},
  {"harness":"claude","provider":"test","model":"m","roles":["builder","reviewer"]},
  {"harness":"agy","provider":"test","model":"m","roles":["builder"],"extra_args":["--dangerously-skip-permissions"]}
]`

// testTwoProviderJSON has builders on two providers, so a rate limit on one
// leaves the other ungated.
const testTwoProviderJSON = `[
  {"harness":"opencode","provider":"test","model":"m","roles":["builder"]},
  {"harness":"claude","provider":"test","model":"m","roles":["builder","reviewer"]},
  {"harness":"agy","provider":"other","model":"m","roles":["builder"]}
]`

// candidateSet loads a candidate set from a JSON body, for tests that need a
// specific configuration without a file in the repo.
func candidateSet(t *testing.T, body string) *candidate.Set {
	t.Helper()
	path := filepath.Join(t.TempDir(), "candidates.json")
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatalf("write candidate set fixture: %v", err)
	}
	set, err := candidate.Load(path)
	if err != nil {
		t.Fatalf("load candidate set fixture: %v", err)
	}
	return set
}

// testStores is the machine database a Deps keeps its gates and histories in.
func testStores(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "m1"})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// seedLimits stores entries as their own writes left them, with no line in the history.
// The value of each subject is written whole, so it can hold what Record refuses.
func seedLimits(t *testing.T, d Deps, entries ...Entry) {
	t.Helper()
	bySubject := map[string]Ledger{}
	var subjects []string
	for _, e := range entries {
		if _, ok := bySubject[e.Subject]; !ok {
			subjects = append(subjects, e.Subject)
		}
		bySubject[e.Subject] = bySubject[e.Subject].Append(e)
	}
	for _, s := range subjects {
		value, err := encode(bySubject[s])
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if bySubject[s].Entries[0].Kind == RateLimited {
			seedShared(t, d.History, s, string(value))
		} else {
			seedLocal(t, d.History, s, string(value))
		}
	}
}

func seedShared(t *testing.T, d *db.DB, subject, value string) {
	t.Helper()
	if err := d.Tx(func(tx *db.Tx) error {
		stamp, err := hlc.Next(tx.Clock(), baseTime)
		if err != nil {
			return err
		}
		_, err = tx.LimitPut(db.Limit{Subject: subject, Value: json.RawMessage(value), Stamp: stamp, UpdatedAt: baseTime})
		return err
	}); err != nil {
		t.Fatalf("seed the limits of %s: %v", subject, err)
	}
}

func seedLocal(t *testing.T, d *db.DB, subject, value string) {
	t.Helper()
	if err := d.Private().Tx(func(tx *db.Tx) error { return tx.LocalLimitPut("", subject, json.RawMessage(value)) }); err != nil {
		t.Fatalf("seed the local limits of %s: %v", subject, err)
	}
}

// testDeps builds the Deps the moved tests run against: a temp store, the test
// candidate set, a real database and a fixed clock.
func testDeps(t *testing.T) Deps {
	t.Helper()
	set := candidateSet(t, testCandidatesJSON)
	reg, err := roles.Build(nil, set, policy.Policy{})
	if err != nil {
		t.Fatalf("roles.Build: %v", err)
	}
	stores := testStores(t)
	return Deps{
		Store:        storetest.New(t),
		Candidates:   set,
		Gates:        MachineGates(stores),
		History:      stores,
		Now:          func() time.Time { return baseTime },
		RoleRegistry: func() *roles.Registry { return reg },
	}
}

// stepNow is d with a clock that moves one millisecond at each reading: rows of one time
// are read in any order, so a test that names a row by its place gives each its own.
func stepNow(d Deps) Deps {
	var steps atomic.Int64
	d.Now = func() time.Time { return baseTime.Add(time.Duration(steps.Add(1)) * time.Millisecond) }
	return d
}

// testDepsWith is testDeps against a caller's own candidate set, for the tests
// that need a specific configuration rather than the shared three-ref one.
func testDepsWith(t *testing.T, set *candidate.Set) Deps {
	t.Helper()
	reg, err := roles.Build(nil, set, policy.Policy{})
	if err != nil {
		t.Fatalf("roles.Build: %v", err)
	}
	stores := testStores(t)
	return Deps{
		Store:        storetest.New(t),
		Candidates:   set,
		Gates:        MachineGates(stores),
		History:      stores,
		Now:          func() time.Time { return baseTime },
		RoleRegistry: func() *roles.Registry { return reg },
	}
}
