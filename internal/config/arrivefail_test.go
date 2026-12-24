package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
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
	arrivingAgent = `{"shape":"writer","native":{"claude":{"agent":"n"}},"files":{"claude":"aGk="}}`
)

// applyOnce runs ApplyIn in a transaction that rolls back on a failure and on a
// refusal, which is what its comment asks of a caller.
func applyOnce(s *Store, key, value string) (refusal, hard error) {
	errRefused := errors.New("refused")
	err := s.db.Tx(func(tx *db.Tx) error {
		refusal, hard = s.Doc().ApplyIn(tx, key, json.RawMessage(value), Arrival{Stamp: 1 << 40, Machine: "01PEER", Label: "peer"})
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

const sourcedAgent = `{"source":"---\nname: my-agent\ndescription: does the work\nshape: writer\noutput: report\n---\nbody\n"}`

// TestAFileThatCannotBeWrittenIsTriedAgainOrKept pins what RenderArrived does with each
// file error. After a failed disk, and where the path is not found, the agent stays to be
// rendered: a document that names no path is refused before it is stored. What is at the
// path and is no regular file is kept and named, or it would be tried for ever. The other
// agents are written all the same.
func TestAFileThatCannotBeWrittenIsTriedAgainOrKept(t *testing.T) {
	t.Parallel()
	diskFull := errors.New("disk full")
	for _, tc := range []struct {
		call  string
		err   error
		again bool
	}{
		{"find agent", diskFull, true},
		{"read agent", diskFull, true},
		{"write agent", diskFull, true},
		{"find agent", fmt.Errorf("no home: %w", ErrAgentPath), true},
		{"read agent", fmt.Errorf("a link: %w", ErrAgentPath), false},
		{"write agent", fmt.Errorf("a link: %w", ErrAgentPath), false},
	} {
		t.Run(tc.call+": "+tc.err.Error(), func(t *testing.T) {
			t.Parallel()
			healthy, applier := boundStore(t)
			seedDocConfig(t, healthy)
			for key, value := range map[string]string{"agents/x": arrivingAgent, "agents/my-agent": sourcedAgent} {
				if refusal, hard := applyOnce(healthy, key, value); refusal != nil || hard != nil {
					t.Fatalf("%s = refusal %v, failure %v", key, refusal, hard)
				}
			}
			var rendered []string
			render := func(name string) error { rendered = append(rendered, name); return nil }
			kept, err := healthy.WithFiles(failingApplier{newMemApplier(applier.root), tc.call, tc.err}).RenderArrived(render)
			if tc.again != errors.Is(err, tc.err) || tc.again != (len(kept) == 0) {
				t.Fatalf("RenderArrived = kept %v, %v", kept, err)
			}
			if !slices.Equal(rendered, []string{"my-agent"}) {
				t.Errorf("rendered %v, want the agent with a source", rendered)
			}
			left, err := arrivedAgents(healthy.db)
			if err != nil || tc.again != slices.Equal(left, []string{"x"}) {
				t.Errorf("still to render: %v, %v", left, err)
			}
			if _, err := healthy.RenderArrived(render); err != nil {
				t.Fatalf("the next try: %v", err)
			}
			path, _ := applier.AgentFilePath("claude", "n")
			if _, ok, _ := applier.ReadAgentFile(path); ok != tc.again {
				t.Errorf("the definition is there: %v, want %v", ok, tc.again)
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
		"reading the local layer":    `ALTER TABLE setting_local RENAME COLUMN key TO gone`,
		"clearing a stale directory": `CREATE TRIGGER full BEFORE DELETE ON setting_local BEGIN SELECT RAISE(ABORT, 'full'); END`,
		"recording the change":       `DROP TABLE setting_revision`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "stores")
			d, err := db.Open(path, db.Options{Machine: thisMachine})
			if err != nil {
				t.Fatalf("db.Open: %v", err)
			}
			t.Cleanup(func() { _ = d.Close() })
			s := Open(d)
			seedDocConfig(t, s)
			mustPut(t, s, Accounts, claudeAccount)
			mustPut(t, s, Accounts, `[]`)

			raw := dbtest.RawOpen(t, db.SharedPath(path))
			_, err = raw.Exec(breakage)
			_ = raw.Close()
			if err != nil {
				t.Fatalf("break the store: %v", err)
			}

			before := mustCurrent(t, s)
			refusal, hard := applyOnce(s, "accounts/work", opencodeAccount[1:len(opencodeAccount)-1])
			if refusal != nil || hard == nil {
				t.Fatalf("ApplyIn = refusal %v, failure %v; want a failure alone", refusal, hard)
			}
			if got := mustCurrent(t, s); got != before {
				t.Errorf("config = %s, want the unchanged %s", got, before)
			}
		})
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
	} {
		for _, value := range values {
			t.Run(key+" "+value, func(t *testing.T) {
				t.Parallel()
				s := openBoundStore(t)
				seedDocConfig(t, s)
				patch := map[string]string{
					"accounts/work": `{"home":"/here"}`,
					"policy":        `{"serve":{"max_builders":3}}`,
				}[key]
				if err := s.db.Tx(func(tx *db.Tx) error {
					return tx.SettingLocalPut(key, []byte(patch), s.now())
				}); err != nil {
					t.Fatalf("SettingLocalPut: %v", err)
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
