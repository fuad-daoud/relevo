// Package workflow owns the workflows a chain runs: the two shipped
// definitions, the types a chain stores one in, references and params, and the
// engine that walks the steps. It is pure and does no I/O.
package workflow

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// InputMode says whether a chain input is required or absent.
type InputMode string

const (
	InputNone     InputMode = "none"
	InputRequired InputMode = "required"
)

// Inputs declares what a chain is given.
type Inputs struct {
	Plans InputMode `json:"plans"`
}

// MarshalJSON writes a task input too, always none: an older relevo reads the
// key, and a server compares a retried create's definition with the one it
// stored.
func (in Inputs) MarshalJSON() ([]byte, error) {
	if in.Plans == "" {
		in.Plans = InputNone
	}
	return json.Marshal(struct {
		Plans InputMode `json:"plans"`
		Task  InputMode `json:"task"`
	}{in.Plans, InputNone})
}

type ParamKind string

const (
	ParamBool   ParamKind = "bool"
	ParamInt    ParamKind = "int"
	ParamString ParamKind = "string"
)

// Param is a named workflow value with a fixed kind.
type Param struct {
	Kind ParamKind
	Bool bool
	Int  int
	Str  string
}

// MarshalJSON writes a param as its bare value, the form a workflow stores.
func (p Param) MarshalJSON() ([]byte, error) {
	switch p.Kind {
	case ParamBool:
		return json.Marshal(p.Bool)
	case ParamInt:
		return json.Marshal(p.Int)
	case ParamString:
		return json.Marshal(p.Str)
	default:
		return nil, fmt.Errorf("workflow: param has unknown kind %q", string(p.Kind))
	}
}

// UnmarshalJSON reads a param's kind off its bare value.
func (p *Param) UnmarshalJSON(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	switch t := v.(type) {
	case bool:
		*p = Param{Kind: ParamBool, Bool: t}
	case string:
		*p = Param{Kind: ParamString, Str: t}
	default:
		n, err := strconv.Atoi(string(data))
		if err != nil {
			return fmt.Errorf("a param is a bool, an int or a string, got %s", data)
		}
		*p = Param{Kind: ParamInt, Int: n}
	}
	return nil
}

// Definition is one workflow: what it is called, what it takes, and its steps.
type Definition struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	Inputs      Inputs           `json:"inputs"`
	Params      map[string]Param `json:"params,omitempty"`
	Start       string           `json:"start"`
	Steps       map[string]Step  `json:"steps"`
}

// Step is one node of a workflow graph. Its fields are in the order of their
// stored names, the order every release has written them in.
type Step struct {
	Budget  *Budget           `json:"budget,omitempty"`
	Check   string            `json:"check,omitempty"`
	Cleanup string            `json:"cleanup,omitempty"`
	ForEach string            `json:"for-each,omitempty"`
	On      map[string]Target `json:"on,omitempty"`
	Run     string            `json:"run,omitempty"`
	Seed    string            `json:"seed,omitempty"`
	When    string            `json:"when,omitempty"`
}

// Kinds lists the kind keys this step carries, in a fixed order.
func (s Step) Kinds() []string {
	kinds := make([]string, 0, 6)
	if s.Run != "" {
		kinds = append(kinds, "run")
	}
	if s.Check != "" {
		kinds = append(kinds, "check")
	}
	if s.Cleanup != "" {
		kinds = append(kinds, "cleanup")
	}
	if s.ForEach != "" {
		kinds = append(kinds, "for-each")
	}
	if s.When != "" {
		kinds = append(kinds, "when")
	}
	return kinds
}

// TargetKind tells a step target from done and from a halt.
type TargetKind string

const (
	TargetStep TargetKind = "step"
	TargetDone TargetKind = "done"
	TargetHalt TargetKind = "halt"
)

// Target is what an on entry does: go to a step, finish, or halt with a reason.
type Target struct {
	Kind   TargetKind
	Step   string
	Reason string
}

func StepTarget(step string) Target { return Target{Kind: TargetStep, Step: step} }

func DoneTarget() Target { return Target{Kind: TargetDone} }

func HaltTarget(reason string) Target { return Target{Kind: TargetHalt, Reason: reason} }

// MarshalJSON writes a target as a step id, the word done, or {halt: reason}.
func (t Target) MarshalJSON() ([]byte, error) {
	switch t.Kind {
	case TargetStep:
		return json.Marshal(t.Step)
	case TargetDone:
		return json.Marshal("done")
	case TargetHalt:
		return json.Marshal(struct {
			Halt string `json:"halt"`
		}{t.Reason})
	default:
		return nil, fmt.Errorf("workflow: target has unknown kind %q", string(t.Kind))
	}
}

// UnmarshalJSON reads a target as MarshalJSON writes it.
func (t *Target) UnmarshalJSON(data []byte) error {
	var step string
	if json.Unmarshal(data, &step) == nil {
		*t = StepTarget(step)
		if step == "done" {
			*t = DoneTarget()
		}
		return nil
	}
	var halt struct{ Halt *string }
	if err := json.Unmarshal(data, &halt); err != nil || halt.Halt == nil {
		return fmt.Errorf("a target is a step id, done or {halt: reason}, got %s", data)
	}
	*t = HaltTarget(*halt.Halt)
	return nil
}

// Limit is a budget's max: a count, or a reference to a param holding one.
type Limit struct {
	Count int
	Ref   string
}

// Text renders a limit as it is written in a definition, so a wording that
// quotes a budget quotes its own expression rather than a resolved number.
func (l Limit) Text() string {
	if l.Ref == "" {
		return strconv.Itoa(l.Count)
	}
	return l.Ref
}

// MarshalJSON writes a limit as its count or its reference.
func (l Limit) MarshalJSON() ([]byte, error) {
	if l.Ref != "" {
		return json.Marshal(l.Ref)
	}
	return json.Marshal(l.Count)
}

// UnmarshalJSON reads a limit as MarshalJSON writes it.
func (l *Limit) UnmarshalJSON(data []byte) error {
	*l = Limit{}
	if json.Unmarshal(data, &l.Ref) == nil {
		return nil
	}
	if err := json.Unmarshal(data, &l.Count); err != nil {
		return fmt.Errorf("a budget's max is an int or a param reference, got %s", data)
	}
	return nil
}

// Per says which step entries reset a budget's count.
type Per struct {
	Chain bool
	Steps []string
}

// MarshalJSON writes per as chain, a step id, or a list of step ids.
func (p Per) MarshalJSON() ([]byte, error) {
	switch {
	case p.Chain:
		return json.Marshal("chain")
	case len(p.Steps) == 1:
		return json.Marshal(p.Steps[0])
	case len(p.Steps) > 1:
		return json.Marshal(p.Steps)
	default:
		return nil, fmt.Errorf("workflow: budget per names no step")
	}
}

// UnmarshalJSON reads per as MarshalJSON writes it.
func (p *Per) UnmarshalJSON(data []byte) error {
	var step string
	if json.Unmarshal(data, &step) == nil {
		*p = Per{Steps: []string{step}}
		if step == "chain" {
			*p = Per{Chain: true}
		}
		return nil
	}
	*p = Per{}
	if err := json.Unmarshal(data, &p.Steps); err != nil {
		return fmt.Errorf("a budget's per is chain, a step id or a list of them, got %s", data)
	}
	return nil
}

// Budget bounds a step's visits: past Max it goes to Then, and Per resets the
// count whenever one of its steps is entered.
type Budget struct {
	Max  Limit  `json:"max"`
	Per  Per    `json:"per"`
	Then Target `json:"then"`
}
