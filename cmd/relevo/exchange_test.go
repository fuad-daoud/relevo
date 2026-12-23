package main

import (
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/hlc"
	"github.com/fuad-daoud/relevo/internal/pairing"
	"github.com/fuad-daoud/relevo/internal/relevo"
)

// serves runs the part of the machine's daemon that is for other machines.
func (m machineAt) serves() (*db.DB, *config.Store) {
	m.t.Helper()
	d, root := m.open()
	cfg := config.Open(d)
	m.t.Cleanup(serveMachines(m.t.Context(), &daemonHandles{d: d, root: root, rt: relevo.Runtime{Config: cfg}}))
	return d, cfg
}

func freeAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

// TestTwoDaemonsExchange pairs two machines with the commands and has their daemons do the rest: a
// setting goes each way, and an agent of the one is written for the harnesses of the other.
func TestTwoDaemonsExchange(t *testing.T) {
	zen, laptop := newMachineAt(t, "zen"), newMachineAt(t, "laptop")
	machineReachable = pairing.Reachable
	d, theirs := zen.serves()
	var invite MachineInviteDoc
	if zen.doc(&invite, "machine", "invite", "--address", freeAddress(t)); !invite.Reachable {
		t.Fatal("the daemon does not listen")
	}
	laptop.run(append(strings.Fields(invite.Command)[1:], "--yes")...)
	_, mine := laptop.serves() // the last, so that its home is the one agents are written in

	arrives := func(at *config.Store, section config.Section, want string) {
		t.Helper()
		for end := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			body, _, err := at.Body(section)
			if err == nil && string(body) == want {
				return
			}
			if time.Now().After(end) {
				t.Fatalf("%s is %s, %v, want %s", section, body, err, want)
			}
		}
	}
	for i, at := range []*config.Store{theirs, mine} {
		body := []string{`{"max_switches":4}`, `{"max_switches":5}`}[i]
		if _, err := at.Put(config.Policy, []byte(body)); err != nil {
			t.Fatal(err)
		}
		arrives([]*config.Store{mine, theirs}[i], config.Policy, body)
	}

	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	agent := fmt.Sprintf(`{"shape":"writer","native":{"claude":{"agent":"scribe"}},"files":{"claude":%q}}`,
		base64.StdEncoding.EncodeToString([]byte("write it down\n")))
	if err := d.Tx(func(tx *db.Tx) error {
		_, err := changes.Append(tx, time.Now(), entry.KindSetting, "agents/scribe", entry.Setting{Value: entry.Text(agent), Stamp: hlc.At(time.Now())}, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	written := filepath.Join(laptop.home, ".claude", "agents", "scribe.md")
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if body, err := os.ReadFile(written); err == nil && string(body) == "write it down\n" {
			return
		}
		if time.Now().After(end) {
			t.Fatal("the agent is not written")
		}
	}
}
