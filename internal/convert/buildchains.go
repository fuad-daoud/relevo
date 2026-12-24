package convert

import (
	"context"
	"encoding/json"
	"fmt"
)

// roundSettings is the key of a chain's settings that has a column of its own now.
const roundSettings = "round_settings"

// dropMember counts the members of a chain that is not there. They hold a name and a role,
// and the binding of that name is kept with all it has. An event or a check without its
// chain has more to say, so that one is refused.
const dropMember = "members of a chain that is not there"

func (b *builder) buildChains(ctx context.Context) error {
	removed, err := b.sameChainNames(ctx)
	if err != nil {
		return err
	}
	known := map[string]bool{}
	if _, err := b.old.each(ctx, "chains", func(row oldRow) error {
		c := cellReader{row: row}
		v := rawOf(row, cols(`id owner name status reason phase step parent plan plans corrections awaiting_member awaiting_round
			workflow state builder reviewer planner security base branch feature ticket server mastermind_id plan_start_commit
			plan_paths repo worktree`)...)
		v["machine"] = b.old.machineOf(row)
		v["created_at"], v["updated_at"] = b.shared.timed(&c, "created_at"), b.shared.timed(&c, "updated_at")
		id, settings := c.text("id"), c.text("settings")
		builder := bindingKey{v["machine"].(string), c.text("owner"), c.text("builder")}
		if c.err != nil {
			return c.err
		}
		var err error
		if v["settings"], v[roundSettings], err = splitChainSettings(settings); err != nil {
			return fmt.Errorf("chain %s: its settings: %w", id, err)
		}
		v["project"] = textOrNull(b.own[builder].id)
		if was, ok := b.sessions[c.text("mastermind_id")]; ok {
			v["mastermind_id"] = was
		}
		if removed[id] {
			v["removed_at"] = v["updated_at"]
		}
		known[id] = true
		b.rep.Counts["chains"]++
		return b.shared.put(ctx, "chain", v)
	}); err != nil {
		return err
	}
	for _, t := range []struct{ name, time string }{{"chain_member", ""}, {"chain_event", "ts"}, {"chain_check", "created_at"}} {
		old, err := oldTableNamed(t.name)
		if err != nil {
			return err
		}
		if _, err := b.old.each(ctx, t.name, func(row oldRow) error {
			c := cellReader{row: row}
			v := rawOf(row, old.cols...)
			if t.time != "" {
				v[t.time] = b.shared.timed(&c, t.time)
			}
			if !known[c.text("chain_id")] {
				if t.name == "chain_member" && c.err == nil {
					b.rep.Dropped[dropMember]++
					return nil
				}
				return orphanFile(row)
			}
			if c.err != nil {
				return c.err
			}
			b.rep.Counts["rows of "+t.name]++
			return b.shared.put(ctx, t.name, v)
		}); err != nil {
			return err
		}
	}
	return nil
}

// sameChainNames finds the chains a newer one of their name takes off the live list.
// The old version kept a row without a machine beside one that names this machine.
func (b *builder) sameChainNames(ctx context.Context) (map[string]bool, error) {
	type live struct{ id, updated string }
	newest := map[bindingKey]live{}
	removed := map[string]bool{}
	_, err := b.old.each(ctx, "chains", func(row oldRow) error {
		c := cellReader{row: row}
		k := bindingKey{b.old.machineOf(row), c.text("owner"), c.text("name")}
		next := live{c.text("id"), c.text("updated_at")}
		was, ok := newest[k]
		if !ok {
			newest[k] = next
			return c.err
		}
		if laterOf(was.updated, next.updated) != next.updated {
			was, next = next, was
		}
		newest[k], removed[was.id] = next, true
		b.rep.Changed[changeSameName]++
		b.rep.note("chain %s is off the live list: %s has its name %q and is newer", was.id, next.id, k.name)
		return c.err
	})
	return removed, err
}

// splitChainSettings takes what a chain's rounds carry to a server out of its
// settings. Settings without it stay as they were written.
func splitChainSettings(text string) (settings string, rounds any, err error) {
	if text == "" {
		return text, nil, nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		return "", nil, fmt.Errorf("%w: %w", errOldValue, err)
	}
	carried, ok := doc[roundSettings]
	if !ok {
		return text, nil, nil
	}
	delete(doc, roundSettings)
	raw, err := json.Marshal(doc)
	if err != nil {
		return "", nil, err
	}
	return string(raw), string(carried), nil
}
