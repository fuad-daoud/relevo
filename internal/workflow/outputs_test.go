package workflow

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestOutputParsesEachKind(t *testing.T) {
	t.Parallel()

	want := Outputs{
		"answer":   {Kind: OutputOneOf, Values: []string{"yes", "no"}},
		"findings": {Kind: OutputCount},
		"report":   {Kind: OutputArtifact},
	}
	var got Outputs
	if err := json.Unmarshal([]byte(`{"answer": {"one-of": ["yes", "no"]}, "findings": "count", "report": "artifact"}`), &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("outputs = %+v, want %+v", got, want)
	}
	if outcomes := got.Outcomes(); !reflect.DeepEqual(outcomes, []string{"answer", "findings"}) {
		t.Errorf("Outcomes() = %v, want [answer findings]", outcomes)
	}
	if artifacts := got.Artifacts(); !reflect.DeepEqual(artifacts, []string{"report"}) {
		t.Errorf("Artifacts() = %v, want [report]", artifacts)
	}
}

// TestOutputsRefuseABadDeclaration pins that an actor's declared outputs, which
// a person writes, stay strict and name what is wrong.
func TestOutputsRefuseABadDeclaration(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, in, want string }{
		{"empty", `{"x": {"one-of": []}}`, "one-of needs at least one value"},
		{"duplicate values", `{"x": {"one-of": ["yes", "yes"]}}`, `duplicate value "yes"`},
		{"a value of the wrong type", `{"x": {"one-of": ["yes", 2]}}`, "want a string, got number"},
		{"a one-of that is no list", `{"x": {"one-of": "yes"}}`, "want a list, got string"},
		{"an unknown scalar", `{"x": "nope"}`, `got "nope"`},
		{"an object with no one-of", `{"x": {}}`, "want one-of, count or artifact"},
		{"an unknown field", `{"x": {"one-of": ["a"], "extra": 1}}`, `unknown field "extra"`},
		{"a number", `{"x": 5}`, "got number"},
		{"a list", `[1]`, "want an object, got list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got Outputs
			if err := json.Unmarshal([]byte(tc.in), &got); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Unmarshal(%s) = %+v, %v, want an error with %q", tc.in, got, err, tc.want)
			}
		})
	}
	for _, in := range []string{`{"a":`, `{"a":"count"} {"b":"count"}`} {
		if got, err := parseOutputJSON([]byte(in)); err == nil {
			t.Errorf("parseOutputJSON(%s) = %+v, want an error", in, got)
		}
	}
}

func TestFooterOneOf(t *testing.T) {
	t.Parallel()

	o := Outputs{"answer": {Kind: OutputOneOf, Values: []string{"yes", "no"}}}
	want := "```relevo\nanswer: yes   # or: no\n```\n"
	if got := Footer(o, nil); got != want {
		t.Fatalf("Footer() = %q, want %q", got, want)
	}
}

func TestFooterCount(t *testing.T) {
	t.Parallel()

	o := Outputs{"findings": {Kind: OutputCount}}
	want := "```relevo\nfindings: 0   # a count\n```\n"
	if got := Footer(o, nil); got != want {
		t.Fatalf("Footer() = %q, want %q", got, want)
	}
}

func TestFooterArtifact(t *testing.T) {
	t.Parallel()

	plan := Outputs{"plan": {Kind: OutputArtifact}}
	if got, want := Footer(plan, map[string]string{"plan": "plans/one.md"}), "Write plan to plans/one.md.\n"; got != want {
		t.Fatalf("Footer() = %q, want %q", got, want)
	}
	if got, want := Footer(plan, nil), "Write plan to plan.md.\n"; got != want {
		t.Fatalf("Footer() with no path = %q, want %q", got, want)
	}

	mixed := Outputs{
		"plan":    {Kind: OutputArtifact},
		"verdict": {Kind: OutputOneOf, Values: []string{"pass", "changes"}},
	}
	want := "Write plan to p.md.\n\n```relevo\nverdict: pass   # or: changes\n```\n"
	if got := Footer(mixed, map[string]string{"plan": "p.md"}); got != want {
		t.Fatalf("Footer(mixed) = %q, want %q", got, want)
	}
}

func TestFooterWithNoOutcomesHasNoBlock(t *testing.T) {
	t.Parallel()

	if got := Footer(nil, nil); got != "" {
		t.Fatalf("Footer(nil) = %q, want empty", got)
	}
	artifacts := Outputs{"plan": {Kind: OutputArtifact}}
	if got := Footer(artifacts, nil); strings.Contains(got, "```relevo") {
		t.Fatalf("Footer(%+v) = %q, want no relevo block", artifacts, got)
	}
}

func TestOutputsJSONRoundTrip(t *testing.T) {
	t.Parallel()

	orig := Outputs{
		"answer":   {Kind: OutputOneOf, Values: []string{"yes", "no"}},
		"findings": {Kind: OutputCount},
		"report":   {Kind: OutputArtifact},
	}
	data, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("json.Marshal error: %v", err)
	}
	var got Outputs
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("json.Unmarshal error: %v", err)
	}
	if !reflect.DeepEqual(got, orig) {
		t.Fatalf("got %+v, want %+v", got, orig)
	}

	badMarshal := Outputs{"bad": {Kind: "invalid"}}
	if _, err := json.Marshal(badMarshal); err == nil {
		t.Fatalf("expected error marshaling invalid kind, got nil")
	}

	var badUnmarshal Outputs
	if err := json.Unmarshal([]byte(`{"bad": "invalid"}`), &badUnmarshal); err == nil {
		t.Fatalf("expected error unmarshaling invalid kind, got nil")
	}
}
