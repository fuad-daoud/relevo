package workflow

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var updateGolden = flag.Bool("update", false, "rewrite the shipped chains' golden files")

// assertGolden compares got with a file under testdata, rewriting it under
// -update.
func assertGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatalf("write golden: %v", err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if got == string(want) {
		return
	}
	wantLines, gotLines := strings.Split(string(want), "\n"), strings.Split(got, "\n")
	for i := range max(len(wantLines), len(gotLines)) {
		var w, g string
		if i < len(wantLines) {
			w = wantLines[i]
		}
		if i < len(gotLines) {
			g = gotLines[i]
		}
		if w != g {
			t.Fatalf("%s differs at line %d:\nwant %s\ngot  %s", name, i+1, w, g)
		}
	}
}

// walkRun is one shipped chain as it starts: its definition, with the params a
// start would fill, pruned exactly as a start prunes it.
func walkRun(t *testing.T, name string, values map[string]string) Definition {
	t.Helper()
	def, ok := Shipped(name)
	if !ok {
		t.Fatalf("no shipped workflow %q", name)
	}
	def, err := WithParams(def, values)
	if err != nil {
		t.Fatalf("WithParams: %v", err)
	}
	return PruneEmptyCleanup(def)
}

// walkStateText renders the position a chain is in: everything a status, a
// trace or a resume reads.
func walkStateText(s State) string {
	var visits []string
	for _, id := range slices.Sorted(maps.Keys(s.Visits)) {
		if s.Visits[id] > 0 {
			visits = append(visits, fmt.Sprintf("%s:%d", id, s.Visits[id]))
		}
	}
	var iters []string
	for _, id := range slices.Sorted(maps.Keys(s.Iter)) {
		it := s.Iter[id]
		iters = append(iters, fmt.Sprintf("%s:%d/%d done=%t", id, it.Index, len(it.Items), it.Done))
	}
	text := fmt.Sprintf("%s at=%s", s.Status, s.At)
	if s.Status == StatusRunning {
		text += fmt.Sprintf(" awaits=%s/%s", s.Awaiting.Step, s.Awaiting.Member)
	}
	if s.Reason != "" {
		text += fmt.Sprintf(" reason=%q", s.Reason)
	}
	return text + " visits=[" + strings.Join(visits, " ") + "] walk=[" + strings.Join(iters, " ") + "]"
}

func walkActionsText(actions []Action) string {
	var out []string
	for _, a := range actions {
		text := string(a.Kind) + " " + a.Step
		for _, f := range []struct{ name, value string }{
			{"actor", a.Actor}, {"seed", a.Seed}, {"command", a.Command},
			{"reason", a.Reason}, {"override", a.Override},
		} {
			if f.value != "" {
				text += fmt.Sprintf(" %s=%q", f.name, f.value)
			}
		}
		out = append(out, text)
	}
	return strings.Join(out, "; ")
}

// walkKey is what decides a position's future: where it is, how often it was
// there, and the results a pass is gated on.
func walkKey(s State) string {
	var results []string
	for _, id := range slices.Sorted(maps.Keys(s.Results)) {
		results = append(results, id+"="+s.Results[id].Status+"/"+s.Results[id].Override)
	}
	return walkStateText(s) + " " + strings.Join(results, " ")
}

func walkClone(t *testing.T, s State) State {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	var out State
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	return out
}

type walkEvent struct {
	label string
	event Event
}

// walkEvents are the closes a chain can see at the step it awaits: what the
// step's member or command can end with, then a stop and a round that needs the
// human.
func walkEvents(def Definition, s State) []walkEvent {
	at := s.Awaiting
	base := Event{Step: at.Step, Member: at.Member, Round: at.Round, Run: at.Run}
	var out []walkEvent
	add := func(label string, change func(*Event)) {
		e := base
		change(&e)
		out = append(out, walkEvent{label, e})
	}
	step := def.Steps[at.Step]
	switch {
	case step.Run != "":
		closed := func(outcome, value string) func(*Event) {
			return func(e *Event) {
				e.Kind, e.Status = EventStepClosed, "done"
				if outcome != "" {
					e.Outcomes = map[string]string{outcome: value}
				}
			}
		}
		switch {
		case strings.Contains(step.Run, "reviewer"):
			add("verdict=pass", closed("verdict", "pass"))
			add("verdict=changes", closed("verdict", "changes"))
			add("verdict=pass override", func(e *Event) {
				closed("verdict", "pass")(e)
				e.Override = "accepted"
			})
		case strings.Contains(step.Run, "security"):
			add("findings=0", closed("findings", "0"))
			add("findings=2", closed("findings", "2"))
		default:
			add("done", closed("", ""))
		}
		add("status=halted", func(e *Event) {
			e.Kind, e.Status, e.Reason = EventStepClosed, "halted", "the runner gave up"
		})
	case step.Cleanup != "":
		add("exit 0", func(e *Event) { e.Kind, e.Result = EventCheckClosed, "green" })
		add("exit 1", func(e *Event) { e.Kind, e.Result, e.ExitCode = EventCheckClosed, "red", 1 })
	default:
		add("green", func(e *Event) { e.Kind, e.Result = EventCheckClosed, "green" })
		add("red", func(e *Event) { e.Kind, e.Result = EventCheckClosed, "red" })
		add("same red again", func(e *Event) { e.Kind, e.Result, e.RepeatRed = EventCheckClosed, "red", true })
	}
	add("needs you", func(e *Event) { e.Kind, e.Reason = EventNeedsYou, "a question" })
	add("stopped", func(e *Event) { e.Kind = EventStopped })
	return out
}

// walkAwait gives the awaited close an identity the way relevo does once it has
// acted: a run step's round, a check's run.
func walkAwait(s State) State {
	if s.Status != StatusRunning {
		return s
	}
	if s.Awaiting.Member != "" {
		s.Awaiting.Round = 1
	} else {
		s.Awaiting.Run = 1
	}
	return s
}

// walkEdges is a walk with the positions folded together: each step, each close
// it can see, and each thing that can follow, once. The whole walk of a chain
// with every part on is megabytes, so its golden holds this and the whole walk's
// hash: the edges show what changed, the hash catches a count that moved.
func walkEdges(walk string) string {
	edges := map[string]bool{}
	step := ""
	for line := range strings.SplitSeq(walk, "\n") {
		if at, ok := strings.CutPrefix(line, "running at="); ok {
			step, _, _ = strings.Cut(at, " ")
			continue
		}
		if event, ok := strings.CutPrefix(line, "  "); ok {
			event, _, _ = strings.Cut(event, " visits=[")
			edges[step+": "+event] = true
		}
	}
	return strings.Join(slices.Sorted(maps.Keys(edges)), "\n") +
		fmt.Sprintf("\n\nwhole walk: %d lines, sha256 %x\n", strings.Count(walk, "\n"), sha256.Sum256([]byte(walk)))
}

// walkEverything renders every position a chain can reach and every close it can
// see there, so a change to a step, an edge, a budget or a halt's wording shows
// as a changed line. It returns the halted and stopped positions as well.
func walkEverything(t *testing.T, def Definition, plans []string) (string, map[string]State) {
	t.Helper()
	var out strings.Builder
	ended := map[string]State{}
	start, actions := Start(def, StartInputs{Plans: plans})
	fmt.Fprintf(&out, "start -> %s | %s\n", walkActionsText(actions), walkStateText(start))
	queue, seen := []State{walkAwait(start)}, map[string]bool{walkKey(start): true}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		fmt.Fprintf(&out, "\n%s\n", walkStateText(s))
		for _, e := range walkEvents(def, s) {
			next, actions := Next(def, walkClone(t, s), e.event)
			fmt.Fprintf(&out, "  %s -> %s | %s\n", e.label, walkActionsText(actions), walkStateText(next))
			if next.Status == StatusHalted || next.Status == StatusStopped {
				ended[walkStateText(next)] = next
			}
			if key := walkKey(next); next.Status == StatusRunning && !seen[key] {
				seen[key] = true
				queue = append(queue, walkAwait(next))
			}
		}
	}
	return out.String(), ended
}

var (
	// walkFull turns every part of a chain on: both cleanups, the check and the
	// scan. One correction keeps the walk small; TestShippedCorrectionBudget
	// covers the shipped three.
	walkFull = map[string]string{
		"gate": "make check", "cleanup_round": "tidy", "cleanup_chain": "sweep", "max_corrections": "1",
	}
	walkBare = map[string]string{"scan": "false", "max_corrections": "1"}
)

var shippedNames = []string{"default", "direct-fix"}

// TestShippedDefinitions pins both shipped chains as a chain stores them and
// `show --workflow` prints them, raw and as a start with no cleanup prunes them.
func TestShippedDefinitions(t *testing.T) {
	t.Parallel()

	for _, name := range shippedNames {
		def, ok := Shipped(name)
		if !ok {
			t.Fatalf("no shipped workflow %q", name)
		}
		for suffix, d := range map[string]Definition{"": def, "-pruned": walkRun(t, name, nil)} {
			raw, err := json.MarshalIndent(d, "", "  ")
			if err != nil {
				t.Fatalf("marshal %s: %v", name, err)
			}
			assertGolden(t, "shipped/"+name+suffix+".json", string(raw)+"\n")
			compact, err := json.Marshal(d)
			if err != nil {
				t.Fatalf("marshal %s: %v", name, err)
			}
			back, err := Parse(compact)
			if err != nil {
				t.Fatalf("Parse stored %s: %v", name, err)
			}
			again, err := json.Marshal(back)
			if err != nil {
				t.Fatalf("marshal %s again: %v", name, err)
			}
			if !bytes.Equal(again, compact) {
				t.Errorf("stored %s%s reads back as\n%s\nwant\n%s", name, suffix, again, compact)
			}
		}
	}
}

// TestShippedChainsWalkEveryPosition pins every transition of both shipped
// chains, with every part on and with only plans and reviews.
func TestShippedChainsWalkEveryPosition(t *testing.T) {
	t.Parallel()

	for _, name := range shippedNames {
		for mode, values := range map[string]map[string]string{"full": walkFull, "bare": walkBare} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()

				def := walkRun(t, name, values)
				got, _ := walkEverything(t, def, []string{"one.md", "two.md"})
				if mode == "full" {
					assertGolden(t, "walk/"+name+"-full.golden", walkEdges(got))
				} else {
					assertGolden(t, "walk/"+name+"-bare.golden", got)
				}
				for _, id := range slices.Sorted(maps.Keys(def.Steps)) {
					switch kindOf(def.Steps[id]) {
					case "run", "check", "cleanup":
						if mode == "full" && !strings.Contains(got, "awaits="+id+"/") {
							t.Errorf("the walk never reaches step %s", id)
						}
					}
				}
			})
		}
	}
}

// TestShippedChainsResumeFromEveryStep pins how both chains come back from each
// step they can halt at, and from each step a human can name.
func TestShippedChainsResumeFromEveryStep(t *testing.T) {
	t.Parallel()

	for _, name := range shippedNames {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			def := walkRun(t, name, walkFull)
			_, ended := walkEverything(t, def, []string{"one.md", "two.md"})
			var out strings.Builder
			line := func(label string, s State, opts ResumeOpts) {
				next, actions, err := Resume(def, walkClone(t, s), opts)
				if err != nil {
					fmt.Fprintf(&out, "  %s -> refused: %v\n", label, err)
					return
				}
				fmt.Fprintf(&out, "  %s -> %s | %s\n", label, walkActionsText(actions), walkStateText(next))
			}
			seen := map[string]bool{}
			for _, key := range slices.Sorted(maps.Keys(ended)) {
				s := ended[key]
				at := string(s.Status) + s.At + s.Reason
				if seen[at] {
					continue
				}
				seen[at] = true
				fmt.Fprintf(&out, "\n%s\n", key)
				line("resume", s, ResumeOpts{})
				line("a newer round closed done", s, ResumeOpts{Closed: &Event{
					Kind: EventStepClosed, Step: s.At, Member: s.Awaiting.Member,
					Round: s.Awaiting.Round + 1, Status: "done",
				}})
				if s.At == "review" && s.Status == StatusStopped {
					for _, from := range append(ResumeTargets(def), "nowhere") {
						line("--from "+from, s, ResumeOpts{From: from})
					}
				}
			}
			assertGolden(t, "walk/"+name+"-resume.golden", out.String())
		})
	}
}

// TestShippedCorrectionBudget pins the shipped three corrections a plan and the
// scan's fix each get, and the halt that names the number.
func TestShippedCorrectionBudget(t *testing.T) {
	t.Parallel()

	for _, name := range shippedNames {
		def := walkRun(t, name, nil)
		s, _ := Start(def, StartInputs{Plans: []string{"one.md"}})
		visits := map[string]int{}
		for range 60 {
			if s.Status != StatusRunning {
				break
			}
			s = walkAwait(s)
			visits[s.Awaiting.Step]++
			e := Event{Kind: EventStepClosed, Step: s.Awaiting.Step, Member: s.Awaiting.Member, Round: 1, Status: "done"}
			if strings.HasSuffix(e.Step, "review") {
				e.Outcomes = map[string]string{"verdict": "changes"}
			}
			s, _ = Next(def, s, e)
		}
		if s.Status != StatusHalted || s.Reason != "reviewer still wants changes after 3 corrections" {
			t.Errorf("%s ended %s (%q), want the halt after 3 corrections", name, s.Status, s.Reason)
		}
		if visits["correct"] != 3 {
			t.Errorf("%s ran %d corrections, want 3", name, visits["correct"])
		}
	}
}
