package synclog

import (
	"encoding/json"
	"strings"
	"testing"
)

// retiringDoc is a transactional doc that no longer answers for keys under old/.
type retiringDoc struct{ *txDoc }

func (retiringDoc) KeyRetired(key string) bool { return strings.HasPrefix(key, "old/") }

// TestRetiredKeyIsSkippedOnArrival pins that an unlocked reader takes a retired
// key's entry as handled without the document or its applied state seeing it, and
// still applies the entry beside it.
func TestRetiredKeyIsSkippedOnArrival(t *testing.T) {
	t.Parallel()
	doc := retiringDoc{newTxDoc("config")}
	doc.refuses["old/a"] = true
	log := NewMemTransport("m1")
	signedDoc(t, log, doc, "m1", "old/a", 5, `{"a":1}`, keyA)
	signedDoc(t, log, doc, "m1", "old/a", 6, "", keyA)
	signedDoc(t, log, doc, "m1", "policy", 7, `{"b":1}`, keyA)
	m2, path := peerFile(t, "m2")

	res, err := docImporter(m2, log, keyA, doc).Import()
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if got, want := strings.Join(doc.revisions, "|"), `sync:m1 policy={"b":1}`; got != want {
		t.Errorf("revisions = %q, want %q", got, want)
	}
	if len(res.Stalled)+len(res.Dropped) != 0 || markOf(t, m2, "m1") != 3 {
		t.Errorf("result %+v, mark %d: want the origin followed to 3", res, markOf(t, m2, "m1"))
	}
	if got := exportBack(t, m2, path, doc); got != "" {
		t.Errorf("export after the import sent %q, want nothing", got)
	}
}

// TestLockedReaderDoesNotParkARetiredKey pins that a reader with no key drops the
// entry rather than holding it for a key it will not need.
func TestLockedReaderDoesNotParkARetiredKey(t *testing.T) {
	t.Parallel()
	doc := retiringDoc{newTxDoc("config")}
	log := NewMemTransport("m1")
	signedDoc(t, log, doc, "m1", "old/a", 5, `{"a":1}`, keyA)
	signedDoc(t, log, doc, "m1", "policy", 6, `{"b":1}`, keyA)
	m2, _ := peerFile(t, "m2")

	if _, err := docImporter(m2, log, nil, doc).Import(); err != nil {
		t.Fatalf("locked import: %v", err)
	}
	if got := pendingCount(t, m2); got != 1 {
		t.Errorf("pending = %d, want the policy entry alone", got)
	}
	if got := markOf(t, m2, "m1"); got != 2 {
		t.Errorf("mark = %d, want 2", got)
	}
}

// TestDrainClearsAParkedRetiredKey pins that an entry parked by a reader that knew
// the key leaves the queue without reaching the document.
func TestDrainClearsAParkedRetiredKey(t *testing.T) {
	t.Parallel()
	knew := newTxDoc("config")
	log := NewMemTransport("m1")
	signedDoc(t, log, knew, "m1", "old/a", 5, `{"a":1}`, keyA)
	m2, _ := peerFile(t, "m2")
	if _, err := docImporter(m2, log, nil, knew).Import(); err != nil {
		t.Fatalf("locked import: %v", err)
	}
	if got := pendingCount(t, m2); got != 1 {
		t.Fatalf("pending = %d, want the entry parked", got)
	}

	doc := retiringDoc{newTxDoc("config")}
	if _, err := docImporter(m2, log, keyA, doc).DrainPending(); err != nil {
		t.Fatalf("DrainPending: %v", err)
	}
	if len(doc.revisions) != 0 {
		t.Errorf("revisions = %v, want none", doc.revisions)
	}
	if got := pendingCount(t, m2); got != 0 {
		t.Errorf("pending = %d, want none", got)
	}
}

// TestRetiredKeyIsNotExportedAsADelete pins that a key in the export state the
// document has retired sends nothing, while one it merely lost sends its delete.
func TestRetiredKeyIsNotExportedAsADelete(t *testing.T) {
	t.Parallel()
	knew := newTxDoc("config")
	knew.items["old/a"] = json.RawMessage(`{"a":1}`)
	knew.items["policy"] = json.RawMessage(`{"b":1}`)
	d, path := exporterFile(t, "m1")
	sent := func(doc SharedDoc) string {
		t.Helper()
		r := &recording{MemTransport: NewMemTransport("m1")}
		e := exporter(d, r)
		e.SetKey(keyA)
		e.UseDocs(doc)
		dirty(t, path)
		if _, err := e.Export(); err != nil {
			t.Fatalf("export: %v", err)
		}
		var out []string
		for _, entry := range r.appended() {
			parsed, err := parseDocEntry(func(string) (SharedDoc, error) { return doc, nil }, entry)
			if err != nil {
				t.Fatalf("parse %s: %v", entry.PK, err)
			}
			out = append(out, parsed.Key+"="+string(parsed.Value))
		}
		return strings.Join(out, "|")
	}

	if got, want := sent(knew), `old/a={"a":1}|policy={"b":1}`; got != want {
		t.Fatalf("first export = %q, want %q", got, want)
	}
	if got, want := sent(retiringDoc{newTxDoc("config")}), `policy=null`; got != want {
		t.Errorf("export after retiring = %q, want %q", got, want)
	}
}
