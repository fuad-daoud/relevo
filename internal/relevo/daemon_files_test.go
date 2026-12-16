package relevo

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// TestTickSweepsTheFilesFolderOnceADay pins the pace across Daemons, because a server
// makes one for every owner and tick.
func TestTickSweepsTheFilesFolderOnceADay(t *testing.T) {
	t.Parallel()

	st := storetest.New(t)
	d, err := st.DB()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tick := func() {
		t.Helper()
		rt := Runtime{Store: st, Now: func() time.Time { return now }}
		if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
			t.Fatalf("Tick: %v", err)
		}
	}
	// The first tick comes before anything was saved.
	tick()
	folder := db.FilesDir(d.Dir())
	if _, err := os.Stat(folder); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the sweep made the folder: %v", err)
	}
	if _, err := filestore.Open(folder); err != nil {
		t.Fatal(err)
	}
	left := filepath.Join(folder, "tmp", "put-1")
	if err := os.WriteFile(left, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-48 * time.Hour)
	if err := os.Chtimes(left, old, old); err != nil {
		t.Fatal(err)
	}

	now = now.Add(filesSweepInterval - time.Minute)
	tick()
	if _, err := os.Stat(left); err != nil {
		t.Errorf("swept twice within a day: %v", err)
	}
	now = now.Add(time.Minute)
	tick()
	if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the leftover stays after a day: %v", err)
	}

	// A stamp nobody can read is no reason never to sweep again.
	if err := d.KVPut(filesSweptAtKey, []byte(`"yesterday"`)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(left, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(left, old, old); err != nil {
		t.Fatal(err)
	}
	tick()
	if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the leftover stays behind an unreadable stamp: %v", err)
	}
}

// listing lists the round files of a binding when it is read for the first time.
type listing struct {
	st   *store.Store
	body io.Reader
	seen []string
	err  error
}

func (l *listing) Read(p []byte) (int, error) {
	if l.seen == nil && l.err == nil {
		l.seen, l.err = l.st.RoundFiles("webshop")
	}
	return l.body.Read(p)
}

func (l *listing) Close() error { return nil }

// TestAFileOnItsWayInIsNoRoundFile pins that what is still being fetched for a closed
// round is not one of its files, so half of it is never saved.
func TestAFileOnItsWayInIsNoRoundFile(t *testing.T) {
	t.Parallel()

	st := storetest.New(t)
	if err := st.Save(store.Binding{Name: "webshop", CWD: "/repo", Round: 2, State: store.StateActive}); err != nil {
		t.Fatal(err)
	}
	root := st.Dir("webshop")
	report := st.ReportPath("webshop", 1)
	artifact := filepath.Join(st.ArtifactDir("webshop", 1, "reviewer"), "big.bin")

	fetch := &listing{st: st, body: strings.NewReader("whole")}
	temp, err := downloadTemp(root, artifact, fetch)
	if err != nil || fetch.err != nil {
		t.Fatal(err, fetch.err)
	}
	mirror := &listing{st: st, body: strings.NewReader("whole")}
	if err := writeTempAndRename(root, report, mirror); err != nil || mirror.err != nil {
		t.Fatal(err, mirror.err)
	}
	if len(fetch.seen) != 0 || len(mirror.seen) != 0 {
		t.Errorf("round files under way = %v and %v, want none", fetch.seen, mirror.seen)
	}
	if err := os.Rename(temp, artifact); err != nil {
		t.Fatal(err)
	}
	if got, err := st.RoundFiles("webshop"); err != nil || !slices.Equal(got, []string{"001-report.md", "001-reviewer/big.bin"}) {
		t.Errorf("RoundFiles = %v, %v; want both once they are whole", got, err)
	}
}
