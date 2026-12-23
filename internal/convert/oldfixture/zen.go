package oldfixture

import (
	"crypto/ed25519"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/keys"
)

// ClientKey is the key a machine was enrolled with, as the old version stored it. It is
// the same each time, so two fixtures are equal.
func ClientKey(t testing.TB) []byte {
	t.Helper()
	private := ed25519.NewKeyFromSeed([]byte(strings.Repeat("k", ed25519.SeedSize)))
	raw, err := keys.MarshalPrivate(keys.Keypair{Public: private.Public().(ed25519.PublicKey), Private: private})
	must(t, err)
	return raw
}

// Zen is a small copy of what zen's databases were measured to hold: each kind
// of row that needs a rule of its own is there once.
func Zen(t testing.TB) Spec {
	t.Helper()
	day := func(n int) time.Time { return Start.AddDate(0, 0, n) }
	decimals := Log(1, 2)
	// The engine wrote decimals as text in its own way: one number, two texts.
	decimals[1].JSON = `{"round":1,"kind":"report","usage":{"cost_usd":0.0000001,"out":1200}}`
	decimals[1].History = `{"kind":"report","round":1,"usage":{"out":1200,"cost_usd":1e-07}}`
	// Delivery was marked after the copy was made.
	decimals[3].JSON = `{"round":2,"kind":"report","confirmed":true}`
	decimals[3].History = `{"round":2,"kind":"report","confirmed":false}`

	older := Log(1)
	older = append(older, Event{Round: 1, After: 5 * time.Minute, Kind: "pick", Direction: "to_planner", HistoryOnly: true})

	stream := []byte(strings.Repeat(`{"type":"assistant","text":"a long line of history"}`+"\n", 200))
	s := Spec{EngineLog: true}
	for _, b := range []Binding{
		{Name: "api", Machine: Self, Created: day(0), RecordID: "rec-api", HistoryID: "his-api", Events: decimals, Rounds: []int{1, 2}},
		// Its log shows a round the history never got.
		{Name: "late", Machine: Self, Created: day(1), RecordID: "rec-late", HistoryID: "his-late", Events: Log(1, 2), Rounds: []int{1}},
		// The history kept an entry its record lost.
		{Name: "older", Machine: Self, Created: day(2), RecordID: "rec-older", HistoryID: "his-older", Events: older, Rounds: []int{1}},
		// No history, and no machine: from before rows named one.
		{Name: "bare", Created: day(3), RecordID: "rec-bare", Events: Log(1, 2)},
		// No record: its binding was deleted.
		{Name: "gone", Machine: Self, Created: day(4), HistoryID: "his-gone", Events: Log(1), Rounds: []int{1}},
		// One name, used by two clients of this server at one time. The history
		// does not say whose the copy is.
		{Name: "web", Owner: "laptop", Machine: Self, Created: day(5), RecordID: "rec-web-l", HistoryID: "his-web", Events: Log(1, 2), Rounds: []int{1, 2}},
		{Name: "web", Owner: "phone", Machine: Self, Created: day(5), RecordID: "rec-web-p", Events: Log(1)},
		// One name, used again after the first binding was archived.
		{Name: "api", Machine: Self, Created: day(-9), Archived: Stored(day(-8)), RecordID: "rec-api-0", HistoryID: "his-api-0",
			Events: Log(1), Rounds: []int{1}, History: map[string]any{"final_state": "done", "archived_at": Stored(day(-8))}},
		// The same name and time on the other machine, brought here by cloud sync.
		{Name: "api", Machine: Other, Created: day(0), RecordID: "rec-api-o", HistoryID: "his-api-o", Events: Log(1), Rounds: []int{1}},
	} {
		s.Shared = append(s.Shared, b.Rows(t)...)
	}
	s.Shared = append(s.Shared,
		Row{"installation", map[string]any{"id": Self, "label": "zen", "first_seen": Stored(day(-9)), "last_seen": Stored(day(5))}},
		Row{"installation", map[string]any{"id": Other, "label": "zen"}},
		Row{"repo", map[string]any{"id": "repo-1", "origin_url": "git@example.com:a/b.git", "common_dir": "/w/b/.git", "origin": Self}},
		// One body under two names, compressed and not.
		Row{"round_file", map[string]any{"record_id": "rec-api", "name": "001-runner.jsonl", "round": 1, "body": Zstd(t, stream),
			"body_codec": 1, "bytes": len(stream)}},
		Row{"round_file", map[string]any{"record_id": "rec-api", "name": "001-copy.jsonl", "round": 1, "body": stream, "bytes": len(stream)}},
		Row{"round_file", map[string]any{"record_id": "rec-api", "name": "001-done", "round": 1, "body": []byte{}}},
		// Raw output is bytes, not text.
		Row{"round_file", map[string]any{"record_id": "rec-api", "name": "001-gate.log", "round": 1, "body": []byte("ok\xff\xfe"), "bytes": 4}},
		Row{"transcript", map[string]any{"id": "tr-1", "owner_kind": "round", "owner_id": "his-api-r1", "record_json": Zstd(t, stream),
			"record_json_codec": 1, "rendered": "plain"}},
		Row{"transcript", map[string]any{"id": "tr-2", "owner_kind": "round", "owner_id": "his-api-r1", "seq": 1, "record_json": "{}",
			"rendered": Zstd(t, stream), "rendered_codec": 1}},
		// Text from before the engine repaired it.
		Row{"artifact", map[string]any{"id": "ar-1", "round_id": "his-api-r1", "kind": "report", "text": "half a rune \xe2\x82"}},
	)
	s.Local = []Row{
		{"config_doc", map[string]any{"name": "policy", "body": `{"max_rounds":3}`}},
		{"config_meta", map[string]any{"id": 1, "version": 12}},
		{"config_revision", map[string]any{"rev": 1, "at": Stored(day(1)), "source": "cli", "message": "one more round", "version": 12, "changes": "[]", "snapshot": "{}"}},
		{"config_write_stamp", map[string]any{"key": "policy", "stamp": "115000000000000000"}},
		{"shared_applied", map[string]any{"doc": "config", "key": "policy", "origin": Other, "stamp": "99000000000000000"}},
		{"secret", map[string]any{"name": "client.key", "value": ClientKey(t), "updated_at": Stored(day(2))}},
		{"kv", map[string]any{"key": "ledger", "value_json": `{"entries":[]}`}},
	}
	s.Loose = map[string][]byte{
		"api/003-prompt.md":     []byte("the round still on disk"),
		"api/out/003-report.md": []byte("its report"),
	}
	return s
}
