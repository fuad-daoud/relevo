package pairing

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/remote"
)

const (
	// maxPeerBody bounds the body of a request that is not of a join. It is only read for a
	// machine that says it is a paired one.
	maxPeerBody = 64 << 10
	// drainTime is how long the listener waits for its requests once it is to stop. It is well
	// under the five seconds that `relevo daemon stop` waits for the daemon.
	drainTime = 2 * time.Second
)

// Audience is what a request to the machine with that id is signed for. No server has an
// audience like it, so a request to the one is never one to the other, though this machine
// signs both with the same key.
func Audience(machine string) string { return "machine:" + machine }

// Listen answers the machines that were paired with this one, and the two requests of a join,
// at addr until ctx ends.
func (p *Pairing) Listen(ctx context.Context, addr string) error {
	l, err := p.bind(addr)
	if err != nil {
		return err
	}
	return l.serve(ctx)
}

// listener is one that is bound, and answers once it is served.
type listener struct {
	net.Listener
	srv *http.Server
	// sock is what it accepts on, which Run closes before the drain.
	sock net.Listener
}

func (p *Pairing) bind(addr string) (listener, error) {
	pair, ok, err := p.tlsPair()
	if err != nil {
		return listener{}, err
	}
	if !ok {
		return listener{}, errors.New("this machine has no certificate before its first invite")
	}
	handler, err := p.handler(keys.Fingerprint(pair.Certificate[0]))
	if err != nil {
		return listener{}, err
	}
	ln, err := p.net.listen(addr)
	if err != nil {
		return listener{}, err
	}
	return listener{sock: ln, Listener: tls.NewListener(ln, &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}}), srv: &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// A machine with this one's key waits while all this one wrote is signed again.
		WriteTimeout:   answerTimeout + 30*time.Second,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 16 << 10,
		// Anyone who reaches the port can fill the log with handshakes that fail.
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}}, nil
}

// serve answers until ctx ends, and then for drainTime at most. A request that takes longer
// can still be at work in the stores when serve has returned. That is no more than a process
// which ends there: each step of a join leaves what the same commands finish.
func (l listener) serve(ctx context.Context) error {
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(stopped)
		drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainTime)
		defer cancel()
		if l.srv.Shutdown(drain) != nil {
			_ = l.srv.Close() // what is left has had its time
		}
	})
	err := l.srv.Serve(l.Listener)
	if !stop() {
		<-stopped
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return fmt.Errorf("listen on %s: %w", l.Addr(), err)
}

func (p *Pairing) handler(fingerprint string) (http.Handler, error) {
	self, err := p.Self()
	if err != nil {
		return nil, err
	}
	inviter, err := NewInviter(p, fingerprint, p.now)
	if err != nil {
		return nil, err
	}
	join := inviter.Handler()
	paired := p.onlyPaired(Audience(self.ID), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		refuse(w, http.StatusNotFound, remote.CodeNotFound, "not found")
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && (r.URL.Path == HelloPath || r.URL.Path == ProvePath) {
			join.ServeHTTP(w, r)
			return
		}
		paired.ServeHTTP(w, r)
	}), nil
}

// onlyPaired lets a request of a paired machine through to next. Every other one gets the
// same answer, which says nothing of who is known here. Only a machine that signed with its
// key is told that its clock is wrong.
func (p *Pairing) onlyPaired(audience string, next http.Handler) http.Handler {
	// Twice, because a request of a clock that is ahead is good for that much longer.
	nonces := remote.NewNonceWindow(2 * remote.MaxClockSkew)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Before the body, which nobody unknown can make this machine read.
		if _, status := p.lookup(remote.ClientID(r.Header.Get(remote.HeaderClient))); status != remote.KeyActive {
			refuseUnknown(w)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPeerBody))
		if err != nil {
			refuse(w, http.StatusRequestEntityTooLarge, remote.CodeTooLarge, "the request cannot be read")
			return
		}
		sum := sha256.Sum256(body)
		_, err = remote.Verify(r.Header, r.Method, r.URL.RequestURI(), sum[:], p.now(), p.lookup, nonces, []string{audience})
		if errors.Is(err, remote.ErrStale) {
			refuse(w, http.StatusUnauthorized, remote.CodeOf(err), err.Error())
			return
		}
		if err != nil {
			refuseUnknown(w)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

// lookup returns the key of a paired machine. It reads the stores every time, so that a
// machine that was taken out is refused at once, on a connection that is open too.
func (p *Pairing) lookup(id remote.ClientID) (ed25519.PublicKey, remote.KeyStatus) {
	if id == "" {
		return nil, remote.KeyUnknown
	}
	trusted, err := p.trusted()
	if err != nil {
		slog.Error("a machine was refused: the paired machines cannot be read", "error", err)
		return nil, remote.KeyUnknown
	}
	for _, t := range trusted {
		if remote.IDOf(t.Key) == id {
			return t.Key, remote.KeyActive
		}
	}
	return nil, remote.KeyUnknown
}

func refuseUnknown(w http.ResponseWriter) {
	// Without it the server would wait for the rest of the body before it answers.
	w.Header().Set("Connection", "close")
	refuse(w, http.StatusUnauthorized, remote.CodeOf(remote.ErrUnknownClient), "not a paired machine")
}

func refuse(w http.ResponseWriter, status int, code remote.Code, message string) {
	writeAnswer(w, status, remote.ErrorBody{Code: code, Message: message})
}

// Run keeps the listener as the stores want it until ctx ends: on while an invite is valid or
// a peer connects to this one, off otherwise, and at the place the last invite named.
func (p *Pairing) Run(ctx context.Context) {
	if err := p.settle(); err != nil {
		slog.Error("this machine's new key is not in its place", "error", err)
	}
	tick := time.NewTicker(p.every)
	defer tick.Stop()
	var on listening
	defer on.stop()
	said := ""
	for {
		err := p.follow(ctx, &on)
		switch now := fmt.Sprint(err); {
		case err == nil:
			said = ""
		case now != said:
			// Once for each failure: it is tried again at every tick.
			slog.Error("other machines cannot reach this one", "error", err)
			said = now
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// listening is the listener that runs, with no cancel when there is none.
type listening struct {
	at     string
	cancel context.CancelFunc
	sock   net.Listener
	// ended has the error it ended with.
	ended chan error
}

func (l *listening) stop() {
	if l.cancel != nil {
		l.cancel()
		<-l.ended
	}
	*l = listening{}
}

func (p *Pairing) follow(ctx context.Context, on *listening) error {
	at, err := p.wanted()
	if err != nil {
		return err
	}
	if on.cancel != nil {
		select {
		case err := <-on.ended:
			on.cancel()
			*on = listening{}
			return err
		default:
		}
	}
	if at == on.at {
		return nil
	}
	if on.cancel != nil {
		if at == "" {
			if off, err := p.quiet(on); err != nil || !off {
				return err
			}
		}
		slog.Info("no longer listening for other machines", "address", on.at)
	}
	on.stop()
	if at == "" {
		return nil
	}
	l, err := p.bind(at)
	if err != nil {
		return err
	}
	listenCtx, cancel := context.WithCancel(ctx)
	*on = listening{at: at, cancel: cancel, sock: l.sock, ended: make(chan error, 1)}
	go func(ended chan<- error) { ended <- l.serve(listenCtx) }(on.ended)
	slog.Info("listening for other machines", "address", at)
	return nil
}

// wanted is where to listen, empty for nowhere. An invite that ran out is deleted, so its code
// is kept no longer than it is good for.
func (p *Pairing) wanted() (string, error) {
	invite, ok, err := p.Invite()
	if err != nil {
		return "", err
	}
	open := ok && invite.Valid(p.now())
	if ok && !open {
		drop := func(Invite) (Invite, bool) { return Invite{}, false }
		if err := p.ChangeInvite(invite.ID, drop); err != nil && !errors.Is(err, ErrNoInvite) {
			return "", err
		}
	}
	if on, err := p.needed(open); err != nil || !on {
		return "", err
	}
	at, _, err := p.place()
	return at.Listen, err
}

// needed says whether the listener has to be on: for a valid invite, or a peer that connects.
func (p *Pairing) needed(invited bool) (bool, error) {
	if invited {
		return true, nil
	}
	peers, err := p.peersIn()
	return slices.ContainsFunc(peers, func(v Peer) bool { return !v.Dials }), err
}

// quiet closes the listener's socket if it is still not needed, inside a write transaction of
// the database the invite is stored in. An invite stored after wanted read it is seen here, and
// one stored later finds the socket closed already, so whatever answers it stays: `relevo
// machine invite` waits for an answer. The drain comes after the commit, because a join it lets
// finish writes there too.
func (p *Pairing) quiet(on *listening) (bool, error) {
	off := false
	err := p.db.Private().Tx(func(t *db.Tx) error {
		row, ok, err := t.InviteGet()
		if err != nil {
			return err
		}
		invited := false
		if ok {
			invite, err := inviteOf(row)
			if err != nil {
				return err
			}
			invited = invite.Valid(p.now())
		}
		if need, err := p.needed(invited); err != nil || need {
			return err
		}
		on.cancel()
		_ = on.sock.Close() // the file is let go whatever close says, and the drain cannot do more
		off = true
		return nil
	})
	return off, err
}

// Waiting says whether this machine has to stay up for others: it is paired with one, or has an
// invite that is valid.
func (p *Pairing) Waiting() (bool, error) {
	invite, ok, err := p.Invite()
	if err != nil || ok && invite.Valid(p.now()) {
		return err == nil, err
	}
	peers, err := p.peersIn()
	return len(peers) > 0, err
}

// peersIn returns the peers that were not taken out. One whose join is not finished is among
// them: the listener that answers its join must not go off between the invite that is used and
// the key that is saved.
func (p *Pairing) peersIn() ([]Peer, error) {
	known, err := p.known()
	if err != nil {
		return nil, err
	}
	var out []Peer
	for _, k := range known {
		if k.paired && k.State != Removed {
			out = append(out, k.Peer)
		}
	}
	return out, nil
}
