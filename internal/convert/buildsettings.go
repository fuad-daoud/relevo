package convert

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// droppedSections are the sections of the old settings nothing reads any more.
var droppedSections = []string{"sync", "hooks", "workflows"}

const (
	dropSection    = "settings: the section "
	dropPolicy     = "settings: policy."
	dropStamp      = "stamps of edits to what is not kept"
	countSettings  = "settings"
	countTombstone = "settings that were removed"
)

// buildSettings gives every item of the settings its own row.
func (b *builder) buildSettings(ctx context.Context) error {
	local := map[string]json.RawMessage{}
	localAt := map[string]string{}
	if _, err := b.old.each(ctx, "config_local", func(row oldRow) error {
		c := cellReader{row: row}
		key, patch := c.text("key"), json.RawMessage(c.text("patch"))
		at := b.shared.timed(&c, "updated_at")
		if c.err != nil {
			return c.err
		}
		if b.dropsSection(sectionOf(key)) {
			return nil
		}
		if v, err := parseJSON(string(patch)); err != nil || !isObject(v) {
			return fmt.Errorf("config_local %s: the patch is no object: %w", key, errOldValue)
		}
		patch, err := b.withoutRetired(key, patch)
		local[key], localAt[key] = patch, at
		return err
	}); err != nil {
		return err
	}
	var empty []string
	held := map[string]bool{}
	if _, err := b.old.each(ctx, "config_doc", func(row oldRow) error {
		c := cellReader{row: row}
		name, at := c.text("name"), b.shared.timed(&c, "updated_at")
		body := json.RawMessage(c.text("body"))
		if c.err != nil {
			return c.err
		}
		if b.dropsSection(name) {
			return nil
		}
		sec, err := b.sectionRows(ctx, name, body, at, held)
		if err != nil {
			return fmt.Errorf("settings section %s: %w", name, err)
		}
		if sec.Empty {
			empty = append(empty, name)
		}
		return b.addLocal(sec.Local, at, local, localAt)
	}); err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(local)) {
		if err := b.shared.put(ctx, "setting_local", values{"key": key, "patch": string(local[key]), "updated_at": localAt[key]}); err != nil {
			return err
		}
		b.rep.Counts["settings of this machine alone"]++
	}
	if len(empty) > 0 {
		if err := b.meta(ctx, config.EmptySectionsKey, strings.Join(empty, " ")); err != nil {
			return err
		}
	}
	if err := b.removedSettings(ctx, held); err != nil {
		return err
	}
	return b.buildRevisions(ctx)
}

func sectionOf(key string) string { name, _, _ := strings.Cut(key, config.ItemSeparator); return name }

func (b *builder) dropsSection(name string) bool {
	if !slices.Contains(droppedSections, name) {
		return false
	}
	b.rep.Dropped[dropSection+name]++
	return true
}

func (b *builder) sectionRows(ctx context.Context, name string, body json.RawMessage, at string, held map[string]bool) (config.StoredSection, error) {
	body, err := b.withoutRetired(name, body)
	if err != nil {
		return config.StoredSection{}, err
	}
	sec, err := config.FromOldSection(config.Section(name), body)
	if err != nil {
		return sec, err
	}
	if n := nameless(body); name == string(config.Candidates) && n > 0 {
		b.rep.Changed[changeName] += n
	}
	for _, it := range sec.Items {
		edit := b.stamps[it.Key]
		if edit.stamp == 0 {
			edit.machine = b.old.self
		}
		held[it.Key] = true
		b.rep.Counts[countSettings]++
		if err := b.shared.put(ctx, "setting", values{"key": it.Key, "value": string(it.Value), "stamp": int64(edit.stamp),
			"machine": edit.machine, "updated_at": at, "position": it.Position, "removed": 0}); err != nil {
			return sec, err
		}
	}
	return sec, nil
}

// nameless counts the items of a list that say no name.
func nameless(body json.RawMessage) int {
	var items []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(body, &items) != nil {
		return 0
	}
	n := 0
	for _, it := range items {
		if it.Name == "" {
			n++
		}
	}
	return n
}

func isObject(v any) bool { _, ok := v.(map[string]any); return ok }

// addLocal lays the fields of this machine that were still in the shared settings
// under what its own layer says already. The old version read them in that order.
func (b *builder) addLocal(fields map[string]json.RawMessage, at string, local map[string]json.RawMessage, localAt map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		b.rep.Changed[changeLocal]++
		over, ok := local[key]
		if !ok {
			local[key], localAt[key] = fields[key], at
			continue
		}
		both, err := underPatch(fields[key], over)
		if err != nil {
			return fmt.Errorf("settings of this machine for %s: %w", key, err)
		}
		local[key] = both
	}
	return nil
}

// underPatch is a patch that does what below does and then what over does. Objects
// are joined field by field, as a merge patch is applied.
func underPatch(below, over json.RawMessage) (json.RawMessage, error) {
	var a, o map[string]json.RawMessage
	if json.Unmarshal(below, &a) != nil || a == nil || json.Unmarshal(over, &o) != nil || o == nil {
		return over, nil
	}
	for key, value := range o {
		if was, ok := a[key]; ok {
			var err error
			if value, err = underPatch(was, value); err != nil {
				return nil, err
			}
		}
		a[key] = value
	}
	return json.Marshal(a)
}

// withoutRetired takes out of a policy what the old version used and nothing reads.
// The mode its server ran rounds in stays while it asks for a protection: a server
// refuses to start on it, and starting without a word would drop what the owner
// believes is in place.
func (b *builder) withoutRetired(key string, body json.RawMessage) (json.RawMessage, error) {
	if key != string(config.Policy) {
		return body, nil
	}
	var policy map[string]json.RawMessage
	if err := json.Unmarshal(body, &policy); err != nil || policy == nil {
		return body, nil // the split says what is wrong with it
	}
	changed := false
	drop := func(from map[string]json.RawMessage, prefix, name string) {
		if _, ok := from[name]; ok {
			delete(from, name)
			b.rep.Dropped[dropPolicy+prefix+name]++
			changed = true
		}
	}
	drop(policy, "", "notify")
	var serve map[string]json.RawMessage
	if json.Unmarshal(policy["serve"], &serve) == nil && !asksIsolation(serve["isolation"]) {
		before := len(serve)
		for _, name := range []string{"isolation", "isolation_image", "isolation_shared_logins"} {
			drop(serve, "serve.", name)
		}
		if len(serve) != before {
			raw, err := json.Marshal(serve)
			if err != nil {
				return nil, err
			}
			policy["serve"] = raw
		}
	}
	if !changed {
		return body, nil
	}
	return json.Marshal(policy)
}

func asksIsolation(mode json.RawMessage) bool {
	switch string(mode) {
	case "", "null", `""`, `"none"`:
		return false
	}
	return true
}

// removedSettings keeps the stamp of every item that is gone, so that its removal
// still wins over an older edit another machine may bring.
func (b *builder) removedSettings(ctx context.Context, held map[string]bool) error {
	for _, key := range slices.Sorted(maps.Keys(b.stamps)) {
		if held[key] || strings.HasPrefix(key, limitKeys) || strings.HasPrefix(key, answerKeys) {
			continue
		}
		if slices.Contains(droppedSections, sectionOf(key)) || !config.HasSection(key) {
			b.rep.Dropped[dropStamp]++
			continue
		}
		edit := b.stamps[key]
		b.rep.Counts[countTombstone]++
		if err := b.shared.put(ctx, "setting", values{"key": key, "value": nil, "stamp": int64(edit.stamp), "machine": edit.machine,
			"updated_at": madeAt(edit.stamp), "position": 0, "removed": 1}); err != nil {
			return err
		}
	}
	return nil
}

// madeAt is when a stamp was issued.
func madeAt(s hlc.Stamp) string { return s.Time().UTC().Format(newTime) }

func (b *builder) buildRevisions(ctx context.Context) error {
	_, err := b.old.each(ctx, "config_revision", func(row oldRow) error {
		c := cellReader{row: row}
		v := rawOf(row, "rev", "source", "message", "version", "changes", "snapshot")
		v["at"] = b.shared.timed(&c, "at")
		if c.err != nil {
			return c.err
		}
		b.rep.Counts["edits of the settings"]++
		return b.shared.put(ctx, "setting_revision", v)
	})
	return err
}

func (b *builder) meta(ctx context.Context, key, value string) error {
	return b.shared.put(ctx, "store_meta", values{"key": key, "value": value})
}

// The kv rows that describe settings or stamps, which are kept beside them now.
var metaKeys = map[string]string{"sync.agenthash.v1": "config.agenthash", "sync.filehash.v1": "config.filehash"}

const (
	oldClockKey = "sync.hybrid_clock.v1"
	newClockKey = "clock"
)

// buildMeta keeps the version of the settings and the position of the clock.
func (b *builder) buildMeta(ctx context.Context) error {
	if _, err := b.old.each(ctx, "config_meta", func(row oldRow) error {
		c := cellReader{row: row}
		version := c.integer("version")
		if c.err != nil {
			return c.err
		}
		return b.meta(ctx, "config_version", strconv.FormatInt(version, 10))
	}); err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(metaKeys)) {
		value, ok, err := b.old.kvValue(ctx, key)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := b.meta(ctx, metaKeys[key], string(value)); err != nil {
			return err
		}
	}
	return b.buildClock(ctx)
}

// buildClock sets the clock above every stamp there is. One issued below them would
// lose to an edit that came before it.
func (b *builder) buildClock(ctx context.Context) error {
	value, ok, err := b.old.kvValue(ctx, oldClockKey)
	if err != nil {
		return err
	}
	var top hlc.Stamp
	if ok {
		var text string
		if err := json.Unmarshal(value, &text); err != nil {
			return fmt.Errorf("kv %s: %w: %w", oldClockKey, errOldValue, err)
		}
		if top, err = hlc.ParseStamp(text); err != nil {
			return fmt.Errorf("kv %s: %w: %w", oldClockKey, errOldValue, err)
		}
	}
	for _, s := range b.stamps {
		top = max(top, s.stamp)
	}
	if top == 0 {
		return nil
	}
	return b.meta(ctx, newClockKey, top.String())
}
