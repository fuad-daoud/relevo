package config

import (
	"encoding/json"
	"testing"
)

func TestFromOldSection(t *testing.T) {
	for name, tc := range map[string]struct {
		sec   Section
		body  string
		items []StoredItem
		local map[string]string
		empty bool
	}{
		"a list keeps its order": {sec: Candidates, body: `[{"name":"b","harness":"claude","model":"m"},{"name":"a","harness":"codex","model":"m"}]`,
			items: []StoredItem{{Key: "candidates/b", Position: 1}, {Key: "candidates/a", Position: 2}}},
		"a candidate gets a name": {sec: Candidates, body: `[{"harness":"codex","provider":"openai","model":"gpt"}]`,
			items: []StoredItem{{Key: "candidates/gpt", Position: 1}}},
		"an object has no order": {sec: Actors, body: `{"x":{}}`, items: []StoredItem{{Key: "actors/x"}}},
		"an account's directory": {sec: "accounts", body: `[{"name":"work","harness":"claude","config_dir":"/d"}]`,
			items: []StoredItem{{Key: "accounts/work", Position: 1}}, local: map[string]string{"accounts/work": `{"config_dir":"/d"}`}},
		"an empty list":       {sec: Candidates, body: `[]`, empty: true},
		"one nobody knows":    {sec: "themes", body: `{"t":1}`, items: []StoredItem{{Key: "themes"}}},
		"a whole one is kept": {sec: Policy, body: `{}`, items: []StoredItem{{Key: "policy"}}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := FromOldSection(tc.sec, json.RawMessage(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if got.Empty != tc.empty || len(got.Items) != len(tc.items) || len(got.Local) != len(tc.local) {
				t.Fatalf("got %+v", got)
			}
			for i, want := range tc.items {
				if got.Items[i].Key != want.Key || got.Items[i].Position != want.Position || !json.Valid(got.Items[i].Value) {
					t.Errorf("item %d is %+v, want %+v", i, got.Items[i], want)
				}
			}
			for key, want := range tc.local {
				if string(got.Local[key]) != want {
					t.Errorf("local %s is %s, want %s", key, got.Local[key], want)
				}
			}
		})
	}
}

func TestFromOldSectionThatCannotBeRead(t *testing.T) {
	for sec, body := range map[Section]string{Candidates: `{`, Actors: `[]`, "accounts": `{"a":1}`} {
		if got, err := FromOldSection(sec, json.RawMessage(body)); err == nil {
			t.Errorf("%s of %s gives %+v", sec, body, got)
		}
	}
}

func TestHasSection(t *testing.T) {
	for key, want := range map[string]bool{"policy": true, "candidates/x": true, "gates/x": false, "themes": false} {
		if HasSection(key) != want {
			t.Errorf("HasSection(%q) is not %v", key, want)
		}
	}
}
