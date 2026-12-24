package db

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// answerStamps is the stamp of every project that has one, by its label.
func answerStamps(t *testing.T, d *DB) map[string]hlc.Stamp {
	t.Helper()
	rows, err := d.sqlDB.Query(`SELECT label, stamp FROM project WHERE stamp <> 0`)
	if err != nil {
		t.Fatalf("read the stamps: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]hlc.Stamp{}
	for rows.Next() {
		var label string
		var stamp int64
		if err := rows.Scan(&label, &stamp); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out[label] = hlc.Stamp(stamp)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// TestARepositoryAnswerIsStamped pins what a person's answer about a repository
// leaves in its project's row: a stamp, later at each change, and a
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
	if got := answerStamps(t, d); len(got) != 0 {
		t.Errorf("stamps = %v after answers with no remote, want none", got)
	}

	var last hlc.Stamp
	for _, answer := range []Consent{ConsentYes, ConsentNo, ConsentUnset} {
		if _, err := d.SetRepoConsent(Repo{OriginURL: ptr(consentURL)}, answer, consentNow()); err != nil {
			t.Fatalf("SetRepoConsent(%q): %v", answer, err)
		}
		got := answerStamps(t, d)
		if len(got) != 1 || got["o/r"] <= last {
			t.Fatalf("stamps = %v after %q, want the project's later than %d", got, answer, last)
		}
		last = got["o/r"]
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
	if got := answerStamps(t, d); len(got) != 0 {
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
	if _, err := d.sqlDB.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON store_meta WHEN NEW.key = 'clock' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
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
	if got := answerStamps(t, d); len(got) != 0 {
		t.Errorf("stamps = %v, want none", got)
	}
}

// TestARepositorysAnswerIsOne pins whose answer a read returns: a repository with a
// remote is one project on every machine, so the last answer of a person holds for all of
// them. One that only exists here is answered here alone.
func TestARepositorysAnswerIsOne(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "stores")
	here := openConsentDB(t, path, "01HQ0000000000000000000000")
	peer := openConsentDB(t, path, "01HQPEER000000000000000000")
	for _, step := range []struct {
		by     *DB
		answer Consent
	}{{peer, ConsentYes}, {here, ConsentNo}} {
		if _, err := step.by.SetRepoConsent(Repo{OriginURL: ptr(consentURL)}, step.answer, consentNow()); err != nil {
			t.Fatalf("SetRepoConsent: %v", err)
		}
		for _, d := range []*DB{here, peer} {
			if got, err := d.RepoConsent(Repo{OriginURL: ptr(consentURL)}); err != nil || got != step.answer {
				t.Errorf("machine %s reads %q, %v, want %q", d.Machine(), got, err, step.answer)
			}
		}
	}
}

// TestAnAnswerNamesItsMachine pins which machine an answer's stamp is compared with: the
// one it was given on, not the one that first saw the repository.
func TestAnAnswerNamesItsMachine(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "stores")
	first := openConsentDB(t, path, "01HQ0000000000000000000000")
	seeProject(t, first, consentURL, "/repo/.git")
	second := openConsentDB(t, path, "01HQPEER000000000000000000")
	// The directory alone names the project too.
	if _, err := second.SetRepoConsent(Repo{CommonDir: ptr("/repo/.git")}, ConsentYes, consentNow()); err != nil {
		t.Fatalf("SetRepoConsent: %v", err)
	}
	got := queryStrings(t, first, `SELECT machine || ' ' || consent || ' ' || (stamp > 0) FROM project`)
	if len(got) != 1 || got[0] != "01HQPEER000000000000000000 yes 1" {
		t.Errorf("project = %q, want the answering machine with a stamp", got)
	}
}

// TestAnAnswerTakenBackIsNotBroughtBack pins what a project that moves to another brings:
// its answer and stamp, unless the person took an answer of the other back since.
func TestAnAnswerTakenBackIsNotBroughtBack(t *testing.T) {
	t.Parallel()
	const oldURL, newURL = "https://github.com/o/old", "https://github.com/o/new"
	for _, tc := range []struct {
		name  string
		order []string
		want  Consent
	}{
		{"the moving answer is older", []string{oldURL, newURL}, ConsentUnset},
		{"the moving answer is newer", []string{newURL, oldURL}, ConsentYes},
	} {
		d := openTestDB(t)
		for _, url := range tc.order {
			answer := ConsentYes
			if url == newURL {
				answer = ConsentUnset
			}
			if _, err := d.SetRepoConsent(Repo{OriginURL: ptr(url)}, answer, consentNow()); err != nil {
				t.Fatalf("SetRepoConsent: %v", err)
			}
		}
		before := answerStamps(t, d)
		if _, err := d.ProjectRename(ProjectRenameParams{FromURL: oldURL, ToURL: newURL}); err != nil {
			t.Fatalf("ProjectRename: %v", err)
		}
		if got, err := d.RepoConsent(Repo{OriginURL: ptr(newURL)}); err != nil || got != tc.want {
			t.Errorf("%s: the answer is %q, %v, want %q", tc.name, got, err, tc.want)
		}
		if got := answerStamps(t, d)["o/new"]; got != max(before["o/old"], before["o/new"]) {
			t.Errorf("%s: the stamp is %d, want the later of %v", tc.name, got, before)
		}
	}
}

// TestAnAnswerWithoutARemoteMovesByItsTime pins the same for an answer that has no stamp:
// the time it was given is all there is to say whether it came before or after. An answer
// the other still has stays.
func TestAnAnswerWithoutARemoteMovesByItsTime(t *testing.T) {
	t.Parallel()
	const dir = "/repo/.git"
	for _, tc := range []struct {
		name  string
		other []Consent
		after time.Duration
		want  Consent
	}{
		{"given after the other was taken back", []Consent{ConsentYes, ConsentUnset}, time.Hour, ConsentNo},
		{"given before the other was taken back", []Consent{ConsentYes, ConsentUnset}, -time.Hour, ConsentUnset},
		{"the other never had one", nil, -time.Hour, ConsentNo},
		{"the other has one", []Consent{ConsentYes}, time.Hour, ConsentYes},
	} {
		d := openTestDB(t)
		for _, answer := range tc.other {
			if _, err := d.SetRepoConsent(Repo{OriginURL: ptr(consentURL)}, answer, time.Now()); err != nil {
				t.Fatalf("SetRepoConsent: %v", err)
			}
		}
		if _, err := d.SetRepoConsent(Repo{CommonDir: ptr(dir)}, ConsentNo, time.Now().Add(tc.after)); err != nil {
			t.Fatalf("SetRepoConsent: %v", err)
		}
		seeProject(t, d, consentURL, dir)
		if got, err := d.RepoConsent(Repo{OriginURL: ptr(consentURL)}); err != nil || got != tc.want {
			t.Errorf("%s: the answer is %q, %v, want %q", tc.name, got, err, tc.want)
		}
	}
}

// TestAnAnswerWithoutARemoteIsStampedWithItsTime pins the stamp that such an answer gets
// with the first remote: of the time it was given, so that one given since on another
// machine wins over it. This also holds where the project of the remote has the later stamp
// of nothing, of an answer that was taken back before.
func TestAnAnswerWithoutARemoteIsStampedWithItsTime(t *testing.T) {
	t.Parallel()
	const dir = "/repo/.git"
	ago := func(d time.Duration) time.Time { return time.Now().Add(-d).Truncate(time.Millisecond) }
	for _, takenBack := range []bool{false, true} {
		d := openConsentDB(t, filepath.Join(t.TempDir(), "stores"), "01HQ0000000000000000000000")
		given, since := ago(48*time.Hour), hlc.At(ago(24*time.Hour))
		if takenBack {
			id := seeProject(t, d, consentURL, "")
			if _, err := d.sqlDB.Exec(`UPDATE project SET stamp = ?, machine = '01PEER' WHERE id = ?`, int64(hlc.At(ago(72*time.Hour))), id); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := d.SetRepoConsent(Repo{CommonDir: ptr(dir)}, ConsentNo, given); err != nil {
			t.Fatalf("SetRepoConsent: %v", err)
		}
		id := seeProject(t, d, consentURL, dir)
		got := answerStamps(t, d)["o/r"]
		if !got.Time().Equal(given) || got >= since {
			t.Errorf("taken back before: %v: the stamp is of %v, want %v, before one of %v", takenBack, got.Time(), given, since.Time())
		}
		if row := queryStrings(t, d, `SELECT consent || ' ' || machine FROM project WHERE id = '`+id+`'`); len(row) != 1 || row[0] != "no "+d.Machine() {
			t.Errorf("taken back before: %v: the project has %q, want this machine's answer", takenBack, row)
		}
	}
}

// TestTheClockIsPastTheStampOfAnAnswer: the stamp of a time is not one the clock gave out,
// so the clock must learn of it.
func TestTheClockIsPastTheStampOfAnAnswer(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ahead := time.Now().Add(time.Hour)
	if _, err := d.SetRepoConsent(Repo{CommonDir: ptr("/repo/.git")}, ConsentNo, ahead); err != nil {
		t.Fatalf("SetRepoConsent: %v", err)
	}
	seeProject(t, d, consentURL, "/repo/.git")
	first := answerStamps(t, d)["o/r"]
	if _, err := d.SetRepoConsent(Repo{OriginURL: ptr(consentURL)}, ConsentYes, time.Now()); err != nil {
		t.Fatalf("SetRepoConsent: %v", err)
	}
	if next := answerStamps(t, d)["o/r"]; next <= first {
		t.Errorf("the next answer has the stamp %d, want one after %d", next, first)
	}
}

// TestAnAnswerOfAnUnknownTimeGetsNoStamp: nothing says whether another one is newer.
func TestAnAnswerOfAnUnknownTimeGetsNoStamp(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	id := seeProject(t, d, consentURL, "")
	if _, err := d.sqlDB.Exec(`UPDATE project SET consent = 'yes' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	seeProject(t, d, "", "/repo/.git")
	if got := seeProject(t, d, consentURL, "/repo/.git"); got != id {
		t.Fatalf("the directory is in %s, want %s", got, id)
	}
	if got := answerStamps(t, d); len(got) != 0 {
		t.Errorf("stamps = %v, want none", got)
	}
}
