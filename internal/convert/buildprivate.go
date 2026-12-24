package convert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// errUnknownKey stops on a kv row no rule speaks of. Dropping it would be a guess.
var errUnknownKey = errors.New("no rule says what becomes of this key")

const (
	livePrefix       = "live/"
	mastermindPrefix = "mastermind/"
	plannerPrefix    = "planner/"
	syncPrefix       = "sync."
	configImportKey  = "config.import"

	dropSecret = "secrets of cloud sync"
	dropKV     = "kv: "
)

// keptKeys stay in kv under the key they have. One that ends in a slash or a colon
// stands for every key it begins.
var keptKeys = []string{"daemon", "serve.daemon", "serve.clients", "claim/", "wait/", "muse_allowance", "serve.muse_allowance",
	"agents-manifest", "release-check", "opencode-active:", "planner.pruned_at"}

// movedKeys have a home of their own now, and another part of the build puts them
// there.
var movedKeys = []string{"ledger", "serve.ledger", "availability", "latency", "serve.availability", "serve.latency",
	oldClockKey, "sync.agenthash.v1", "sync.filehash.v1", livePrefix}

// droppedKeys are marks of work that was done once, what cloud sync noted, and what
// nothing reads any more.
var droppedKeys = []string{"history.pruned_at", "ingested.archive.", "ui", "serve.ui", "mirror-dedupe.v1", "mirror-dedupe.v2",
	"zstd-compress.v1", "origin-backfill.v1", "split-local.v1", "turso-cdc-drop.v1", "board.themes.seeded.v1", "hooks.log", syncPrefix}

// ruleOf is the entry of rules that speaks of key, "" when none does.
func ruleOf(rules []string, key string) string {
	for _, rule := range rules {
		if key == rule || strings.ContainsAny(rule[len(rule)-1:], "/:.") && strings.HasPrefix(key, rule) {
			return rule
		}
	}
	return ""
}

// droppedSecrets opened the cloud that no longer exists.
var droppedSecrets = []string{"turso.token", "sync.key", "sync.key.epoch", "sync.key.old.", "r2."}

func (b *builder) buildPrivate(ctx context.Context) error {
	for _, part := range []func(context.Context) error{
		b.buildSecrets, b.buildConsents, b.buildLatency, b.buildLive, b.buildKV, b.buildImports, b.buildLocalLimits,
	} {
		if err := part(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (b *builder) buildSecrets(ctx context.Context) error {
	_, err := b.old.each(ctx, "secret", func(row oldRow) error {
		c := cellReader{row: row}
		name, value := c.text("name"), c.bytes("value")
		at := b.private.timed(&c, "updated_at")
		if c.err != nil {
			return c.err
		}
		if ruleOf(droppedSecrets, name) != "" {
			b.rep.Dropped[dropSecret]++
			return nil
		}
		b.rep.Counts["secrets"]++
		return b.private.put(ctx, "secret", values{"name": name, "value": value, "updated_at": at})
	})
	return err
}

func (b *builder) buildConsents(ctx context.Context) error {
	_, err := b.old.each(ctx, "session_consent", func(row oldRow) error {
		c := cellReader{row: row}
		v := rawOf(row, "harness_kind", "session_id", "answer", "told")
		v["answer_at"], v["told_at"] = b.private.timedOrNull(&c, "answer_at"), b.private.timedOrNull(&c, "told_at")
		if c.err != nil {
			return c.err
		}
		b.rep.Counts["answers of sessions"]++
		return b.private.put(ctx, "session_consent", v)
	})
	return err
}

func (b *builder) buildLatency(ctx context.Context) error {
	_, err := b.old.each(ctx, "latency_sample", func(row oldRow) error {
		v := rawOf(row, "id", "at_ms", "token", "host", "ttft_ms", "total_ms", "err")
		v["machine"] = b.old.machineOf(row)
		b.rep.Counts["latency samples"]++
		return b.private.put(ctx, "latency_sample", v)
	})
	return err
}

// buildLive writes the live documents. One whose record is gone is kept as it is:
// it costs a few bytes, and no rule drops it.
func (b *builder) buildLive(ctx context.Context) error {
	for _, m := range b.all {
		if m.Record == nil {
			continue
		}
		doc, err := b.documents(m)
		if err != nil {
			return err
		}
		delete(b.live, m.ID)
		if doc.Live == "" {
			continue
		}
		if err := b.private.put(ctx, "live", values{"binding_id": m.ID, "doc": doc.Live}); err != nil {
			return err
		}
	}
	for id, doc := range b.live {
		if err := b.private.put(ctx, "live", values{"binding_id": id, "doc": string(doc)}); err != nil {
			return err
		}
	}
	return nil
}

// readLive takes in the live documents, which the bindings' own are made with.
func (b *builder) readLive(ctx context.Context) error {
	b.live = map[string][]byte{}
	_, err := b.old.each(ctx, "kv", func(row oldRow) error {
		c := cellReader{row: row}
		if id, ok := strings.CutPrefix(c.text("key"), livePrefix); ok {
			b.live[id] = c.bytes("value_json")
		}
		return c.err
	})
	return err
}

func (b *builder) buildKV(ctx context.Context) error {
	var planners []oldRow
	masterminds := map[string]bool{}
	put := func(row oldRow, key string) error {
		v := rawOf(row, "value_json", "updated_at")
		v["key"] = key
		b.rep.Counts["kv rows"]++
		return b.private.put(ctx, "kv", v)
	}
	if _, err := b.old.each(ctx, "kv", func(row oldRow) error {
		c := cellReader{row: row}
		key := c.text("key")
		if c.err != nil {
			return c.err
		}
		id, mastermind := strings.CutPrefix(key, mastermindPrefix)
		switch {
		case mastermind:
			masterminds[id] = true
			return put(row, key)
		case strings.HasPrefix(key, plannerPrefix):
			planners = append(planners, row)
		case ruleOf(keptKeys, key) != "":
			return put(row, key)
		case ruleOf(movedKeys, key) != "":
		case ruleOf(droppedKeys, key) != "":
			b.rep.Dropped[dropKV+ruleOf(droppedKeys, key)]++
		default:
			return fmt.Errorf("kv %s: %w", key, errUnknownKey)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, row := range planners {
		c := cellReader{row: row}
		id := strings.TrimPrefix(c.text("key"), plannerPrefix)
		if masterminds[id] {
			b.rep.Dropped[dropKV+plannerPrefix+", where "+mastermindPrefix+" has the same one"]++
			continue
		}
		if err := put(row, mastermindPrefix+id); err != nil {
			return err
		}
	}
	return nil
}

// buildImports keeps the files settings were once imported from. Nothing reads them,
// but an imported file can hold commands, and no other copy has to exist.
func (b *builder) buildImports(ctx context.Context) error {
	var all []values
	if _, err := b.old.each(ctx, "config_import", func(row oldRow) error {
		c := cellReader{row: row}
		v := rawOf(row, "id", "name", "source_path", "imported_at")
		// A body is bytes in JSON, as it need not be text.
		v["body"] = c.bytes("body")
		all = append(all, v)
		return c.err
	}); err != nil || len(all) == 0 {
		return err
	}
	raw, err := json.Marshal(all)
	if err != nil {
		return fmt.Errorf("encode the imported files: %w", err)
	}
	b.rep.Counts["imported settings files"] = len(all)
	return b.private.put(ctx, "kv", values{"key": configImportKey, "value_json": string(raw), "updated_at": b.now.Format(newTime)})
}

func (b *builder) buildLocalLimits(ctx context.Context) error {
	rows, err := b.limits(ctx, false)
	if err != nil {
		return err
	}
	for _, row := range rows {
		value, err := json.Marshal(row.entries)
		if err != nil {
			return fmt.Errorf("limit of %s: %w", row.subject, err)
		}
		if err := b.private.put(ctx, "local_limit", values{"scope": row.scope, "subject": row.subject, "value": string(value)}); err != nil {
			return err
		}
		b.rep.Counts["limits of this machine alone"] += len(row.entries)
	}
	return b.limitEvents(ctx, false, nil)
}

// droppedTables served cloud sync and the copying into the history, and the engine.
var droppedTables = []string{"ingest_cursor", "schema_version", "sync_outbox", "shared_outbox", "shared_pending", "shared_export_state",
	"sync_import_mark", "sync_signed_from", "sync_epoch_cut", "sync_binding_term", "sync_writer_after", "sync_binding_left", "sync_fenced_change"}

// countDropped says how much went with those tables, and which rows both old files
// held. Every other table was read by now.
func (b *builder) countDropped(ctx context.Context) error {
	for _, table := range droppedTables {
		if _, err := b.old.each(ctx, table, func(oldRow) error { b.rep.Dropped["table "+table]++; return nil }); err != nil {
			return err
		}
	}
	for _, t := range oldTables {
		count := b.old.counts[t.name]
		if count.Dropped > 0 {
			b.rep.Dropped["rows of "+t.name+" that served cloud sync"] += count.Dropped
		}
		if n := len(count.Repeats); n > 0 {
			b.rep.Counts["rows of "+t.name+" that both old files held"] = n
		}
		for _, repeat := range count.Repeats {
			if repeat.Differs {
				b.rep.note("%s %s differed between the two old files; the one the old version read was kept", t.name, repeat.Key)
			}
		}
	}
	return nil
}
