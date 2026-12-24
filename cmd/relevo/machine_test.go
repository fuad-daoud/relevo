package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/bugreport"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/convert"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/pairing"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/view"
)

// machineAt is one machine of a test: a home whose verbs run in this process.
type machineAt struct {
	t    *testing.T
	home string
}

func newMachineAt(t *testing.T, name string) machineAt {
	t.Helper()
	reach := machineReachable
	machineReachable = func(context.Context, pairing.Invitation) error { return nil }
	t.Cleanup(func() { machineReachable = reach })
	m := machineAt{t: t, home: t.TempDir()}
	m.run("machine", "rename", name)
	return m
}

func (m machineAt) use() {
	m.t.Setenv("HOME", m.home)
	m.t.Setenv("XDG_STATE_HOME", filepath.Join(m.home, "state"))
	m.t.Setenv("XDG_CONFIG_HOME", filepath.Join(m.home, "config"))
}

func (m machineAt) try(stdin string, args ...string) (stdout, stderr string, err error) {
	m.t.Helper()
	m.use()
	out, errOut, err := runWithStdin(m.t, stdin, args...)
	return string(out), string(errOut), err
}

func (m machineAt) run(args ...string) string {
	m.t.Helper()
	out, errOut, err := m.try("", args...)
	if err != nil {
		m.t.Fatalf("relevo %s: %v (stderr: %s)", strings.Join(args[:2], " "), err, errOut)
	}
	return out
}

func (m machineAt) doc(into any, args ...string) {
	m.t.Helper()
	if err := json.Unmarshal([]byte(m.run(append(args, "--json")...)), into); err != nil {
		m.t.Fatalf("relevo %s --json: %v", strings.Join(args[:2], " "), err)
	}
}

// open is another process of the machine.
func (m machineAt) open() (*db.DB, string) {
	m.t.Helper()
	m.use()
	d, err := openDBDirect(machineRoot())
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { _ = d.Close() })
	return d, machineRoot()
}

func (m machineAt) giveServers(names ...string) {
	m.t.Helper()
	d, _ := m.open()
	servers := map[string]remote.ServerEntry{}
	for _, name := range names {
		servers[name] = remote.ServerEntry{URL: "https://" + name + ".example:7777", CA: "system"}
	}
	raw, err := json.Marshal(servers)
	if err != nil {
		m.t.Fatal(err)
	}
	if _, err := config.Open(d).PutDoc(config.Doc{config.Servers: raw}); err != nil {
		m.t.Fatal(err)
	}
}

// invites makes an invite and answers in the place of the daemon: the join, and who asks for old rounds. It returns the
// arguments of the join command.
func (m machineAt) invites() []string {
	m.t.Helper()
	var invite MachineInviteDoc
	m.doc(&invite, "machine", "invite", "--address", "127.0.0.1")
	d, root := m.open()
	cert, err := keys.SelfSigned(nil, time.Now())
	if err != nil {
		m.t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(cert.CertPEM, cert.KeyPEM)
	if err != nil {
		m.t.Fatal(err)
	}
	fingerprint := keys.Fingerprint(pair.Certificate[0])
	inviter, err := pairing.NewInviter(pairing.New(d, root, config.Open(d)), fingerprint, time.Now)
	if err != nil {
		m.t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", inviter.Handler())
	mux.HandleFunc(remote.HistoryPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(remote.HeaderAudience) != pairing.Audience(d.Machine()) {
			m.t.Errorf("a request to this machine is signed for %q", r.Header.Get(remote.HeaderAudience))
		}
		historyOf(d, root).Handler().ServeHTTP(w, r)
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	srv.StartTLS()
	m.t.Cleanup(srv.Close)
	words := strings.Fields(invite.Command)
	return []string{srv.Listener.Addr().String(), fingerprint, words[len(words)-1]}
}

func terminal(t *testing.T) {
	t.Helper()
	stat := stdinStat
	stdinStat = func() (os.FileInfo, error) { return os.Stat(os.DevNull) }
	t.Cleanup(func() { stdinStat = stat })
}

func noTerminal(t *testing.T) {
	t.Helper()
	stat := stdinStat
	stdinStat = func() (os.FileInfo, error) { return nil, errors.New("no terminal") }
	t.Cleanup(func() { stdinStat = stat })
}

// TestMachineVerbs pairs two machines with the verbs alone, and takes one out again.
func TestMachineVerbs(t *testing.T) {
	zen, laptop := newMachineAt(t, "zen"), newMachineAt(t, "laptop")

	var alone MachineListDoc
	zen.doc(&alone, "machine", "list")
	if len(alone.Machines) != 1 || alone.Machines[0].Name != "zen" || alone.Machines[0].State != "this machine" {
		t.Fatalf("a machine alone lists %+v", alone.Machines)
	}

	join := zen.invites()
	var joined MachineJoinDoc
	laptop.doc(&joined, append([]string{"machine", "join", "--yes"}, join...)...)
	if joined.Name != "zen" || joined.ID != alone.Machines[0].ID || joined.Address != join[0] {
		t.Errorf("joined %+v, want zen at %s", joined, join[0])
	}
	for m, want := range map[machineAt][]string{laptop: {"laptop this machine", "zen paired"}, zen: {"zen this machine", "laptop paired"}} {
		var list MachineListDoc
		m.doc(&list, "machine", "list")
		var got []string
		for _, row := range list.Machines {
			got = append(got, row.Name+" "+row.State)
		}
		if strings.Join(got, ", ") != strings.Join(want, ", ") {
			t.Errorf("machines %v, want %v", got, want)
		}
		if len(list.Enroll) != 0 {
			t.Errorf("a machine with the key it always had is to be enrolled: %+v", list.Enroll)
		}
	}
	at, _ := laptop.open()
	if err := at.PeerSynced(joined.ID, db.PeerSync{SyncedAt: time.Now().Add(-time.Hour - time.Second), Behind: 2, Version: 2}, nil); err != nil {
		t.Fatal(err)
	}
	const stands = "synced 1h 0m ago, 2 behind, 2 to send, upgrade this machine: it speaks sync 1, zen 2"
	var list MachineListDoc
	laptop.doc(&list, "machine", "list")
	if row := list.Machines[1]; row.Sync != stands || row.SyncedAt == "" || row.Behind != 2 || row.Ahead != 2 || !strings.HasPrefix(row.Problem, "upgrade") || list.Machines[0].Sync != "" {
		t.Errorf("how the exchange stands: %+v", list.Machines)
	}
	for _, args := range [][]string{{"machine", "list"}, {"status", "--all-masterminds"}} {
		if out := laptop.run(args...); !strings.Contains(out, stands) {
			t.Errorf("%v does not say how the exchange stands:\n%s", args, out)
		}
	}
	if table := laptop.run("machine", "list"); !strings.Contains(table, "zen") || !strings.Contains(table, join[0]) {
		t.Errorf("the table misses zen or its address:\n%s", table)
	}

	zen.giveServers("contabo", "berlin")
	out := zen.run("machine", "remove", "laptop")
	d, _ := laptop.open()
	raw, _, err := d.SecretGet(db.ClientKey)
	if err != nil {
		t.Fatal(err)
	}
	key, err := keys.ParsePrivate(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, server := range []string{"berlin", "contabo"} {
		if line := fmt.Sprintf("on %s: relevo serve revoke %s\n", server, remote.IDOf(key.Public)); !strings.Contains(out, line) {
			t.Errorf("remove prints no %q:\n%s", line, out)
		}
	}
	var left MachineListDoc
	if zen.doc(&left, "machine", "list"); len(left.Machines) != 1 {
		t.Errorf("after the removal: %+v", left.Machines)
	}
	var again MachineRemoveDoc
	if zen.doc(&again, "machine", "remove", "laptop"); again.Name != "laptop" || len(again.Revoke) != 2 {
		t.Errorf("the same removal once more: %+v", again)
	}
}

// TestEveryMachineRefusalNamesWhatToRun goes through the verbs' own refusals and the ones of
// the package below, which have to keep their sentence and end with the code of a refusal.
func TestEveryMachineRefusalNamesWhatToRun(t *testing.T) {
	zen, laptop := newMachineAt(t, "zen"), newMachineAt(t, "laptop")
	join := zen.invites()
	code := join[2]
	noTerminal(t)
	for name, c := range map[string]struct {
		args []string
		code errorCode
		says string
	}{
		"no verb":                    {[]string{"machine"}, codeUsage, "wants list, invite, join, collect, rename, remove or renew"},
		"a join without its verb":    {append([]string{"machine"}, join...), codeUsage, "wants list"},
		"list takes nothing":         {[]string{"machine", "list", "x"}, codeUsage, "no argument"},
		"list has no such flag":      {[]string{"machine", "list", "--yes"}, codeUsage, "yes"},
		"invite takes nothing":       {[]string{"machine", "invite", "x"}, codeUsage, "no argument"},
		"invite has no such flag":    {[]string{"machine", "invite", "--yes"}, codeUsage, "yes"},
		"invite at a wrong place":    {[]string{"machine", "invite", "--listen", "nowhere"}, codeRefused, "--listen is"},
		"join wants more":            {[]string{"machine", "join", join[0]}, codeUsage, "relevo machine invite"},
		"join has no such flag":      {[]string{"machine", "join", "--force"}, codeUsage, "force"},
		"nobody to say yes":          {append([]string{"machine", "join"}, join...), codeUsage, "--yes"},
		"words in another order":     {[]string{"machine", "join", "--yes", code, join[1], join[0]}, codeRefused, "not a join code"},
		"another certificate":        {[]string{"machine", "join", "--yes", join[0], "sha256:" + strings.Repeat("0", 64), code}, codeRefused, "certificate"},
		"nobody is there":            {[]string{"machine", "join", "--yes", "127.0.0.1:1", join[1], code}, codeRemoteUnreachable, "reach the other machine"},
		"collect wants a name":       {[]string{"machine", "collect"}, codeUsage, "or --all"},
		"collect from an empty name": {[]string{"machine", "collect", ""}, codeUsage, "or --all"},
		"collect wants one name":     {[]string{"machine", "collect", "a", "b"}, codeUsage, "or --all"},
		"collect of one or all":      {[]string{"machine", "collect", "a", "--all"}, codeUsage, "or --all"},
		"collect has no such flag":   {[]string{"machine", "collect", "--yes"}, codeUsage, "yes"},
		"collect from nobody":        {[]string{"machine", "collect", "berlin"}, codeRefused, "relevo machine list"},
		"rename wants a name":        {[]string{"machine", "rename"}, codeUsage, "new name"},
		"rename has no such flag":    {[]string{"machine", "rename", "--yes"}, codeUsage, "yes"},
		"a name that is none":        {[]string{"machine", "rename", "a b"}, codeRefused, "letters, digits"},
		"remove wants a name":        {[]string{"machine", "remove"}, codeUsage, "name or the id"},
		"remove has no such flag":    {[]string{"machine", "remove", "--yes"}, codeUsage, "yes"},
		"a machine nobody knows":     {[]string{"machine", "remove", "berlin"}, codeRefused, "relevo machine list"},
		"a machine removes itself":   {[]string{"machine", "remove", "laptop"}, codeRefused, "is this machine"},
	} {
		t.Run(name, func(t *testing.T) {
			stdout, stderr, err := laptop.try("", c.args...)
			got := requireCLIError(t, err, c.code, "")
			if !strings.Contains(got.message, c.says) {
				t.Errorf("message %q, want %q in it", got.message, c.says)
			}
			if said := stdout + stderr + err.Error(); strings.Contains(said, code) {
				t.Errorf("the code is in what it says: %s", said)
			}
		})
	}
	// Nothing of that used the invite up.
	laptop.run(append([]string{"machine", "join", "--yes"}, join...)...)
}

// TestJoinAsks covers the question, and a code that is typed to keep it out of the process list.
func TestJoinAsks(t *testing.T) {
	zen, laptop := newMachineAt(t, "zen"), newMachineAt(t, "laptop")
	join := zen.invites()
	terminal(t)
	for _, answer := range []string{"", "\n", "n\n", "yep\n"} {
		_, stderr, err := laptop.try(answer, append([]string{"machine", "join"}, join...)...)
		_ = requireCLIError(t, err, codeRefused, "")
		if !strings.Contains(stderr, pairingIsPower) || !strings.Contains(stderr, join[0]) {
			t.Errorf("the question does not say what it is about: %s", stderr)
		}
	}
	stdout, stderr, err := laptop.try(join[2]+"\ny\n", "machine", "join", join[0], join[1])
	if err != nil {
		t.Fatalf("join with a typed code: %v", err)
	}
	if !strings.Contains(stdout, "paired with zen") || !strings.Contains(stderr, "The code") {
		t.Errorf("stdout %q, stderr %q", stdout, stderr)
	}

	noTerminal(t)
	join = zen.invites()
	_, stderr, err = laptop.try(join[2]+"\n", "machine", "join", "--yes", join[0], join[1])
	if err != nil || stderr != "" {
		t.Errorf("join with a code from a pipe: %v, stderr %q, want none", err, stderr)
	}
}

func TestInvitePrintsWhatToRun(t *testing.T) {
	zen := newMachineAt(t, "zen")
	out := zen.run("machine", "invite", "--address", "127.0.0.1:7500")
	var command []string
	for _, line := range strings.Split(out, "\n") {
		if words := strings.Fields(line); len(words) == 6 && words[0] == "relevo" {
			command = words
		}
	}
	if command == nil {
		t.Fatalf("no join command in:\n%s", out)
	}
	if to, err := pairing.ParseInvitation(command[3], command[4], command[5]); err != nil || to.Address != "127.0.0.1:7500" {
		t.Errorf("the printed command reads back as %v, %v", to, err)
	}
	if !strings.Contains(out, pairingIsPower) || !strings.Contains(out, "10 minutes") {
		t.Errorf("invite does not say what it means:\n%s", out)
	}

	machineReachable = func(_ context.Context, at pairing.Invitation) error { return errors.New("nobody at " + at.Address) }
	out, stderr, err := zen.try("", "machine", "invite", "--address", "127.0.0.1")
	if err != nil || !strings.Contains(out, "relevo machine join") || !strings.Contains(stderr, "nobody at 127.0.0.1:7433") {
		t.Errorf("an invite nobody answers for yet: %v\n%s\n%s", err, out, stderr)
	}
	var doc MachineInviteDoc
	if zen.doc(&doc, "machine", "invite", "--address", "127.0.0.1"); doc.Reachable || doc.Moved == nil {
		t.Errorf("the document %+v, want not reachable and an empty list", doc)
	}

	// A machine that joined looks for zen where it was.
	newMachineAt(t, "laptop").run(append([]string{"machine", "join", "--yes"}, zen.invites()...)...)
	if out := zen.run("machine", "invite", "--address", "127.0.0.1:7501"); !strings.Contains(out, "old one: laptop") {
		t.Errorf("a new address does not name who loses its way:\n%s", out)
	}
}

func TestInviteStartsTheDaemon(t *testing.T) {
	zen := newMachineAt(t, "zen")
	zen.use()
	starts := countStarts(t)
	out, _, err := captureOutput(t, func() error {
		verbArgs = []string{"machine", "invite"}
		return cmdMachine([]string{"invite", "--address", "127.0.0.1"})
	})
	if got := starts(); err != nil || len(got) != 1 || got[0] != machineRoot() {
		t.Errorf("starts = %v, %v, want one for this machine\n%s", got, err, out)
	}
}

// TestInviteStartsADaemonInThePlaceOfOneThatLeaves has a daemon that still holds its lock when the
// invite is stored, and then ends.
func TestInviteStartsADaemonInThePlaceOfOneThatLeaves(t *testing.T) {
	zen := newMachineAt(t, "zen")
	zen.use()
	starts := countStarts(t)
	lock, err := store.New(machineRoot()).AcquireDaemonLock()
	if err != nil {
		t.Fatal(err)
	}
	machineReachable = func(ctx context.Context, _ pairing.Invitation) error {
		if got := starts(); len(got) != 0 {
			t.Errorf("a second daemon was started beside the first: %v", got)
		}
		if err := lock.Close(); err != nil {
			t.Error(err)
		}
		for ; len(starts()) == 0; time.Sleep(time.Millisecond) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		return nil
	}
	if out, stderr, err := captureOutput(t, func() error {
		verbArgs = []string{"machine", "invite"}
		return cmdMachine([]string{"invite", "--address", "127.0.0.1"})
	}); err != nil || len(starts()) != 1 {
		t.Errorf("starts = %v, %v\n%s%s", starts(), err, out, stderr)
	}
}

// TestAMachineWithItsKeyIsTold has a machine with a copy of another one's key join it: the
// other one takes a new key, and `machine list` there says what that asks of its servers until
// they were seen to know it.
func TestAMachineWithItsKeyIsTold(t *testing.T) {
	zen, laptop := newMachineAt(t, "zen"), newMachineAt(t, "laptop")
	zen.giveServers("contabo")
	from, _ := zen.open()
	to, _ := laptop.open()
	raw, _, err := from.SecretGet(db.ClientKey)
	if err == nil {
		err = config.Open(to).PutSecret(db.ClientKey, raw)
	}
	if err != nil {
		t.Fatal(err)
	}
	join := append([]string{"machine", "join", "--yes"}, zen.invites()...)
	_, _, err = laptop.try("", join...)
	if got := requireCLIError(t, err, codeRefused, ""); !strings.Contains(got.message, "run the same command once more") {
		t.Errorf("message %q", got.message)
	}
	laptop.run(join...)

	self, err := pairing.New(from, filepath.Join(zen.home, "state", "relevo"), config.Open(from)).Self()
	if err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("on contabo: relevo serve enroll --label zen --key %q\n", keys.MarshalPublic(self.Key.Public, "zen"))
	if out := zen.run("machine", "list"); !strings.Contains(out, line) {
		t.Errorf("machine list prints no %q:\n%s", line, out)
	}
	if out := laptop.run("machine", "list"); strings.Contains(out, "enroll") {
		t.Errorf("the machine that kept its key is told to enroll:\n%s", out)
	}

	zen.use()
	rt, err := newRuntime()
	if err != nil {
		t.Fatal(err)
	}
	if err := noteEnrolled(rt, []relevo.ServerProbe{{Name: "contabo", State: "not enrolled"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(zen.run("machine", "list"), line) {
		t.Error("a server that does not know the new key is no longer named")
	}
	if err := noteEnrolled(rt, []relevo.ServerProbe{{Name: "contabo", State: "enrolled"}}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(zen.run("machine", "list"), line) {
		t.Error("a server that knows the new key is still named")
	}
}

// TestServerListNotesWhoKnowsTheNewKey asks a server that knows this machine: the list is the
// result whether the note of it can be saved or not.
func TestServerListNotesWhoKnowsTheNewKey(t *testing.T) {
	zen := newMachineAt(t, "zen")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"label":"zen"}`)) // the list says when nothing arrived
	}))
	t.Cleanup(srv.Close)
	d, _ := zen.open()
	raw, err := json.Marshal(map[string]remote.ServerEntry{"contabo": {URL: srv.URL, Fingerprint: keys.Fingerprint(srv.Certificate().Raw)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.Open(d).PutDoc(config.Doc{config.Servers: raw}); err != nil {
		t.Fatal(err)
	}

	if err := d.KVPut("machine.enroll", []byte(`"no list"`)); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := zen.try("", "config", "server", "list")
	if err != nil || !strings.Contains(out, "enrolled as zen") || !strings.Contains(stderr, "relevo machine list") {
		t.Errorf("with no way to note it: %v\n%s\n%s", err, out, stderr)
	}
	out, stderr, err = zen.try("", "config", "server", "list", "--json")
	if err != nil || !strings.Contains(out, "enrolled") || stderr != "" {
		t.Errorf("as a document: %v\n%s\n%s, want nothing on stderr", err, out, stderr)
	}

	if err := d.KVPut("machine.enroll", []byte(`["contabo"]`)); err != nil {
		t.Fatal(err)
	}
	if out := zen.run("machine", "list"); !strings.Contains(out, "on contabo: relevo serve enroll") {
		t.Errorf("before the server was asked:\n%s", out)
	}
	zen.run("config", "server", "list")
	if out := zen.run("machine", "list"); strings.Contains(out, "contabo") {
		t.Errorf("after it answered:\n%s", out)
	}
}

// TestRecordLeavesOutTheJoinCode covers the failures that a bug report takes along.
func TestRecordLeavesOutTheJoinCode(t *testing.T) {
	docsEnv(t)
	code := pairing.NewInvite(time.Now()).Code.Text()
	for _, args := range [][]string{
		{"machine", "join", "127.0.0.1:7433", "sha256:0", code, "--yes"},
		{"machine", code},
	} {
		recordInternal(args, fail(codeInternal, "boom"))
		e, ok, err := bugreport.ReadLastError(filepath.Dir(lastErrorSlot(t)))
		if err != nil || !ok {
			t.Fatalf("ReadLastError: %v (ok=%v)", err, ok)
		}
		if said := fmt.Sprintf("%+v", e); strings.Contains(said, code) || e.Argv[0] != "machine" {
			t.Errorf("the record of %d words: %s", len(args), said)
		}
	}
}

func TestMachineErrorCodes(t *testing.T) {
	own := fail(codeUsage, "as it is")
	for name, c := range map[string]struct {
		err  error
		want errorCode
	}{
		"its own":           {own, codeUsage},
		"a refusal":         {fmt.Errorf("x: %w", pairing.ErrSameName), codeRefused},
		"no answer":         {fmt.Errorf("x: %w", &url.Error{Op: "Post", URL: "https://a", Err: http.ErrServerClosed}), codeRemoteUnreachable},
		"it failed there":   {fmt.Errorf("%w: %w", pairing.ErrUnfinished, pairing.ErrFailedThere), codeNotAvailable},
		"this machine's":    {errors.New("disk"), codeInternal},
		"a setting is none": {fmt.Errorf("x: %w", config.ErrInvalidValue), codeConfigInvalid},
	} {
		got := machineError(c.err)
		_ = requireCLIError(t, got, c.want, "")
		if !errors.Is(got, c.err) && c.want != codeInternal {
			t.Errorf("%s: the cause is lost", name)
		}
	}
	if err := machineError(exitCodeErr{code: 1}); !errors.Is(err, exitCodeErr{code: 1}) {
		t.Errorf("an exit code alone is %v", err)
	}
	if err := machineError(nil); err != nil {
		t.Errorf("no failure is %v", err)
	}
}

func TestContractMachineDocs(t *testing.T) {
	code, err := pairing.ParseCode("AAAQEAYEAUDAOCAJBIFQYDIOB4")
	if err != nil {
		t.Fatal(err)
	}
	synced := time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)
	zen := pairing.Peer{ID: "m_zen", Name: "zen", Address: "192.168.1.7:7433"}
	for golden, doc := range map[string]any{
		"machine-list-json": machineListDocOf([]pairing.Machine{
			{Peer: pairing.Peer{ID: "m_laptop", Name: "laptop"}, State: pairing.This},
			{Peer: zen, State: pairing.Paired},
			{Peer: pairing.Peer{ID: "m_old"}, State: pairing.JoinAgain},
		}, []view.MachineStatus{{ID: "m_zen", Name: "zen", SyncedAt: &synced, SyncedAgo: "2m", Behind: 3, Ahead: 1}}, []string{"contabo"}, "ed25519 AAAA laptop"),
		"machine-invite-json": machineInviteDocOf(pairing.Offered{
			Invitation: pairing.Invitation{Address: zen.Address, Fingerprint: "sha256:0f1e", Code: code},
			ExpiresAt:  time.Date(2026, 9, 29, 12, 10, 0, 0, time.UTC),
		}, true),
		"machine-join-json": machineJoinDocOf(zen),
		"machine-collect-json": MachineCollectDoc{Sources: []MachineCollected{
			machineCollectedOf("contabo", relevo.HistoryCollected{
				Held: 12, Waiting: 3, WaitingFor: []string{"zen"}, Left: map[string]int{"zen takes it": 4},
				Problems: []store.CollectProblem{{Binding: "api", Round: 2, Reason: "binding \"api\" names no repository here to put the round's commits in"}},
			}, nil),
			machineCollectedOf("berlin", relevo.HistoryCollected{}, client.ErrNoHistory),
		}},
		"machine-rename-json": MachineRenameDoc{ID: "m_laptop", Name: "laptop", OldName: "arch"},
		"machine-remove-json": machineRemoveDocOf(pairing.Gone{ID: "m_zen", Name: "zen", Client: "SHA256:2b3c4d5e6f70", Servers: []string{"contabo"}}),
		"machine-renew-json": machineRenewDocOf(&convert.Renewed{
			ID: "m_new", Name: "laptop", Key: keys.MarshalPublic(bytes.Repeat([]byte{1}, 32), ""), OldID: "m_laptop", OldKey: keys.MarshalPublic(bytes.Repeat([]byte{2}, 32), ""),
			Folder: "/state/relevo/.stores.renewed-20260929T121000.000Z", Bindings: 3, Rounds: 41, Uncollected: 2, Servers: []string{"contabo"},
		}),
	} {
		t.Run(golden, func(t *testing.T) { assertGolden(t, golden, encodeDoc(t, doc)) })
	}
}
