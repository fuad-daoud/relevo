package convert

import (
	"context"
	"fmt"
	"slices"
)

// compareChains compares the chains and what belongs to them.
func (c *comparer) compareChains(ctx context.Context) error {
	rows, err := c.oldRows(ctx, "chains")
	if err != nil {
		return err
	}
	newest := map[string]string{}
	nameOfChain := func(row oldRow) string {
		return rowText(c.old.machineOf(row), cellOf(row, "owner"), cellOf(row, "name"))
	}
	count := map[string]int{}
	for _, row := range rows {
		at, _ := moment(row.cell("updated_at")).(string)
		newest[nameOfChain(row)] = max(newest[nameOfChain(row)], at)
		count[nameOfChain(row)]++
	}
	want := expected{}
	live := map[string]int{}
	for _, row := range rows {
		updated := moment(row.cell("updated_at"))
		k := nameOfChain(row)
		w := map[string]any{"machine": c.old.machineOf(row), "created_at": moment(row.cell("created_at")), "updated_at": updated,
			"removed_at": rule(func(got any) bool {
				if got == nil {
					live[k]++
					return updated == newest[k] && live[k] == 1
				}
				return count[k] > 1 && got == updated
			}), "project": c.chainProject(row), "round_settings": rule(func(any) bool { return true })}
		for _, col := range row.table.cols {
			if _, ok := w[col]; !ok && col != "origin" {
				w[col] = row.cell(col)
			}
		}
		if id := c.sessionID[cellOf(row, "mastermind_id")]; id != "" {
			w["mastermind_id"] = id
		}
		id := cellOf(row, "id")
		w["settings"] = rule(func(got any) bool { return c.chainSettings(ctx, id, got, cellOf(row, "settings")) })
		c.add(want, "chain", id, w)
	}
	if err := c.table(ctx, c.shared, "chain", []string{"id"}, want); err != nil {
		return err
	}
	for k := range count {
		if live[k] != 1 {
			c.differ("chain", k, "removed_at", fmt.Sprintf("%d chains of its name are live", live[k]))
		}
	}
	return c.chainParts(ctx)
}

// chainParts compares the rows that belong to a chain.
func (c *comparer) chainParts(ctx context.Context) error {
	chains, err := c.oldRows(ctx, "chains")
	if err != nil {
		return err
	}
	there := map[string]bool{}
	for _, row := range chains {
		there[cellOf(row, "id")] = true
	}
	for _, t := range []struct {
		name, time string
		key        []string
	}{{"chain_member", "", []string{"chain_id", "binding"}}, {"chain_event", "ts", []string{"chain_id", "seq"}}, {"chain_check", "created_at", []string{"chain_id", "run"}}} {
		rows, err := c.oldRows(ctx, t.name)
		if err != nil {
			return err
		}
		want := expected{}
		for _, row := range rows {
			if t.name == "chain_member" && !there[cellOf(row, "chain_id")] {
				c.dropped["members of a chain that is not there"]++
				continue
			}
			w := newRow{}
			for _, col := range row.table.cols {
				w[col] = row.cell(col)
			}
			key := keyOfRow(w, t.key)
			if t.time != "" {
				w[t.time] = moment(row.cell(t.time))
			}
			c.add(want, t.name, key, w)
		}
		if err := c.table(ctx, c.shared, t.name, t.key, want); err != nil {
			return err
		}
	}
	return nil
}

// chainSettings puts what a chain's rounds carry back into its settings and compares
// them with the old ones.
func (c *comparer) chainSettings(ctx context.Context, id string, got any, was string) bool {
	text, _ := got.(string)
	rows, err := query(ctx, c.shared, `SELECT round_settings FROM chain WHERE id = ?`, id)
	if err != nil || len(rows) != 1 {
		return false
	}
	carried := rows[0]["round_settings"]
	if carried == nil {
		return equalTexts(text, was) && objectOf(was)["round_settings"] == nil
	}
	whole := objectOf(text)
	v, err := document(fmt.Sprint(carried))
	if err != nil || whole == nil || whole["round_settings"] != nil {
		return false
	}
	whole["round_settings"] = v
	return equalValues(any(whole), any(objectOf(was)))
}

// chainProject is the project of the binding a chain builds with.
func (c *comparer) chainProject(row oldRow) rule {
	var of []any
	for _, got := range c.bindings {
		if got.text("machine") == c.old.machineOf(row) && got.text("owner") == cellOf(row, "owner") && got.text("name") == cellOf(row, "builder") {
			if got["removed_at"] == nil {
				of = []any{got["project"]}
				break
			}
			of = append(of, got["project"])
		}
	}
	return func(got any) bool { return len(of) == 0 && got == nil || slices.Contains(of, got) }
}
