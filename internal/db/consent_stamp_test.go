package db

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/hlc"
)

const consentURL = "https://github.com/o/r"

// openConsentDB is one installation's handle on the stores at path.
func openConsentDB(t *testing.T, path, origin string) *DB {
	t.Helper()
	d, err := Open(path, Options{Machine: origin})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func stampedKeys(t *testing.T, d *DB) map[string]hlc.Stamp {
	t.Helper()
	rows, err := d.sqlDB.Query(`SELECT key, stamp FROM config_write_stamp`)
	if err != nil {
		t.Fatalf("read the stamps: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]hlc.Stamp{}
	for rows.Next() {
		var key, text string
		if err := rows.Scan(&key, &text); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if out[key], err = hlc.ParseStamp(text); err != nil {
			t.Fatalf("ParseStamp(%q): %v", text, err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// TestARepositoryAnswerIsStamped pins what a person's answer about a repository
// leaves beside it: a stamp under the remote's URL, later at each change, and a
// clear is a change. A checkout with no remote has no name another machine could
// use, so it leaves none.
func TestARepositoryAnswerIsStamped(t *testing.T) {
	t.Parallel()
	d := openConsentDB(t, filepath.Join(t.TempDir(), "stores"), "01HQ0000000000000000000000")

	for _, ref := range []Repo{{CommonDir: ptr("/other/.git")}, {CommonDir: ptr("/third/.git"), OriginURL: ptr("")}} {
		if _, err := d.SetRepoConsent(ref, ConsentYes, consentNow()); err != nil {
			t.Fatalf("SetRepoConsent(%+v): %v", ref, err)
		}
	}
	if got := stampedKeys(t, d); len(got) != 0 {
		t.Errorf("stamps = %v after answers with no remote, want none", got)
	}

	var last hlc.Stamp
	for _, answer := range []Consent{ConsentYes, ConsentNo, ConsentUnset} {
		if _, err := d.SetRepoConsent(Repo{OriginURL: ptr(consentURL)}, answer, consentNow()); err != nil {
			t.Fatalf("SetRepoConsent(%q): %v", answer, err)
		}
		got := stampedKeys(t, d)
		if len(got) != 1 || got["consent/"+consentURL] <= last {
			t.Fatalf("stamps = %v after %q, want one under the URL later than %d", got, answer, last)
		}
		last = got["consent/"+consentURL]
	}
}

// TestARefusedAnswerIsUnstamped pins the order of the two writes: an answer that did
// not land leaves no stamp saying this machine last wrote it.
func TestARefusedAnswerIsUnstamped(t *testing.T) {
	t.Parallel()
	d := openConsentDB(t, filepath.Join(t.TempDir(), "stores"), "01HQ0000000000000000000000")
	if _, err := d.SetRepoConsent(Repo{OriginURL: ptr(consentURL)}, Consent("maybe"), consentNow()); err == nil {
		t.Fatal("SetRepoConsent stored an answer no reader understands")
	}
	if got := stampedKeys(t, d); len(got) != 0 {
		t.Errorf("stamps = %v, want none for a refused answer", got)
	}
}

// TestAnAnswerAndItsStampAreOneWrite pins that an answer whose stamp cannot be
// written is not kept, whether the repository's row is new or already answered: an
// answer without its stamp could lose to an older one from another machine.
func TestAnAnswerAndItsStampAreOneWrite(t *testing.T) {
	t.Parallel()
	d := openConsentDB(t, filepath.Join(t.TempDir(), "stores"), "01HQ0000000000000000000000")
	answered, unseen := Repo{OriginURL: ptr(consentURL)}, Repo{OriginURL: ptr(consentURL + "2")}
	if _, err := d.SetRepoConsent(answered, ConsentYes, consentNow()); err != nil {
		t.Fatalf("SetRepoConsent: %v", err)
	}
	if _, err := d.sqlDB.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON config_write_stamp BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatalf("add the trigger: %v", err)
	}

	for _, tc := range []struct {
		ref  Repo
		want Consent
	}{{answered, ConsentYes}, {unseen, ConsentUnset}} {
		if _, err := d.SetRepoConsent(tc.ref, ConsentNo, consentNow()); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("SetRepoConsent(%s) = %v, want the refused stamp", *tc.ref.OriginURL, err)
		}
		if got, err := d.RepoConsent(tc.ref); err != nil || got != tc.want {
			t.Errorf("RepoConsent(%s) = %q, %v after an answer with no stamp, want %q", *tc.ref.OriginURL, got, err, tc.want)
		}
	}
}

// TestASessionsAnswerIsUnstamped pins that a session's answer, its clear and what it
// was told stay this machine's: none of them records a stamp.
func TestASessionsAnswerIsUnstamped(t *testing.T) {
	t.Parallel()
	d := openConsentDB(t, filepath.Join(t.TempDir(), "stores"), "01HQ0000000000000000000000")
	if err := d.SetSessionConsent("claude", "s1", ConsentNo, consentNow()); err != nil {
		t.Fatalf("SetSessionConsent: %v", err)
	}
	if err := d.SetSessionTold("claude", "s1", "ask", consentNow()); err != nil {
		t.Fatalf("SetSessionTold: %v", err)
	}
	if err := d.ClearSessionConsent("claude", "s1"); err != nil {
		t.Fatalf("ClearSessionConsent: %v", err)
	}
	if got := stampedKeys(t, d); len(got) != 0 {
		t.Errorf("stamps = %v, want none", got)
	}
}

// TestAPeerRowDoesNotAnswerForThisMachine pins whose answer a read returns when the
// file holds two installations' rows for one URL: a person's decision must not be
// answerable from what another installation decided.
func TestAPeerRowDoesNotAnswerForThisMachine(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "stores")
	ref := Repo{OriginURL: ptr(consentURL)}
	own := openConsentDB(t, path, "01HQ0000000000000000000000")
	peer := openConsentDB(t, path, "01HQPEER000000000000000000")
	if _, err := peer.SetRepoConsent(ref, ConsentYes, consentNow()); err != nil {
		t.Fatalf("the peer's SetRepoConsent: %v", err)
	}

	if got, err := own.RepoConsent(ref); err != nil || got != ConsentUnset {
		t.Errorf("RepoConsent = %q, %v before this machine answered, want unset", got, err)
	}
	if _, err := own.SetRepoConsent(ref, ConsentNo, consentNow()); err != nil {
		t.Fatalf("SetRepoConsent: %v", err)
	}
	if got, err := own.RepoConsent(ref); err != nil || got != ConsentNo {
		t.Errorf("RepoConsent = %q, %v, want this machine's own no", got, err)
	}
	if got, err := peer.RepoConsent(ref); err != nil || got != ConsentYes {
		t.Errorf("the peer's RepoConsent = %q, %v, want its yes left alone", got, err)
	}
}
