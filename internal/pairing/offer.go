package pairing

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/refusal"
)

// The listener has a certificate of its own, not the one of `relevo serve`: a machine can be
// both, and what knows one by its certificate must not take it for the other.
const (
	tlsCertSecret = "machine.tls.cert"
	tlsKeySecret  = "machine.tls.key"
)

// listenKey is the kv row with the place of the listener. It outlives the invite it was
// written for, because the machines that joined connect there.
const listenKey = "machine.listen"

const defaultPort = "7433"

// place is where the listener is.
type place struct {
	// Listen is what it binds, and Address what the other machine connects to.
	Listen  string `json:"listen"`
	Address string `json:"address"`
}

// network is what this package asks of the machine it runs on.
type network struct {
	// addresses returns the addresses of the interfaces that are up.
	addresses func() ([]netip.Addr, error)
	listen    func(address string) (net.Listener, error)
}

var realNetwork = network{
	addresses: interfaceAddresses,
	listen:    func(address string) (net.Listener, error) { return net.Listen("tcp", address) },
}

func interfaceAddresses() ([]netip.Addr, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, i := range interfaces {
		if i.Flags&net.FlagUp == 0 {
			continue
		}
		addresses, err := i.Addrs()
		if err != nil {
			return nil, err
		}
		for _, a := range addresses {
			if p, err := netip.ParsePrefix(a.String()); err == nil {
				out = append(out, p.Addr().Unmap())
			}
		}
	}
	return out, nil
}

// OfferOptions are the flags of `relevo machine invite`.
type OfferOptions struct {
	// Address is what the other machine connects to, with or without a port. Empty, it is
	// the one in use, or else the first private one of this machine.
	Address string
	// Listen is what the listener binds, <host>:<port>. Empty, it is Address alone.
	Listen string
}

// Offered is an invite that was made.
type Offered struct {
	Invitation
	ExpiresAt time.Time
	// Moved names the machines that connect to another address than this invite's. They do
	// not find this one any more until they join again.
	Moved []string
}

// Offer makes an invite in the place of the last one. The listener starts with it, in the
// daemon, so nothing is listening before the first call.
func (p *Pairing) Offer(o OfferOptions) (Offered, error) {
	self, err := p.Self()
	if err != nil {
		return Offered{}, err
	}
	if err := self.check(); err != nil {
		return Offered{}, err
	}
	if err := p.ready(); err != nil {
		return Offered{}, err
	}
	dialing, err := p.dialing()
	if err != nil {
		return Offered{}, err
	}
	last, _, err := p.place()
	if err != nil {
		return Offered{}, err
	}
	at, err := p.choosePlace(o, last, len(dialing) > 0)
	if err != nil {
		return Offered{}, err
	}
	raw, _ := json.Marshal(at) // texts always encode
	fingerprint, err := p.certificate()
	if err != nil {
		return Offered{}, err
	}
	invite := NewInvite(p.now())
	if err := p.db.Private().Tx(func(t *db.Tx) error {
		return errors.Join(t.KVPut(listenKey, raw), t.InvitePut(invite.row()))
	}); err != nil {
		return Offered{}, err
	}
	out := Offered{Invitation: Invitation{Address: at.Address, Fingerprint: fingerprint, Code: invite.Code}, ExpiresAt: invite.ExpiresAt}
	if at.Address != last.Address {
		for _, d := range dialing {
			out.Moved = append(out.Moved, d.Name)
		}
	}
	return out, nil
}

// dialing returns the peers that connect to this machine.
func (p *Pairing) dialing() ([]Peer, error) {
	trusted, err := p.trusted()
	if err != nil {
		return nil, err
	}
	var out []Peer
	for _, t := range trusted {
		if !t.Dials {
			out = append(out, t)
		}
	}
	return out, nil
}

func (p *Pairing) place() (at place, ok bool, err error) {
	raw, ok, err := p.db.KVGet(listenKey)
	if err != nil || !ok {
		return place{}, false, err
	}
	if err := json.Unmarshal(raw, &at); err != nil {
		return place{}, false, fmt.Errorf("where this machine listens: %w", err)
	}
	return at, true, nil
}

// choosePlace keeps the last place while machines connect to it and nobody asks for another.
func (p *Pairing) choosePlace(o OfferOptions, last place, inUse bool) (place, error) {
	own, err := p.net.addresses()
	if err != nil {
		return place{}, fmt.Errorf("this machine's addresses: %w", err)
	}
	if o == (OfferOptions{}) && inUse && binds(last.Listen, own) {
		return last, nil
	}
	listenHost, port := "", defaultPort
	if o.Listen != "" {
		if listenHost, port, err = net.SplitHostPort(o.Listen); err != nil || !binds(o.Listen, own) {
			return place{}, refusal.New("--listen is <address>:<port> with an address of this machine, or :<port> for all of them")
		}
	}
	address := o.Address
	switch {
	case address != "":
		if _, _, err := net.SplitHostPort(address); err != nil {
			address = net.JoinHostPort(address, port)
		}
	case listenHost != "" && !unspecified(listenHost):
		address = o.Listen
	default:
		first, ok := firstPrivate(own)
		if !ok {
			return place{}, refusal.New("this machine has no private address; say where the other one reaches it with --address <host>")
		}
		address = net.JoinHostPort(first.String(), port)
	}
	if !dialable(address) {
		return place{}, refusal.New("--address is a host name or an address, with or without :<port>")
	}
	if o.Listen != "" {
		return place{Listen: o.Listen, Address: address}, nil
	}
	if !binds(address, own) {
		return place{}, refusal.New("%s is no address of this machine; say what it has to listen on with --listen <address>:<port>", address)
	}
	return place{Listen: address, Address: address}, nil
}

// binds says whether this machine can listen on address. A name is none it can: which
// address it stands for can change.
func binds(address string, own []netip.Addr) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return false
	}
	if unspecified(host) {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	for _, a := range own {
		if a.WithZone("") == ip {
			return true
		}
	}
	return false
}

func unspecified(host string) bool {
	ip, err := netip.ParseAddr(host)
	return host == "" || (err == nil && ip.IsUnspecified())
}

// firstPrivate prefers IPv4, which the other machine is surer to have too.
func firstPrivate(own []netip.Addr) (netip.Addr, bool) {
	for _, four := range []bool{true, false} {
		for _, a := range own {
			if a.IsPrivate() && a.Is4() == four {
				return a, true
			}
		}
	}
	return netip.Addr{}, false
}

// certificate returns the fingerprint of the listener's certificate, made at the first call
// and kept: every machine that joined knows this one by it.
func (p *Pairing) certificate() (fingerprint string, err error) {
	if pair, ok, err := p.tlsPair(); err != nil || ok {
		if err != nil {
			return "", err
		}
		return keys.Fingerprint(pair.Certificate[0]), nil
	}
	made, err := keys.SelfSigned(nil, p.now())
	if err != nil {
		return "", err
	}
	err = p.db.Private().Tx(func(t *db.Tx) error {
		_, cert, err := t.SecretGet(tlsCertSecret)
		if err != nil || cert {
			return err // another process made one meanwhile
		}
		return errors.Join(t.SecretPut(tlsCertSecret, made.CertPEM, p.now()), t.SecretPut(tlsKeySecret, made.KeyPEM, p.now()))
	})
	if err != nil {
		return "", err
	}
	pair, ok, err := p.tlsPair()
	if err != nil || !ok {
		return "", errors.Join(errors.New("this machine's certificate was not saved"), err)
	}
	return keys.Fingerprint(pair.Certificate[0]), nil
}

func (p *Pairing) tlsPair() (pair tls.Certificate, ok bool, err error) {
	cert, hasCert, certErr := p.db.SecretGet(tlsCertSecret)
	key, hasKey, keyErr := p.db.SecretGet(tlsKeySecret)
	if err := errors.Join(certErr, keyErr); err != nil || !hasCert && !hasKey {
		return pair, false, err
	}
	pair, err = tls.X509KeyPair(cert, key)
	if err != nil {
		return pair, false, fmt.Errorf("this machine's certificate cannot be used: %w", err)
	}
	return pair, true, nil
}

// Reachable waits until the listener of an invitation answers at its address, as the other
// machine will look for it, or ctx ends. It sends nothing but the start of the connection.
func Reachable(ctx context.Context, at Invitation) error {
	dialer := &tls.Dialer{Config: pinned(at.Fingerprint)}
	for {
		conn, err := dialer.DialContext(ctx, "tcp", at.Address)
		if err == nil {
			_ = conn.Close() // it was there
			return nil
		}
		if errors.Is(err, ErrOtherCertificate) {
			return err // something else is, and stays, in that place
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(reachableEvery):
		}
	}
}

const reachableEvery = 200 * time.Millisecond

// Join pairs this machine with the one that made the invitation.
func (p *Pairing) Join(ctx context.Context, to Invitation) (Peer, error) {
	if err := p.ready(); err != nil {
		return Peer{}, err
	}
	return Join(ctx, p, p.now, to)
}
