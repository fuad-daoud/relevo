package config

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
)

// The shared document as it syncs: which key each section contributes, and
// that nothing this machine alone knows is among them.

const (
	docCandidates = `[{"name":"m","harness":"claude","provider":"anthropic","model":"sonnet","roles":["builder"]}]`
	docAgents     = `{"my-exec":{"shape":"writer","native":{"claude":{"agent":"my-exec"}}}}`
	docActors     = `{"builder-1":{"shape":"writer","agent":"my-exec"}}`
	docAccounts   = `[{"name":"work","harness":"claude","groups":["anthropic"],"config_dir":"/tmp/claude-work"}]`
	docPolicy     = `{"order":{"builder":["claude/anthropic/sonnet"]}}`
	docServers    = `{"zen":{"url":"https://zen:7777","fingerprint":"sha256:abcd"}}`
	docPrices     = `{"as_of":"2026-01-01","source":"file","models":{}}`
)

// seedDocConfig stores one valid body for every section, so a doc that is
// missing a key can only be missing it because the split left it out.
func seedDocConfig(t *testing.T, s *Store) {
	t.Helper()

	seedSections(t, s, map[Section]string{
		Candidates: docCandidates,
		Agents:     docAgents,
		Actors:     docActors,
		Accounts:   docAccounts,
		Policy:     docPolicy,
		Roles:      `{}`,
		Prices:     docPrices,
		Servers:    docServers,
		Workflows:  storedWorkflows,
	})
}

func sortedItemKeys(t *testing.T, doc *SharedDoc) []string {
	t.Helper()
	items, err := doc.Items()
	if err != nil {
		t.Fatalf("Items: %v", err)
	}
	keys := make([]string, 0, len(items))
	for key := range items {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func TestConfigItemsSplitPerItemAndPerSection(t *testing.T) {
	t.Parallel()

	s := openBoundStore(t)
	seedDocConfig(t, s)

	want := []string{
		"accounts/work",
		"actors/builder-1",
		"agents/my-exec",
		"candidates/m",
		"policy",
		"prices",
		"roles",
		"servers/zen",
		"workflows",
	}
	got := sortedItemKeys(t, s.Doc())
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("Items keys =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// The per-item sections are split, so one account is one entry and the
	// entry is that account rather than the array around it.
	items, err := s.Doc().Items()
	if err != nil {
		t.Fatalf("Items: %v", err)
	}
	var account map[string]json.RawMessage
	if err := json.Unmarshal(items["accounts/work"], &account); err != nil {
		t.Fatalf("accounts/work = %s, want one account object", items["accounts/work"])
	}
	if _, ok := account["name"]; !ok {
		t.Errorf("accounts/work = %s, want the account's own fields", items["accounts/work"])
	}

	// The whole-section sections keep their body whole, because there is no
	// item in them to split on.
	if got := string(items["policy"]); got != docPolicy {
		t.Errorf("policy = %s, want the stored body", got)
	}
}

func TestConfigItemsCarryNoMachineField(t *testing.T) {
	t.Parallel()

	s := openBoundStore(t)
	seedDocConfig(t, s)

	items, err := s.Doc().Items()
	if err != nil {
		t.Fatalf("Items: %v", err)
	}
	if strings.Contains(string(items["accounts/work"]), "config_dir") {
		t.Errorf("accounts/work = %s, want no directory: a machine field must not be exported",
			items["accounts/work"])
	}
}

// TestConfigSectionNamesDoNotCollideWithDocPrefixes is the write-stamp key
// rule. A stamp key is `<doc>/<key>` for every doc
// but the config, which keeps its bare keys -- so a config key is a bare
// section or item name. If a section were named `gates`, `consent` or
// `session_consent`, that config key and the other document's key would be the
// same string in one table, and one document's stamp would answer for the
// other's write.
func TestConfigSectionNamesDoNotCollideWithDocPrefixes(t *testing.T) {
	t.Parallel()
	// The documents that live beside the config in one stamp table. Kept as a
	// literal so a document added later has to be added here, where its
	// collision is refused rather than discovered in a write stamp table.
	documents := []string{"gates", "consent", "session_consent"}
	for _, sec := range Sections {
		for _, doc := range documents {
			if string(sec) == doc {
				t.Errorf("config section %q is also a shared document name; its write stamp would collide", sec)
			}
		}
	}
}
