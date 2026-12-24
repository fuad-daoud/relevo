package convert

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
)

// Two records can have one name, from before and after rows named a machine, and can have
// been written in one millisecond, which two texts can name. The folder is of the one that
// stays live, and of the one made last when none does.
func TestAFolderIsOfTheOneThatHasTheName(t *testing.T) {
	const sameTime = "2026-10-01T09:00:00"
	archived := func(created string) fields { return fields{"archived_at": sameTime + "Z", "created_at": created} }
	for name, tc := range map[string]struct {
		first, second fields
		whose         string
	}{
		"one text":                  {nil, nil, "b"},
		"a time without its zeros":  {fields{"updated_at": sameTime + ".000Z"}, fields{"updated_at": sameTime + "Z"}, "b"},
		"a time with them":          {fields{"updated_at": sameTime + "Z"}, fields{"updated_at": sameTime + ".000Z"}, "b"},
		"more digits than are kept": {fields{"updated_at": sameTime + ".0004Z"}, fields{"updated_at": sameTime + ".000Z"}, "a"},
		"more digits in the second": {fields{"updated_at": sameTime + ".000Z"}, fields{"updated_at": sameTime + ".0004Z"}, "b"},
		"another zone":              {fields{"updated_at": sameTime + "Z"}, fields{"updated_at": "2026-10-01T11:00:00+02:00"}, "b"},
		"the first is newer":        {fields{"updated_at": sameTime + ".001Z"}, fields{"updated_at": sameTime + "Z"}, "a"},
		"neither says when":         {fields{"updated_at": ""}, fields{"updated_at": ""}, "b"},
		"none is live":              {archived(sameTime + "Z"), archived(sameTime + ".001Z"), "b"},
		"none, the first is newer":  {archived(sameTime + ".001Z"), archived(sameTime + "Z"), "a"},
		"one was made at no time":   {archived(""), archived(sameTime + "Z"), "b"},
		"the other was":             {archived(sameTime + "Z"), archived(""), "a"},
		"only the first is live":    {nil, archived(sameTime + ".001Z"), "a"},
	} {
		// Which of the two names its machine makes no difference, so one case asks for that.
		orders := [][2]string{{"", oldfixture.Self}}
		if name == "one text" {
			orders = append(orders, [2]string{oldfixture.Self, ""})
		}
		for _, machines := range orders {
			t.Run(name+" "+machines[0], func(t *testing.T) {
				first := oldfixture.Binding{Name: "twin", Machine: machines[0], Created: oldfixture.Start, RecordID: "a", Record: tc.first}
				second := oldfixture.Binding{Name: "twin", Machine: machines[1], Created: oldfixture.Start, RecordID: "b", Record: tc.second}
				dir, _ := mustConvert(t, fixture(t, oldfixture.Spec{Shared: append(first.Rows(t), second.Rows(t)...), Loose: map[string][]byte{"twin/001-report.md": []byte("its report")}}))
				got := one(t, db.SharedPath(dir), `SELECT id, removed_at FROM round_file JOIN binding ON binding_id = id`)
				if live := tc.first["archived_at"] == nil; got["id"] != tc.whose || live != (got["removed_at"] == nil) {
					t.Errorf("the file is of %v", got)
				}
			})
		}
	}
}

// v0.27.3 moved a runner's files into out/ and left one whose name was taken there. Both
// are kept, and the one in out/ has the name.
func TestAFileBesideTheFolderForOutputIsKept(t *testing.T) {
	type kept struct{ body, from string }
	for name, tc := range map[string]struct {
		loose map[string]string
		want  map[string]kept
	}{
		"other contents": {map[string]string{"003-report.md": "left behind"}, map[string]kept{"003-report.history.md": {"left behind", "003-report.md"}}},
		"the same":       {map[string]string{"003-report.md": "its report"}, nil},
		"in a folder": {map[string]string{"003-work/a.txt": "left behind", "003-work/b.txt": "alone", "out/003-work/a.txt": "in out"},
			map[string]kept{"003-work/a.txt": {"in out", "out/003-work/a.txt"}, "003-work/a.history.txt": {"left behind", "003-work/a.txt"},
				"003-work/b.txt": {"alone", "003-work/b.txt"}}},
	} {
		t.Run(name, func(t *testing.T) {
			s := oldfixture.Zen(t)
			for path, body := range tc.loose {
				s.Loose["api/"+path] = []byte(body)
			}
			root := fixture(t, s)
			dir, _ := mustConvert(t, root)
			got := map[string]string{}
			for _, r := range all(t, db.SharedPath(dir), `SELECT name, hash FROM round_file WHERE binding_id = 'rec-api' AND round = 3 AND name <> '003-prompt.md'`) {
				got[r.text("name")] = r.text("hash")
			}
			report, _ := digestOf([]byte("its report"))
			want := map[string]string{"003-report.md": report}
			for name, file := range tc.want {
				want[name], _ = digestOf([]byte(file.body))
			}
			if !maps.Equal(got, want) {
				t.Errorf("the files are %v, want %v", got, want)
			}
			// The comparison looks for each of them on its own.
			for name, file := range tc.want {
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
				_, rep, err := convertTo(t, root, nil, func(t testing.TB, dir string) {
					change(t, db.SharedPath(dir), `DELETE FROM round_file WHERE binding_id = 'rec-api' AND name = ?`, name)
				})
				if !errors.Is(err, ErrDifferent) || !strings.Contains(fmt.Sprint(rep.Differences), filepath.Join(root, "api", filepath.FromSlash(file.from))) {
					t.Errorf("without %s: %v, %v", name, err, rep.Differences)
				}
			}
		})
	}
}

// The files of a binding whose record is gone are its rounds' all the same. Two that had
// the name leave open whose they are.
func TestLooseFilesOfABindingOnlyTheHistoryKnows(t *testing.T) {
	gone := func(id string, hour int) []oldfixture.Row {
		return oldfixture.Binding{Name: "gone", Machine: oldfixture.Self, Created: oldfixture.Start.Add(time.Duration(hour) * time.Hour), HistoryID: id, Rounds: []int{1},
			Events: oldfixture.Log(1)}.Rows(t)
	}
	there := oldfixture.Binding{Name: "gone", Machine: oldfixture.Other, Created: oldfixture.Start, HistoryID: "his-there", Rounds: []int{1}}.Rows(t)
	for name, tc := range map[string]struct {
		rows  []oldfixture.Row
		whose string
		note  string
	}{
		"one":                        {gone("his-1", 1), "his-1", ""},
		"one here and one elsewhere": {append(gone("his-1", 1), there...), "his-1", ""},
		"elsewhere":                  {there, "", "1 files, and no binding here is known to have them"},
		"two":                        {append(gone("his-1", 1), gone("his-2", 2)...), "", "1 files, and 2 bindings only the history knows had its name"},
		"a record as well":           {append(gone("his-1", 1), boundAs(t, "rec", "gone")...), "rec", ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := oldfixture.Spec{Shared: tc.rows, Loose: map[string][]byte{"gone/001-report.md": []byte("its report"),
				// A client's folder of the same name is not this binding's: the history names no owner.
				"serve/bindings/" + clientDir + "/gone/001-report.md": []byte("a client's report")}}
			dir, rep := mustConvert(t, fixture(t, s))
			got := ""
			for _, r := range all(t, db.SharedPath(dir), `SELECT binding_id FROM round_file`) {
				got += r.text("binding_id")
			}
			if notes := strings.Join(rep.Notes, "\n"); got != tc.whose || !strings.Contains(notes, tc.note) || tc.note == "" && strings.Count(notes, "stays on the disk") != 1 {
				t.Errorf("the file is of %q, want %q, and the notes are\n%s", got, tc.whose, notes)
			}
		})
	}
}

// A server names a folder after each of its clients. One with another name is nobody's,
// also where a binding of this machine has the name of what is in it.
func TestAFolderOfNoClientIsNamed(t *testing.T) {
	s := oldfixture.Zen(t)
	paths := []string{"alice/api/001-report.md", "alice/api/out/002-report.md", "alice/a/001-work/a.txt", "alice/003-work/001-b.txt", "alice/out/004-report.md",
		"api/001-report.md", "alice/a/notes.md"}
	for _, path := range paths {
		s.Loose["serve/bindings/"+path] = []byte("in " + path)
	}
	root := fixture(t, s)
	dir, rep := mustConvert(t, root)
	for _, path := range paths {
		hash, _ := digestOf([]byte("in " + path))
		if got := all(t, db.SharedPath(dir), `SELECT * FROM round_file WHERE hash = ?`, hash); len(got) != 0 {
			t.Errorf("%s was taken: %v", path, got)
		}
	}
	if n := rep.Counts["files that are in no store and stay on the disk"]; n != 6 {
		t.Errorf("%d files are said to stay, want 6", n)
	}
	notes := strings.Join(rep.Notes, "\n")
	for folder, n := range map[string]int{"alice": 2, "alice/api": 2, "alice/a": 1, "api": 1} {
		want := fmt.Sprintf("%s stays on the disk: %d files, and no binding here is known to have them", filepath.Join(root, "serve", "bindings", filepath.FromSlash(folder)), n)
		if strings.Count(notes, want) != 1 {
			t.Errorf("want a note that says %q, got\n%s", want, notes)
		}
	}
}

func TestAFolderOfNoClientThatCannotBeReadIsAnError(t *testing.T) {
	s := oldfixture.Zen(t)
	s.Loose["serve/bindings/alice/a/001-report.md"] = []byte("its report")
	root := fixture(t, s)
	stray := filepath.Join(root, "serve", "bindings", "alice")
	if err := os.Chmod(stray, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stray, 0o700) })
	if _, err := os.ReadDir(stray); err == nil {
		t.Skip("everything can be read here")
	}
	if _, _, err := convertTo(t, root, nil); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("convert = %v", err)
	}
}

func boundAs(t *testing.T, id, name string) []oldfixture.Row {
	t.Helper()
	return oldfixture.Binding{Name: name, Machine: oldfixture.Self, Created: oldfixture.Start.Add(time.Hour * 9), RecordID: id, Events: oldfixture.Log(1)}.Rows(t)
}
