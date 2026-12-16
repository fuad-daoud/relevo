package workflow

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// This file pins the branches the reading and engine tests leave unexercised.
// Each case names the behaviour it pins, not just the line it reaches.

// jsonValue decodes one JSON document into the generic shape the decoders
// read, with numbers as json.Number.
func jsonValue(t *testing.T, doc string) any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode %q: %v", doc, err)
	}
	return v
}

func TestTypeNameNamesEveryDecodedShape(t *testing.T) {
	cases := []struct {
		v    any
		want string
	}{
		{nil, "null"},
		{true, "bool"},
		{"x", "string"},
		{json.Number("1"), "number"},
		{[]any{}, "list"},
		{map[string]any{}, "object"},
		{int(1), "int"},
	}
	for _, tc := range cases {
		if got := typeName(tc.v); got != tc.want {
			t.Errorf("typeName(%#v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}

func TestObjectAndListAtRejectBadShapes(t *testing.T) {
	if got, err := objectAt(jsonValue(t, `[]`), ""); err == nil {
		t.Errorf("objectAt(list) = %+v, want an error", got)
	}
	if got, err := listAt(jsonValue(t, `{}`), ""); err == nil {
		t.Errorf("listAt(object) = %+v, want an error", got)
	}
}

func TestOutcomeValueValidRejectsAnArtifact(t *testing.T) {
	if outcomeValueValid(Output{Kind: OutputArtifact}, "x") {
		t.Fatal("an artifact accepted a block value")
	}
}

func TestSnippetBoundsALongUnterminatedReference(t *testing.T) {
	_, err := Refs("{{" + strings.Repeat("a", 40))
	if err == nil {
		t.Fatal("a long unterminated reference parsed without error")
	}
	if !strings.Contains(err.Error(), "...") {
		t.Fatalf("err = %v, want the snippet truncated", err)
	}
}

func TestRenderParamsLeavesAnUnterminatedReferenceAlone(t *testing.T) {
	if got := RenderParams(Default(), "before {{params.gate"); got != "before {{params.gate" {
		t.Fatalf("RenderParams = %q, want the text unchanged", got)
	}
}

func TestParamRenderAndParseRejectAnUnknownKind(t *testing.T) {
	if got := (Param{Kind: ParamKind("nope")}).render(); got != "" {
		t.Fatalf("render = %q, want empty", got)
	}
	if _, err := (Param{Kind: ParamKind("nope")}).withValue("x"); err == nil {
		t.Fatal("withValue accepted an unknown kind")
	}
	if _, err := WithParams(Default(), nil); err != nil {
		t.Fatalf("WithParams(nil) = %v, want the definition unchanged", err)
	}
}

func TestDefinitionPartsRejectUnknownKinds(t *testing.T) {
	if _, err := (Param{Kind: ParamKind("nope")}).MarshalJSON(); err == nil {
		t.Error("a param with an unknown kind marshalled without error")
	}
	if _, err := (Target{Kind: TargetKind("nope")}).MarshalJSON(); err == nil {
		t.Error("a target with an unknown kind marshalled without error")
	}
	if _, err := (Per{}).MarshalJSON(); err == nil {
		t.Error("an empty per marshalled without error")
	}
	if got, err := (Per{Steps: []string{"a", "b"}}).MarshalJSON(); err != nil || string(got) != `["a","b"]` {
		t.Fatalf("per list = %s, err %v", got, err)
	}
	if _, err := json.Marshal(Budget{Max: Limit{Ref: "{{params.regate}}"}, Per: Per{Chain: true}, Then: DoneTarget()}); err != nil {
		t.Fatalf("marshal a budget: %v", err)
	}
}

func TestResumeClosedRejectsForeignCloses(t *testing.T) {
	def := Default()
	base := State{
		Status:   StatusHalted,
		At:       "build",
		Awaiting: Awaiting{Step: "build", Member: "builder", Round: 1},
	}
	if _, _, err := Resume(def, base, ResumeOpts{Closed: &Event{Kind: EventCheckClosed}}); err == nil {
		t.Error("a check close resumed a halted chain")
	}
	unknown := base
	unknown.At = "ghost"
	if _, _, err := Resume(def, unknown, ResumeOpts{Closed: &Event{Kind: EventStepClosed, Step: "ghost", Member: "builder", Round: 2}}); err == nil {
		t.Error("a close on an unknown step resumed a halted chain")
	}
	notRun := base
	notRun.At = "check"
	if _, _, err := Resume(def, notRun, ResumeOpts{Closed: &Event{Kind: EventStepClosed, Step: "check", Member: "builder", Round: 2}}); err == nil {
		t.Error("a close on a check step resumed a halted chain")
	}
}

func TestEnterRejectsUnknownAndKindlessSteps(t *testing.T) {
	def := tdef("a", map[string]Step{"a": {Run: "builder"}})
	if _, acts := enter(def, runningState(), "ghost", 0); len(acts) != 1 || acts[0].Kind != ActionHalt {
		t.Fatalf("enter(ghost) = %+v, want a halt", acts)
	}
	kindless := tdef("a", map[string]Step{"a": {}})
	if _, acts := enter(kindless, runningState(), "a", 0); len(acts) != 1 || acts[0].Kind != ActionHalt {
		t.Fatalf("enter(kindless) = %+v, want a halt", acts)
	}
}

func TestRenderLimitTreatsANonIntParamAsZero(t *testing.T) {
	def := Default()
	if got := renderLimit(def, Limit{Ref: "{{params.gate}}"}); got != 0 {
		t.Fatalf("renderLimit(a string param) = %d, want 0", got)
	}
	if got := renderLimit(def, Limit{Count: 4}); got != 4 {
		t.Fatalf("renderLimit(4) = %d, want 4", got)
	}
}

func TestForEachHaltsPastTheWalkCap(t *testing.T) {
	def := Default()
	if _, acts := walkForEach(def, runningState(), "plans", def.Steps["plans"], len(def.Steps)+2); len(acts) != 1 || acts[0].Kind != ActionHalt {
		t.Fatalf("walkForEach past the cap = %+v, want a halt", acts)
	}
}

func TestWhenTrueAndControlRouteEdges(t *testing.T) {
	def := tdef("w", map[string]Step{"w": {When: "{{params.b}}"}, "t": {Run: "builder"}})
	def.Params = map[string]Param{"b": {Kind: ParamBool, Bool: true}}
	if !whenTrue(def, "{{params.b}}") {
		t.Fatal("whenTrue did not read a true bool")
	}
	if whenTrue(def, "{{task}}") {
		t.Fatal("whenTrue read a non-params reference as true")
	}
	if whenTrue(def, "garbage") {
		t.Fatal("whenTrue read a non-reference as true")
	}
	if _, acts := controlRoute(def, runningState(), "w", map[string]Target{}, "next", 0); len(acts) != 1 || acts[0].Kind != ActionHalt {
		t.Fatalf("controlRoute with no edge = %+v, want a halt", acts)
	}
}

func TestNextUnmatchedDoneAndHaltedReasons(t *testing.T) {
	nothing := tdef("a", map[string]Step{"a": {Run: "builder", On: map[string]Target{"status=halted": StepTarget("a")}}})
	e := Event{Kind: EventStepClosed, Step: "a", Member: "builder", Round: 1, Status: "done"}
	s, acts := Next(nothing, awaitingRun("a", "builder", 1), e)
	if s.Status != StatusHalted || s.Reason != "a done: no edge matches" {
		t.Fatalf("done with no edge: reason %q", s.Reason)
	}
	if len(acts) != 1 || acts[0].Kind != ActionHalt {
		t.Fatalf("actions = %+v, want a halt", acts)
	}

	outcomes := tdef("a", map[string]Step{"a": {Run: "reviewer", On: map[string]Target{"verdict=pass": StepTarget("a")}}})
	e = Event{Kind: EventStepClosed, Step: "a", Member: "reviewer", Round: 1, Status: "done",
		Outcomes: map[string]string{"verdict": "changes"}}
	s, _ = Next(outcomes, awaitingRun("a", "reviewer", 1), e)
	if want := "a done: no edge matches outcomes verdict=changes"; s.Reason != want {
		t.Fatalf("reason = %q, want %q", s.Reason, want)
	}

	reasonless := tdef("a", map[string]Step{"a": {Run: "builder", On: map[string]Target{"status=halted": StepTarget("a")}}})
	e = Event{Kind: EventStepClosed, Step: "a", Member: "builder", Round: 1, Status: "blocked"}
	s, _ = Next(reasonless, awaitingRun("a", "builder", 1), e)
	if s.Reason != "a blocked" {
		t.Fatalf("reason = %q, want the bare step and status", s.Reason)
	}
}

func TestNextMatchFallbacks(t *testing.T) {
	statusDone := tdef("a", map[string]Step{
		"a": {Run: "builder", On: map[string]Target{"status=done": StepTarget("b")}},
		"b": {Run: "builder"},
	})
	e := Event{Kind: EventStepClosed, Step: "a", Member: "builder", Round: 1, Status: "done"}
	if s, _ := Next(statusDone, awaitingRun("a", "builder", 1), e); s.At != "b" {
		t.Fatalf("status=done edge: at = %q, want b", s.At)
	}

	elseOn := tdef("a", map[string]Step{
		"a": {Run: "builder", On: map[string]Target{"else": StepTarget("b")}},
		"b": {Run: "builder"},
	})
	if s, _ := Next(elseOn, awaitingRun("a", "builder", 1), e); s.At != "b" {
		t.Fatalf("else edge: at = %q, want b", s.At)
	}

	count := tdef("a", map[string]Step{
		"a": {Run: "security", On: map[string]Target{"n=0": StepTarget("b")}},
		"b": {Run: "builder"},
	})
	countEvent := Event{Kind: EventStepClosed, Step: "a", Member: "security", Round: 1, Status: "done",
		Outcomes: map[string]string{"n": "0"}}
	if s, _ := Next(count, awaitingRun("a", "security", 1), countEvent); s.At != "b" {
		t.Fatalf("count =0 arm: at = %q, want b", s.At)
	}
}

func TestCheckClosedFallbacks(t *testing.T) {
	none := tdef("c", map[string]Step{"c": {Check: "make check", On: map[string]Target{"green": DoneTarget()}}})
	e := Event{Kind: EventCheckClosed, Step: "c", Run: 1, Result: "red"}
	if s, _ := Next(none, awaitingCheck("c", 1), e); s.Reason != "c red: no edge matches" {
		t.Fatalf("no edge: reason = %q", s.Reason)
	}
	bare := tdef("c", map[string]Step{"c": {Check: "make check", On: map[string]Target{"red": DoneTarget()}}})
	if s, _ := Next(bare, awaitingCheck("c", 1), e); s.Status != StatusDone {
		t.Fatalf("bare result: status = %q, want done", s.Status)
	}
	elseOn := tdef("c", map[string]Step{"c": {Check: "make check", On: map[string]Target{"else": DoneTarget()}}})
	if s, _ := Next(elseOn, awaitingCheck("c", 1), e); s.Status != StatusDone {
		t.Fatalf("else: status = %q, want done", s.Status)
	}
}

func TestNextGuardsAndNilMaps(t *testing.T) {
	def := tdef("a", map[string]Step{"a": {Run: "builder", On: map[string]Target{"done": StepTarget("b")}}, "b": {Run: "builder"}})

	// A needs_you while a check is awaited matches the check.
	checking := tdef("c", map[string]Step{"c": {Check: "make check", On: map[string]Target{"green": DoneTarget()}}})
	e := Event{Kind: EventNeedsYou, Step: "c", Run: 4, Reason: "stop"}
	if s, _ := Next(checking, awaitingCheck("c", 4), e); s.Status != StatusHalted || s.Reason != "stop" {
		t.Fatalf("needs_you on a check: %q %q", s.Status, s.Reason)
	}

	// An unknown kind changes nothing.
	before := awaitingRun("a", "builder", 1)
	if s, acts := Next(def, before, Event{Kind: EventKind("bogus")}); len(acts) != 0 || !reflect.DeepEqual(s, before) {
		t.Fatalf("unknown kind: state %+v, actions %+v", s, acts)
	}

	// A state with nil maps gains them when a step is entered.
	sent, acts := enter(def, State{Status: StatusRunning}, "b", 0)
	if len(acts) != 1 || acts[0].Kind != ActionSend {
		t.Fatalf("enter on nil maps: actions %+v, want a send", acts)
	}
	if sent.Results == nil || sent.Visits == nil || sent.Iter == nil {
		t.Fatalf("enter left a state map nil: %+v", sent)
	}
	if m := ensureResults(nil); m == nil || len(m) != 0 {
		t.Fatalf("ensureResults(nil) = %v, want an empty map", m)
	}
	if m := ensureResults(map[string]Result{"x": {}}); len(m) != 1 {
		t.Fatalf("ensureResults(one) = %v, want the map back", m)
	}
}
