package relevo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/machinesync"
	"github.com/fuad-daoud/relevo/internal/pairing"
)

// recorder keeps everything that two machines say to each other, on the plain side of TLS.
type recorder struct {
	pairing.Exchange
	mu   sync.Mutex
	said []string
}

func (r *recorder) Answer(machine string, w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		panic(err)
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	got := httptest.NewRecorder()
	r.Exchange.Answer(machine, got, req)
	r.mu.Lock()
	r.said = append(r.said, fmt.Sprintf("%s %s\n%v\n%s", req.Method, req.URL, req.Header, body),
		fmt.Sprintf("answer to %s %s: %d\n%v\n%s", req.Method, req.URL, got.Code, got.Header(), got.Body))
	r.mu.Unlock()
	for k, v := range got.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(got.Code)
	_, _ = w.Write(got.Body.Bytes())
}

// requireNothingPrivateOnTheWire pairs the machine with another one, over loopback, and looks for
// the markers in every request and answer until that one has everything. A saved file may name a
// path, as what a person or an agent wrote does; all else of a request may not.
func requireNothingPrivateOnTheWire(t *testing.T, w *toldWorld, joins bool) {
	t.Helper()
	open := func(root string, d *db.DB) *pairing.Pairing {
		p := pairing.New(d, root, config.Open(d))
		shared := d.SharedOnly()
		p.Exchange = machinesync.New(machinesync.Deps{DB: shared, Peers: d, Config: config.Open(shared), Now: time.Now}, nil)
		return p
	}
	runs := func(p *pairing.Pairing) {
		ctx, cancel := context.WithCancel(context.Background())
		over := make(chan struct{})
		go func() { defer close(over); p.Run(ctx) }()
		t.Cleanup(func() { cancel(); <-over })
	}
	root := t.TempDir()
	inst, err := installation.Load(root)
	if err == nil {
		err = installation.Rename(root, "laptop")
	}
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(db.StoresDir(root), db.Options{Machine: inst.ID, Label: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	// The name of the computer that runs the test may be none for a machine.
	if err := installation.Rename(w.rt.Store.Root(), "desk"); err != nil {
		t.Fatal(err)
	}
	laptop, here := open(root, d), open(w.rt.Store.Root(), w.db)
	inviter, joiner := here, laptop
	if joins {
		inviter, joiner = laptop, here
	}
	rec := &recorder{Exchange: inviter.Exchange}
	inviter.Exchange = rec

	// What was planted in their place is no key and no invite that a listener can use.
	if err := w.db.Private().Tx(func(tx *db.Tx) error {
		return errors.Join(tx.SecretDelete("machine.tls.key"), tx.InviteDelete("i"))
	}); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := ln.Addr().String()
	_ = ln.Close()
	made, err := inviter.Offer(pairing.OfferOptions{Address: address})
	if err != nil {
		t.Fatal(err)
	}
	runs(inviter)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := pairing.Reachable(ctx, made.Invitation); err != nil {
		t.Fatal(err)
	}
	if _, err := joiner.Join(ctx, made.Invitation); err != nil {
		t.Fatal(err)
	}
	runs(joiner)
	for {
		mine, err := changes.Heads(w.db)
		if err != nil {
			t.Fatal(err)
		}
		theirs, err := changes.Heads(d)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Equal(mine, theirs) {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("the lists do not become the same: %+v and %+v", mine, theirs)
		}
		time.Sleep(5 * time.Millisecond)
	}
	holds := markersOf(w.db)
	var keys []string
	for _, name := range []string{"machine.tls.key", db.ClientKey} {
		raw, ok, err := w.db.SecretGet(name)
		if err != nil || !ok && !joins {
			t.Fatalf("the secret %s: %t, %v", name, ok, err)
		}
		if !ok {
			continue // only a machine that is joined has it
		}
		// The first and last line name the format alone.
		keys = append(keys, strings.Split(strings.TrimSpace(string(raw)), "\n")[1])
	}
	rec.requireNothing(t, func(s string) bool {
		return holds(s) || slices.ContainsFunc(keys, func(key string) bool { return strings.Contains(s, key) })
	})
}

func (r *recorder) requireNothing(t *testing.T, holds func(string) bool) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, files := 0, 0
	for _, said := range r.said {
		head, body, _ := strings.Cut(said, "\n")
		if strings.HasPrefix(head, "answer to GET /v1/sync/files/") || strings.HasPrefix(head, "PUT /v1/sync/files/") {
			files++
			said = head
		}
		if holds(said) {
			t.Errorf("a marker is on the wire: %.2000s", said)
		}
		// The value of an entry goes as base64, where no marker is seen.
		_, body, _ = strings.Cut(body, "\n")
		var batch struct{ Entries []struct{ Value string } }
		if json.Unmarshal([]byte(body), &batch) != nil {
			continue
		}
		for _, e := range batch.Entries {
			entries++
			if value, err := base64.StdEncoding.DecodeString(e.Value); err != nil || holds(string(value)) {
				t.Errorf("an entry holds a marker, or is no base64: %.2000s, %v", value, err)
			}
		}
	}
	if entries == 0 || files == 0 {
		t.Errorf("%d entries and %d files were on the wire, so nothing was proved", entries, files)
	}
}
