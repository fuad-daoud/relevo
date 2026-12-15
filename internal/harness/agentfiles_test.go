package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

const agentFilesAgent = "reviewer"

func TestAgentFilesStates(t *testing.T) {
	agyPath := "/home/u/.gemini/config/agents/reviewer.md"
	shipped, err := AgentDoc(agentFilesAgent, "agy")
	if err != nil {
		t.Fatalf("AgentDoc: %v", err)
	}
	old := []byte("an older relevo definition\n")
	edited := []byte("---\nname: reviewer\nmodel: haiku\n---\n\nbody\n")
	oldSum := sha256.Sum256(old)
	oldSHA := hex.EncodeToString(oldSum[:])
	shippedSum := sha256.Sum256(shipped)
	shippedSHA := hex.EncodeToString(shippedSum[:])

	tests := []struct {
		name      string
		file      []byte // nil = absent
		manifest  map[string]string
		wantState FileState
	}{
		{"identical file gives up to date", shipped, nil, FileUpToDate},
		{"manifest-matching old copy gives stale", old, map[string]string{".gemini/config/agents/reviewer.md": oldSHA}, FileStale},
		{"hand-edited file gives your edit", edited, nil, FileEdited},
		{"your edit over an older shipped copy gives edit + newer", edited, map[string]string{".gemini/config/agents/reviewer.md": oldSHA}, FileEditedNewer},
		{"your edit over the current shipped copy stays your edit", edited, map[string]string{".gemini/config/agents/reviewer.md": shippedSHA}, FileEdited},
		{"absent file gives missing", nil, nil, FileMissing},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := freshEnv()
			env.lookPaths["agy"] = "/bin/agy"
			if tc.file != nil {
				env.files[agyPath] = tc.file
			}
			if tc.manifest != nil {
				env.manifest = tc.manifest
			}

			results, err := Install(env, InstallOptions{Kind: "agy", Role: agentFilesAgent, DryRun: true})
			if err != nil {
				t.Fatalf("Install: %v", err)
			}
			got, err := agentFilesFromResults(env, results)
			if err != nil {
				t.Fatalf("agentFilesFromResults: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("got %d entries, want 1: %+v", len(got), got)
			}
			if got[0].Path != agyPath || got[0].State != tc.wantState {
				t.Errorf("entry = %+v, want %s %s", got[0], agyPath, tc.wantState)
			}
		})
	}
}
