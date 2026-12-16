package availability

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/db"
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

// testGates returns a Gates handle over a real temp database.
func testGates(t *testing.T) db.KV {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// testHistory is what a Deps writes its history rows into and reads them back
// from. It is not the stores of testGates, so a row that went through the wrong
// field of the Deps is missing.
func testHistory(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "m1"})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// testDeps builds the Deps the moved tests run against: a temp store, the test
// candidate set, a real gates database, a real history and a fixed clock.
func testDeps(t *testing.T) Deps {
	t.Helper()
	set := candidateSet(t, testCandidatesJSON)
	reg, err := roles.Build(nil, set, policy.Policy{})
	if err != nil {
		t.Fatalf("roles.Build: %v", err)
	}
	return Deps{
		Store:        storetest.New(t),
		Candidates:   set,
		Gates:        testGates(t),
		History:      testHistory(t),
		Now:          func() time.Time { return baseTime },
		RoleRegistry: func() *roles.Registry { return reg },
	}
}

// testDepsWith is testDeps against a caller's own candidate set, for the tests
// that need a specific configuration rather than the shared three-ref one.
func testDepsWith(t *testing.T, set *candidate.Set) Deps {
	t.Helper()
	reg, err := roles.Build(nil, set, policy.Policy{})
	if err != nil {
		t.Fatalf("roles.Build: %v", err)
	}
	return Deps{
		Store:        storetest.New(t),
		Candidates:   set,
		Gates:        testGates(t),
		History:      testHistory(t),
		Now:          func() time.Time { return baseTime },
		RoleRegistry: func() *roles.Registry { return reg },
	}
}

// badJSONKV returns invalid bytes for every key, so a reader hits the decode
// failure a hand-edited file causes.
type badJSONKV struct{}

func (badJSONKV) KVGet(string) ([]byte, bool, error) { return []byte("not json"), true, nil }
func (badJSONKV) KVPut(string, []byte) error         { return nil }
func (badJSONKV) KVDelete(string) error              { return nil }
