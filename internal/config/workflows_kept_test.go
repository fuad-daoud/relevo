package config

import (
	"encoding/json"
	"testing"
)

// storedWorkflows is a workflows section as v0.27.3 wrote it.
const storedWorkflows = `{"ship":{"source":"name: ship\nstart: build\nsteps:\n  build: { run: builder }\n","definition":{"name":"ship","inputs":{"plans":"none","task":"none"},"params":{},"start":"build","steps":{"build":{"run":"builder"}}}}}`

// TestStoredWorkflowsAreKeptUnread pins what is left of saved workflows: the
// settings load whatever the section holds, and neither an edit of another
// section nor an import that does not name it changes a byte of it.
func TestStoredWorkflowsAreKeptUnread(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"saved by v0.27.3": storedWorkflows,
		"not a workflow":   `["any", {"body": 1}]`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			seedSections(t, s, map[Section]string{Candidates: docCandidates, Workflows: body})
			assertKept := func(after string) {
				t.Helper()
				if _, err := s.Load(); err != nil {
					t.Fatalf("Load after %s: %v", after, err)
				}
				got, ok, err := s.Body(Workflows)
				if err != nil || !ok || string(got) != body {
					t.Errorf("after %s the section = %s (stored %v, err %v), want %s", after, got, ok, err, body)
				}
			}
			assertKept("the seed")

			if _, err := s.Put(Policy, []byte(docPolicy)); err != nil {
				t.Fatalf("Put policy: %v", err)
			}
			assertKept("an unrelated edit")

			exported, err := s.Current()
			if err != nil {
				t.Fatalf("Current: %v", err)
			}
			if string(exported[Workflows]) == "" {
				t.Error("an export leaves the section out")
			}
			delete(exported, Workflows)
			if _, err := s.PutDoc(exported); err != nil {
				t.Fatalf("PutDoc: %v", err)
			}
			assertKept("an import without it")
		})
	}
}

// TestAnExportWithWorkflowsImports pins that a settings file a release with
// saved workflows exported still imports, and that the section arrives.
func TestAnExportWithWorkflowsImports(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	doc := map[Section]json.RawMessage{Workflows: json.RawMessage(storedWorkflows)}
	if _, err := s.PutDoc(doc); err != nil {
		t.Fatalf("PutDoc: %v", err)
	}
	got, ok, err := s.Body(Workflows)
	if err != nil || !ok || string(got) != storedWorkflows {
		t.Errorf("section = %s (stored %v, err %v), want the imported body", got, ok, err)
	}
}
