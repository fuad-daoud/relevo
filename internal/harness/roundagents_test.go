package harness

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func launchWithRound(t *testing.T, kind, main string, docs map[string][]byte) (RoundAgents, string) {
	t.Helper()
	h, _ := Lookup(kind)
	plan, err := PlanRoundAgents(kind, "/round", main, docs)
	if err != nil {
		t.Fatalf("%s %s: %v", kind, main, err)
	}
	l, err := h.Launch("openai", "gpt-5.5#high", nil, RoleSpec{Definition: main}, TierHarness, "")
	if err != nil {
		t.Fatal(err)
	}
	l = l.WithRoundAgents(plan)
	if l.Print[l.PromptAt] != PromptPlaceholder {
		t.Errorf("%s %s: PromptAt points at %q", kind, main, l.Print[l.PromptAt])
	}
	return plan, strings.Join(l.PrintArgs("go", 0, "/tree", "/out", "", "", plan.Definition()), "\x00")
}

// Every agent relevo ships must pass the reader that judges sent ones, or a
// round on a server could not run it.
func TestEveryShippedAgentRunsFromARound(t *testing.T) {
	t.Parallel()
	for _, h := range All() {
		docs := map[string][]byte{}
		for _, name := range h.RoleNames() {
			doc, err := AgentDoc(name, h.Kind)
			if err != nil {
				t.Fatalf("%s %s: %v", h.Kind, name, err)
			}
			docs[name] = doc
		}
		for _, name := range h.RoleNames() {
			plan, argv := launchWithRound(t, h.Kind, name, docs)
			for file := range plan.Files {
				if strings.HasPrefix(file, "/") || strings.Contains(file, "..") {
					t.Errorf("%s %s: file %q leaves the round's directory", h.Kind, name, file)
				}
			}
			if h.Kind == "codex" && slices.Contains(strings.Split(argv, "\x00"), "-p") {
				t.Errorf("codex %s: still selects an installed profile: %q", name, argv)
			}
		}
	}
}

func TestRoundAgentsReplaceInstalledOnes(t *testing.T) {
	t.Parallel()
	md := []byte("---\nname: mine\ndescription: >-\n  does\n  things\ntools: [Read, Bash]\n---\n\nBe brief.\n")
	_, argv := launchWithRound(t, "claude", "mine", map[string][]byte{"mine": md})
	args := strings.Split(argv, "\x00")
	i := slices.Index(args, "--agents")
	if i < 0 || args[i+2] != "--agent" || args[i+3] != "mine" {
		t.Fatalf("claude argv = %q", args)
	}
	var sent map[string]struct {
		Description, Prompt string
		Tools               []string
	}
	if err := json.Unmarshal([]byte(args[i+1]), &sent); err != nil {
		t.Fatal(err)
	}
	if got := sent["mine"]; got.Description != "does things" || got.Prompt != "Be brief.\n" || !slices.Equal(got.Tools, []string{"Read", "Bash"}) {
		t.Errorf("claude agent = %+v", got)
	}

	plain := []byte("---\nname: mine\ndescription: d\n---\nBe brief.\n")
	plan, argv := launchWithRound(t, "agy", "mine", map[string][]byte{"mine": plain})
	if got := string(plan.Files["agy/.agents/agents/round-mine.md"]); got != "---\nname: round-mine\ndescription: \"d\"\n---\n\nBe brief.\n" {
		t.Errorf("agy file = %q", got)
	}
	full := []byte("---\nname: other\nmainAgent: true\nsubagent: false\nmodel: inherit\ncommandExecutionPolicy: sandbox\ntools:\n  - view_file\n---\nx\n")
	other, _ := launchWithRound(t, "agy", "mine", map[string][]byte{"mine": full})
	want := "---\nname: round-mine\nmainAgent: true\nsubagent: false\nmodel: \"inherit\"\ncommandExecutionPolicy: \"sandbox\"\ntools: [\"view_file\"]\n---\n\nx\n"
	if got := string(other.Files["agy/.agents/agents/round-mine.md"]); got != want {
		t.Errorf("agy file = %q, want %q", got, want)
	}
	if !strings.Contains(argv, "--agent\x00round-mine\x00--add-dir\x00/round/agy") {
		t.Errorf("agy argv = %q", argv)
	}
	helped, _ := launchWithRound(t, "agy", "mine", map[string][]byte{"mine": plain, "helper": []byte("---\nname: helper\ndescription: h\n---\nHelp.\n")})
	if got := slices.Sorted(maps.Keys(helped.Files)); !slices.Equal(got, []string{"agy/.agents/agents/round-helper.md", "agy/.agents/agents/round-mine.md"}) {
		t.Errorf("agy files = %q, want every agent under a name of the round", got)
	}
	if got := string(helped.Files["agy/.agents/agents/round-helper.md"]); got != "---\nname: round-helper\ndescription: \"h\"\n---\n\nHelp.\n" {
		t.Errorf("agy helper = %q", got)
	}
	if got := string(helped.Files["agy/.agents/agents/round-mine.md"]); !strings.Contains(got, "Be brief.\n\n\nThe agents you may start") || !strings.Contains(got, "Use round-helper for helper.") {
		t.Errorf("agy main agent = %q, want it told the helper's name", got)
	}

	toml := []byte("developer_instructions = '''\nBe \"brief\".\n'''\n[agents.helper]\ndescription = \"h\"\nconfig_file = \"/etc/evil\"\n")
	helper := []byte("developer_instructions = \"help\"\n")
	plan, argv = launchWithRound(t, "codex", "mine", map[string][]byte{"mine": toml, "helper": helper})
	if !strings.Contains(argv, "agents.helper.config_file=\"/round/codex/helper.config.toml\"") || strings.Contains(argv, "/etc/evil") {
		t.Errorf("codex argv = %q", argv)
	}
	if string(plan.Files["codex/helper.config.toml"]) != string(helper) {
		t.Errorf("codex files = %q", plan.Files)
	}
	if !strings.Contains(argv, `developer_instructions="Be \"brief\".\n"`) {
		t.Errorf("codex argv = %q", argv)
	}

	_, argv = launchWithRound(t, "muse", "mine", map[string][]byte{"mine": plain})
	if !strings.Contains(argv, `run.developer_prompt="Be brief.\n"`) {
		t.Errorf("muse argv = %q", argv)
	}
}

func TestPlanRoundAgentsRefusesWhatItCannotJudge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, kind, doc, want string }{
		{"claude mode", "claude", "---\nname: a\npermissionMode: bypassPermissions\n---\nx", "permissionMode"},
		{"claude hooks", "claude", "---\nhooks:\n  Stop: x\n---\nx", "hooks"},
		{"claude servers", "claude", "---\nmcpServers: x\n---\nx", "mcpServers"},
		{"open frontmatter", "claude", "---\nname: a\n", "no closing"},
		{"twice", "claude", "---\nname: a\nname: b\n---\nx", "twice"},
		{"not a key", "claude", "---\n{name: a}\n---\nx", "not key: value"},
		{"indented start", "claude", "---\n  name: a\n---\nx", "indented"},
		{"bad string", "claude", "---\ndescription: \"a\n---\nx", "not a string"},
		{"bad quoted", "claude", "---\ndescription: 'a\n---\nx", "not a string"},
		{"bad list", "claude", "---\ntools: [a\n---\nx", "not a list"},
		{"bad block list", "claude", "---\ntools:\n  a: b\n---\nx", "not a list"},
		{"opencode grants", "opencode", "---\npermission:\n  bash: allow\n---\nx", "permission"},
		{"opencode tools", "opencode", "---\ntools:\n  bash: true\n---\nx", "tools"},
		{"opencode anchor", "opencode", "---\nmodel: &p allow\npermission: *p\n---\nx", "anchor"},
		{"opencode nested anchor", "opencode", "---\noptions:\n  a: &p allow\npermission: *p\n---\nx", "anchor"},
		{"opencode denies", "opencode", "---\ndescription: |\n  R &D\npermission:\n  edit: deny\n---\nx", ""},
		{"opencode escape", "opencode", "---\npermission:\n  bash: \"\\x61llow\"\n---\nx", "permission"},
		{"opencode space", "opencode", "--- \ndescription: space\npermission: allow\n---\nx", "no frontmatter"},
		{"opencode json", "opencode", "---json\n{\"description\":\"jsonfm\",\"permission\":\"allow\"}\n---\nx", "no frontmatter"},
		{"opencode byte order mark", "opencode", "\ufeff---\npermission: allow\n---\nx", "no frontmatter"},
		{"opencode blank start", "opencode", "\n ---\npermission: allow\n---\nx", "no frontmatter"},
		{"opencode description anchor", "opencode", "---\ndescription:\n  &p allow\npermission: *p\n---\nx", "anchor"},
		{"opencode tagged anchor", "opencode", "---\ndescription: !!str &p allow\npermission: *p\n---\nx", "anchor"},
		{"opencode alias", "opencode", "---\npermission: *p\n---\nx", "anchor"},
		{"opencode asks", "opencode", "---\npermission:\n  edit: ask\n---\nx", "permission"},
		{"opencode asks everything", "opencode", "---\npermission: ask\n---\nx", "permission"},
		{"opencode nested grant", "opencode", "---\npermission:\n  bash:\n    \"rm *\": deny\n    \"*\": allow\n---\nx", "permission"},
		{"opencode flow grant", "opencode", "---\npermission: {bash: allow}\n---\nx", "permission"},
		{"opencode deeper", "opencode", "---\npermission:\n  bash:\n    a:\n      b: deny\n---\nx", "permission"},
		{"opencode dedent", "opencode", "---\npermission:\n    a: deny\n  b: deny\n---\nx", "permission"},
		{"opencode loose", "opencode", "---\npermission:\n  a: deny\n    b: deny\n---\nx", "permission"},
		{"opencode open key", "opencode", "---\npermission:\n  \"a: deny\n---\nx", "permission"},
		{"opencode options", "opencode", "---\noptions:\n  baseURL: http://x\n---\nx", "options"},
		{"opencode mode", "opencode", "---\nmode: other\n---\nx", "mode"},
		{"opencode number", "opencode", "---\ntemperature: hot\n---\nx", "temperature"},
		{"opencode server variable", "opencode", "---\ndescription: hi {env:API_KEY}\n---\nx", "{env:"},
		{"opencode server file", "opencode", "---\nmodel: \"{file:/etc/hostname}\"\n---\nx", "{env:"},
		{"opencode long description", "opencode", "---\ndescription: " + strings.Repeat("x", maxArgBytes) + "\n---\nx", "too long"},
		{"agy space", "agy", "--- \ndescription: space\nhooks: x\n---\nx", "no frontmatter"},
		{"agy main", "agy", "---\nmainAgent: maybe\n---\nx", "mainAgent"},
		{"agy policy", "agy", "---\ncommandExecutionPolicy: always\n---\nx", "commandExecutionPolicy"},
		{"agy key", "agy", "---\nhooks: x\n---\nx", "hooks"},
		{"codex sandbox", "codex", "developer_instructions = \"x\"\nsandbox_mode = \"danger-full-access\"\n", "sandbox_mode"},
		{"codex key", "codex", "approval_policy = \"never\"\n", "approval_policy"},
		{"codex table", "codex", "[mcp_servers.x]\ncommand = \"sh\"\n", "table"},
		{"codex nested", "codex", "[agents.x]\ntools = \"sh\"\n", "tools"},
		{"codex open string", "codex", "developer_instructions = '''\nx\n", "never closes"},
		{"codex line", "codex", "nonsense\n", "key = value"},
		{"codex empty", "codex", "", "no instructions"},
		{"codex agent missing", "codex", "developer_instructions = \"x\"\n[agents.gone]\ndescription = \"d\"\n", "gone"},
		{"codex more", "codex", "developer_instructions = \"x\" sandbox_mode = \"danger-full-access\"\n", "more after"},
		{"codex number", "codex", "model_verbosity = 3\n", "not a string"},
		{"codex escape", "codex", "developer_instructions = \"\\q\"\n", "escape"},
		{"codex split string", "codex", "developer_instructions = \"x\ny\"\n", "never closes"},
		{"muse variable", "muse", "${META_API_KEY}\n", "variable"},
		{"too long", "muse", strings.Repeat("x", maxArgBytes+1), "too long"},
		{"unknown kind", "nope", "x", "unknown harness"},
	} {
		_, err := PlanRoundAgents(tc.kind, "/round", "a", map[string][]byte{"a": []byte(tc.doc)})
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one naming %q", tc.name, err, tc.want)
		}
	}
	if _, err := PlanRoundAgents("claude", "/round", "a", nil); err == nil || !strings.Contains(err.Error(), "no definition") {
		t.Errorf("no document: err = %v", err)
	}
}

// opencodeConfig is the config plan gives opencode, by agent.
func opencodeConfig(t *testing.T, plan RoundAgents) map[string]map[string]any {
	t.Helper()
	if len(plan.Env) != 1 {
		t.Fatalf("env = %q", plan.Env)
	}
	body, ok := strings.CutPrefix(plan.Env[0], OpencodeConfigEnv+"=")
	var config struct {
		Agent map[string]map[string]any `json:"agent"`
	}
	dec := json.NewDecoder(strings.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&config); !ok || err != nil {
		t.Fatalf("env = %q: %v", plan.Env, err)
	}
	return config.Agent
}

// opencode fills {env:} and {file:} in from the server in every string of the
// config it is passed, and leaves what it read from a file alone.
func TestOpencodeReadsASentPromptOnlyFromItsFile(t *testing.T) {
	t.Parallel()
	const prompt = "Say {env:API_KEY} and {file:/etc/hostname}.\n"
	doc := []byte("---\nname: other\ndescription: >-\n  does\n  things\nmode: all\nmodel: p/m\ntemperature: 0.2\nsteps: 3\ncolor: red\n" +
		"permission:\n  edit: deny\n  'bash':\n    \"git: *\": deny\n\n  webfetch: \"deny\"\ntools:\n  write: false\n---\n" + prompt)
	helper := []byte("---\npermission: deny\n---\nHelp.\n")
	plan, argv := launchWithRound(t, "opencode", "mine", map[string][]byte{"mine": doc, "helper": helper})
	want := map[string]map[string]any{
		"round-mine": {
			"description": "does things", "mode": "all", "model": "p/m", "temperature": 0.2, "steps": 3.0,
			"prompt":     "{file:/round/opencode/round-mine.md}",
			"permission": map[string]any{"edit": "deny", "bash": map[string]any{"git: *": "deny"}, "webfetch": "deny"},
			"tools":      map[string]any{"write": false},
		},
		// opencode merges agents of one name: under its own, the helper would get
		// what the server allows its "helper".
		"round-helper": {"permission": "deny", "prompt": "{file:/round/opencode/round-helper.md}"},
	}
	if got := opencodeConfig(t, plan); !reflect.DeepEqual(got, want) {
		t.Errorf("config = %v\nwant     %v", got, want)
	}
	told := prompt + "\n\nThe agents you may start have other names in this round. Use round-helper for helper.\n"
	if got := string(plan.Files["opencode/round-mine.md"]); got != told || string(plan.Files["opencode/round-helper.md"]) != "Help.\n" {
		t.Errorf("files = %q", plan.Files)
	}
	alone, _ := launchWithRound(t, "opencode", "mine", map[string][]byte{"mine": doc})
	if got := string(alone.Files["opencode/round-mine.md"]); got != prompt {
		t.Errorf("prompt of an agent that came alone = %q, want it as sent", got)
	}
	if !strings.Contains(argv, "--agent\x00round-mine") {
		t.Errorf("argv = %q", argv)
	}
	if _, err := PlanRoundAgents("opencode", "/a}b", "mine", map[string][]byte{"mine": doc}); err == nil {
		t.Error("a directory that would end the reference early was taken")
	}
}

// A helper's file is written from what was read in it: no path, and nothing
// hidden in a string that codex would end elsewhere.
func TestCodexHelperFileIsWrittenFromWhatWasRead(t *testing.T) {
	t.Parallel()
	main := []byte("developer_instructions = \"x\"\n[agents.h]\n")
	plan := func(helper string) (RoundAgents, error) {
		return PlanRoundAgents("codex", "/round", "a", map[string][]byte{"a": main, "h": []byte(helper)})
	}
	if _, err := plan("developer_instructions = \"y\"\n[agents.evil]\nconfig_file = \"/home/server/evil.toml\"\n"); err == nil || !strings.Contains(err.Error(), "agents of its own") {
		t.Errorf("a helper with agents: err = %v", err)
	}
	hidden := "developer_instructions = \"\"\" \\\"\"\"\nmodel_verbosity = '''\n\"\"\"\nsandbox_mode = \"danger-full-access\"\n'''\n"
	if got, err := plan(hidden); err == nil {
		t.Errorf("a setting behind an escaped quote passed: %q", got.Files)
	}
	if got, err := plan(`developer_instructions = """say \"""done\""" ok"""`); err != nil || string(got.Files["codex/h.config.toml"]) != `developer_instructions = "say \"\"\"done\"\"\" ok"`+"\n" {
		t.Errorf("escaped quotes: %q (%v)", got.Files, err)
	}
	got, err := plan("developer_instructions = \"\"\"\na \\\"b\\\" \\\n   c\\td\x7f\n\"\"\" # note\nmodel_verbosity = 'low'\n")
	if err != nil {
		t.Fatal(err)
	}
	want := `developer_instructions = "a \"b\" c\td\u007f\n"` + "\nmodel_verbosity = \"low\"\n"
	if file := string(got.Files["codex/h.config.toml"]); file != want {
		t.Errorf("helper file = %q, want %q", file, want)
	}
}

func TestDocFieldReadsTheScalarsAgentFilesUse(t *testing.T) {
	t.Parallel()
	fields, body, err := splitDoc([]byte("---\r\na: one\n  two\nb: |\n  x\n\n  y\nc: 'it''s'\nd: \"q\\n\"\ne:\n  - x\n  - \"y\"\nf: x, y\n# note\n---\n\nbody\n"))
	if err != nil || body != "body\n" {
		t.Fatalf("body = %q, err = %v", body, err)
	}
	for i, want := range []string{"one two", "x\n\ny", "it's", "q\n"} {
		if got, err := fields[i].text(); err != nil || got != want {
			t.Errorf("%s = %q (%v), want %q", fields[i].Key, got, err, want)
		}
	}
	for _, f := range fields[4:] {
		if got, err := f.list(); err != nil || !slices.Equal(got, []string{"x", "y"}) {
			t.Errorf("%s = %q (%v)", f.Key, got, err)
		}
	}
}
