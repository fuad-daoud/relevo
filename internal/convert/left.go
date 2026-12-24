package convert

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// The document of an old binding is read into the type a binding has today and
// written again. What that type has no field for would be gone without a word, so
// the documents that came out are laid beside the one that went in.

// oldNames are the keys of a record that were renamed, and whose new name an old
// document may lack.
var oldNames = map[string]string{"builder": "runner", "builder_candidate": "candidate", "role": "actor",
	"builder_missing_since": "runner_missing_since", "builder_screen": "runner_screen", "builder_screen_at": "runner_screen_at"}

// renamed gives a record's keys their names of today.
func renamed(doc any) any {
	object, ok := doc.(map[string]any)
	if !ok {
		return doc
	}
	rename := func(in map[string]any, names map[string]string) {
		for old, now := range names {
			if v, ok := in[old]; ok && in[now] == nil {
				in[now] = v
				delete(in, old)
			}
		}
	}
	rename(object, oldNames)
	consults, _ := object["consults"].([]any)
	for _, c := range consults {
		if c, ok := c.(map[string]any); ok {
			rename(c, map[string]string{"role": "actor"})
		}
	}
	return object
}

// elsewhere are the places of a live document's fields in a record.
var elsewhere = map[string]string{"stream_offset": "runner.stream_offset", "remote_live": "runner.remote_live", "remote_status": "runner.remote_status",
	"remote_unreachable_since": "remote_unreachable_since", "serve_last_seen": "serve.last_seen", "clocks": "progress", "viewed_at": "viewed_at"}

// leftOf returns, by path, what old says and none of the new documents does.
func leftOf(old any, docs ...string) (map[string]any, error) {
	var now []any
	for i, text := range docs {
		if text == "" {
			continue
		}
		doc, err := parseJSON(text)
		if err != nil {
			return nil, err
		}
		if i == len(docs)-1 {
			doc = asRecord(doc)
		}
		now = append(now, doc)
	}
	left := map[string]any{}
	collectLeft("", old, now, left)
	return left, nil
}

// asRecord lays a live document out as the record once held its fields.
func asRecord(live any) any {
	out := map[string]any{}
	fields, _ := live.(map[string]any)
	for name, v := range fields {
		path, ok := elsewhere[name]
		if !ok {
			continue
		}
		at := out
		head, rest, nested := strings.Cut(path, ".")
		if nested {
			inner, _ := out[head].(map[string]any)
			if inner == nil {
				inner = map[string]any{}
				out[head] = inner
			}
			at, path = inner, rest
		}
		at[path] = v
	}
	return out
}

func liveLeft(old any, live string) (map[string]any, error) { return leftOf(old, live, "") }

// collectLeft walks old beside the new documents' values for the same path.
func collectLeft(path string, old any, now []any, left map[string]any) {
	switch o := old.(type) {
	case map[string]any:
		objects := slices.DeleteFunc(slices.Clone(now), func(v any) bool { _, ok := v.(map[string]any); return !ok })
		if len(objects) == 0 {
			break
		}
		for key, v := range o {
			var at []any
			for _, object := range objects {
				if n, ok := object.(map[string]any)[key]; ok {
					at = append(at, n)
				}
			}
			collectLeft(join(path, key), v, at, left)
		}
		return
	case []any:
		lists := slices.DeleteFunc(slices.Clone(now), func(v any) bool { l, ok := v.([]any); return !ok || len(l) != len(o) })
		if len(lists) == 0 {
			break
		}
		for i, v := range o {
			var at []any
			for _, list := range lists {
				at = append(at, list.([]any)[i])
			}
			collectLeft(join(path, strconv.Itoa(i)), v, at, left)
		}
		return
	}
	if len(now) == 0 && isNoTime(old) || slices.ContainsFunc(now, func(v any) bool { return sameLeaf(old, v) }) {
		return
	}
	left[path] = old
}

// isNoTime reports the year 1, which the old version wrote where there was no time
// and a document of today leaves out.
func isNoTime(v any) bool {
	text, ok := v.(string)
	at, err := time.Parse(time.RFC3339Nano, text)
	return ok && err == nil && at.IsZero()
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// sameLeaf compares two values, and two ways to write one moment as equal.
func sameLeaf(a, b any) bool {
	if sameValue(a, b) {
		return true
	}
	x, okX := a.(string)
	y, okY := b.(string)
	if !okX || !okY {
		return false
	}
	s, errS := time.Parse(time.RFC3339Nano, x)
	t, errT := time.Parse(time.RFC3339Nano, y)
	return errS == nil && errT == nil && s.Equal(t)
}
