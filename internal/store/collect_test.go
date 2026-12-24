package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

func TestCheckRoundFile(t *testing.T) {
	t.Parallel()
	hash := strings.Repeat("0f", 32)
	for _, name := range []string{"001-report.md", "001-out/site/index.html", "001-a..b.md"} {
		if err := CheckRoundFile(db.RoundFile{Name: name, Round: 1, Hash: hash}); err != nil {
			t.Errorf("%q is refused: %v", name, err)
		}
	}
	for name, f := range map[string]db.RoundFile{
		"empty":         {Name: "", Round: 1, Hash: hash},
		"above":         {Name: "001-out/../../x", Round: 1, Hash: hash},
		"not clean":     {Name: "001-out//x", Round: 1, Hash: hash},
		"absolute":      {Name: "/001-x", Round: 1, Hash: hash},
		"a zero byte":   {Name: "001-x\x00", Round: 1, Hash: hash},
		"another round": {Name: "002-x", Round: 1, Hash: hash},
		"no round":      {Name: "x", Round: 1, Hash: hash},
		"no hash":       {Name: "001-x", Round: 1},
		"a capital":     {Name: "001-x", Round: 1, Hash: strings.ToUpper(hash)},
		"a path":        {Name: "001-x", Round: 1, Hash: "../" + hash[3:]},
		"no size":       {Name: "001-x", Round: 1, Hash: hash, Bytes: -1},
	} {
		if err := CheckRoundFile(f); err == nil {
			t.Errorf("%s: %q with hash %q is taken", name, f.Name, f.Hash)
		}
	}
}

// TestEveryNameARunnerCanGiveAFileIsTaken walks files with odd names, as a server does,
// and passes what it finds to the check a machine makes of a server's list.
func TestEveryNameARunnerCanGiveAFileIsTaken(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	save(t, s, Binding{Name: "webshop", CWD: t.TempDir(), Round: 2, State: StateActive})
	names := []string{
		"001-builder/shot 12:30.png", `001-builder/a\b.txt`, `001-builder/b\..\c.txt`, "001-builder/C:/x", "001-builder/a\nb",
		"001-builder/b...", "001-notes: 2.md", "01-short.md",
	}
	if runtime.GOOS != "darwin" { // its file system takes only names in UTF-8
		names = append(names, "001-builder/\xff.txt")
	}
	for _, name := range names {
		write(t, filepath.Join(s.OutDir("webshop"), name), name)
	}
	files, err := s.roundFilesOfDir("webshop", 1)
	if err != nil || len(files) != len(names) {
		t.Fatalf("files = %+v, %v, want %d", files, err, len(names))
	}
	for _, f := range files {
		if err := CheckRoundFile(db.RoundFile{Name: f.name, Round: f.round, Hash: strings.Repeat("0f", 32)}); err != nil {
			t.Errorf("a file the walk names is refused: %v", err)
		}
	}
}

func hashOf(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// arrive puts contents in the place where a transfer leaves them.
func arrive(t *testing.T, s *Store, body string) db.RoundFile {
	t.Helper()
	f := db.RoundFile{Round: 1, Hash: hashOf(body), Bytes: int64(len(body)), MTime: time.Unix(1_700_000_000, 0).UTC()}
	p, err := s.Arriving(f.Hash, f.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Write([]byte(body)[p.Offset():]); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	return f
}

func take(s *Store, c CollectedRound) error {
	return s.WithLock(func(tx *Tx) error { return tx.TakeRound(c) })
}

// TestTakeRoundKeepsThisMachinesOwnFiles pins a file that both sides have under one
// name: the same contents are one file, and others are kept beside it.
func TestTakeRoundKeepsThisMachinesOwnFiles(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	b := save(t, s, Binding{Name: "webshop", CWD: t.TempDir(), Round: 2, State: StateActive})
	write(t, s.ReportPath("webshop", 1), "mine")
	write(t, s.DiffPath("webshop", 1), "same")
	id, err := s.RecordID(b.Name)
	if err != nil {
		t.Fatal(err)
	}
	report, diff, log := arrive(t, s, "theirs"), arrive(t, s, "same"), arrive(t, s, "log")
	report.Name, diff.Name, log.Name = "001-report.md", "001-diff.patch", "001-builder.log"
	c := CollectedRound{
		RecordID: id, Round: 1, Manifest: []byte(`{"round":1}`),
		Files: []db.RoundFile{report, diff, log},
		Row:   &db.Round{Number: 1, Outcome: db.OutcomeReported},
	}
	for range 2 {
		if err := take(s, c); err != nil {
			t.Fatalf("TakeRound: %v", err)
		}
		files, err := s.SavedFiles(id)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, f := range files {
			got[f.Name] = f.Hash
		}
		want := map[string]string{
			"001-report.md": hashOf("mine"), "001-server-report.md": hashOf("theirs"), "001-diff.patch": hashOf("same"),
			"001-builder.log": hashOf("log"), "001-server-round.json": hashOf(`{"round":1}`),
		}
		if len(got) != len(want) {
			t.Errorf("files = %v, want %d of them", got, len(want))
		}
		for name, hash := range want {
			if got[name] != hash {
				t.Errorf("%s = %s, want %s", name, got[name], hash)
			}
		}
	}
	for _, body := range []string{"mine", "theirs", "log"} {
		if ok, err := s.HasSaved(hashOf(body)); err != nil || !ok {
			t.Errorf("%q is not saved: %v, %v", body, ok, err)
		}
	}
}

// TestACollectedRoundIsToldOnce: the files of it that this machine had not saved yet and
// those that came from the server are one piece of news, and the same once more is none.
func TestACollectedRoundIsToldOnce(t *testing.T) {
	s, b := sentRound(t)
	b.Round = 2
	save(t, s, b)
	write(t, s.ReportPath("webshop", 1), "mine")
	id, err := s.RecordID("webshop")
	if err != nil {
		t.Fatal(err)
	}
	log := arrive(t, s, "log")
	log.Name = "001-builder.log"
	for range 2 {
		if err := take(s, CollectedRound{RecordID: id, Round: 1, Manifest: []byte(`{"round":1}`), Files: []db.RoundFile{log}}); err != nil {
			t.Fatalf("TakeRound: %v", err)
		}
		wantToldRounds(t, s, "the collection", "started", "finished", "later")
	}
}

// TestTakeRoundSavesAllOrNothing pins a round of which one file has not arrived whole, a
// name that leads out, and a round this machine still writes.
func TestTakeRoundSavesAllOrNothing(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	save(t, s, Binding{Name: "webshop", CWD: t.TempDir(), Round: 2, State: StateActive})
	id, err := s.RecordID("webshop")
	if err != nil {
		t.Fatal(err)
	}
	whole, half := arrive(t, s, "whole"), arrive(t, s, "half")
	whole.Name, half.Name = "001-report.md", "001-builder.log"
	half.Hash, half.Bytes = hashOf("half of it"), 10
	c := CollectedRound{RecordID: id, Round: 1, Manifest: []byte("{}"), Files: []db.RoundFile{whole, half}}
	if err := take(s, c); err == nil || !strings.Contains(err.Error(), "0 of 10 bytes") {
		t.Errorf("TakeRound without a whole file = %v, want it told", err)
	}
	c.Files = []db.RoundFile{{Name: "../x", Round: 1, Hash: whole.Hash}}
	if err := take(s, c); err == nil {
		t.Error("TakeRound took a name that leads out")
	}
	c.Files, c.Round = nil, 2
	if err := take(s, c); !errors.Is(err, ErrRoundNotSettled) {
		t.Errorf("TakeRound of an open round = %v, want ErrRoundNotSettled", err)
	}
	if files, err := s.SavedFiles(id); err != nil || len(files) != 0 {
		t.Errorf("files = %+v, %v, want none", files, err)
	}
	c.RecordID = "01NOBODY"
	if err := take(s, c); !errors.Is(err, ErrNotFound) {
		t.Errorf("TakeRound of nobody's = %v, want ErrNotFound", err)
	}
}

// TestTakeRoundAddsToABindingThatIsGone pins a round of a binding that left the live
// list: it is found by its record id, and a later binding of the name gets nothing.
func TestTakeRoundAddsToABindingThatIsGone(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	save(t, s, Binding{Name: "webshop", CWD: t.TempDir(), Round: 2, State: StateDone, Builder: Endpoint{Server: "zen"}})
	old, err := s.RecordID("webshop")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("webshop"); err != nil {
		t.Fatal(err)
	}
	save(t, s, Binding{Name: "webshop", CWD: t.TempDir(), Round: 2, State: StateActive})
	f := arrive(t, s, "late")
	f.Name = "001-report.md"
	if err := take(s, CollectedRound{RecordID: old, Round: 1, Manifest: []byte("{}"), Files: []db.RoundFile{f}, Row: &db.Round{Outcome: db.OutcomeReported}}); err != nil {
		t.Fatal(err)
	}
	files, err := s.SavedFiles(old)
	if err != nil || !slices.ContainsFunc(files, func(got db.RoundFile) bool { return got.Name == f.Name && got.Hash == f.Hash }) {
		t.Errorf("files of the old binding = %+v, %v, want the report", files, err)
	}
	d, err := s.DB()
	if err != nil {
		t.Fatal(err)
	}
	if rounds, err := d.Rounds(old); err != nil || len(rounds) != 1 || rounds[0].Number != 1 || rounds[0].Outcome != db.OutcomeReported {
		t.Errorf("rounds of the old binding = %+v, %v, want round 1 as the server had it", rounds, err)
	}
	now, err := s.RecordID("webshop")
	if err != nil {
		t.Fatal(err)
	}
	if files, err := s.SavedFiles(now); err != nil || len(files) != 0 {
		t.Errorf("files of the new binding = %+v, %v, want none", files, err)
	}
	if servers, err := s.CollectServers(); err != nil || !slices.Equal(servers, []string{"zen"}) {
		t.Errorf("CollectServers = %v, %v, want zen, though its binding is gone", servers, err)
	}
}

// TestTakeRoundGivesItsLogToABindingMadeToCollectIt takes rounds out of their order, and one
// again after the server had more of it. A binding that is here for more keeps its own log
// and round.
func TestTakeRoundGivesItsLogToABindingMadeToCollectIt(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	given := KeptID("01GIVEN", testDB(t, s).Machine())
	if err := s.WithLock(func(tx *Tx) error {
		return tx.SaveRemoved(Binding{
			RecordID: given, Name: "api", CWD: t.TempDir(), State: StateDone, Round: 1,
			Builder: Endpoint{Mode: ModeRemote, Server: "zen"}, Link: &RemoteLink{ID: "01GIVEN"},
		}, "zen")
	}); err != nil {
		t.Fatal(err)
	}
	save(t, s, Binding{Name: "webshop", CWD: t.TempDir(), Round: 4, State: StateActive, Link: &RemoteLink{ID: "01THEIRS"}})
	own, err := s.RecordID("webshop")
	if err != nil {
		t.Fatal(err)
	}
	said := func(round int, kinds ...Kind) (out []json.RawMessage) {
		for _, k := range kinds {
			out = append(out, fmt.Appendf(nil, `{"ts":"2026-01-02T03:04:05Z","round":%d,"direction":"to_planner","kind":%q,"confirmed":false}`, round, k))
		}
		return out
	}
	for _, c := range []CollectedRound{
		{Round: 3, Events: said(3, KindPrompt, KindReport)},
		{Round: 2, Events: said(2, KindPrompt)},
		{Round: 2, Events: said(2, KindPrompt)},
		{Round: 2, Events: said(2, KindPrompt, KindReport)},
	} {
		c.Manifest = []byte("{}")
		for _, c.RecordID = range []string{given, own} {
			if err := take(s, c); err != nil {
				t.Fatalf("TakeRound of round %d of %s: %v", c.Round, c.RecordID, err)
			}
		}
	}
	broken := CollectedRound{RecordID: given, Round: 4, Manifest: []byte("{}"), Events: []json.RawMessage{[]byte(`"rain"`)}}
	if err := take(s, broken); err == nil {
		t.Error("TakeRound took an entry that is none")
	}
	for id, want := range map[string]struct {
		round int
		log   string
	}{given: {3, "1:3 prompt true, 2:3 report true, 3:2 prompt true, 4:2 report true"}, own: {4, ""}} {
		held, err := s.Copy(id)
		if err != nil {
			t.Fatal(err)
		}
		log, err := s.ArchivedLog(id)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range log {
			got = append(got, fmt.Sprintf("%d:%d %s %v", e.Seq, e.Round, e.Kind, e.Confirmed))
		}
		if held.Binding.Round != want.round || strings.Join(got, ", ") != want.log {
			t.Errorf("%s is on round %d with the log %v, want round %d and %s", id, held.Binding.Round, got, want.round, want.log)
		}
	}
	if _, err := s.RecordID("api"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the binding is on the live list: %v", err)
	}
}

// TestADamagedFileIsTakenAgain pins that a saved file that cannot be read counts as
// absent, and that the copy that comes for it takes its place.
func TestADamagedFileIsTakenAgain(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	save(t, s, Binding{Name: "webshop", CWD: t.TempDir(), Round: 2, State: StateActive})
	if err := s.WithLock(func(tx *Tx) error {
		return tx.PutRoundFile("webshop", 1, s.ReportPath("webshop", 1), []byte("the report"))
	}); err != nil {
		t.Fatal(err)
	}
	hash := hashOf("the report")
	if ok, err := s.HasSaved(hash); err != nil || !ok {
		t.Fatalf("HasSaved = %v, %v, want it here", ok, err)
	}
	if ok, err := s.HasSaved(hashOf("another")); err != nil || ok {
		t.Errorf("HasSaved of nothing = %v, %v, want false", ok, err)
	}
	var stored string
	if err := filepath.WalkDir(db.FilesDir(filepath.Join(s.Root(), ".stores")), func(path string, _ os.DirEntry, err error) error {
		if strings.HasPrefix(filepath.Base(path), hash) {
			stored = path
		}
		return err
	}); err != nil || stored == "" {
		t.Fatalf("the saved file: %q, %v", stored, err)
	}
	if err := os.WriteFile(stored, []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.HasSaved(hash); err != nil || ok {
		t.Errorf("HasSaved of a damaged file = %v, %v, want false, so that it is fetched again", ok, err)
	}
	id, err := s.RecordID("webshop")
	if err != nil {
		t.Fatal(err)
	}
	f := arrive(t, s, "the report")
	f.Name = "001-report.md"
	if err := take(s, CollectedRound{RecordID: id, Round: 1, Manifest: []byte("{}"), Files: []db.RoundFile{f}}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.HasSaved(hash); err != nil || !ok {
		t.Errorf("HasSaved after the file came again = %v, %v, want the good copy in the damaged one's place", ok, err)
	}
}

// TestACollectProblemKeepsWhenItBegan pins what `relevo status` shows: since when, until
// another round is the one that fails, and nothing once it is over.
func TestACollectProblemKeepsWhenItBegan(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	if got, err := s.CollectProblems(); err != nil || len(got) != 0 {
		t.Fatalf("CollectProblems of a new store = %+v, %v", got, err)
	}
	at := time.Unix(1_700_000_000, 0).UTC()
	set := func(round int, reason string, since time.Time) {
		t.Helper()
		if err := s.SetCollectProblem("zen", &CollectProblem{Binding: "webshop", Round: round, Reason: reason, Since: since}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(want ...CollectProblem) {
		t.Helper()
		if got, err := s.CollectProblems(); err != nil || !slices.Equal(got, want) {
			t.Errorf("CollectProblems = %+v, %v, want %+v", got, err, want)
		}
	}
	set(1, "disk full", at)
	set(1, "disk full", at.Add(time.Hour))
	want(CollectProblem{"zen", "webshop", 1, "disk full", at, false})
	set(1, "no route", at.Add(2*time.Hour))
	want(CollectProblem{"zen", "webshop", 1, "no route", at, false})
	set(2, "no route", at.Add(3*time.Hour))
	want(CollectProblem{"zen", "webshop", 2, "no route", at.Add(3 * time.Hour), false})
	for range 2 {
		if err := s.SetCollectProblem("zen", nil); err != nil {
			t.Fatal(err)
		}
		want()
	}
	// The round that has not settled keeps its time beside whatever else goes wrong.
	for i, since := range []time.Time{at, at.Add(time.Hour)} {
		if err := s.SetCollectUnsettled("zen", &CollectProblem{Binding: "webshop", Round: 3, Reason: "still written", Since: since}); err != nil {
			t.Fatal(err)
		}
		set(4+i, "disk full", since)
		want(CollectProblem{"zen", "webshop", 4 + i, "disk full", since, false}, CollectProblem{"zen", "webshop", 3, "still written", at, true})
	}
	if err := s.SetCollectProblem("zen", nil); err != nil {
		t.Fatal(err)
	}
	want(CollectProblem{"zen", "webshop", 3, "still written", at, true})
	if err := s.SetCollectUnsettled("zen", nil); err != nil {
		t.Fatal(err)
	}
	want()
}

// TestAFullDiskLeavesNothingHalfSaved stands a file where the files folder has to be, so
// that nothing can be written there.
func TestAFullDiskLeavesNothingHalfSaved(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	save(t, s, Binding{Name: "webshop", CWD: t.TempDir(), Round: 2, State: StateActive})
	d, err := s.DB()
	if err != nil {
		t.Fatal(err)
	}
	dir := db.FilesDir(d.Dir())
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Clean(dir), "")
	if _, err := s.Arriving(hashOf("x"), 1); err == nil {
		t.Error("Arriving = nil error on a disk that takes nothing")
	}
}
