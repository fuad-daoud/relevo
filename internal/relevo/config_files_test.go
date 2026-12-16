package relevo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// These tests drive the hooks and agents sections through a config store bound
// to the real disk applier: what a config write reads off this machine's disk,
// and what an item writes back onto it.

// filesMachine is one machine's config store with its own home and config root.
type filesMachine struct {
	d    *db.DB
	cfg  *config.Store
	home string
	root string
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
	m.root = filepath.Join(m.home, "config", "relevo")
	m.use(t)
	if m.cfg, err = MachineConfigWithFiles(d); err != nil {
		t.Fatalf("MachineConfigWithFiles: %v", err)
	}
	if got := m.cfg.ConfigRoot(); got != m.root {
		t.Fatalf("config root = %q, want %q", got, m.root)
	}
	return m
}

func (m *filesMachine) use(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", m.home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Dir(m.root))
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
	if err := m.d.LocalOrSelf().Tx(func(tx *db.Tx) error {
		refusal, err := m.cfg.Doc().ApplyIn(tx, key, value, "other")
		if refusal != nil {
			t.Errorf("ApplyIn(%s) refused: %v", key, refusal)
		}
		return err
	}); err != nil {
		t.Fatalf("apply %s: %v", key, err)
	}
}

func (m *filesMachine) hooks(t *testing.T) config.HookDoc {
	t.Helper()
	doc, err := m.cfg.HookDoc()
	if err != nil {
		t.Fatalf("HookDoc: %v", err)
	}
	return doc
}

// hookScript puts an executable script in the event's directory and returns the
// root-relative name the config document carries it under.
func (m *filesMachine) hookScript(t *testing.T, event, file, body string) string {
	t.Helper()
	rel := config.HookPathOf(event, file)
	writeFileAt(t, filepath.Join(m.root, filepath.FromSlash(rel)), body, 0o755)
	return rel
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

func hookRows(rels ...string) string {
	rows := make([][]string, len(rels))
	for i, rel := range rels {
		rows[i] = []string{rel}
	}
	body, err := json.Marshal(map[string]any{"events": map[string]any{"PreToolUse": rows}})
	if err != nil {
		panic(err)
	}
	return string(body)
}

// agentItem is the key one agent travels under.
func agentItem(name string) string { return string(config.Agents) + "/" + name }

const nativeAgentBody = `{"shape":"writer","native":{"claude":{"agent":"my-native"}}}`

// TestAConfigWriteReadsAnEditedHookScript pins that a script edited on disk is
// stored with the next write of the hooks section.
func TestAConfigWriteReadsAnEditedHookScript(t *testing.T) {
	m := newFilesMachine(t)
	rel := m.hookScript(t, "PreToolUse", "check.sh", "first\n")
	for _, body := range []string{"first\n", "edited\n"} {
		m.hookScript(t, "PreToolUse", "check.sh", body)
		m.set(t, config.Hooks, hookRows(rel))
		file, ok := m.hooks(t).Files[rel]
		if !ok || string(file.Contents) != body || !file.Exec {
			t.Fatalf("stored %s = %q, exec %v (present %v), want %q executable", rel, file.Contents, file.Exec, ok, body)
		}
	}
}

// TestAHookScriptLandsUnderThisMachinesRoot pins where an item's script goes and
// that it can run there.
func TestAHookScriptLandsUnderThisMachinesRoot(t *testing.T) {
	a, b := newFilesMachine(t), newFilesMachine(t)
	a.use(t)
	rel := a.hookScript(t, "PreToolUse", "check.sh", "#!/bin/sh\nexit 0\n")
	a.set(t, config.Hooks, hookRows(rel))
	b.apply(t, a, string(config.Hooks))
	wantFile(t, filepath.Join(b.root, "hooks", "PreToolUse.d", "check.sh"), "#!/bin/sh\nexit 0\n", true)
}

// TestAHookScriptEditedHereIsKept pins the hash guard: an item's copy replaces a
// script relevo last wrote or read, never one a person edited since.
func TestAHookScriptEditedHereIsKept(t *testing.T) {
	a, b := newFilesMachine(t), newFilesMachine(t)
	kept := b.hookScript(t, "PreToolUse", "kept.sh", "mine\n")
	other := b.hookScript(t, "PreToolUse", "other.sh", "theirs\n")
	b.set(t, config.Hooks, hookRows(kept, other))
	b.hookScript(t, "PreToolUse", "kept.sh", "edited here\n")

	a.use(t)
	a.hookScript(t, "PreToolUse", "kept.sh", "from a\n")
	a.hookScript(t, "PreToolUse", "other.sh", "from a\n")
	a.set(t, config.Hooks, hookRows(kept, other))
	b.apply(t, a, string(config.Hooks))

	wantFile(t, filepath.Join(b.root, filepath.FromSlash(kept)), "edited here\n", true)
	wantFile(t, filepath.Join(b.root, filepath.FromSlash(other)), "from a\n", true)
}

// TestAHookOutsideTheRootStaysOnThisMachine pins the path rule: a row naming a
// file outside the config root still runs here and is in no item.
func TestAHookOutsideTheRootStaysOnThisMachine(t *testing.T) {
	m := newFilesMachine(t)
	outside := filepath.Join(t.TempDir(), "elsewhere.sh")
	writeFileAt(t, outside, "#!/bin/sh\n", 0o755)
	rel := m.hookScript(t, "PreToolUse", "check.sh", "shared\n")
	m.set(t, config.Hooks, hookRows(outside, rel))

	doc := m.hooks(t)
	if rows := doc.Local["PreToolUse"]; len(rows) != 1 || len(rows[0]) != 1 || rows[0][0] != outside {
		t.Errorf("machine half = %v, want the outside-root row alone", doc.Local)
	}
	body := string(m.items(t)[string(config.Hooks)])
	if strings.Contains(body, outside) {
		t.Errorf("the hooks item carries the outside path %s:\n%s", outside, body)
	}
	if !strings.Contains(body, rel) {
		t.Errorf("the hooks item lost %s:\n%s", rel, body)
	}
}

// TestAnUnnamedExecutableIsNotCarried pins the scope: a script no row names, and
// one under another tool's directory beside relevo, are in no item.
func TestAnUnnamedExecutableIsNotCarried(t *testing.T) {
	a, b := newFilesMachine(t), newFilesMachine(t)
	a.use(t)
	named := a.hookScript(t, "PreToolUse", "named.sh", "named\n")
	unnamed := a.hookScript(t, "PreToolUse", "unnamed.sh", "unnamed\n")
	writeFileAt(t, filepath.Join(filepath.Dir(a.root), "hooks", "PreToolUse.d", "other.sh"), "other\n", 0o755)
	a.set(t, config.Hooks, hookRows(named))
	b.apply(t, a, string(config.Hooks))

	files := b.hooks(t).Files
	if _, ok := files[named]; !ok || len(files) != 1 {
		t.Errorf("carried %v, want only %s", files, named)
	}
	if _, err := os.Stat(filepath.Join(b.root, filepath.FromSlash(unnamed))); !os.IsNotExist(err) {
		t.Errorf("stat the unnamed executable on the other machine = %v, want none", err)
	}
}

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
