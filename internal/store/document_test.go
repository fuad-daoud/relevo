package store

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// bindingSides says where each field of a binding is kept. A name covers everything
// below it. A field in none of them fails TestEveryBindingFieldIsOnOneSide, and so
// does one in two: whoever adds a field decides here who may read it.
var bindingSides = map[string][]string{
	"shared": strings.Fields(`
		format name subdir planner_id candidate builder_pinned account actor shape tier round_tier round_cpu
		round_cpus gate gate_timeout_ms round_verify regate repair_count last_gate_sig round state round_cap
		round_timeout_ms round_started_at queued_at halt_notified_round finish_pending halt halt_at owed_halt
		round_switches round_excluded oom_requeue round_oom_kills runner_missing_since stalled_since
		stop_requested_at stop_grace_ms exploring_since stale_since round_baseline_tree round_closed_tree
		round_baseline_head round_closed_baseline_head round_repo_baseline_tree runner_screen runner_screen_at
		planner_screen planner_screen_at held_grace forked_from forked_at_round branch base base_ref landed_at
		landed_pr archived existing_branch link feature ticket consult_cap edges owner remote_halt_kind
		remote_absorb_failures remote_bundle_failures created_at updated_at
		runner.kind runner.mode runner.server
		repo_ref.origin_url
		last_verdict.round last_verdict.verdict last_verdict.reasons
		serve.repo_id serve.result_commit serve.dirty_commit
		serve.author_name serve.author_email serve.trimpath
		progress.tree progress.tree_at progress.output progress.resumed_at
		consults.id consults.actor consults.round consults.state consults.spawned_at consults.nudged_at consults.note`),
	"local": strings.Fields(`
		cwd worktree repo planner gate_run check_run abandoned_sessions owed_chain owed_repair
		owed_verify
		repo_ref.common_dir serve.bare_repo last_verdict.findings
		consults.endpoint consults.ask_path consults.findings_path
		runner.agent_name runner.pane_id runner.session_id runner.pid runner.started_at runner.log_path
		runner.stream_round runner.stream_start runner.stream_segments runner.stream_session_id
		runner.last_shipped runner.last_known runner.remote_queue`),
	"live": strings.Fields(`
		remote_unreachable_since runner.stream_offset runner.remote_status runner.remote_live serve.last_seen
		progress.sampled_at progress.output_at progress.cpu_ticks progress.cpu_ticks_at viewed_at
		remote_file_failures`),
	"served_round": strings.Fields(`serve.closed_round serve.acked_round`),
}

// sideOf returns the sides path is on.
func sideOf(path string) []string {
	var on []string
	for side, fields := range bindingSides {
		for _, f := range fields {
			if path == f || strings.HasPrefix(path, f+".") {
				on = append(on, side)
			}
		}
	}
	return on
}

// fieldPaths returns the JSON path of every field below t, with no mark for a list.
func fieldPaths(t reflect.Type, prefix string) []string {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || t == reflect.TypeFor[time.Time]() {
		return []string{prefix}
	}
	var out []string
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if prefix != "" {
			name = prefix + "." + name
		}
		out = append(out, fieldPaths(t.Field(i).Type, name)...)
	}
	return out
}

// jsonPaths returns the path of every value in raw that is not an object.
func jsonPaths(t *testing.T, raw []byte) map[string]bool {
	t.Helper()
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	out := map[string]bool{}
	var walk func(v any, path string)
	walk = func(v any, path string) {
		switch v := v.(type) {
		case map[string]any:
			for k, sub := range v {
				walk(sub, strings.TrimPrefix(path+"."+k, "."))
			}
		case []any:
			for _, sub := range v {
				walk(sub, path)
			}
		default:
			out[path] = true
		}
	}
	walk(doc, "")
	return out
}

// fill gives every field below v a value that is not its zero one. Text is text of
// its own for each field, so a field that moved shows as itself.
func fill(v reflect.Value, r *rand.Rand, path string) {
	if v.Type() == reflect.TypeFor[time.Time]() {
		v.Set(reflect.ValueOf(time.Unix(1+r.Int64N(1<<32), r.Int64N(1e9)).UTC()))
		return
	}
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			if tag := v.Type().Field(i).Tag.Get("json"); tag != "-" {
				fill(v.Field(i), r, path+"/"+tag)
			}
		}
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem(), r, path)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1+r.IntN(3), 3))
		for i := range v.Len() {
			fill(v.Index(i), r, path)
		}
	case reflect.String:
		v.SetString(fmt.Sprintf("%s#%d", path, r.IntN(1000)))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(1 + r.Int64N(1<<40))
	case reflect.Uint64:
		v.SetUint(1 + r.Uint64N(1<<40))
	case reflect.Uint8:
		v.SetUint(1 + r.Uint64N(255))
	case reflect.Float64:
		v.SetFloat(1 + r.Float64())
	default:
		panic("fill: no value for a " + v.Type().String() + " at " + path)
	}
}

// thin puts fields of v back to their zero value at random, so that the absent and
// the empty ones are joined too.
func thin(v reflect.Value, r *rand.Rand) {
	for v.Kind() == reflect.Pointer && !v.IsNil() {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct || v.Type() == reflect.TypeFor[time.Time]() {
		return
	}
	for i := range v.NumField() {
		if r.IntN(3) == 0 {
			v.Field(i).SetZero()
			continue
		}
		thin(v.Field(i), r)
	}
}

// TestEveryBindingFieldIsOnOneSide pins which half keeps each field: every field of
// the struct is listed on exactly one side, and the documents hold what the list
// says and nothing else.
func TestEveryBindingFieldIsOnOneSide(t *testing.T) {
	for _, path := range fieldPaths(reflect.TypeFor[Binding](), "") {
		if on := sideOf(path); len(on) != 1 {
			t.Errorf("%s is on the sides %v, want exactly one: add it to bindingSides, and to localBinding when another machine must not read it", path, on)
		}
	}

	var b Binding
	fill(reflect.ValueOf(&b).Elem(), rand.New(rand.NewPCG(1, 2)), "")
	doc, local, err := splitBinding(b)
	if err != nil {
		t.Fatalf("splitBinding: %v", err)
	}
	halves := map[string]map[string]bool{"shared": jsonPaths(t, doc), "local": jsonPaths(t, local)}
	for side, paths := range halves {
		for path := range paths {
			if !slices.Contains(sideOf(path), side) {
				t.Errorf("the %s half holds %s, which is on the side %v", side, path, sideOf(path))
			}
		}
		for _, f := range bindingSides[side] {
			if !paths[f] && !slices.ContainsFunc(fieldPaths(reflect.TypeFor[Binding](), ""), func(p string) bool {
				return strings.HasPrefix(p, f+".") && paths[p]
			}) {
				t.Errorf("the %s half does not hold %s", side, f)
			}
		}
	}
}

// TestNoPathOfThisMachineIsShared gives a binding a directory of this machine in
// every field that holds one, and looks for it in the half another machine reads.
func TestNoPathOfThisMachineIsShared(t *testing.T) {
	const here = "/home/me/state/"
	b := Binding{
		Name: "api", CWD: here + "tree", Worktree: here + "tree", Repo: here + "repo",
		MasterMind:  Endpoint{SessionID: here + "session", LogPath: here + "log", PID: 41},
		Builder:     Endpoint{Kind: "claude", LogPath: here + "log", SessionID: here + "session", PID: 42},
		RepoRef:     &RepoRef{OriginURL: "github.com/o/r", CommonDir: here + "repo/.git"},
		GateRun:     &GateRun{PID: 43, Command: "make"},
		CheckRun:    &CheckRun{PID: 44, LogPath: here + "check.log"},
		Serve:       &ServeFacts{BareRepo: here + "bare.git"},
		LastVerdict: &Verdict{Round: 1, Findings: here + "001-findings.md"},
		Consults: []Consult{{
			ID: "aa", AskPath: here + "ask.md", FindingsPath: here + "findings.md",
			Endpoint: Endpoint{PID: 45, LogPath: here + "consult.log"},
		}},
	}
	doc, _, err := splitBinding(b)
	if err != nil {
		t.Fatalf("splitBinding: %v", err)
	}
	if strings.Contains(string(doc), here) || strings.Contains(string(doc), `"pid"`) {
		t.Errorf("the shared half names this machine: %s", doc)
	}
}

// TestSplitJoinIsExact splits and joins bindings with random values in random
// fields. What the halves do not carry, the live document and a table do.
func TestSplitJoinIsExact(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	for i := range 500 {
		var b Binding
		fill(reflect.ValueOf(&b).Elem(), r, "")
		if i > 0 {
			thin(reflect.ValueOf(&b).Elem(), r)
		}
		// Decoding gives these their defaults, and no stored binding is without them.
		b.Role, b.Shape, b.Format = "builder", ShapeWriter, BindingFormat
		b.RecordID = ""

		doc, local, err := splitBinding(b)
		if err != nil {
			t.Fatalf("splitBinding: %v", err)
		}
		got, err := joinBinding(doc, local)
		if err != nil {
			t.Fatalf("joinBinding: %v", err)
		}
		got = mergeLive(got, liveOf(b))
		if b.Serve != nil {
			got.Serve.ClosedRound, got.Serve.ConfirmedRound = b.Serve.ClosedRound, b.Serve.ConfirmedRound
		}
		if !reflect.DeepEqual(got, b) {
			g, _ := json.Marshal(got)
			w, _ := json.Marshal(b)
			t.Fatalf("binding %d changed:\n got %s\nwant %s", i, g, w)
		}
	}
}

// TestAnotherMachinesHalfReadsAlone pins what a binding is without its local half.
func TestAnotherMachinesHalfReadsAlone(t *testing.T) {
	b := Binding{Name: "api", CWD: "/w", State: StateActive, Round: 3, Shape: ShapeWriter, Role: "builder",
		Builder: Endpoint{Kind: "claude", Mode: ModeHeadless, PID: 9}}
	doc, _, err := splitBinding(b)
	if err != nil {
		t.Fatalf("splitBinding: %v", err)
	}
	got, err := joinBinding(doc, nil)
	if err != nil {
		t.Fatalf("joinBinding: %v", err)
	}
	if got.Round != 3 || got.Builder.Kind != "claude" || got.CWD != "" || got.Builder.PID != 0 {
		t.Errorf("joined = %+v, want the shared fields and no others", got)
	}
}

func TestJoinRefusesABrokenHalf(t *testing.T) {
	for _, halves := range [][2]string{{"{", "{}"}, {"{}", "{"}} {
		if _, err := joinBinding([]byte(halves[0]), []byte(halves[1])); err == nil {
			t.Errorf("joinBinding(%q, %q) gave no error", halves[0], halves[1])
		}
	}
}
