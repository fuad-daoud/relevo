package relevo

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/harness"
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

// apply lands one of from's items here, and returns the files that were kept for it.
func (m *filesMachine) apply(t *testing.T, from *filesMachine, key string) (kept []string) {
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
	kept, err := RenderArrivedAgents(m.cfg, harness.OSInstallEnvKV(m.d))
	if err != nil {
		t.Fatalf("render %s: %v", key, err)
	}
	return kept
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
		if kept := b.apply(t, a, agentItem(name)); !slices.Equal(kept, []string{b.definition("my-native")}) {
			t.Errorf("%s: kept %v, want the definition of b's person", name, kept)
		}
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

// TestAKeptDefinitionIsNoEditUntilItIsEditedAgain pins what follows from keeping a file: the
// next write of the section does not send it out over the agent that arrived, and a change
// the person makes after that is an edit like any other.
func TestAKeptDefinitionIsNoEditUntilItIsEditedAgain(t *testing.T) {
	a, b := newFilesMachine(t), newFilesMachine(t)
	a.use(t)
	writeFileAt(t, a.definition("my-native"), "a's definition\n", 0o644)
	a.set(t, config.Agents, `{"my-native":`+nativeAgentBody+`}`)
	writeFileAt(t, b.definition("my-native"), "what b's person wrote\n", 0o644)
	b.apply(t, a, agentItem("my-native"))

	a.use(t)
	arrived := string(a.items(t)[agentItem("my-native")])
	b.use(t)
	b.set(t, config.Agents, string(mustAgents(t, b)))
	if got := string(b.items(t)[agentItem("my-native")]); got != arrived {
		t.Errorf("the agent is %s after another write, want it as it arrived: %s", got, arrived)
	}
	writeFileAt(t, b.definition("my-native"), "what b's person wrote later\n", 0o644)
	if changed, err := b.cfg.CaptureAgentFiles(); err != nil || !changed {
		t.Fatalf("CaptureAgentFiles of a new edit = %t, %v", changed, err)
	}
	a.apply(t, b, agentItem("my-native"))
	wantFile(t, a.definition("my-native"), "what b's person wrote later\n", false)
}

func mustAgents(t *testing.T, m *filesMachine) []byte {
	t.Helper()
	body, _, err := m.cfg.Body(config.Agents)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// fullDisk writes no file.
type fullDisk struct{ harness.InstallEnv }

func (fullDisk) WriteFile(string, []byte) error { return errors.New("disk full") }

// TestAnArrivedSourceIsRenderedForTheHarnessesHere pins that an agent with a source gets the
// files this machine makes of it, that one a person edited stays, and that an agent that could
// not be written is written the next time.
func TestAnArrivedSourceIsRenderedForTheHarnessesHere(t *testing.T) {
	a, b := newFilesMachine(t), newFilesMachine(t)
	bin := t.TempDir()
	writeFileAt(t, filepath.Join(bin, "claude"), "", 0o755)
	t.Setenv("PATH", bin)
	source := func(body string) string {
		raw, err := json.Marshal(map[string]string{"source": customSource("my-agent", "claude, codex") + body})
		if err != nil {
			t.Fatal(err)
		}
		return `{"my-agent":` + string(raw) + `}`
	}
	a.use(t)
	a.set(t, config.Agents, source("one"))

	value := a.items(t)[agentItem("my-agent")]
	b.use(t)
	if err := b.d.Tx(func(tx *db.Tx) error {
		refusal, err := b.cfg.Doc().ApplyIn(tx, agentItem("my-agent"), value, config.Arrival{Stamp: 1 << 40, Machine: "01PEER", Label: "other"})
		return errors.Join(refusal, err)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := RenderArrivedAgents(b.cfg, fullDisk{harness.OSInstallEnvKV(b.d)}); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("RenderArrivedAgents on a full disk = %v", err)
	}
	if kept, err := RenderArrivedAgents(b.cfg, harness.OSInstallEnvKV(b.d)); err != nil || len(kept) != 0 {
		t.Fatalf("the next try kept %v, %v", kept, err)
	}
	got, err := os.ReadFile(b.definition("my-agent"))
	if err != nil || !strings.Contains(string(got), "one") {
		t.Errorf("the definition is %q, %v", got, err)
	}

	writeFileAt(t, b.definition("my-agent"), "mine\n", 0o644)
	a.use(t)
	a.set(t, config.Agents, source("two"))
	if kept := b.apply(t, a, agentItem("my-agent")); len(kept) != 1 {
		t.Errorf("kept %v, want the definition b's person edited", kept)
	}
	wantFile(t, b.definition("my-agent"), "mine\n", false)
}
