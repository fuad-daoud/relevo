package convert

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/availability"
)

// ownTrouble are the kinds of a limit that only this machine met.
var ownTrouble = []string{"spawn_failed", "exited_no_report", "roles_missing", "skill_missing"}

// oldLimit is one entry of a ledger.
type oldLimit struct {
	value map[string]any
	at    time.Time
}

// compareLimits compares the limits and their two histories.
func (c *comparer) compareLimits(ctx context.Context) error {
	clean, err := c.cleaner(ctx)
	if err != nil {
		return err
	}
	shared, local := map[[2]string][]oldLimit{}, map[[2]string][]oldLimit{}
	for key, scope := range map[string]string{"ledger": "", "serve.ledger": "serve"} {
		text, ok, err := c.old.kvValue(ctx, key)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		list, _ := objectOf(string(text))["entries"].([]any)
		for _, v := range list {
			entry, _ := v.(map[string]any)
			subject, _ := entry["subject"].(string)
			said, _ := entry["at"].(string)
			at, _ := time.Parse(time.RFC3339Nano, said)
			into := local
			if entry["kind"] == "rate_limited" {
				into = shared
			}
			into[[2]string{scope, subject}] = append(into[[2]string{scope, subject}], oldLimit{entry, at})
		}
	}
	want := expected{}
	for k, entries := range shared {
		e, stamped := c.edits["gates/"+k[1]]
		if k[0] != "" || !stamped {
			e = edit{machine: c.old.self}
			for _, l := range entries {
				if ms := l.at.UnixMilli(); ms > 0 {
					e.stamp = max(e.stamp, ms<<16)
				}
			}
		}
		want[rowText(k[0], k[1])] = map[string]any{"scope": k[0], "subject": k[1], "value": sameLimits(entries, clean), "stamp": e.stamp,
			"machine": e.machine, "updated_at": stampTime(e.stamp)}
	}
	for key, e := range c.edits {
		subject, ok := strings.CutPrefix(key, "gates/")
		if k := rowText("", subject); ok && want[k] == nil {
			want[k] = map[string]any{"scope": "", "subject": subject, "value": nil, "stamp": e.stamp, "machine": e.machine, "updated_at": stampTime(e.stamp)}
		}
	}
	if err := c.table(ctx, c.shared, "usage_limit", []string{"scope", "subject"}, want); err != nil {
		return err
	}
	want = expected{}
	for k, entries := range local {
		want[rowText(k[0], k[1])] = map[string]any{"scope": k[0], "subject": k[1], "value": sameLimits(entries, nil)}
	}
	if err := c.table(ctx, c.private, "local_limit", []string{"scope", "subject"}, want); err != nil {
		return err
	}
	return c.compareLimitEvents(ctx, clean)
}

func (c *comparer) compareLimitEvents(ctx context.Context, clean func(string) string) error {
	rows, err := c.oldRows(ctx, "availability_event")
	if err != nil {
		return err
	}
	shared, local := expected{}, expected{}
	for _, row := range rows {
		want := map[string]any{"machine": c.old.machineOf(row)}
		for _, col := range row.table.cols {
			if col != "origin" {
				want[col] = row.cell(col)
			}
		}
		if slices.Contains(ownTrouble, cellOf(row, "kind")) {
			c.add(local, "local_limit_event", cellOf(row, "id"), want)
			continue
		}
		want["note"] = clean(cellOf(row, "note"))
		c.add(shared, "usage_limit_event", cellOf(row, "id"), want)
	}
	if err := c.table(ctx, c.shared, "usage_limit_event", []string{"id"}, shared); err != nil {
		return err
	}
	return c.table(ctx, c.private, "local_limit_event", []string{"id"}, local)
}

// sameLimits is a rule for the list of one subject's entries, in their order.
func sameLimits(want []oldLimit, clean func(string) string) rule {
	return func(got any) bool {
		text, _ := got.(string)
		v, err := document(text)
		list, ok := v.([]any)
		if err != nil || !ok || len(list) != len(want) {
			return false
		}
		for i, l := range want {
			entry := map[string]any{}
			for key, v := range l.value {
				if note, ok := v.(string); ok && key == "note" && clean != nil {
					v = clean(note)
				}
				entry[key] = v
			}
			if !equalValues(list[i], entry) {
				return false
			}
		}
		return true
	}
}

// cleaner is what a reason must have gone through before another machine may read
// it. The accounts come from the new settings, which were compared by now.
func (c *comparer) cleaner(ctx context.Context) (func(string) string, error) {
	locals := map[string]map[string]any{}
	if err := queryEach(ctx, c.shared, func(got newRow) error {
		locals[got.text("key")] = objectOf(got.text("patch"))
		return nil
	}, `SELECT key, patch FROM setting_local`); err != nil {
		return nil, err
	}
	names := map[string]map[string]any{}
	if err := queryEach(ctx, c.shared, func(got newRow) error {
		names[got.text("key")] = objectOf(got.text("value"))
		return nil
	}, `SELECT key, value FROM setting WHERE removed = 0`); err != nil {
		return nil, err
	}
	var accounts account.Set
	for key, patch := range locals {
		name, ok := strings.CutPrefix(key, "accounts/")
		if !ok {
			continue
		}
		whole, _ := patched(names[key], patch).(map[string]any)
		whole["name"] = name
		raw, err := json.Marshal(whole)
		if err != nil {
			return nil, err
		}
		var a account.Account
		if json.Unmarshal(raw, &a) == nil {
			accounts = append(accounts, a)
		}
	}
	return func(note string) string { return availability.LimitNote(availability.Deps{Accounts: accounts}, note) }, nil
}
