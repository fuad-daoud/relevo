package relevo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// These tests drive the agents section through a config store bound
// to the real disk applier: what a config write reads off this machine's disk,
// and what an item writes back onto it.

// filesMachine is one machine's config store with its own home.
type filesMachine struct {
	d    *db.DB
	cfg  *config.Store
	home string
}

// newFilesMachine leaves the process pointed at the machine it returns, because
// the applier resolves the harness home from the environment. use points it
// back at another one.
func newFilesMachine(t *testing.T) *filesMachine {
	t.Helper()
	d, err := storetest.New(t).DB()
	if err != nil {
		t.Fatalf("store db: %v", err)
	}
	m := &filesMachine{d: d, home: t.TempDir()}
	m.use(t)
	m.cfg = config.Open(d).WithFiles(AgentFileApplier())
	return m
}

func (m *filesMachine) use(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", m.home)
}

func (m *filesMachine) set(t *testing.T, sec config.Section, body string) {
	t.Helper()
	if _, err := m.cfg.As("config set", "").Put(sec, []byte(body)); err != nil {
		t.Fatalf("config set %s: %v", sec, err)
	}
}

func (m *filesMachine) items(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	items, err := m.cfg.Doc().Items()
	if err != nil {
		t.Fatalf("Items: %v", err)
	}
	return items
}

// apply lands one of from's items here.
func (m *filesMachine) apply(t *testing.T, from *filesMachine, key string) {
	t.Helper()
	from.use(t)
	value, ok := from.items(t)[key]
	if !ok {
		t.Fatalf("no item %q to apply", key)
	}
	m.use(t)
	if err := m.d.Tx(func(tx *db.Tx) error {
		refusal, err := m.cfg.Doc().ApplyIn(tx, key, value, config.Arrival{Stamp: 1 << 40, Machine: "01PEER", Label: "other"})
		if refusal != nil {
			t.Errorf("ApplyIn(%s) refused: %v", key, refusal)
		}
		return err
	}); err != nil {
		t.Fatalf("apply %s: %v", key, err)
	}
}

func (m *filesMachine) definition(agent string) string {
	return filepath.Join(m.home, ".claude", "agents", agent+".md")
}

func writeFileAt(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func wantFile(t *testing.T, path, want string, executable bool) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(data) != want {
		t.Errorf("%s = %q, want %q", path, data, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode()&0o111 != 0; got != executable {
		t.Errorf("%s mode = %v, want executable %v", path, info.Mode(), executable)
	}
}

// agentItem is the key one agent travels under.
func agentItem(name string) string { return string(config.Agents) + "/" + name }

const nativeAgentBody = `{"shape":"writer","native":{"claude":{"agent":"my-native"}}}`

// TestAConfigWriteReadsAnEditedDefinition pins that a native definition edited on
// disk is stored with the next write of the agents section, and that its item
// writes it under another machine's own home, never executable.
func TestAConfigWriteReadsAnEditedDefinition(t *testing.T) {
	a, b := newFilesMachine(t), newFilesMachine(t)
	for _, body := range []string{"first\n", "edited\n"} {
		a.use(t)
		writeFileAt(t, a.definition("my-native"), body, 0o644)
		a.set(t, config.Agents, `{"my-native":`+nativeAgentBody+`}`)
		b.apply(t, a, agentItem("my-native"))
		wantFile(t, b.definition("my-native"), body, false)
	}
}

// TestADefinitionEditedHereIsKept pins that an item never replaces a definition
// this machine's person wrote, while the agent itself still lands.
func TestADefinitionEditedHereIsKept(t *testing.T) {
	a, b := newFilesMachine(t), newFilesMachine(t)
	a.use(t)
	writeFileAt(t, a.definition("my-native"), "a's definition\n", 0o644)
	a.set(t, config.Agents, `{"my-native":`+nativeAgentBody+`,"beta-agent":`+nativeAgentBody+`}`)

	writeFileAt(t, b.definition("my-native"), "what b's person wrote\n", 0o644)
	for _, name := range []string{"my-native", "beta-agent"} {
		b.apply(t, a, agentItem(name))
	}
	wantFile(t, b.definition("my-native"), "what b's person wrote\n", false)

	loaded, err := b.cfg.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, name := range []string{"my-native", "beta-agent"} {
		if got := loaded.Agents[name].Native["claude"].Agent; got != "my-native" {
			t.Errorf("%s names the definition %q, want my-native", name, got)
		}
	}
}
