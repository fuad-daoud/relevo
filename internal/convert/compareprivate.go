package convert

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

func (c *comparer) comparePrivate(ctx context.Context) error {
	for _, part := range []func(context.Context) error{c.compareSecrets, c.compareKV, c.compareLiveDocs, c.comparePairings} {
		if err := part(ctx); err != nil {
			return err
		}
	}
	answers, err := c.oldRows(ctx, "session_consent")
	if err != nil {
		return err
	}
	want := expected{}
	for _, row := range answers {
		c.add(want, "session_consent", rowText(row.cell("harness_kind"), row.cell("session_id")), map[string]any{
			"harness_kind": row.cell("harness_kind"), "session_id": row.cell("session_id"), "answer": row.cell("answer"), "told": row.cell("told"),
			"answer_at": momentOrNone(row.cell("answer_at")), "told_at": momentOrNone(row.cell("told_at"))})
	}
	if err := c.table(ctx, c.private, "session_consent", []string{"harness_kind", "session_id"}, want); err != nil {
		return err
	}
	samples, err := c.oldRows(ctx, "latency_sample")
	if err != nil {
		return err
	}
	want = expected{}
	for _, row := range samples {
		w := map[string]any{"machine": c.old.machineOf(row)}
		for _, col := range row.table.cols {
			if col != "origin" {
				w[col] = row.cell(col)
			}
		}
		c.add(want, "latency_sample", cellOf(row, "id"), w)
	}
	return c.table(ctx, c.private, "latency_sample", []string{"id"}, want)
}

// comparePairings holds the machines that are trusted and the invite to be none: no old
// machine was paired, and nothing in the old databases may decide that one is.
func (c *comparer) comparePairings(ctx context.Context) error {
	if err := c.table(ctx, c.private, "peer", []string{"machine"}, expected{}); err != nil {
		return err
	}
	if err := c.table(ctx, c.private, "peer_head", []string{"machine", "list"}, expected{}); err != nil {
		return err
	}
	return c.table(ctx, c.private, "invite", []string{"id"}, expected{})
}

// compareSecrets compares the secrets. A difference names the secret and never what
// it is.
func (c *comparer) compareSecrets(ctx context.Context) error {
	rows, err := c.oldRows(ctx, "secret")
	if err != nil {
		return err
	}
	want := expected{}
	for _, row := range rows {
		name := cellOf(row, "name")
		if name == "turso.token" || name == "sync.key" || name == "sync.key.epoch" || strings.HasPrefix(name, "sync.key.old.") || strings.HasPrefix(name, "r2.") {
			c.dropped["secrets of cloud sync"]++
			continue
		}
		value := []byte(cellOf(row, "value"))
		c.add(want, "secret", name, map[string]any{"name": name, "updated_at": moment(row.cell("updated_at")), "value": rule(func(got any) bool {
			b, ok := got.([]byte)
			return ok && bytes.Equal(b, value)
		})})
	}
	return c.table(ctx, c.private, "secret", []string{"name"}, want)
}

// compareKV says of every key where it went, and fails for one it does not know.
func (c *comparer) compareKV(ctx context.Context) error {
	rows, err := c.oldRows(ctx, "kv")
	if err != nil {
		return err
	}
	want := expected{}
	planners := map[string]oldRow{}
	put := func(key string, row oldRow) {
		c.add(want, "kv", key, map[string]any{"key": key, "value_json": row.cell("value_json"), "updated_at": row.cell("updated_at")})
	}
	for _, row := range rows {
		key := cellOf(row, "key")
		family, rest, _ := strings.Cut(key, "/")
		switch {
		case rest != "" && (family == "claim" || family == "wait" || family == "mastermind"), strings.HasPrefix(key, "opencode-active:"):
			put(key, row)
		case family == "planner" && strings.Contains(key, "/"):
			planners[rest] = row
		case family == "live" && strings.Contains(key, "/"): // compareBindings and compareLiveDocs
		default:
			c.plainKey(key, row, put)
		}
	}
	for id, row := range planners {
		if want["mastermind/"+id] != nil {
			c.dropped["kv: planner/, where mastermind/ has the same one"]++
			continue
		}
		put("mastermind/"+id, row)
	}
	imports, err := c.oldRows(ctx, "config_import")
	if err != nil {
		return err
	}
	if len(imports) > 0 {
		want["config.import"] = map[string]any{"key": "config.import", "updated_at": rule(func(got any) bool { return got == moment(got) }),
			"value_json": rule(func(got any) bool { return holdsImports(fmt.Sprint(got), imports) })}
	}
	return c.table(ctx, c.private, "kv", []string{"key"}, want)
}

// plainKey is compareKV for a key that stands alone.
func (c *comparer) plainKey(key string, row oldRow, put func(string, oldRow)) {
	switch key {
	case "daemon", "serve.daemon", "serve.clients", "muse_allowance", "serve.muse_allowance", "agents-manifest", "release-check", "planner.pruned_at":
		put(key, row)
	case "ledger", "serve.ledger", "availability", "latency", "serve.availability", "serve.latency": // compareLimits
	case "sync.hybrid_clock.v1", "sync.agenthash.v1", "sync.filehash.v1": // compareMeta
	case "history.pruned_at", "ui", "serve.ui", "mirror-dedupe.v1", "mirror-dedupe.v2", "zstd-compress.v1", "origin-backfill.v1",
		"split-local.v1", "turso-cdc-drop.v1", "board.themes.seeded.v1", "hooks.log":
		c.dropped["kv: "+key]++
	default:
		for _, family := range []string{"sync.", "ingested.archive."} {
			if strings.HasPrefix(key, family) {
				c.dropped["kv: "+family]++
				return
			}
		}
		c.differ("kv", key, "", "no rule says where this key goes")
	}
}

func holdsImports(text string, want []oldRow) bool {
	var got []struct {
		ID       json.Number `json:"id"`
		Name     string      `json:"name"`
		Path     string      `json:"source_path"`
		Body     []byte      `json:"body"`
		Imported string      `json:"imported_at"`
	}
	if json.Unmarshal([]byte(text), &got) != nil || len(got) != len(want) {
		return false
	}
	for i, row := range want {
		g := got[i]
		if !sameStored(row.cell("id"), g.ID.String()) || !sameStored(g.Name, cellOf(row, "name")) || !sameStored(g.Path, cellOf(row, "source_path")) ||
			!bytes.Equal(g.Body, []byte(cellOf(row, "body"))) || !sameStored(g.Imported, cellOf(row, "imported_at")) {
			return false
		}
	}
	return true
}

// oldLive are the live documents by their record's id.
func (c *comparer) oldLive(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	_, err := c.old.each(ctx, "kv", func(row oldRow) error {
		if id, ok := strings.CutPrefix(cellOf(row, "key"), "live/"); ok {
			out[id] = cellOf(row, "value_json")
		}
		return nil
	})
	return out, err
}

// compareLiveDocs checks that each live document is a binding's, whose fields
// compareBindings compared, or is kept as it was because its binding is gone.
func (c *comparer) compareLiveDocs(ctx context.Context) error {
	c.looked["live"] = true
	old, err := c.oldLive(ctx)
	if err != nil {
		return err
	}
	found := map[string]bool{}
	if err := queryEach(ctx, c.private, func(got newRow) error {
		id := got.text("binding_id")
		found[id] = true
		if c.bindings[id] != nil && !c.finished[id] {
			return nil
		}
		if was, ok := old[id]; !ok {
			c.differ("live", id, "", whatExtra)
		} else if !sameStored(got["doc"], was) {
			c.differ("live", id, "doc", whatOther)
		}
		return nil
	}, `SELECT * FROM live`); err != nil {
		return err
	}
	for id := range old {
		if !found[id] && (c.bindings[id] == nil || c.finished[id]) {
			c.differ("live", id, "", whatMissing)
		}
	}
	return nil
}
