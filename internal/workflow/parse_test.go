package workflow

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const everyFieldJSON = `{
  "name": "sample",
  "description": "a sample workflow",
  "inputs": {"plans": "required", "task": "none"},
  "params": {"builder": "builder", "regate": 2, "scan": true},
  "start": "plans",
  "steps": {
    "plans": {"for-each": "plans", "on": {"next": "build", "empty": "done"}},
    "build": {"run": "{{params.builder}}", "seed": "{{plans.current}}", "on": {"done": "check"}},
    "check": {"check": "make check", "on": {"green": "done", "red": {"halt": "check red"}}},
    "gate": {"when": "{{params.scan}}", "on": {"true": "build", "false": "done"}},
    "tidy": {"cleanup": "make clean", "on": {"done": "done"}},
    "repair": {"run": "{{params.builder}}", "seed": "shipped:repair", "budget": {"max": "{{params.regate}}", "per": ["build", "check"], "then": "done"}, "on": {"done": "done"}}
  }
}`

func mustParse(t *testing.T, data string) Definition {
	t.Helper()
	def, err := Parse([]byte(data))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return def
}

func TestParseReadsEveryField(t *testing.T) {
	on := func(key string, to Target) map[string]Target { return map[string]Target{key: to} }
	want := Definition{
		Name: "sample", Description: "a sample workflow", Start: "plans",
		Inputs: Inputs{Plans: InputRequired},
		Params: map[string]Param{
			"builder": {Kind: ParamString, Str: "builder"},
			"regate":  {Kind: ParamInt, Int: 2},
			"scan":    {Kind: ParamBool, Bool: true},
		},
		Steps: map[string]Step{
			"plans": {ForEach: "plans", On: map[string]Target{"next": StepTarget("build"), "empty": DoneTarget()}},
			"build": {Run: "{{params.builder}}", Seed: "{{plans.current}}", On: on("done", StepTarget("check"))},
			"check": {Check: "make check", On: map[string]Target{"green": DoneTarget(), "red": HaltTarget("check red")}},
			"gate":  {When: "{{params.scan}}", On: map[string]Target{"true": StepTarget("build"), "false": DoneTarget()}},
			"tidy":  {Cleanup: "make clean", On: on("done", DoneTarget())},
			"repair": {
				Run: "{{params.builder}}", Seed: "shipped:repair", On: on("done", DoneTarget()),
				Budget: &Budget{Max: Limit{Ref: "{{params.regate}}"}, Per: Per{Steps: []string{"build", "check"}}, Then: DoneTarget()},
			},
		},
	}
	if got := mustParse(t, everyFieldJSON); !reflect.DeepEqual(got, want) {
		t.Fatalf("Parse = %+v, want %+v", got, want)
	}
}

// TestParseLeavesAnUnknownPartOut pins the reader's tolerance: a definition
// with a step kind and fields this release does not have still reads, with the
// steps it does know whole.
func TestParseLeavesAnUnknownPartOut(t *testing.T) {
	def := mustParse(t, `{"name": "old", "extra": 1, "inputs": {"plans": "optional", "task": "required"}, "start": "split", "steps": {
	  "split": {"split": {"each": "plans"}, "on": {"joined": "merge"}},
	  "merge": {"run": "builder", "on": {"done": "done"}}
	}}`)
	if got := def.Steps["split"]; len(got.Kinds()) != 0 || got.On["joined"] != StepTarget("merge") {
		t.Errorf("split = %+v, want no kind and its edge", got)
	}
	if def.Steps["merge"].Run != "builder" || def.Inputs.Plans != "optional" {
		t.Errorf("def = %+v, want the known parts read", def)
	}
}

func TestParseRefusesWhatIsNotADefinition(t *testing.T) {
	for _, in := range []string{
		"   \n\t",
		`{"name":`,
		`{"name": "x"} {"name": "y"}`,
		`[]`,
		`{"name": 5}`,
		`{"inputs": []}`,
		`{"inputs": {"plans": 5}}`,
		`{"params": []}`,
		`{"params": {"x": 1.5}}`,
		`{"params": {"x": []}}`,
		`{"steps": []}`,
		`{"steps": {"a": 5}}`,
		`{"steps": {"a": {"run": 5}}}`,
		`{"steps": {"a": {"budget": []}}}`,
		`{"steps": {"a": {"budget": {"max": 1.5}}}}`,
		`{"steps": {"a": {"budget": {"max": true}}}}`,
		`{"steps": {"a": {"budget": {"per": 5}}}}`,
		`{"steps": {"a": {"budget": {"per": ["b", 2]}}}}`,
		`{"steps": {"a": {"on": []}}}`,
		`{"steps": {"a": {"on": {"done": 5}}}}`,
		`{"steps": {"a": {"on": {"done": {"other": 1}}}}}`,
		`{"steps": {"a": {"on": {"done": {"halt": 5}}}}}`,
	} {
		if got, err := Parse([]byte(in)); err == nil || !strings.HasPrefix(err.Error(), "workflow: ") {
			t.Errorf("Parse(%s) = %+v, %v, want an error", in, got, err)
		}
	}
}

func TestParseKeepsEveryKindKeyOfAStep(t *testing.T) {
	step := mustParse(t, `{"steps": {"a": {"run": "x", "check": "y", "on": {"done": "done"}}}}`).Steps["a"]
	if want := []string{"run", "check"}; !reflect.DeepEqual(step.Kinds(), want) {
		t.Fatalf("kinds = %v, want %v", step.Kinds(), want)
	}
}

func TestBudgetReadsACountAndEachPer(t *testing.T) {
	def := mustParse(t, `{"steps": {
	  "a": {"budget": {"max": 3, "per": "b", "then": "done"}},
	  "b": {"budget": {"max": "{{params.n}}", "per": ["c", "d"], "then": {"halt": "stop"}}},
	  "c": {"budget": {"max": 1, "per": "chain", "then": "done"}}
	}}`)
	for id, want := range map[string]Budget{
		"a": {Max: Limit{Count: 3}, Per: Per{Steps: []string{"b"}}, Then: DoneTarget()},
		"b": {Max: Limit{Ref: "{{params.n}}"}, Per: Per{Steps: []string{"c", "d"}}, Then: HaltTarget("stop")},
		"c": {Max: Limit{Count: 1}, Per: Per{Chain: true}, Then: DoneTarget()},
	} {
		if got := *def.Steps[id].Budget; !reflect.DeepEqual(got, want) {
			t.Errorf("budget %s = %+v, want %+v", id, got, want)
		}
	}
}

func TestDefinitionRoundTripsThroughJSON(t *testing.T) {
	direct, _ := Shipped("direct-fix")
	for _, def := range []Definition{Default(), direct, mustParse(t, everyFieldJSON)} {
		data, err := json.Marshal(def)
		if err != nil {
			t.Fatalf("marshal %s: %v", def.Name, err)
		}
		if got := mustParse(t, string(data)); !reflect.DeepEqual(def, got) {
			t.Fatalf("round trip changed %s:\n before %#v\n after  %#v", def.Name, def, got)
		}
	}
}

// TestInputsAlwaysNameNoTask pins the key an older relevo reads beside plans.
func TestInputsAlwaysNameNoTask(t *testing.T) {
	for in, want := range map[Inputs]string{
		{}:                     `{"plans":"none","task":"none"}`,
		{Plans: InputRequired}: `{"plans":"required","task":"none"}`,
	} {
		if got, err := json.Marshal(in); err != nil || string(got) != want {
			t.Errorf("Marshal(%+v) = %s, %v, want %s", in, got, err, want)
		}
	}
}

// TestCannotRunTakesTheShippedWorkflowsAlone pins what a stored definition has
// to be to run: a shipped name, with nothing in it this release left unread.
func TestCannotRunTakesTheShippedWorkflowsAlone(t *testing.T) {
	stored := func(name string, edit func(map[string]any)) []byte {
		def, _ := Shipped(name)
		data, err := json.Marshal(def)
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		edit(doc)
		out, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		return out
	}
	step := func(doc map[string]any, id string) map[string]any {
		return doc["steps"].(map[string]any)[id].(map[string]any)
	}
	const parts = `workflow "default" has parts this relevo cannot run`
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"default", stored("default", func(map[string]any) {}), ""},
		{"direct-fix", stored("direct-fix", func(map[string]any) {}), ""},
		{"a null part", stored("default", func(d map[string]any) { d["later"] = nil }), ""},
		{"another name", stored("default", func(d map[string]any) { d["name"] = "mine" }), `workflow "mine" is a custom one, which relevo no longer runs`},
		{"no name", []byte(`{}`), `workflow "" is a custom one, which relevo no longer runs`},
		{"an unknown part", stored("default", func(d map[string]any) { d["later"] = 1 }), parts},
		{"an unknown object", stored("default", func(d map[string]any) { d["later"] = map[string]any{} }), parts},
		{"an unknown list", stored("default", func(d map[string]any) { d["later"] = []any{} }), parts},
		{"a step of an unknown kind", stored("default", func(d map[string]any) { step(d, "build")["fork"] = map[string]any{"each": "plans"} }), parts},
		{"a task it would not give", stored("default", func(d map[string]any) { d["inputs"].(map[string]any)["task"] = "required" }), parts},
		{"not a definition", []byte(`[]`), "workflow: json: cannot unmarshal array into Go value of type workflow.Definition"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := CannotRun(tc.data); got != tc.want {
				t.Errorf("CannotRun = %q, want %q", got, tc.want)
			}
		})
	}
}
