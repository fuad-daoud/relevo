package convert

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/store"
)

// How a record's keys were named, and where a live document's fields were in it.
var (
	modernNames = strings.NewReplacer("builder_missing_since", "runner_missing_since", "builder_screen_at", "runner_screen_at",
		"builder_screen", "runner_screen", "builder_candidate", "candidate")
	wasInRecord = map[string][]string{"stream_offset": {"runner", "stream_offset"}, "remote_live": {"runner", "remote_live"},
		"remote_status": {"runner", "remote_status"}, "remote_unreachable_since": {"remote_unreachable_since"},
		"viewed_at": {"viewed_at"}, "serve_last_seen": {"serve", "last_seen"}, "clocks": {"progress"}}
)

// modern gives a record the names its keys have today. A key under both names keeps
// the old one, which then nothing but old_row can hold.
func modern(doc map[string]any) map[string]any {
	out := map[string]any{}
	for key, v := range doc {
		name := modernNames.Replace(key)
		switch key {
		case "builder":
			name = "runner"
		case "role":
			name = "actor"
		case "consults":
			v = modernConsults(v)
		}
		if was, both := doc[name]; both && name != key && was != nil {
			name = key
		}
		out[name] = v
	}
	return out
}

func modernConsults(v any) any {
	list, ok := v.([]any)
	if !ok {
		return v
	}
	out := make([]any, len(list))
	for i, one := range list {
		out[i] = one
		consult, ok := one.(map[string]any)
		if !ok || consult["role"] == nil || consult["actor"] != nil {
			continue
		}
		renamed := map[string]any{}
		for key, v := range consult {
			if key == "role" {
				key = "actor"
			}
			renamed[key] = v
		}
		out[i] = renamed
	}
	return out
}

func asOnceInRecord(live map[string]any) map[string]any {
	out := map[string]any{}
	for key, v := range live {
		path, ok := wasInRecord[key]
		if !ok {
			continue
		}
		at := out
		for _, step := range path[:len(path)-1] {
			inner, _ := at[step].(map[string]any)
			if inner == nil {
				inner = map[string]any{}
				at[step] = inner
			}
			at = inner
		}
		at[path[len(path)-1]] = v
	}
	return out
}

// overrides is what a live document puts in place of what the record says. It always
// has the cursor, and its clocks stand together: one it leaves out is none. Any other
// field it has no value for leaves the record's standing.
func overrides(live map[string]any) map[string]any {
	if live == nil {
		return nil
	}
	said := maps.Clone(live)
	maps.DeleteFunc(said, func(key string, v any) bool { return key != "clocks" && saysNothing(v) })
	out := asOnceInRecord(said)
	runner, _ := out["runner"].(map[string]any)
	if runner == nil {
		runner = map[string]any{}
		out["runner"] = runner
	}
	if runner["stream_offset"] == nil {
		runner["stream_offset"] = json.Number("0")
	}
	if clocks, ok := out["progress"].(map[string]any); ok {
		all := map[string]any{"sampled_at": nil, "output_at": nil, "cpu_ticks": nil, "cpu_ticks_at": nil}
		maps.Copy(all, clocks)
		out["progress"] = all
	}
	return out
}

// newLeaves is everything the new documents of a binding say, as one document.
func (c *comparer) newLeaves(s *subject) map[string]any {
	all := map[string]any{}
	for _, doc := range []map[string]any{objectOf(s.got.text("doc")), objectOf(s.got.text("local_doc")), asOnceInRecord(objectOf(s.liveNow))} {
		one := map[string]any{}
		leaves("", doc, one)
		for path, v := range one {
			if was, ok := all[path]; !ok || saysNothing(was) {
				all[path] = v
			}
		}
	}
	delete(all, "")
	return all
}

// onlyHere are the places of a document that say something of this machine alone.
var onlyHere = regexp.MustCompile(`^(cwd|planner\..*|gate_run\b.*|check_run\b.*|abandoned_sessions\b.*|worktree|repo|remote_unreachable_since|` +
	`repo_ref\.common_dir|last_verdict\.findings|serve\.(bare_repo|last_seen|closed_round|acked_round)|` +
	`progress\.(sampled_at|output_at|cpu_ticks|cpu_ticks_at)|consults\.\d+\.(endpoint|ask_path|findings_path)\b.*)$`)

func hereOnly(path string) bool {
	if rest, ok := strings.CutPrefix(path, "runner."); ok {
		return rest != "kind" && rest != "mode" && rest != "server"
	}
	return onlyHere.MatchString(path)
}

// addedPaths are what the documents of today say and those of v0.27.3 need not.
var addedPaths = []string{"archived", "shape", "actor", "format"}

// elsewhereNow are kept in served_round, and old_row has the two numbers too.
var elsewhereNow = []string{"serve.closed_round", "serve.acked_round"}

// compareDocuments holds each thing the record and its live document said to the new
// documents. What their types have no field for is in old_row, and nothing else may
// be there.
func (c *comparer) compareDocuments(s *subject) {
	was, over, now := map[string]any{}, map[string]any{}, c.newLeaves(s)
	leaves("", s.document, was)
	leaves("", s.live, over)
	aside := map[string]any{}
	for path, v := range s.side.Document {
		leaves(path, v, aside)
	}
	for _, path := range sortedPaths(was) {
		v := was[path]
		replaced := replacedBy(s.liveWas, over, path)
		kept, set := aside[path]
		switch got, ok := now[path]; {
		case ok && equalValues(got, v), path == "":
		case set && !equalValues(kept, v):
			c.differ("binding", s.id, path, "old_row has another value than the record")
		case set && (replaced || saysNothing(v) || !hasPlace(path) || slices.Contains(elsewhereNow, path)):
		case set:
			c.differ("binding", s.id, path, "is set aside although the document has a place for it")
		case v == nil || !sameMoment(fmt.Sprint(v), yearOne):
			c.differ("binding", s.id, path, whatMissing)
		}
	}
	for path, v := range now {
		old, ok := over[path]
		if !ok {
			old, ok = was[path]
		}
		if (!ok || !equalValues(v, old)) && !saysNothing(v) && !slices.Contains(addedPaths, path) {
			c.differ("binding", s.id, path, whatExtra)
		}
	}
	c.asideIsOld(s, aside, was)
	c.compareLive(s)
	c.added(s, was, now)
	shared := map[string]any{}
	leaves("", objectOf(s.got.text("doc")), shared)
	for path, v := range shared {
		if hereOnly(path) && v != nil {
			c.differ("binding", s.id, path, "is in the half other machines may read")
		}
	}
}

// replacedBy reports whether a live document put something in the place of what its
// record says at a path. Its remote_live stands for the record's whole, and the rest is
// laid over the record field by field.
func replacedBy(live, over map[string]any, path string) bool {
	if _, ok := over[path]; ok {
		return true
	}
	return strings.HasPrefix(path, "runner.remote_live.") && !saysNothing(live["remote_live"])
}

// compareLive holds each thing the live document said to the new one.
func (c *comparer) compareLive(s *subject) {
	was, now, aside := map[string]any{}, map[string]any{}, map[string]any{}
	leaves("", s.liveWas, was)
	leaves("", objectOf(s.liveNow), now)
	for path, v := range s.side.Live {
		leaves(path, v, aside)
	}
	for _, path := range sortedPaths(was) {
		v := was[path]
		if got, ok := now[path]; path == "" || ok && equalValues(got, v) {
			continue
		}
		kept, set := aside[path]
		top, rest, _ := strings.Cut(path, ".")
		placed := wasInRecord[top] != nil && (rest == "" || hasPlace(pathTo(strings.Join(wasInRecord[top], "."), rest)))
		if !set && v != nil && !sameMoment(fmt.Sprint(v), yearOne) || set && (!equalValues(kept, v) || placed && !saysNothing(v)) {
			c.differ("live", s.id, path, "is not what the old live document says")
		}
	}
	for path, v := range now {
		// Those of wasInRecord may come from the record, which compareDocuments checks.
		if top, _, _ := strings.Cut(path, "."); path != "" && wasInRecord[top] == nil && was[path] == nil && !saysNothing(v) {
			c.differ("live", s.id, path, whatExtra)
		}
	}
	for path := range aside {
		if _, ok := was[path]; !ok {
			c.differ("binding", s.id, path, "old_row has what the live document never said")
		}
	}
}

func (c *comparer) asideIsOld(s *subject, aside, was map[string]any) {
	for path := range aside {
		if _, ok := was[path]; !ok {
			c.differ("binding", s.id, path, "old_row has what the record never said")
		}
	}
}

// added checks what a new document says that an old one may have left out.
func (c *comparer) added(s *subject, was, now map[string]any) {
	actor, _ := was["actor"].(string)
	shape, _ := was["shape"].(string)
	for path, want := range map[string]any{"actor": cmp.Or(actor, "builder"), "shape": cmp.Or(shape, "writer"),
		"archived": cellOf(*s.record, "archived_at") != ""} {
		if got := now[path]; !equalValues(got, want) && (!saysNothing(got) || !saysNothing(want)) {
			c.differ("binding", s.id, path, whatOther)
		}
	}
}

func sortedPaths(of map[string]any) []string {
	out := make([]string, 0, len(of))
	for path := range of {
		out = append(out, path)
	}
	slices.Sort(out)
	return out
}

var places = fieldsOf(reflect.TypeFor[store.Binding]())

var aNumber = regexp.MustCompile(`(^|\.)\d+(\.|$)`)

// hasPlace reports whether a binding of today has a field at a path of its document.
func hasPlace(path string) bool {
	for aNumber.MatchString(path) {
		path = aNumber.ReplaceAllString(path, "$1#$2")
	}
	return places[path]
}

// fieldsOf lists the paths of every field of a type as they are in JSON. Every index
// of a list is #.
func fieldsOf(t reflect.Type) map[string]bool {
	out := map[string]bool{}
	var walk func(path string, t reflect.Type)
	walk = func(path string, t reflect.Type) {
		for t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		switch {
		case t == reflect.TypeFor[time.Time]() || t.Kind() != reflect.Struct && t.Kind() != reflect.Slice:
			out[path] = true
		case t.Kind() == reflect.Slice:
			out[path] = true
			walk(pathTo(path, "#"), t.Elem())
		default:
			for i := range t.NumField() {
				name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
				if name == "-" {
					continue
				}
				if name == "" && t.Field(i).Anonymous {
					walk(path, t.Field(i).Type)
					continue
				}
				walk(pathTo(path, cmp.Or(name, t.Field(i).Name)), t.Field(i).Type)
			}
		}
	}
	walk("", t)
	return out
}
