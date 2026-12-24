package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/machinesync"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// oldMachineAt is a machine whose data an older relevo wrote, and which was converted.
func oldMachineAt(t *testing.T, bindings ...oldfixture.Binding) machineAt {
	t.Helper()
	m := machineAt{t: t, home: t.TempDir()}
	m.use()
	// The folder of a server is there as long as the server is.
	if err := os.MkdirAll(filepath.Join(machineRoot(), "serve", "bindings"), 0o700); err != nil {
		t.Fatal(err)
	}
	var rows []oldfixture.Row
	for _, b := range bindings {
		b.Machine, b.Created = oldfixture.Self, oldfixture.Start
		rows = append(rows, b.Rows(t)...)
	}
	oldfixture.Build(t, machineRoot(), oldfixture.Spec{Shared: rows})
	m.run("convert", "--json")
	return m
}

// servedRound is round 1 of a binding that a server held for a client. link is the id of the
// binding that sent it, on the machine that the fixtures are of.
func servedRound(id, name, link string) oldfixture.Binding {
	b := oldfixture.Binding{Name: name, Owner: string(remote.IDOf(make([]byte, 32))), RecordID: id, Archived: oldfixture.Stored(oldfixture.Start.Add(time.Hour)), Events: oldfixture.Log(1)}
	if link != "" {
		b.Record = map[string]any{"link_origin": oldfixture.Self, "link_id": link}
	}
	return b
}

// answersAt has a machine's settings name servers at these addresses.
func (m machineAt) answersAt(servers map[string]string) {
	m.t.Helper()
	d, _ := m.open()
	entries := map[string]remote.ServerEntry{}
	for name, url := range servers {
		entries[name] = remote.ServerEntry{URL: url, Insecure: true}
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		m.t.Fatal(err)
	}
	if _, err := config.Open(d).PutDoc(config.Doc{config.Servers: raw}); err != nil {
		m.t.Fatal(err)
	}
}

// synced has each machine say that it has all of the other's, as after an exchange.
func synced(t *testing.T, machines ...machineAt) {
	t.Helper()
	for i, m := range machines {
		d, _ := m.open()
		other, _ := machines[1-i].open()
		heads, err := changes.Heads(d)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.PeerSynced(other.Machine(), db.PeerSync{SyncedAt: time.Now()}, heads); err != nil {
			t.Fatal(err)
		}
	}
}

// receives has a machine store and do every change of another one, as an exchange does.
func (m machineAt) receives(from machineAt) {
	m.t.Helper()
	src, _ := from.open()
	d, _ := m.open()
	files, err := filestore.Open(db.FilesDir(d.Dir()))
	if err != nil {
		m.t.Fatal(err)
	}
	deps := machinesync.Deps{DB: d, Files: files, Config: config.Open(d), Now: time.Now, Peer: src.Machine(), Peers: d}
	heads, err := changes.Heads(src)
	if err != nil {
		m.t.Fatal(err)
	}
	for _, h := range heads {
		if h.Machine != src.Machine() {
			continue
		}
		entries, err := changes.Read(src, h.List, 0, 1<<30)
		if err != nil {
			m.t.Fatal(err)
		}
		for _, e := range entries {
			out, err := machinesync.Receive(deps, e)
			if err == nil && out.State == machinesync.NeedsFiles {
				for _, hash := range out.Files {
					r, err := filestore.At(db.FilesDir(src.Dir())).Open(hash)
					if err != nil {
						m.t.Fatal(err)
					}
					if _, _, err := files.Put(r); err != nil {
						m.t.Fatal(err)
					}
					_ = r.Close() // it was only read
				}
				out, err = machinesync.Receive(deps, e)
			}
			if err != nil || out.State != machinesync.Applied {
				m.t.Errorf("entry %d (%s %s) = %+v, %v", e.Number, e.Kind, e.Key, out, err)
			}
		}
	}
}

func (m machineAt) collects(name string) MachineCollected {
	m.t.Helper()
	out, stderr, err := m.try("", "machine", "collect", name, "--json")
	var doc MachineCollectDoc
	if err != nil || json.Unmarshal([]byte(out), &doc) != nil {
		m.t.Fatalf("collect %s: %v\n%s%s", name, err, out, stderr)
	}
	if len(doc.Sources) != 1 || doc.Sources[0].Name != name {
		m.t.Fatalf("collected from %+v, want %s alone", doc.Sources, name)
	}
	return doc.Sources[0]
}

// TestServerKeepsHistoryUntilBothHold has two paired machines collect from one server that was
// converted: a round that the laptop sent, and one of a machine nobody knows. Each round gets
// one binding, and is given up only once the other machine has it too. Asking once more is
// harmless at any time.
func TestServerKeepsHistoryUntilBothHold(t *testing.T) {
	contabo := oldMachineAt(t, servedRound("01SERVEDAPI", "api", "01LAPTOPAPI"), servedRound("01SERVEDWEB", "web", ""))
	laptop := oldMachineAt(t, oldfixture.Binding{Name: "api", RecordID: "01LAPTOPAPI", HistoryID: "01LAPTOPAPIH", Archived: oldfixture.Stored(oldfixture.Start.Add(time.Hour)), Rounds: []int{1}, Events: oldfixture.Log(1)})
	laptop.run("machine", "rename", "laptop")
	zen := newMachineAt(t, "zen")
	laptop.run(append([]string{"machine", "join", "--yes"}, zen.invites()...)...)

	server, root := contabo.open()
	srv := httptest.NewServer(historyOf(server, root).Handler())
	t.Cleanup(srv.Close)
	for _, m := range []machineAt{laptop, zen} {
		m.answersAt(map[string]string{"contabo": srv.URL})
	}
	held := func(want int) {
		t.Helper()
		confirmed := 0
		for _, id := range []string{"01SERVEDAPI", "01SERVEDWEB"} {
			rounds, err := server.ServedRounds(id)
			if err != nil || len(rounds) != 1 {
				t.Fatalf("the rounds of %s: %+v, %v", id, rounds, err)
			}
			if rounds[0].ConfirmedAt != nil {
				confirmed++
			}
		}
		if confirmed != want {
			t.Errorf("the server may delete %d rounds, want %d", confirmed, want)
		}
	}

	if got := zen.collects("contabo"); got.Waiting != 0 || len(got.Left) != 2 || !strings.Contains(got.Left[0].Reason+got.Left[1].Reason, "did not sync with laptop yet") {
		t.Errorf("before zen knows the laptop's bindings: %+v", got)
	}
	synced(t, zen, laptop)
	for range 2 {
		if got := zen.collects("contabo"); got.Waiting != 1 || !slices.Equal(got.WaitingFor, []string{"laptop"}) || len(got.Left) != 1 || got.Left[0].Reason != "laptop takes it" {
			t.Errorf("zen: %+v, want the stranger's round", got)
		}
		if got := laptop.collects("contabo"); got.Waiting != 1 || !slices.Equal(got.WaitingFor, []string{"zen"}) || len(got.Left) != 1 || !strings.Contains(got.Left[0].Reason, "zen keeps such a round") {
			t.Errorf("the laptop: %+v, want its own round", got)
		}
		held(0)
	}
	for m, id := range map[machineAt]string{zen: "", laptop: "01LAPTOPAPI"} {
		d, root := m.open()
		if id == "" {
			id = store.KeptID("01SERVEDWEB", d.Machine())
		}
		st := store.New(root)
		own, err := st.Copy(id)
		log, logErr := st.ArchivedLog(id)
		if err != nil || logErr != nil || own.Binding.Round != 1 || len(log) != 2 {
			t.Errorf("%s: %+v with %d entries, %v, %v", id, own.Binding, len(log), err, logErr)
		}
		_ = st.Close()
	}

	synced(t, zen, laptop)
	if got := laptop.collects("contabo"); got.Held != 1 {
		t.Errorf("the laptop: %+v, want its round given up", got)
	}
	held(1)
	if got := zen.collects("contabo"); got.Held != 1 || got.Waiting != 0 {
		t.Errorf("zen: %+v, want the stranger's round given up", got)
	}
	held(2)
	if out := zen.run("machine", "collect", "contabo"); out != "contabo: no old rounds\n" {
		t.Errorf("with nothing left it says %q", out)
	}
}

// TestAMachineThatIsAServerInItsOwnSettingsKeepsARoundOnce has a machine that was a server
// collect a stranger's round from itself, once under the name its settings have for it. The
// client's binding stays as it was, and the one made beside it is one that the other machine
// can store: what it says it has is what lets the round be deleted.
func TestAMachineThatIsAServerInItsOwnSettingsKeepsARoundOnce(t *testing.T) {
	const served = "01SERVEDWEB"
	zen := oldMachineAt(t, servedRound(served, "web", ""))
	zen.run("machine", "rename", "zen")
	laptop := newMachineAt(t, "laptop")
	laptop.run(append([]string{"machine", "join", "--yes"}, zen.invites()...)...)
	synced(t, zen, laptop)
	d, root := zen.open()
	srv := httptest.NewServer(historyOf(d, root).Handler())
	t.Cleanup(srv.Close)
	zen.answersAt(map[string]string{"contabo": srv.URL})
	has := func(id string) string {
		t.Helper()
		b, _, err := d.BindingByID(id)
		files, filesErr := d.RoundFileList(id)
		log, logErr := d.Events(id, 0)
		if err := errors.Join(err, filesErr, logErr); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%+v %+v %+v", b, files, log)
	}

	before := has(served)
	for range 2 {
		var got MachineCollectDoc
		zen.doc(&got, "machine", "collect", "--all")
		if len(got.Sources) != 2 || got.Sources[0].Waiting != 1 || got.Sources[1].Waiting != 1 {
			t.Errorf("collected %+v, want the round from both names", got)
		}
	}
	if after := has(served); after != before {
		t.Errorf("the client's binding is\n%s\nwant\n%s", after, before)
	}
	own, err := d.OwnBindings()
	if err != nil || len(own) != 1 || own[0].ID != store.KeptID(served, d.Machine()) || own[0].LinkID != served {
		t.Errorf("this machine's own bindings are %+v, %v, want one for the round", own, err)
	}

	laptop.receives(zen)
	there, _ := laptop.open()
	if b, held, err := there.BindingByID(store.KeptID(served, d.Machine())); err != nil || !held || b.Machine != d.Machine() {
		t.Errorf("the laptop has %+v, %t, %v", b, held, err)
	}
	synced(t, zen, laptop)
	if got := zen.collects("contabo"); got.Held != 1 {
		t.Errorf("once the laptop has it: %+v", got)
	}
}

// TestMachineCollectAsksEveryone has a machine collect from all there is. A server that is away
// and one of an older relevo are said once, the rest goes on, and the command fails.
func TestMachineCollectAsksEveryone(t *testing.T) {
	zen := oldMachineAt(t, servedRound("01SERVEDAPI", "api", "01LAPTOPAPI"))
	zen.run("machine", "rename", "zen")
	laptop := newMachineAt(t, "laptop")
	laptop.run(append([]string{"machine", "join", "--yes"}, zen.invites()...)...)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	old := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(old.Close)
	laptop.answersAt(map[string]string{"away": gone.URL, "old": old.URL})

	out, _, err := laptop.try("", "machine", "collect", "--all")
	var exit exitCodeErr
	if !errors.As(err, &exit) || exit.code != 1 {
		t.Errorf("with a server away: %v, want exit 1", err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	want := []string{"away: remote server unreachable", "old: it does not know the question for old rounds: upgrade relevo there", "laptop: no old rounds", "zen: 1 round left there: "}
	if len(lines) != len(want) {
		t.Fatalf("it says\n%s", out)
	}
	for i, start := range want {
		if !strings.HasPrefix(lines[i], start) {
			t.Errorf("line %d is %q, want %q", i, lines[i], start)
		}
	}
	_, _, err = zen.try("", "machine", "collect", "laptop")
	if got := requireCLIError(t, err, codeRefused, ""); !strings.Contains(got.message, "does not connect to laptop") {
		t.Errorf("from a machine that only connects here: %s", got.message)
	}

	// The inviter was the server itself.
	synced(t, zen, laptop)
	if got := zen.collects("zen"); got.Waiting != 1 {
		t.Fatalf("zen from itself: %+v", got)
	}
	d, root := zen.open()
	st := store.New(root)
	t.Cleanup(func() { _ = st.Close() })
	own, err := st.Copy(store.KeptID("01SERVEDAPI", d.Machine()))
	if err != nil || own.Binding.Name != "api" || own.Binding.Builder.Server != "" || own.ArchivedAt.IsZero() {
		t.Errorf("its own binding: %+v, %v", own, err)
	}
	synced(t, zen, laptop)
	if out := zen.run("machine", "collect", "--all"); out != "zen: 1 round collected; it may delete them\n" {
		t.Errorf("after the laptop has it: %q", out)
	}
}

func TestPrintCollected(t *testing.T) {
	var b strings.Builder
	printCollected(&b, MachineCollected{
		Name: "zen", Held: 2, Waiting: 1, WaitingFor: []string{"laptop", "desk"}, Error: "gone",
		Problems: []MachineCollectProblem{{Binding: "api", Round: 3, Reason: "broken"}},
	})
	const want = "zen: 2 rounds collected; it may delete them\n" +
		"zen: 1 round collected; it keeps them until laptop and desk has them too, so run this again after that\n" +
		"zen: round 3 of api: broken\nzen: gone\n"
	if b.String() != want {
		t.Errorf("it says\n%swant\n%s", b.String(), want)
	}
}
