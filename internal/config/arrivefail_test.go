package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// failingApplier is the memory applier with one call that fails.
type failingApplier struct {
	*memApplier
	call string
	err  error
}

func (f failingApplier) failure(call string) error {
	if call == f.call {
		return f.err
	}
	return nil
}

func (f failingApplier) ReadHookFile(path string) ([]byte, bool, error) {
	if err := f.failure("read hook"); err != nil {
		return nil, false, err
	}
	return f.memApplier.ReadHookFile(path)
}

func (f failingApplier) WriteHookFile(path string, data []byte, exec bool) (bool, error) {
	if err := f.failure("write hook"); err != nil {
		return false, err
	}
	return f.memApplier.WriteHookFile(path, data, exec)
}

func (f failingApplier) AgentFilePath(kind, agent string) (string, error) {
	if err := f.failure("find agent"); err != nil {
		return "", err
	}
	return f.memApplier.AgentFilePath(kind, agent)
}

func (f failingApplier) ReadAgentFile(path string) ([]byte, bool, error) {
	if err := f.failure("read agent"); err != nil {
		return nil, false, err
	}
	return f.memApplier.ReadAgentFile(path)
}

func (f failingApplier) WriteAgentFile(path string, data []byte) (bool, error) {
	if err := f.failure("write agent"); err != nil {
		return false, err
	}
	return f.memApplier.WriteAgentFile(path, data)
}

const (
	arrivingHook  = `{"files":{"hooks/PreToolUse.d/check.sh":{"contents":"eA==","exec":true}}}`
	arrivingAgent = `{"shape":"writer","native":{"claude":{"agent":"n"}},"files":{"claude":"aGk="}}`
)

// applyOnce runs ApplyIn in a transaction that rolls back on a failure and on a
// refusal, which is what its comment asks of a caller.
func applyOnce(s *Store, key, value string) (refusal, hard error) {
	errRefused := errors.New("refused")
	err := s.db.Tx(func(tx *db.Tx) error {
		refusal, hard = s.Doc().ApplyIn(tx, key, json.RawMessage(value), "peer")
		if refusal != nil {
			return errRefused
		}
		return hard
	})
	if err != nil && refusal == nil && hard == nil {
		hard = fmt.Errorf("transaction: %w", err)
	}
	return refusal, hard
}

// TestAFileThatCannotLandIsARefusalOnlyWhenThisMachineWillNotTakeIt pins which
// result of ApplyIn each file error is. A failed disk is the second one, so the item
// is tried again and never recorded as lost; a target that is not a regular file
// stays a refusal, or one such item would stop everything behind it. Once rolled
// back, neither leaves a trace and neither asks for a render.
func TestAFileThatCannotLandIsARefusalOnlyWhenThisMachineWillNotTakeIt(t *testing.T) {
	t.Parallel()

	diskFull := errors.New("disk full")
	cases := []struct {
		call, key, value string
		err              error
		refused          bool
	}{
		{"read hook", "hooks", arrivingHook, diskFull, false},
		{"write hook", "hooks", arrivingHook, diskFull, false},
		{"find agent", "agents/x", arrivingAgent, diskFull, false},
		{"read agent", "agents/x", arrivingAgent, diskFull, false},
		{"write agent", "agents/x", arrivingAgent, diskFull, false},
		{"read hook", "hooks", arrivingHook, fmt.Errorf("a link: %w", ErrHookPath), true},
		{"write hook", "hooks", arrivingHook, fmt.Errorf("a link: %w", ErrHookPath), true},
		{"find agent", "agents/x", arrivingAgent, fmt.Errorf("no home: %w", ErrAgentPath), true},
		{"read agent", "agents/x", arrivingAgent, fmt.Errorf("a link: %w", ErrAgentPath), true},
		{"write agent", "agents/x", arrivingAgent, fmt.Errorf("a link: %w", ErrAgentPath), true},
	}
	for _, tc := range cases {
		t.Run(tc.call+": "+tc.err.Error(), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			healthy := openStore(t).WithFiles(newMemApplier(root), root)
			seedDocConfig(t, healthy)
			before, version, revisions := mustCurrent(t, healthy), mustVersion(t, healthy), revisionCount(t, healthy)

			renders := 0
			s := healthy.WithFiles(failingApplier{newMemApplier(root), tc.call, tc.err}, root).
				WithAgentRenders(func(string) { renders++ })
			refusal, hard := applyOnce(s, tc.key, tc.value)
			got, other := hard, refusal
			if tc.refused {
				got, other = refusal, hard
			}
			if !errors.Is(got, tc.err) || other != nil {
				t.Fatalf("ApplyIn = refusal %v, failure %v; want %v as a refusal: %v", refusal, hard, tc.err, tc.refused)
			}
			if tc.refused && !errors.Is(refusal, ErrInvalidValue) {
				t.Errorf("refusal %v does not carry ErrInvalidValue", refusal)
			}

			if got := mustCurrent(t, healthy); got != before {
				t.Errorf("config = %s, want the unchanged %s", got, before)
			}
			if got := mustVersion(t, healthy); got != version {
				t.Errorf("version = %d, want the unchanged %d", got, version)
			}
			if got := revisionCount(t, healthy); got != revisions {
				t.Errorf("revisions = %d, want the unchanged %d", got, revisions)
			}
			if renders != 0 {
				t.Errorf("an item that did not land asked for %d renders", renders)
			}

			// The same item lands once the cause is gone.
			if refusal, hard := applyOnce(healthy, tc.key, tc.value); refusal != nil || hard != nil {
				t.Errorf("the next try = refusal %v, failure %v; want it landed", refusal, hard)
			}
		})
	}
}

// TestAFailingStoreIsNeverARefusal pins that a store which cannot read the machine's
// own layer, or cannot record the change, is the second result of ApplyIn: the item
// is sound, and a caller told otherwise would record it as lost.
func TestAFailingStoreIsNeverARefusal(t *testing.T) {
	t.Parallel()
	for name, breakage := range map[string]string{
		"reading the local layer": `ALTER TABLE config_local RENAME COLUMN key TO gone`,
		"recording the change":    `DROP TABLE config_revision`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "relevo.db")
			d, err := db.Open(path)
			if err != nil {
				t.Fatalf("db.Open: %v", err)
			}
			t.Cleanup(func() { _ = d.Close() })
			s := Open(d)
			seedDocConfig(t, s)

			raw := dbtest.RawOpen(t, path)
			_, err = raw.Exec(breakage)
			_ = raw.Close()
			if err != nil {
				t.Fatalf("break the store: %v", err)
			}

			before := mustCurrent(t, s)
			refusal, hard := applyOnce(s, "servers/zen", `{"url":"https://zen:2222","fingerprint":"sha256:abcd"}`)
			if refusal != nil || hard == nil {
				t.Fatalf("ApplyIn = refusal %v, failure %v; want a failure alone", refusal, hard)
			}
			if got := mustCurrent(t, s); got != before {
				t.Errorf("config = %s, want the unchanged %s", got, before)
			}
		})
	}
}

// TestAnOversizeScriptIsARefusalWithNoConfigRoot pins the cap where it is checked last:
// a store with no root to hold the names against checks no hooks body before the write,
// and the script is still refused rather than reported as a failed disk.
func TestAnOversizeScriptIsARefusalWithNoConfigRoot(t *testing.T) {
	t.Parallel()
	applier := newMemApplier(t.TempDir())
	s := openStore(t).WithFiles(applier, "")
	big := mustJSON(map[string]any{"files": map[string]any{
		"hooks/PreToolUse.d/a.sh": map[string]any{"contents": make([]byte, MaxHookFileBytes+1)},
	}})

	refusal, hard := applyOnce(s, "hooks", string(big))
	if !errors.Is(refusal, errOversize) || hard != nil {
		t.Fatalf("ApplyIn = refusal %v, failure %v; want %v as a refusal", refusal, hard, errOversize)
	}
	if applier.writes != 0 {
		t.Errorf("a refused script was written %d times", applier.writes)
	}
}

// TestAMalformedItemOverALocalPatchIsARefusal pins that a value of the wrong shape is
// never taken for a failing store, also where this machine's own fields are merged over
// it: a caller tries a failure again, so one bad item would stop all that follow it.
func TestAMalformedItemOverALocalPatchIsARefusal(t *testing.T) {
	t.Parallel()
	for key, values := range map[string][]string{
		"accounts/work": {`123`, `"x"`, `[]`, `{`, `{"a":`, `{"provider":7}`},
		"policy":        {`123`, `"x"`, `[]`, `null`, `{`, `{"a":`, `{"max_switches":[]}`},
		"hooks":         {`123`, `"x"`, `[]`, `null`, `{`, `{"a":`, `{"events":7}`},
	} {
		for _, value := range values {
			t.Run(key+" "+value, func(t *testing.T) {
				t.Parallel()
				s := openRootedStore(t)
				seedDocConfig(t, s)
				patch := map[string]string{
					"accounts/work": `{"home":"/here"}`,
					"policy":        `{"serve":{"max_builders":3}}`,
					"hooks":         `{"local":{"PreToolUse":[["/here/check.sh"]]}}`,
				}[key]
				if err := s.db.Tx(func(tx *db.Tx) error {
					return tx.ConfigLocalPut(key, []byte(patch), s.now())
				}); err != nil {
					t.Fatalf("ConfigLocalPut: %v", err)
				}
				before := mustCurrent(t, s)
				refusal, hard := applyOnce(s, key, value)
				if !errors.Is(refusal, ErrInvalidValue) || hard != nil {
					t.Errorf("ApplyIn = refusal %v, failure %v; want a refusal alone", refusal, hard)
				}
				if got := mustCurrent(t, s); got != before {
					t.Errorf("config = %s, want the unchanged %s", got, before)
				}
			})
		}
	}
}
