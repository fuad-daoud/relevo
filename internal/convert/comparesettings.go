package convert

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// How the settings are laid out: lists and objects have a row for each item, and
// every other section is one row.
var (
	listSections   = []string{"candidates", "accounts"}
	objectSections = []string{"agents", "actors", "servers", "repos"}
	wholeSections  = []string{"policy", "roles", "prices"}
	goneSections   = []string{"sync", "hooks", "workflows"}
	// ownFields name something on this machine, so no other machine may read them.
	ownFields = map[string][]string{"accounts": {"config_dir", "home"}, "policy": {"serve"}}
)

// oldItem is one item of the old shared settings.
type oldItem struct {
	key, section string
	value        any
	position     int64
	nameless     bool
	at           any
}

func (c *comparer) compareSettings(ctx context.Context) error {
	c.looked["setting"], c.looked["setting_local"] = true, true
	items, empty, err := c.oldItems(ctx)
	if err != nil {
		return err
	}
	locals, localAt, err := c.oldLocals(ctx)
	if err != nil {
		return err
	}
	shared, err := byKey(ctx, c, `SELECT * FROM setting`)
	if err != nil {
		return err
	}
	mine, err := byKey(ctx, c, `SELECT * FROM setting_local`)
	if err != nil {
		return err
	}
	wantLocal := map[string]any{}
	for key, at := range localAt {
		wantLocal[key] = at
	}
	for _, it := range items {
		if it.nameless {
			c.namelessItem(&it, shared)
		}
		got, ok := shared[it.key]
		delete(shared, it.key)
		if !ok {
			c.differ("setting", it.key, "", whatMissing)
			continue
		}
		e := c.edits[it.key]
		if e.stamp == 0 {
			e.machine = c.old.self
		}
		c.row("setting", it.key, got, map[string]any{"key": it.key, "value": rule(func(any) bool { return true }), "stamp": e.stamp,
			"machine": e.machine, "updated_at": it.at, "position": it.position, "removed": int64(0)})
		c.oneSetting(it, got, mine[it.key], locals[it.key])
		if _, ok := wantLocal[it.key]; !ok && len(ownPart(it.section, it.value)) > 0 {
			wantLocal[it.key] = it.at
		}
	}
	c.tombstones(shared)
	for key, at := range wantLocal {
		got, ok := mine[key]
		delete(mine, key)
		if !ok {
			c.differ("setting_local", key, "", whatMissing)
			continue
		}
		c.row("setting_local", key, got, map[string]any{"key": key, "updated_at": at, "patch": rule(func(v any) bool {
			text, _ := v.(string)
			return holdsPatch(objectOf(text), locals[key])
		})})
	}
	for key := range mine {
		c.differ("setting_local", key, "", whatExtra)
	}
	return c.settingsAround(ctx, empty)
}

func byKey(ctx context.Context, c *comparer, statement string) (map[string]newRow, error) {
	out := map[string]newRow{}
	return out, queryEach(ctx, c.shared, func(got newRow) error { out[got.text("key")] = got; return nil }, statement)
}

// oldItems takes the old sections apart, and leaves out what nothing reads any more.
func (c *comparer) oldItems(ctx context.Context) (items []oldItem, empty []string, err error) {
	rows, err := c.oldRows(ctx, "config_doc")
	if err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		name, at := storedAs(cellOf(row, "name")), moment(row.cell("updated_at"))
		if slices.Contains(goneSections, name) {
			c.dropped["settings: the section "+name]++
			continue
		}
		body, err := document(cellOf(row, "body"))
		if err != nil {
			c.differ("config_doc", name, "body", "cannot be read")
			continue
		}
		n := 0
		switch list, _ := body.([]any); {
		case slices.Contains(listSections, name):
			for i, v := range list {
				object, _ := v.(map[string]any)
				called, _ := object["name"].(string)
				items = append(items, oldItem{key: name + "/" + called, section: name, value: v, position: int64(i + 1), nameless: called == "", at: at})
				n++
			}
		case slices.Contains(objectSections, name):
			object, _ := body.(map[string]any)
			for called, v := range object {
				items = append(items, oldItem{key: name + "/" + called, section: name, value: v, at: at})
				n++
			}
		default:
			items = append(items, oldItem{key: name, section: name, value: c.livePolicy(name, body), at: at})
			n++
		}
		if n == 0 {
			empty = append(empty, name)
		}
	}
	return items, empty, nil
}

// livePolicy is a policy without the fields nothing reads. A mode that asks a server
// for protection stays, as a server must refuse it by name.
func (c *comparer) livePolicy(key string, v any) any {
	policy, ok := v.(map[string]any)
	if key != "policy" || !ok {
		return v
	}
	if _, ok := policy["notify"]; ok {
		delete(policy, "notify")
		c.dropped["settings: policy.notify"]++
	}
	serve, _ := policy["serve"].(map[string]any)
	mode := serve["isolation"]
	if mode != nil && mode != "" && mode != "none" {
		return policy
	}
	for _, name := range []string{"isolation", "isolation_image", "isolation_shared_logins"} {
		if _, ok := serve[name]; ok {
			delete(serve, name)
			c.dropped["settings: policy.serve."+name]++
		}
	}
	return policy
}

func (c *comparer) oldLocals(ctx context.Context) (patches map[string]map[string]any, at map[string]any, err error) {
	rows, err := c.oldRows(ctx, "config_local")
	if err != nil {
		return nil, nil, err
	}
	patches, at = map[string]map[string]any{}, map[string]any{}
	for _, row := range rows {
		key := storedAs(cellOf(row, "key"))
		if section, _, _ := strings.Cut(key, "/"); slices.Contains(goneSections, section) {
			c.dropped["settings: the section "+section]++
			continue
		}
		patch := objectOf(cellOf(row, "patch"))
		if patch == nil {
			c.differ("config_local", key, "patch", "is no object")
			continue
		}
		patches[key], _ = c.livePolicy(key, patch).(map[string]any)
		at[key] = moment(row.cell("updated_at"))
	}
	return patches, at, nil
}

// namelessItem finds the row of an item that had no name by its place. The name it
// has now is the only thing it may have gained.
func (c *comparer) namelessItem(it *oldItem, shared map[string]newRow) {
	for key, got := range shared {
		name, ok := strings.CutPrefix(key, it.section+"/")
		if !ok || got["position"] != it.position || got["removed"] != int64(0) {
			continue
		}
		object, _ := it.value.(map[string]any)
		named := maps.Clone(object)
		named["name"] = name
		it.key, it.value = key, named
		return
	}
}

// ownPart are the fields of an item that name something on this machine, under the
// names they are read by. The old version read a name in any case.
func ownPart(section string, v any) map[string]any {
	object, _ := v.(map[string]any)
	out := map[string]any{}
	for _, key := range sortedPaths(object) {
		for _, field := range ownFields[section] {
			if strings.EqualFold(key, field) {
				out[field] = object[key]
			}
		}
	}
	return out
}

// oneSetting checks that a setting reads as before: the shared value with this
// machine's fields over it. It also keeps those fields out of the shared half.
func (c *comparer) oneSetting(it oldItem, got, mine newRow, patch map[string]any) {
	value, err := document(got.text("value"))
	if err != nil {
		c.differ("setting", it.key, "value", "cannot be read")
		return
	}
	if len(ownPart(it.section, value)) > 0 {
		c.differ("setting", it.key, "value", "names something on this machine in the half other machines may read")
	}
	own := ownPart(it.section, it.value)
	rest := it.value
	if len(own) > 0 {
		object, _ := it.value.(map[string]any)
		kept := map[string]any{}
		for key, v := range object {
			if !slices.ContainsFunc(ownFields[it.section], func(f string) bool { return strings.EqualFold(f, key) }) {
				kept[key] = v
			}
		}
		rest = kept
	}
	if !equalValues(value, rest) {
		c.differ("setting", it.key, "value", whatOther)
	}
	was := patched(patched(rest, own), patch)
	if now := patched(value, objectOf(mine.text("patch"))); !equalValues(now, was) {
		c.differ("setting_local", it.key, "patch", "does not make of the setting what the old one was")
	}
}

// patched applies a merge patch: a null takes a key out, an object goes deeper, and
// everything else replaces.
func patched(v any, patch map[string]any) any {
	if patch == nil {
		return v
	}
	object, _ := v.(map[string]any)
	out := map[string]any{}
	maps.Copy(out, object)
	for key, p := range patch {
		if p == nil {
			delete(out, key)
			continue
		}
		if deeper, ok := p.(map[string]any); ok {
			out[key] = patched(out[key], deeper)
			continue
		}
		out[key] = p
	}
	return out
}

// holdsPatch reports whether a patch says everything the old one did. It may say
// more: what was still in the shared settings.
func holdsPatch(now, was map[string]any) bool {
	if now == nil {
		return false
	}
	for key, v := range was {
		got, ok := now[key]
		if !ok {
			return false
		}
		deeper, isObject := v.(map[string]any)
		inner, both := got.(map[string]any)
		if isObject && both && len(deeper) > 0 {
			if !holdsPatch(inner, deeper) {
				return false
			}
		} else if !equalValues(got, v) {
			return false
		}
	}
	return true
}

// tombstones checks the rows left over, which must be the stamps of items that are
// gone, and that no such stamp is missing.
func (c *comparer) tombstones(left map[string]newRow) {
	for _, key := range slices.Sorted(maps.Keys(c.edits)) {
		section, _, split := strings.Cut(key, "/")
		if section == "gates" || section == "consent" {
			continue
		}
		e := c.edits[key]
		perItem := slices.Contains(listSections, section) || slices.Contains(objectSections, section)
		if slices.Contains(goneSections, section) || !perItem && !slices.Contains(wholeSections, section) || perItem != split {
			if _, isThere := left[key]; !isThere && !c.isSetting(key) {
				c.dropped["stamps of edits to what is not kept"]++
			}
			continue
		}
		got, ok := left[key]
		if !ok {
			if !c.isSetting(key) {
				c.differ("setting", key, "", "the stamp of its removal is missing")
			}
			continue
		}
		delete(left, key)
		c.row("setting", key, got, map[string]any{"key": key, "value": nil, "stamp": e.stamp, "machine": e.machine,
			"updated_at": stampTime(e.stamp), "position": int64(0), "removed": int64(1)})
	}
	for key := range left {
		c.differ("setting", key, "", whatExtra)
	}
}

// isSetting reports whether a key has a row that was compared with an old item.
func (c *comparer) isSetting(key string) bool {
	var n int
	err := c.shared.QueryRow(`SELECT COUNT(*) FROM setting WHERE key = ? AND removed = 0`, key).Scan(&n)
	return err == nil && n > 0
}

// stampTime is when a stamp was made: its upper 48 bits are milliseconds.
func stampTime(stamp int64) string {
	return time.UnixMilli(stamp >> 16).UTC().Format("2006-01-02T15:04:05.000Z")
}

// settingsAround compares the history of the settings.
func (c *comparer) settingsAround(ctx context.Context, empty []string) error {
	c.emptySections = empty
	rows, err := c.oldRows(ctx, "config_revision")
	if err != nil {
		return err
	}
	want := expected{}
	for _, row := range rows {
		c.add(want, "setting_revision", fmt.Sprint(row.cell("rev")), map[string]any{"rev": row.cell("rev"), "at": moment(row.cell("at")),
			"source": row.cell("source"), "message": row.cell("message"), "version": row.cell("version"), "changes": row.cell("changes"),
			"snapshot": row.cell("snapshot")})
	}
	if err := c.table(ctx, c.shared, "setting_revision", []string{"rev"}, want); err != nil {
		return err
	}
	// No edit of another machine was ever refused in the old version.
	return c.table(ctx, c.shared, "setting_conflict", []string{"key"}, expected{})
}

// compareMeta compares the facts about the shared file. What the last step writes is
// not there yet.
func (c *comparer) compareMeta(ctx context.Context) error {
	want := expected{}
	put := func(key string, value any) { want[key] = map[string]any{"key": key, "value": value} }
	versions, err := c.oldRows(ctx, "config_meta")
	if err != nil {
		return err
	}
	for _, row := range versions {
		put("config_version", fmt.Sprint(row.cell("version")))
	}
	if len(c.emptySections) > 0 {
		put("config.empty", rule(func(got any) bool {
			text, _ := got.(string)
			names := strings.Fields(text)
			slices.Sort(names)
			return slices.Equal(names, slices.Sorted(slices.Values(c.emptySections)))
		}))
	}
	clock := int64(0)
	for _, e := range c.edits {
		clock = max(clock, e.stamp)
	}
	kv, err := c.oldRows(ctx, "kv")
	if err != nil {
		return err
	}
	for _, row := range kv {
		switch cellOf(row, "key") {
		case "sync.agenthash.v1":
			put("config.agenthash", cellOf(row, "value_json"))
		case "sync.filehash.v1":
			put("config.filehash", cellOf(row, "value_json"))
		case "sync.hybrid_clock.v1":
			var text string
			var stamp int64
			if err := json.Unmarshal([]byte(cellOf(row, "value_json")), &text); err == nil {
				_, err = fmt.Sscan(text, &stamp)
				if err != nil {
					c.differ("kv", "sync.hybrid_clock.v1", "", "is no stamp")
				}
			}
			clock = max(clock, stamp)
		}
	}
	if clock > 0 {
		put("clock", fmt.Sprint(clock))
	}
	return c.table(ctx, c.shared, "store_meta", []string{"key"}, want)
}
