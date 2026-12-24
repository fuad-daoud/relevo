package convert

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/db"
)

// ledgers are the kv rows v0.27.3 kept its limits in, by the scope of their rounds.
var ledgers = []struct{ key, scope string }{{"ledger", ""}, {"serve.ledger", db.ServeScope}}

// localKinds are the limits only this machine ran into. Every other kind is the
// provider's word, which holds on every machine.
var localKinds = []string{string(availability.SpawnFailed), string(availability.ExitedNoReport),
	string(availability.RolesMissing), string(availability.SkillMissing)}

// limitRow is one subject's entries in one ledger.
type limitRow struct {
	scope, subject string
	entries        []json.RawMessage
	newest         time.Time
}

// limits reads both ledgers apart: what is the provider's goes to the shared
// database, and every other entry to the private one, a kind nobody knows included.
func (b *builder) limits(ctx context.Context, shared bool) ([]limitRow, error) {
	var out []limitRow
	for _, ledger := range ledgers {
		value, ok, err := b.old.kvValue(ctx, ledger.key)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		var doc struct {
			Entries []json.RawMessage `json:"entries"`
		}
		if err := decodeDocument(value, &doc); err != nil {
			return nil, fmt.Errorf("kv %s: %w", ledger.key, err)
		}
		at := map[string]int{}
		for i, entry := range doc.Entries {
			var e struct {
				Kind    string    `json:"kind"`
				Subject string    `json:"subject"`
				At      time.Time `json:"at"`
			}
			if err := json.Unmarshal(entry, &e); err != nil {
				return nil, fmt.Errorf("kv %s: entry %d: %w: %w", ledger.key, i, errOldValue, err)
			}
			if (e.Kind == string(availability.RateLimited)) != shared {
				continue
			}
			j, ok := at[e.Subject]
			if !ok {
				j = len(out)
				at[e.Subject] = j
				out = append(out, limitRow{scope: ledger.scope, subject: e.Subject})
			}
			out[j].entries = append(out[j].entries, entry)
			if e.At.After(out[j].newest) {
				out[j].newest = e.At
			}
		}
	}
	return out, nil
}

// buildSharedLimits writes the limits every machine of the owner meets, and their
// history. Other machines will read them, so each reason is cleaned first.
func (b *builder) buildSharedLimits(ctx context.Context) error {
	clean, err := b.noteCleaner(ctx)
	if err != nil {
		return err
	}
	rows, err := b.limits(ctx, true)
	if err != nil {
		return err
	}
	held := map[string]bool{}
	for _, row := range rows {
		for i, entry := range row.entries {
			if row.entries[i], err = cleanEntry(entry, clean); err != nil {
				return fmt.Errorf("limit of %s: %w", row.subject, err)
			}
		}
		edit, ok := b.stamps[limitKeys+row.subject]
		if row.scope != "" || !ok {
			// A server's limits were never stamped.
			edit.machine = b.old.self
			if edit.stamp, err = stampOf(row.newest); err != nil {
				return err
			}
		} else {
			held[row.subject] = true
		}
		value, err := json.Marshal(row.entries)
		if err != nil {
			return fmt.Errorf("limit of %s: %w", row.subject, err)
		}
		if err := b.putLimit(ctx, row.scope, row.subject, string(value), edit); err != nil {
			return err
		}
		b.rep.Counts["usage limits"] += len(row.entries)
	}
	for _, key := range slices.Sorted(maps.Keys(b.stamps)) {
		subject, ok := strings.CutPrefix(key, limitKeys)
		if !ok || held[subject] {
			continue
		}
		if err := b.putLimit(ctx, "", subject, nil, b.stamps[key]); err != nil {
			return err
		}
		b.rep.Counts["usage limits that were cleared"]++
	}
	return b.limitEvents(ctx, true, clean)
}

func (b *builder) putLimit(ctx context.Context, scope, subject string, value any, edit oldStamp) error {
	return b.shared.put(ctx, "usage_limit", values{"scope": scope, "subject": subject, "value": value, "stamp": int64(edit.stamp),
		"machine": edit.machine, "updated_at": madeAt(edit.stamp)})
}

// noteCleaner takes secrets and the directories of this machine's accounts out of a
// reason, and counts those it changed.
func (b *builder) noteCleaner(ctx context.Context) (func(string) string, error) {
	var accounts account.Set
	add := func(row oldRow, key, body string) error {
		c := cellReader{row: row}
		if sectionOf(c.text(key)) != "accounts" {
			return c.err
		}
		var found account.Set
		text := c.text(body)
		if key == "key" {
			text = "[" + text + "]"
		}
		// An account that cannot be read names no directory here either.
		if json.Unmarshal([]byte(text), &found) == nil {
			accounts = append(accounts, found...)
		}
		return c.err
	}
	if _, err := b.old.each(ctx, "config_doc", func(row oldRow) error { return add(row, "name", "body") }); err != nil {
		return nil, err
	}
	names := map[string]account.Account{}
	for _, a := range accounts {
		names[a.Name] = a
	}
	if _, err := b.old.each(ctx, "config_local", func(row oldRow) error {
		was := len(accounts)
		if err := add(row, "key", "patch"); err != nil || len(accounts) == was {
			return err
		}
		c := cellReader{row: row}
		_, name, _ := strings.Cut(c.text("key"), "/")
		local, whole := &accounts[was], names[name]
		local.Name, local.Harness = name, whole.Harness
		return c.err
	}); err != nil {
		return nil, err
	}
	return func(note string) string {
		out := availability.LimitNote(availability.Deps{Accounts: accounts}, note)
		if out != note {
			b.rep.Changed[changeNote]++
		}
		return out
	}, nil
}

// cleanEntry cleans an entry's reason and keeps every other field as it is.
func cleanEntry(entry json.RawMessage, clean func(string) string) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(entry, &fields); err != nil {
		return nil, fmt.Errorf("%w: %w", errOldValue, err)
	}
	var note string
	if json.Unmarshal(fields["note"], &note) != nil {
		return entry, nil
	}
	cleaned := clean(note)
	if cleaned == note {
		return entry, nil
	}
	raw, err := json.Marshal(cleaned)
	if err != nil {
		return nil, err
	}
	fields["note"] = raw
	return json.Marshal(fields)
}

// limitEvents writes the history lines of one of the two databases.
func (b *builder) limitEvents(ctx context.Context, shared bool, clean func(string) string) error {
	table, to := "local_limit_event", b.private
	if shared {
		table, to = "usage_limit_event", b.shared
	}
	_, err := b.old.each(ctx, "availability_event", func(row oldRow) error {
		c := cellReader{row: row}
		if slices.Contains(localKinds, c.text("kind")) == shared {
			return c.err
		}
		v := rawOf(row, "id", "at_ms", "kind", "provider", "account", "token", "source", "binding", "note", "since_ms")
		v["machine"] = b.old.machineOf(row)
		if shared {
			v["note"] = clean(c.text("note"))
		}
		if c.err != nil {
			return c.err
		}
		b.rep.Counts["lines of the limits' history"]++
		return to.put(ctx, table, v)
	})
	return err
}
