package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	withBlock    = "found it\n\n```relevo\nstatus: done\n```\n"
	withoutBlock = "found it\n"
)

// unstripped is a store whose webshop was closed by a process that died before it changed
// the working copies: they are saved without their block and have it still.
func unstripped(t *testing.T, shape string) (*Store, Binding, []string) {
	t.Helper()
	s, b := sentRound(t)
	b.Shape = shape
	b = save(t, s, b)
	copies := []string{s.ReportPath("webshop", 1), s.OutputPath("webshop", 1, "reviewer", "findings")}
	bodies := map[string][]byte{}
	for _, path := range copies {
		write(t, path, withBlock)
		bodies[path] = []byte(withoutBlock)
	}
	b.Round = 2
	if err := s.WithLock(func(tx *Tx) (err error) {
		b, err = tx.SaveClose(b, bodies, LogEntry{Round: 1, Direction: DirToMasterMind, Kind: KindReport})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return s, b, copies
}

// TestAnOutputIsStrippedAgainBeforeItIsSaved: whatever saves a closed round next, the block
// that the close took out of the saved output stays out, and that is no news.
func TestAnOutputIsStrippedAgainBeforeItIsSaved(t *testing.T) {
	for name, next := range map[string]func(*Tx, Binding) error{
		"the collection": settleAtOnce,
		"the pass":       func(tx *Tx, b Binding) error { _, err := tx.SaveSettled(b); return err },
		"the seal":       func(tx *Tx, b Binding) error { _, err := tx.SealRound(b.Name, 1); return err },
		"the archive":    func(tx *Tx, b Binding) error { _, err := tx.SealAll(b.Name); return err },
	} {
		t.Run(name, func(t *testing.T) {
			s, b, copies := unstripped(t, ShapeReader)
			if err := s.WithLock(func(tx *Tx) error { return next(tx, b) }); err != nil {
				t.Fatal(err)
			}
			for i, file := range []string{"001-report.md", "001-reviewer/findings.md"} {
				wantSaved(t, s, file, withoutBlock)
				if left, err := os.ReadFile(copies[i]); err == nil && string(left) != withoutBlock {
					t.Errorf("the working copy of %s is %q", file, left)
				}
			}
			wantToldRounds(t, s, name, "started", "finished")
		})
	}
}

// settleAtOnce saves what is left of the first round for a machine that collects it. The
// strip is no writing that the round has to wait a while after.
func settleAtOnce(tx *Tx, b Binding) error {
	d, err := tx.s.dbForWrite()
	if err != nil {
		return err
	}
	cur, err := tx.s.live(d, b.Name)
	if err != nil {
		return err
	}
	held, err := tx.s.Copy(cur.row.ID)
	if err != nil {
		return err
	}
	return tx.settle(d, held, 1, true)
}

// TestOnlyABlockThatTheCloseLeftOutIsStripped: a writer's report keeps its block, and so
// does an output that says something else than what was saved.
func TestOnlyABlockThatTheCloseLeftOutIsStripped(t *testing.T) {
	const other = "more was found\n\n```relevo\nstatus: done\n```\n"
	for name, c := range map[string]struct{ shape, left string }{
		"a writer":         {ShapeWriter, withBlock},
		"a changed output": {ShapeReader, other},
	} {
		t.Run(name, func(t *testing.T) {
			s, b, copies := unstripped(t, c.shape)
			write(t, copies[0], c.left)
			long := time.Now().Add(-2 * quietAfter)
			if err := os.Chtimes(copies[0], long, long); err != nil {
				t.Fatal(err)
			}
			saveSettled(t, s, b)
			wantSaved(t, s, "001-report.md", c.left)
		})
	}
}

// TestAnOutputThatCannotBeStrippedKeepsNoFileUnsaved pins that a link or a copy that cannot
// be written to does not stand in the way of the other files of the round.
func TestAnOutputThatCannotBeStrippedKeepsNoFileUnsaved(t *testing.T) {
	s, b, copies := unstripped(t, ShapeReader)
	if err := os.Remove(copies[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(copies[1], copies[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(copies[1], 0o444); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(s.Dir("webshop"), "001-notes.txt"), "late")
	saveSettled(t, s, b)
	wantSaved(t, s, "001-notes.txt", "late")
}

// TestOnlyAFileIsRewritten: a runner owns the folder of its output and may put anything in
// the place of it. A link is not followed, and a pipe would never open.
func TestOnlyAFileIsRewritten(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "other.md"), withBlock)
	if err := os.Symlink("other.md", filepath.Join(dir, "link.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "dir.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for _, name := range []string{"link.md", "dir.md"} {
		if err := RewriteSaved(root, name, []byte(withoutBlock)); !errors.Is(err, errNotRegular) {
			t.Errorf("%s = %v, want errNotRegular", name, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(dir, "other.md")); err != nil || string(got) != withBlock {
		t.Errorf("the file behind the link is %q, %v", got, err)
	}
}
