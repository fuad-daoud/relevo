package config

import "testing"

func TestMigrationRecordsNoWriteStamp(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	seedNamelessCandidates(t, s, `[{"harness":"claude","provider":"anthropic","model":"sonnet","roles":["builder"]}]`)

	if changed, err := s.EnsureCandidateNames(); err != nil || !changed {
		t.Fatalf("EnsureCandidateNames = %v, %v; want a write", changed, err)
	}
	if _, ok := writeStamp(t, s, "candidates/sonnet"); ok {
		t.Error("migration stamped candidates/sonnet")
	}

	if _, err := s.As("cli", "config set").Put(Candidates,
		[]byte(`[{"name":"sonnet","harness":"claude","provider":"anthropic","model":"opus","roles":["builder"]}]`)); err != nil {
		t.Fatal(err)
	}
	if _, ok := writeStamp(t, s, "candidates/sonnet"); !ok {
		t.Error("a person's edit left no stamp")
	}
}
