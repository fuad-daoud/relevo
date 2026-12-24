package relevo

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// TestArrivedAgentsAreWrittenOnlyWhereOwnOnesAre has another machine send an agent with its
// definition, one that is rendered from a source, and some whose names are paths. The first
// two land where this machine writes its own, and nothing else is written anywhere.
func TestArrivedAgentsAreWrittenOnlyWhereOwnOnesAre(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	laptop, zen := newRuntime(t), newRuntime(t)
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)
	src, err := laptop.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := changes.Open(src, time.Now()); err != nil {
		t.Fatal(err)
	}
	definition := base64.StdEncoding.EncodeToString([]byte("what it does\n"))
	native := func(file string) string {
		return fmt.Sprintf(`{"shape":"writer","native":{"claude":{"agent":%q}},"files":{"claude":%q}}`, file, definition)
	}
	source, err := json.Marshal(map[string]string{"source": customSource("my-executor", "claude")})
	if err != nil {
		t.Fatal(err)
	}
	bad := 0
	send := func(name, value string) {
		t.Helper()
		if err := src.Tx(func(tx *db.Tx) error {
			_, err := changes.Append(tx, time.Now(), entry.KindSetting, "agents/"+name, entry.Setting{Value: entry.Text(value), Stamp: hlc.At(time.Now())}, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	send("sent", native("sent-file"))
	send("my-executor", string(source))
	for name, file := range map[string]string{"up": "../../../up", "down": "a/b", "root": "/tmp/root", "../name": "fine", "dots": ".."} {
		send(name, native(file))
		bad++
	}

	d, err := zen.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	zen.Config = config.Open(d)
	if kept := arrives(t, zen, laptop); kept != bad {
		t.Errorf("%d agents were not taken, want the %d whose names are paths", kept, bad)
	}
	edited, err := RenderArrivedAgents(zen.Config, harness.OSInstallEnvKV(d))
	if err != nil || len(edited) != 0 {
		t.Errorf("RenderArrivedAgents = %v, %v", edited, err)
	}
	var files []string
	if err := filepath.WalkDir(filepath.Dir(home), func(path string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() && filepath.Ext(path) == ".md" {
			files = append(files, path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".claude", "agents")
	if want := []string{filepath.Join(dir, "my-executor.md"), filepath.Join(dir, "sent-file.md")}; !slices.Equal(files, want) {
		t.Errorf("written %v, want %v", files, want)
	}
	if body, err := os.ReadFile(filepath.Join(dir, "sent-file.md")); err != nil || string(body) != "what it does\n" {
		t.Errorf("the definition is %q, %v", body, err)
	}
}
