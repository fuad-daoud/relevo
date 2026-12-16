package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	relevosync "github.com/fuad-daoud/relevo/internal/sync"
)

// syncStatusNow is the timestamp every marker is stamped with, so a seeded file
// is byte-identical between the two roots a case is compared across.
var syncStatusNow = time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)

// dbSyncStatusCase is one machine's sync state: the local markers that produce
// it, the statusline token those same markers must map to, the exact line
// `db sync status` must print, and the exact document it must print under
// --json. The last two are the golden: the line is the verb's whole output and
// the document is what an agent reads, so both are pinned byte for byte rather
// than compared against whatever the current renderer happens to produce.
type dbSyncStatusCase struct {
	name         string
	enabled      bool
	tickOK       bool
	attention    string
	rebuildAt    string
	rebuildAside string
	backlog      int64
	held         []string
	dropped      []string
	gaps         []string
	remote       string
	namespace    string
	token        string
	wantToken    string
	wantLine     string
	wantDoc      string
}

// dbSyncStatusCases covers every state the statusline has a token for -- off,
// on, behind and err -- and each with and without a backlog, because the
// backlog is the one marker that moves a machine between two of them while the
// enable and the remote stay exactly where they were.
var dbSyncStatusCases = []dbSyncStatusCase{
	{
		name:      "off, never configured",
		wantToken: relevosync.TokenOff,
		wantLine:  "sync off (remote: (none), token: absent)\n",
		wantDoc:   "{\n  \"enabled\": false,\n  \"token_present\": false,\n  \"key\": \"none\"\n}\n",
	},
	{
		name:      "off, a remote configured but sync never turned on",
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
		wantToken: relevosync.TokenOff,
		wantLine:  "sync off (remote: " + syncStatusRemote + ", token: present)\n",
		wantDoc:   "{\n  \"enabled\": false,\n  \"remote_url\": \"" + syncStatusRemote + "\",\n  \"namespace\": \"" + syncStatusNamespace + "\",\n  \"token_present\": true,\n  \"key\": \"none\"\n}\n",
	},
	{
		name:      "on, no backlog",
		enabled:   true,
		tickOK:    true,
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
		wantToken: relevosync.TokenOK,
		wantLine:  "sync on (remote: " + syncStatusRemote + ", token: present)\n",
		wantDoc:   "{\n  \"enabled\": true,\n  \"remote_url\": \"" + syncStatusRemote + "\",\n  \"namespace\": \"" + syncStatusNamespace + "\",\n  \"token_present\": true,\n  \"key\": \"none\"\n}\n",
	},
	{
		name:      "on, a backlog at the threshold",
		enabled:   true,
		tickOK:    true,
		backlog:   relevosync.BacklogThreshold,
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
		wantToken: relevosync.TokenOK,
		wantLine:  "sync on (remote: " + syncStatusRemote + ", token: present) · backlog: 100\n",
		wantDoc:   "{\n  \"enabled\": true,\n  \"remote_url\": \"" + syncStatusRemote + "\",\n  \"namespace\": \"" + syncStatusNamespace + "\",\n  \"token_present\": true,\n  \"key\": \"none\",\n  \"backlog\": 100\n}\n",
	},
	{
		name:      "on, a backlog over the threshold",
		enabled:   true,
		tickOK:    true,
		backlog:   relevosync.BacklogThreshold + 1,
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
		wantToken: relevosync.TokenBehind,
		wantLine:  "sync on (remote: " + syncStatusRemote + ", token: present) · backlog: 101\n",
		wantDoc:   "{\n  \"enabled\": true,\n  \"remote_url\": \"" + syncStatusRemote + "\",\n  \"namespace\": \"" + syncStatusNamespace + "\",\n  \"token_present\": true,\n  \"key\": \"none\",\n  \"backlog\": 101\n}\n",
	},
	{
		name:      "on, a tick that failed with no backlog",
		enabled:   true,
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
		wantToken: relevosync.TokenBehind,
		wantLine:  "sync on (remote: " + syncStatusRemote + ", token: present)\n",
		wantDoc:   "{\n  \"enabled\": true,\n  \"remote_url\": \"" + syncStatusRemote + "\",\n  \"namespace\": \"" + syncStatusNamespace + "\",\n  \"token_present\": true,\n  \"key\": \"none\"\n}\n",
	},
	{
		name:      "on, an error a human must act on",
		enabled:   true,
		tickOK:    true,
		attention: "the remote refused the stored credential",
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
		wantToken: relevosync.TokenErr,
		wantLine:  "sync on (remote: " + syncStatusRemote + ", token: present) · latched: the remote refused the stored credential\n",
		wantDoc:   "{\n  \"enabled\": true,\n  \"remote_url\": \"" + syncStatusRemote + "\",\n  \"namespace\": \"" + syncStatusNamespace + "\",\n  \"token_present\": true,\n  \"key\": \"none\",\n  \"latched\": true,\n  \"latch_cause\": \"the remote refused the stored credential\"\n}\n",
	},
	{
		name:         "on, a replica rebuilt",
		enabled:      true,
		tickOK:       true,
		remote:       syncStatusRemote,
		namespace:    syncStatusNamespace,
		token:        syncStatusSecret,
		rebuildAt:    "2026-10-04T11:00:00Z",
		rebuildAside: "/state/relevo-sync-aside",
		wantToken:    relevosync.TokenOK,
		wantLine:     "sync on (remote: " + syncStatusRemote + ", token: present) · rebuilt: 2026-10-04T11:00:00Z, aside: /state/relevo-sync-aside\n",
		wantDoc:      "{\n  \"enabled\": true,\n  \"remote_url\": \"" + syncStatusRemote + "\",\n  \"namespace\": \"" + syncStatusNamespace + "\",\n  \"token_present\": true,\n  \"key\": \"none\",\n  \"rebuild_at\": \"2026-10-04T11:00:00Z\",\n  \"rebuild_aside\": \"/state/relevo-sync-aside\"\n}\n",
	},
	{
		name:      "on, an origin held by a newer schema",
		enabled:   true,
		tickOK:    true,
		held:      []string{"relevo on this machine is older than zen, which writes schema 5: upgrade this machine to follow it (mark rests at 3)"},
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
		wantToken: relevosync.TokenBehind,
		wantLine:  "sync on (remote: " + syncStatusRemote + ", token: present) · held: relevo on this machine is older than zen, which writes schema 5: upgrade this machine to follow it (mark rests at 3)\n",
		wantDoc:   "{\n  \"enabled\": true,\n  \"remote_url\": \"" + syncStatusRemote + "\",\n  \"namespace\": \"" + syncStatusNamespace + "\",\n  \"token_present\": true,\n  \"key\": \"none\",\n  \"held_origins\": [\n    \"relevo on this machine is older than zen, which writes schema 5: upgrade this machine to follow it (mark rests at 3)\"\n  ]\n}\n",
	},
	{
		name:      "off, with an attention marker still set",
		attention: "the remote refused the stored credential",
		wantToken: relevosync.TokenOff,
		wantLine:  "sync off (remote: (none), token: absent) · latched: the remote refused the stored credential\n",
		wantDoc:   "{\n  \"enabled\": false,\n  \"token_present\": false,\n  \"key\": \"none\",\n  \"latched\": true,\n  \"latch_cause\": \"the remote refused the stored credential\"\n}\n",
	},
}

// seedSyncStatusLocal writes the local markers one case describes, the way an
// enable and a measured tick leave them. Every row goes to the machine-local
// file: there is nowhere else a sync row is allowed to live, so a status
// that finds one anywhere else is wrong.
func seedSyncStatusLocal(t *testing.T, local *db.DB, tc dbSyncStatusCase) {
	t.Helper()
	if tc.remote != "" {
		body, err := json.Marshal(relevosync.Settings{
			Enabled:   tc.enabled,
			RemoteURL: tc.remote,
			Namespace: tc.namespace,
		})
		if err != nil {
			t.Fatalf("encode the sync section: %v", err)
		}
		if err := local.Tx(func(tx *db.Tx) error {
			return tx.ConfigPut(relevosync.SectionSettings, body, syncStatusNow)
		}); err != nil {
			t.Fatalf("write the sync section: %v", err)
		}
	}
	if err := relevosync.MarkEnabled(local, tc.enabled, syncStatusNow); err != nil {
		t.Fatalf("MarkEnabled: %v", err)
	}
	if tc.token != "" {
		if err := relevosync.SetToken(local, []byte(tc.token), syncStatusNow); err != nil {
			t.Fatalf("SetToken: %v", err)
		}
	}
	if tc.enabled {
		ok := "false"
		if tc.tickOK {
			ok = "true"
		}
		tick := []byte(`{"at":"2026-10-04T12:00:00Z","ok":` + ok + `}`)
		if err := local.KVPut(relevosync.KeyLastTick, tick); err != nil {
			t.Fatalf("write the tick marker: %v", err)
		}
	}
	if tc.backlog != 0 {
		body := []byte(strconv.FormatInt(tc.backlog, 10))
		if err := local.KVPut(relevosync.KeyBacklog, body); err != nil {
			t.Fatalf("write the backlog marker: %v", err)
		}
	}
	if tc.attention != "" {
		att := []byte(`{"at":"2026-10-04T12:00:00Z","message":"` + tc.attention + `"}`)
		if err := local.KVPut(relevosync.KeyAttention, att); err != nil {
			t.Fatalf("write the attention marker: %v", err)
		}
	}
	if tc.rebuildAt != "" {
		at, err := time.Parse(time.RFC3339, tc.rebuildAt)
		if err != nil {
			t.Fatalf("parse the rebuild stamp: %v", err)
		}
		body, err := json.Marshal(relevosync.Rebuild{At: at, Aside: tc.rebuildAside})
		if err != nil {
			t.Fatalf("encode the rebuild record: %v", err)
		}
		if err := local.KVPut(relevosync.KeyRebuild, body); err != nil {
			t.Fatalf("write the rebuild record: %v", err)
		}
	}
	if len(tc.held) > 0 || len(tc.dropped) > 0 || len(tc.gaps) > 0 {
		body, err := json.Marshal(relevosync.Trouble{Held: tc.held, Dropped: tc.dropped, Gaps: tc.gaps})
		if err != nil {
			t.Fatalf("encode the trouble marker: %v", err)
		}
		if err := local.KVPut(relevosync.KeyTrouble, body); err != nil {
			t.Fatalf("write the trouble marker: %v", err)
		}
	}
}

// directSyncStatus opens a split pair on a fresh state root, seeds it and returns
// its machine-local file.
func directSyncStatus(t *testing.T, tc dbSyncStatusCase) *db.DB {
	t.Helper()
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	d, err := openDBDirect(machineDBPath())
	if err != nil {
		t.Fatalf("openDBDirect: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	seedSyncStatusLocal(t, d.Local(), tc)
	return d.Local()
}

// syncStatusLine is the line a status over local prints.
func syncStatusLine(t *testing.T, local *db.DB) string {
	t.Helper()
	doc, err := dbSyncStatusRead(local, "")
	if err != nil {
		t.Fatalf("dbSyncStatusRead: %v", err)
	}
	return dbSyncStatusLine(doc)
}

// syncStatusJSON is the document a status over local prints, as a reader of it
// decodes it.
func syncStatusJSON(t *testing.T, local *db.DB) dbSyncStatusDoc {
	t.Helper()
	read, err := dbSyncStatusRead(local, "")
	if err != nil {
		t.Fatalf("dbSyncStatusRead: %v", err)
	}
	out, _, err := captureOutput(t, func() error { return printDoc(read) })
	if err != nil {
		t.Fatalf("print the document: %v", err)
	}
	var doc dbSyncStatusDoc
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode the document: %v", err)
	}
	return doc
}

// statusLineWithEveryR4Field is the document behind the ordering cases: a latch,
// a backlog, both exchange times and a held origin, all set at once.
func statusLineWithEveryR4Field() dbSyncStatusDoc {
	return dbSyncStatusDoc{
		Enabled:      true,
		RemoteURL:    syncStatusRemote,
		TokenPresent: true,
		Latched:      true,
		LatchCause:   "the remote refused this machine's sync log",
		Backlog:      relevosync.BacklogThreshold + 1,
		LastExport:   "2026-10-04T12:00:00Z",
		LastImport:   "2026-10-04T12:01:00Z",
		HeldOrigins:  []string{"relevo on this machine is older than zen, which writes schema 5: upgrade this machine to follow it (mark rests at 3)"},
	}
}

// TestStatusLineShowsLatchBacklogTimesAndHeldOrigins pins the document-to-line
// mapping for every field this surface added. The order is part of the contract
// -- the latch is the one state that stops the machine, so it reads first -- and
// the test fails if any field is missing or the order is wrong.
func TestStatusLineShowsLatchBacklogTimesAndHeldOrigins(t *testing.T) {
	line := dbSyncStatusLine(statusLineWithEveryR4Field())
	for _, want := range []string{
		"latched: the remote refused this machine's sync log",
		"backlog: 101",
		"exported: 2026-10-04T12:00:00Z",
		"imported: 2026-10-04T12:01:00Z",
		"held: relevo on this machine is older than zen",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("status line %q is missing %q", line, want)
		}
	}
	at := -1
	for _, marker := range []string{"latched:", "backlog:", "exported:", "imported:", "held:"} {
		i := strings.Index(line, marker)
		if i < 0 {
			t.Fatalf("status line %q has no %q", line, marker)
		}
		if i <= at {
			t.Errorf("%q is out of order in %q", marker, line)
		}
		at = i
	}
}

// TestStatusLineOmitsWhatNeverHappened pins the other half: a machine with no
// latch, no backlog and no recorded exchange renders the plain line, so a reader
// is not shown a field that claims a measurement that never happened.
func TestStatusLineOmitsWhatNeverHappened(t *testing.T) {
	line := dbSyncStatusLine(dbSyncStatusDoc{Enabled: true, RemoteURL: syncStatusRemote})
	for _, word := range []string{"latched", "rebuilt", "backlog", "exported", "imported", "held", "dropped", "gap"} {
		if strings.Contains(line, word) {
			t.Errorf("a machine with nothing recorded rendered %q (has %q)", line, word)
		}
	}
}

// TestStatusNamesTheHeldOrigin pins that an origin a newer schema held is
// reported on the status surface rather than skipped: the hold reaches the local
// trouble marker, and the sentence the importer wrote reaches the line this
// machine prints.
func TestStatusNamesTheHeldOrigin(t *testing.T) {
	tc := dbSyncStatusCase{
		name:      "held",
		enabled:   true,
		tickOK:    true,
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
		held:      []string{"relevo on this machine is older than zen, which writes schema 5: upgrade this machine to follow it (mark rests at 3)"},
	}
	doc := syncStatusJSON(t, directSyncStatus(t, tc))
	if len(doc.HeldOrigins) != 1 {
		t.Fatalf("the hold did not reach the document: %+v", doc)
	}
	if line := dbSyncStatusLine(doc); !strings.Contains(line, "zen") {
		t.Errorf("the status line does not name the held origin: %q", line)
	}
}

// TestStatusLineSanitizesTroubleFragments pins the render-time rule at the
// human sink: a control byte in an import-trouble sentence -- which arrived over
// the shared sync log -- is made inert on the line `db sync status` prints,
// while the benign text around it and the JSON document stay as the marker
// wrote them.
// Mutation: drop the sanitize.Text calls in dbSyncStatusDetails.
func TestStatusLineSanitizesTroubleFragments(t *testing.T) {
	doc := dbSyncStatusDoc{
		Enabled:      true,
		RemoteURL:    syncStatusRemote,
		TokenPresent: true,
		HeldOrigins:  []string{"zen\x1b[2J\x07 wrote schema 5"},
		Dropped:      []string{"dropped a batch from m2\x07: unreadable"},
		Gaps:         []string{"m3\x1b]52;c;Zm9v\x07 is held at 7"},
	}

	line := dbSyncStatusLine(doc)
	for _, r := range []rune{'\x1b', '\x07', '\x0b', '\x0c', '\r'} {
		if strings.ContainsRune(line, r) {
			t.Errorf("the status line still carries %q: %q", r, line)
		}
	}
	// The benign text survives and the replacement rune marks where the control
	// was, so dropping a fragment cannot pass for making it inert.
	for _, want := range []string{"zen", "wrote schema 5", "m2", "is held at 7", "\uFFFD"} {
		if !strings.Contains(line, want) {
			t.Errorf("the status line %q is missing %q", line, want)
		}
	}

	// The JSON path is untouched: the encoder escapes the control byte rather
	// than rewriting the fragment, so a consumer still reads what the marker
	// carried.
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal the status document: %v", err)
	}
	for _, want := range []string{`\u001b`, `\u0007`, `\u001b]52;c;Zm9v\u0007`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the JSON document %s is missing the escaped %q", data, want)
		}
	}
	if strings.Contains(string(data), "\uFFFD") {
		t.Errorf("the JSON document %s was sanitized", data)
	}
}

// TestDBSyncStatusRendersEachState pins, for every state the statusline has a
// token for, the line, the document and the token the same rows give.
func TestDBSyncStatusRendersEachState(t *testing.T) {
	for _, tc := range dbSyncStatusCases {
		t.Run(tc.name, func(t *testing.T) {
			local := directSyncStatus(t, tc)
			doc, err := dbSyncStatusRead(local, "")
			if err != nil {
				t.Fatalf("dbSyncStatusRead: %v", err)
			}
			if got := dbSyncStatusLine(doc); got != tc.wantLine || strings.Contains(got, syncStatusSecret) {
				t.Errorf("line = %q, want the golden %q", got, tc.wantLine)
			}
			out, _, err := captureOutput(t, func() error { return printDoc(doc) })
			if err != nil || string(out) != tc.wantDoc {
				t.Errorf("document = %q, %v, want the golden %q", out, err, tc.wantDoc)
			}
			token, err := relevosync.StatusToken(local)
			if err != nil || token != tc.wantToken {
				t.Errorf("token = %q, %v, want the golden %q", token, err, tc.wantToken)
			}
		})
	}
}

// TestStatusNamesDroppedBatchesAndGaps pins that the two trouble reports besides
// a hold reach the status surface on both shapes: the text line names the
// dropped batch and the gap, and --json carries both arrays. A document that
// dropped either field would leave a reader with a machine that looks caught up
// when a batch and the entries behind a hole are still waiting on them.
func TestStatusNamesDroppedBatchesAndGaps(t *testing.T) {
	tc := dbSyncStatusCase{
		name:      "held, dropped and gapped",
		enabled:   true,
		tickOK:    true,
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
		held:      []string{"relevo on this machine is older than zen, which writes schema 5: upgrade it (mark rests at 3)"},
		dropped:   []string{"dropped entries from m2 up to sequence 4: unreadable body"},
		gaps:      []string{"m3 is held at 6: a batch reaches 9, want 7; the entries in between have not arrived"},
	}
	local := directSyncStatus(t, tc)

	text := syncStatusLine(t, local)
	for _, want := range []string{"held:", "dropped:", "gap:", "unreadable body", "want 7"} {
		if !strings.Contains(text, want) {
			t.Errorf("status line %q is missing %q", text, want)
		}
	}

	doc := syncStatusJSON(t, local)
	if len(doc.HeldOrigins) != 1 || len(doc.Dropped) != 1 || len(doc.Gaps) != 1 {
		t.Errorf("document = %+v, want one held, one dropped and one gap", doc)
	}
}

// TestStatusShowsAJoinInProgress pins that a join the daemon is running appears
// on the status surface with its start time, on both shapes. The join marker is
// machine-local, so status can show one with no worker open.
func TestStatusShowsAJoinInProgress(t *testing.T) {
	tc := dbSyncStatusCase{
		name:      "joining",
		enabled:   true,
		tickOK:    true,
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
	}
	local := directSyncStatus(t, tc)
	if err := relevosync.WriteJoin(local, syncStatusNow); err != nil {
		t.Fatalf("WriteJoin: %v", err)
	}

	text := syncStatusLine(t, local)
	if !strings.Contains(text, "joining since 2026-10-04T12:00:00Z") {
		t.Errorf("status line %q does not show the join in progress", text)
	}

	doc := syncStatusJSON(t, local)
	if !doc.Joining || doc.JoinSince != "2026-10-04T12:00:00Z" {
		t.Errorf("document joining = %t since %q, want the marker's start", doc.Joining, doc.JoinSince)
	}
}

// TestStatusKeyClauseStale pins the stale key clause: a machine whose held
// epoch is below the recorded remote epoch reports the passphrase change and
// names the one command that unblocks it, on the line the command prints.
func TestStatusKeyClauseStale(t *testing.T) {
	got := dbSyncKeyClause("stale")
	if !strings.Contains(got, "the passphrase changed") || !strings.Contains(got, "relevo db sync unlock") {
		t.Fatalf("stale clause = %q, want the passphrase change naming the unlock", got)
	}
	// The document carries the same state under key, so the --json reader
	// sees the stale name and nothing else has to guess.
	line := dbSyncStatusLine(dbSyncStatusDoc{Enabled: true, RemoteURL: syncStatusRemote, Key: "stale"})
	if !strings.Contains(line, "the passphrase changed") {
		t.Fatalf("status line %q does not render the stale clause", line)
	}
}

// TestStatusShowsAFailedJoin pins that a join the daemon failed appears on
// the status surface with its failure time, message and resume hint, on both
// shapes. The failure record beside the marker is what tells a dead join
// from one still running, so the line never says joining since -- and a
// locked key stays locked in the document while the line drops the unlock
// instruction, because unlock needs sync on.
func TestStatusShowsAFailedJoin(t *testing.T) {
	tc := dbSyncStatusCase{
		name:      "failed join",
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
	}
	local := directSyncStatus(t, tc)
	if err := local.KVPut(relevosync.KeyRemoteKDF, []byte("1")); err != nil {
		t.Fatalf("KVPut: %v", err)
	}
	if err := relevosync.WriteJoin(local, syncStatusNow); err != nil {
		t.Fatalf("WriteJoin: %v", err)
	}
	const failure = "sync: the enable did not finish before the daemon restarted"
	if err := relevosync.WriteJoinFailure(local, syncStatusNow, failure); err != nil {
		t.Fatalf("WriteJoinFailure: %v", err)
	}

	text := syncStatusLine(t, local)
	want := "join failed at 2026-10-04T12:00:00Z: " + failure + "; re-run `relevo db sync enable` to resume"
	if !strings.Contains(text, want) {
		t.Errorf("status line %q does not render %q", text, want)
	}
	if strings.Contains(text, "joining since") {
		t.Errorf("status line %q shows a dead join as running", text)
	}
	if strings.Contains(text, "relevo db sync unlock") {
		t.Errorf("status line %q names an unlock that needs sync on", text)
	}
	if !strings.Contains(text, ", key: locked") {
		t.Errorf("status line %q does not keep the locked state", text)
	}

	doc := syncStatusJSON(t, local)
	if doc.JoinFailedAt != "2026-10-04T12:00:00Z" || doc.JoinFailure != failure {
		t.Errorf("document failure = %q %q, want the record's time and message", doc.JoinFailedAt, doc.JoinFailure)
	}
	if doc.Joining || doc.JoinSince != "" {
		t.Errorf("document joining = %t since %q, want a failed join to read as failed", doc.Joining, doc.JoinSince)
	}
	if doc.Key != "locked" {
		t.Errorf("document key = %q, want locked", doc.Key)
	}
}

// TestStatusShowsAFailedJoinWithoutAMarker pins the belt-and-braces shape: a
// failure with no marker beside it renders the same failure, time and resume
// hint. The message carries a control byte, which an enable's own error text
// can hold, to pin the render-time rule at the failure's sink: the line makes
// it inert while the document keeps what the record wrote.
func TestStatusShowsAFailedJoinWithoutAMarker(t *testing.T) {
	tc := dbSyncStatusCase{
		name:      "failed join, no marker",
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
	}
	local := directSyncStatus(t, tc)
	const failure = "sync: enable: import: zen\x1b[2J\x07 held the body"
	if err := relevosync.WriteJoinFailure(local, syncStatusNow, failure); err != nil {
		t.Fatalf("WriteJoinFailure: %v", err)
	}

	text := syncStatusLine(t, local)
	if strings.Contains(text, "joining since") {
		t.Errorf("status line %q shows a dead join as running", text)
	}
	for _, want := range []string{"join failed at 2026-10-04T12:00:00Z", "held the body", "re-run `relevo db sync enable` to resume", "\uFFFD"} {
		if !strings.Contains(text, want) {
			t.Errorf("status line %q is missing %q", text, want)
		}
	}
	for _, r := range []rune{'\x1b', '\x07'} {
		if strings.ContainsRune(text, r) {
			t.Errorf("the status line still carries %q: %q", r, text)
		}
	}

	doc := syncStatusJSON(t, local)
	if doc.JoinFailedAt != "2026-10-04T12:00:00Z" || doc.JoinFailure != failure {
		t.Errorf("document failure = %q %q, want the record untouched", doc.JoinFailedAt, doc.JoinFailure)
	}
}

// TestStatusDropsTheUnlockInstructionForAnOffJoinWithALockedKey pins the key
// clause while a join is what is off: the line keeps `key: locked` but drops
// the unlock instruction, because unlock needs sync on and the resume hint
// beside it says what does instead. The join itself keeps today's wording.
func TestStatusDropsTheUnlockInstructionForAnOffJoinWithALockedKey(t *testing.T) {
	tc := dbSyncStatusCase{
		name:      "off join, locked",
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
	}
	local := directSyncStatus(t, tc)
	if err := local.KVPut(relevosync.KeyRemoteKDF, []byte("1")); err != nil {
		t.Fatalf("KVPut: %v", err)
	}
	if err := relevosync.WriteJoin(local, syncStatusNow); err != nil {
		t.Fatalf("WriteJoin: %v", err)
	}

	text := syncStatusLine(t, local)
	if !strings.Contains(text, "joining since 2026-10-04T12:00:00Z") {
		t.Errorf("status line %q does not show the join in progress", text)
	}
	if !strings.Contains(text, ", key: locked") {
		t.Errorf("status line %q does not keep the locked state", text)
	}
	if strings.Contains(text, "relevo db sync unlock") {
		t.Errorf("status line %q names an unlock that needs sync on", text)
	}
}

// TestStatusKeepsTheUnlockInstructionForAnOnJoinWithALockedKey pins the other
// half: a locked join with sync on is owed history still sending, so the join
// keeps today's wording and the locked clause keeps its instruction.
func TestStatusKeepsTheUnlockInstructionForAnOnJoinWithALockedKey(t *testing.T) {
	tc := dbSyncStatusCase{
		name:      "on join, locked",
		enabled:   true,
		tickOK:    true,
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
	}
	local := directSyncStatus(t, tc)
	if err := local.KVPut(relevosync.KeyRemoteKDF, []byte("1")); err != nil {
		t.Fatalf("KVPut: %v", err)
	}
	if err := relevosync.WriteJoin(local, syncStatusNow); err != nil {
		t.Fatalf("WriteJoin: %v", err)
	}

	text := syncStatusLine(t, local)
	if !strings.Contains(text, "joining since 2026-10-04T12:00:00Z") {
		t.Errorf("status line %q does not show the join in progress", text)
	}
	if !strings.Contains(text, "locked: run relevo db sync unlock") {
		t.Errorf("status line %q does not keep the unlock instruction", text)
	}

	doc := syncStatusJSON(t, local)
	if doc.Key != "locked" || !doc.Joining {
		t.Errorf("document key = %q joining = %t, want locked and joining", doc.Key, doc.Joining)
	}
}
