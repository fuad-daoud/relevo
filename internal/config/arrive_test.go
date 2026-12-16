package config

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// otherSecret is a secret name with no rule of its own.
const otherSecret = "other.secret"

const (
	zenA = `{"zen":{"url":"https://zen:1111","fingerprint":"sha256:abcd"}}`
	zenB = `{"zen":{"url":"https://zen:2222","fingerprint":"sha256:abcd"}}`
)

// arrive hands the document one item from a peer: applied, and recorded as lost in
// the same transaction when it is refused.
func arrive(d *SharedDoc, key string, value json.RawMessage) error {
	var refusal error
	if err := d.store.db.Tx(func(t *db.Tx) error {
		var err error
		if refusal, err = d.ApplyIn(t, key, value, "peer"); refusal == nil || err != nil {
			return err
		}
		return d.SupersedeIn(t, key, value, "peer", refusal.Error())
	}); err != nil {
		return err
	}
	return refusal
}

// stampAfter reports whether got is a later stamp than before, which is empty when
// there was none.
func stampAfter(t *testing.T, got, before string) bool {
	t.Helper()
	if got == "" {
		return false
	}
	stamp, err := hlc.ParseStamp(got)
	if err != nil {
		t.Fatalf("ParseStamp(%q): %v", got, err)
	}
	if before == "" {
		return true
	}
	prev, err := hlc.ParseStamp(before)
	if err != nil {
		t.Fatalf("ParseStamp(%q): %v", before, err)
	}
	return stamp > prev
}

func sources(t *testing.T, s *Store) string {
	t.Helper()
	rows, err := s.Log(0)
	if err != nil {
		t.Fatalf("Log: %v", err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, r.Source)
	}
	return strings.Join(out, "|")
}

func itemOf(t *testing.T, s *Store, key string) json.RawMessage {
	t.Helper()
	items, err := s.Doc().Items()
	if err != nil {
		t.Fatalf("Items: %v", err)
	}
	return items[key]
}

func stampOf(t *testing.T, s *Store, key string) (hlc.Stamp, bool) {
	t.Helper()
	var (
		stamp hlc.Stamp
		ok    bool
	)
	if err := s.db.Tx(func(tx *db.Tx) error {
		var err error
		stamp, ok, err = s.Doc().ItemWriteStampIn(tx, key)
		return err
	}); err != nil {
		t.Fatalf("ItemWriteStampIn(%s): %v", key, err)
	}
	return stamp, ok
}

// TestAnArrivingItemLandsLikeALocalWrite pins what a peer's item does: the value
// this machine serves becomes the peer's, the version moves so a running reader
// reloads, the revision names the peer, and the item gains no stamp here, because
// this machine did not write it.
func TestAnArrivingItemLandsLikeALocalWrite(t *testing.T) {
	t.Parallel()

	const key = "servers/zen"
	from, to := openRootedStore(t), openRootedStore(t)
	if _, err := from.As("config set", "").Put(Servers, []byte(zenB)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, ok := stampOf(t, from, key); !ok {
		t.Fatal("a local edit recorded no stamp, so nothing could weigh it")
	}
	want := itemOf(t, from, key)
	before, err := to.Version()
	if err != nil {
		t.Fatalf("Version: %v", err)
	}

	if err := arrive(to.Doc(), key, want); err != nil {
		t.Fatalf("arrive: %v", err)
	}
	if got := itemOf(t, to, key); string(got) != string(want) {
		t.Errorf("%s = %s, want the arriving %s", key, got, want)
	}
	if after, err := to.Version(); err != nil || after <= before {
		t.Errorf("version = %d, %v; want it past %d so a running reader reloads", after, err, before)
	}
	if got := sources(t, to); got != "sync:peer" {
		t.Errorf("sources = %q, want the arrival alone", got)
	}
	if stamp, ok := stampOf(t, to, key); ok {
		t.Errorf("the arriving item was stamped %d here, so it would be sent back as this machine's edit", stamp)
	}
}

// TestALosingItemIsRecordedAndChangesNothing pins SupersedeIn: the config, its
// version and the local edit's stamp stay as they were, and the revision carries
// the peer, the reason and the value that lost.
func TestALosingItemIsRecordedAndChangesNothing(t *testing.T) {
	t.Parallel()

	const key = "servers/zen"
	s := openRootedStore(t)
	if _, err := s.As("config set", "").Put(Servers, []byte(zenB)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	value, version := itemOf(t, s, key), mustVersion(t, s)
	stamp, _ := stampOf(t, s, key)

	if err := s.db.Tx(func(tx *db.Tx) error {
		return s.Doc().SupersedeIn(tx, key, json.RawMessage(`{"url":"https://zen:1111"}`), "m9", "older than %s here")
	}); err != nil {
		t.Fatalf("SupersedeIn: %v", err)
	}

	if got := itemOf(t, s, key); string(got) != string(value) {
		t.Errorf("%s = %s, want the unchanged %s", key, got, value)
	}
	if got := mustVersion(t, s); got != version {
		t.Errorf("version = %d, want the unchanged %d", got, version)
	}
	if got, _ := stampOf(t, s, key); got != stamp {
		t.Errorf("stamp = %d, want the unchanged %d", got, stamp)
	}
	rows, err := s.Log(1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Log = %d rows, %v", len(rows), err)
	}
	row := rows[0]
	if row.Source != "sync-superseded:m9" || row.Message != "older than %s here" {
		t.Errorf("revision = %q %q, want the peer and the reason as given", row.Source, row.Message)
	}
	if !strings.Contains(string(row.Changes), "https://zen:1111") || !strings.Contains(string(row.Changes), key) {
		t.Errorf("changes = %s, want the key and the value that lost", row.Changes)
	}
}

func mustVersion(t *testing.T, s *Store) int64 {
	t.Helper()
	v, err := s.Version()
	if err != nil {
		t.Fatalf("Version: %v", err)
	}
	return v
}

// TestApplyInRefusesWhatThisMachineCannotHold pins the refusals of an arriving item
// end to end: a key of no section here, a path outside the hooks and agent
// directories, and a file or a set of files over the caps. Each is a refused value
// rather than a store failure, records nothing by itself, and leaves the stored
// config, the version and the disk as they were.
func TestApplyInRefusesWhatThisMachineCannotHold(t *testing.T) {
	t.Parallel()

	bigHook := mustJSON(map[string]any{"files": map[string]any{
		"hooks/PreToolUse.d/a.sh": map[string]any{"contents": make([]byte, MaxHookFileBytes+1)},
	}})
	many := map[string]any{}
	for i := range MaxHooksValueBytes/MaxHookFileBytes + 1 {
		many["hooks/PreToolUse.d/"+string(rune('a'+i))+".sh"] = map[string]any{"contents": make([]byte, MaxHookFileBytes)}
	}
	hookFile := func(rel string) string {
		return `{"files":{` + jsonStr(rel) + `:{"contents":"eA==","exec":true}}}`
	}
	cases := map[string]struct {
		key, value string
		want       error
		why        string
	}{
		"a section another build dropped": {"sync", `{"enabled":true}`, ErrInvalidValue, "names no section"},
		"a section nobody has":            {"nosuchsection/x", `{}`, ErrInvalidValue, "names no section"},
		"a hook climbing out":             {"hooks", hookFile("hooks/PreToolUse.d/../../../etc/passwd"), ErrHookPath, "not under hooks"},
		"a hook at an absolute path":      {"hooks", hookFile("/etc/passwd"), ErrHookPath, "not a root-relative"},
		"a hook with a backslash":         {"hooks", hookFile(`hooks\PreToolUse.d\check.sh`), ErrHookPath, "not a root-relative"},
		"a hook outside the directory":    {"hooks", hookFile("scripts/check.sh"), ErrHookPath, "not under hooks"},
		"one hook over the file cap":      {"hooks", string(bigHook), ErrInvalidValue, "over the 262144 cap"},
		"hooks over the total cap":        {"hooks", string(mustJSON(map[string]any{"files": many})), ErrInvalidValue, "over the 2097152 cap"},
		"an agent climbing out":           {"agents/x", `{"shape":"writer","native":{"claude":{"agent":"../x"}}}`, ErrInvalidValue, "holds a slash"},
		"an agent file over the cap": {"agents/x", `{"shape":"writer","native":{"claude":{"agent":"x"}},"files":{"claude":"` +
			strings.Repeat("eHh4", MaxAgentFileBytes/3+1) + `"}}`, ErrInvalidValue, "over the 262144"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, applier, _ := hooksRootStore(t)
			seedDocConfig(t, s)
			before, version, revisions := mustCurrent(t, s), mustVersion(t, s), revisionCount(t, s)
			writes := applier.writes

			var refusal error
			if err := s.db.Tx(func(tx *db.Tx) error {
				var err error
				refusal, err = s.Doc().ApplyIn(tx, tc.key, json.RawMessage(tc.value), "peer")
				return err
			}); err != nil {
				t.Fatalf("ApplyIn reported a store failure: %v", err)
			}
			if !errors.Is(refusal, tc.want) || !strings.Contains(refusal.Error(), tc.why) {
				t.Fatalf("refusal = %v, want %v naming %q", refusal, tc.want, tc.why)
			}
			if got := mustCurrent(t, s); got != before {
				t.Errorf("config = %s, want the unchanged %s", got, before)
			}
			if got := mustVersion(t, s); got != version {
				t.Errorf("version = %d, want the unchanged %d", got, version)
			}
			if got := revisionCount(t, s); got != revisions {
				t.Errorf("revisions = %d, want the unchanged %d: the caller records a refusal", got, revisions)
			}
			if applier.writes != writes {
				t.Errorf("a refused item wrote %d files", applier.writes-writes)
			}
		})
	}
}

func mustCurrent(t *testing.T, s *Store) string {
	t.Helper()
	doc, err := s.Current()
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	body, err := EncodeDoc(doc)
	if err != nil {
		t.Fatalf("EncodeDoc: %v", err)
	}
	return string(body)
}
