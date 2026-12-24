package pairing

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/refusal"
)

const (
	connectTimeout = 10 * time.Second
	// answerTimeout leaves the inviter time to sign all it wrote again, which it
	// does before it answers a machine that has its key.
	answerTimeout = 2 * time.Minute
)

// Join pairs this machine with the one that made the invitation, and saves it
// once that machine has proved that it holds the code too.
func Join(ctx context.Context, store JoinerStore, now func() time.Time, to Invitation) (Peer, error) {
	self, err := store.Self()
	if err != nil {
		return Peer{}, fmt.Errorf("read this machine's identity: %w", err)
	}
	if err := self.check(); err != nil {
		return Peer{}, err
	}
	nonce := make([]byte, nonceSize)
	_, _ = rand.Read(nonce) // never fails: it ends the process instead
	mine := greetingOf(self, nonce)
	mine.Version = self.Version

	client := pinnedClient(to.Fingerprint)
	defer client.CloseIdleConnections()
	var theirs greeting
	if err := post(ctx, client, to.Address, HelloPath, mine, &theirs); err != nil {
		return Peer{}, err
	}
	inviter, ok := theirs.party()
	if !ok {
		return Peer{}, ErrBadAnswer
	}
	p := Peer{
		ID: inviter.ID, Name: inviter.Name, Key: inviter.Key,
		Address: to.Address, Fingerprint: to.Fingerprint, Dials: true, PairedAt: now(),
	}
	// This has to come before the proof, which makes the other machine save this one.
	known, err := store.Peers()
	if err != nil {
		return Peer{}, fmt.Errorf("read the known machines: %w", err)
	}
	switch spent, named := clash(known, p); {
	case spent:
		return Peer{}, ErrSpentHere
	case named:
		return Peer{}, ErrKnownHere
	}

	joiner, _ := mine.party()
	t := transcript(to.Fingerprint, joiner, inviter)
	if err := exchangeProofs(ctx, client, to, self, inviter, t); err != nil {
		return Peer{}, err
	}
	err = store.SavePeer(p, self.Key.Public)
	if errors.Is(err, ErrStartAgain) {
		// The other machine let in the key the hello carried, and refuses this id with
		// another key for good.
		return Peer{}, refusal.New("this machine took a new key while it joined, and %s let in the one before; "+
			"run `relevo machine remove %s` there, and this machine has to become a new one, with `relevo machine renew`", inviter.Name, self.Name)
	}
	if err != nil {
		return Peer{}, fmt.Errorf("%w: %w", ErrUnfinished, err)
	}
	return p, nil
}

func exchangeProofs(ctx context.Context, client *http.Client, to Invitation, self Self, inviter party, t [32]byte) error {
	req := proveRequest{Nonce: inviter.Nonce, proof: prove(to.Code, asJoiner, self.Key, t)}
	var answer proof
	err := post(ctx, client, to.Address, ProvePath, req, &answer)
	var other *versionError
	switch {
	case errors.As(err, &other):
		older := inviter.Name
		if self.Version < other.inviter {
			older = "this machine"
		}
		return fmt.Errorf("%w: %s speaks %d, this machine %d; upgrade %s", ErrVersion, inviter.Name, other.inviter, self.Version, older)
	case errors.Is(err, ErrOtherCertificate):
		return err // the proof was not sent
	case errors.Is(err, ErrStartAgain) && inviter.Key.Equal(self.Key.Public):
		return fmt.Errorf("%w: %s had the same key as this machine and has a new one now; "+
			"`relevo machine list` there says what to run on each server", err, inviter.Name)
	case err != nil && reasonOf(err) == reasonInternal:
		return fmt.Errorf("%w: %w", ErrUnfinished, err)
	case err != nil:
		return err
	case !answer.proves(to.Code, asInviter, inviter.Key, t):
		return ErrUnproven
	}
	return nil
}

// pinnedClient talks only to the holder of one certificate. The check runs inside
// the handshake, so no request is written before it passed. The zero Transport
// uses no proxy, and a redirect is not followed but read as an answer.
func pinnedClient(fingerprint string) *http.Client {
	return &http.Client{
		Timeout:       answerTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialContext:            (&net.Dialer{Timeout: connectTimeout}).DialContext,
			TLSHandshakeTimeout:    connectTimeout,
			MaxResponseHeaderBytes: maxBody,
			DisableCompression:     true,
			TLSClientConfig:        pinned(fingerprint),
		},
	}
}

func pinned(fingerprint string) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		// The pin replaces the names and the issuer: the certificate is
		// self-signed and the address may be any the owner reaches.
		InsecureSkipVerify: true,
		VerifyConnection: func(s tls.ConnectionState) error {
			if len(s.PeerCertificates) == 0 || keys.Fingerprint(s.PeerCertificates[0].Raw) != fingerprint {
				return ErrOtherCertificate
			}
			return nil
		},
	}
}

// post sends one request and reads the answer into answer. A refusal comes back
// as this machine's own error for the word that was sent.
func post(ctx context.Context, client *http.Client, address, path string, body, answer any) error {
	raw, _ := json.Marshal(body) // texts, numbers and bytes always encode
	target := url.URL{Scheme: "https", Host: address, Path: path}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if errors.Is(err, ErrOtherCertificate) {
		return ErrOtherCertificate
	}
	if err != nil {
		return fmt.Errorf("reach the other machine: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(got) > maxBody {
		return ErrBadAnswer
	}
	if resp.StatusCode == http.StatusOK {
		if json.Unmarshal(got, answer) != nil {
			return ErrBadAnswer
		}
		return nil
	}
	var refused refusalBody
	if json.Unmarshal(got, &refused) != nil {
		return ErrBadAnswer
	}
	if err := errorOf(refused.Refused); !errors.Is(err, ErrVersion) {
		return err
	}
	return &versionError{inviter: refused.Version}
}
