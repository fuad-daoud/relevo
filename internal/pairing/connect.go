package pairing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"net/http"

	"github.com/fuad-daoud/relevo/internal/remote"
)

// Exchange is what two paired machines have to say to each other. This package finds out who the
// other one is, and keeps everybody else out.
type Exchange interface {
	// Answer answers a request of a paired machine, whose body is read already. The context of the
	// request ends when the listener is to stop.
	Answer(machine string, w http.ResponseWriter, r *http.Request)
	// Keep stays in touch with a machine that this one joined, until ctx ends. send signs a
	// request and sends it to that machine alone. target is a path with its query.
	Keep(ctx context.Context, machine string, send func(ctx context.Context, method, target string, body []byte) (*http.Response, error))
}

// connections are the machines that this one stays connected to, by their id.
type connections map[string]connection

type connection struct {
	peer Peer
	// end returns once nothing is sent or stored any more.
	end func()
}

// keep ends the connections that are not to one of these peers any more, or to another address.
func (c connections) keep(peers []Peer) {
	stay := map[string]bool{}
	for _, v := range peers {
		on, ok := c[v.ID]
		stay[v.ID] = ok && v.Dials && len(v.Key) > 0 && on.peer.Address == v.Address && on.peer.Fingerprint == v.Fingerprint
	}
	for id, on := range c {
		if !stay[id] {
			on.end()
			delete(c, id)
		}
	}
}

// connect follows the peers as they are stored. One whose join did not finish has no key, and is
// left alone until it has.
func (p *Pairing) connect(ctx context.Context, on connections, peers []Peer) {
	on.keep(peers)
	for _, v := range peers {
		if _, ok := on[v.ID]; !ok && v.Dials && len(v.Key) > 0 && p.Exchange != nil {
			on[v.ID] = p.stayConnected(ctx, v)
		}
	}
}

func (p *Pairing) stayConnected(ctx context.Context, to Peer) connection {
	ctx, cancel := context.WithCancel(ctx)
	over := make(chan struct{})
	client := pinnedClient(to.Fingerprint)
	go func() {
		defer close(over)
		defer client.CloseIdleConnections()
		p.Exchange.Keep(ctx, to.ID, func(ctx context.Context, method, target string, body []byte) (*http.Response, error) {
			self, err := p.Self()
			if err != nil {
				return nil, err
			}
			nonce, err := remote.NewNonce()
			if err != nil {
				return nil, err
			}
			req, err := http.NewRequestWithContext(ctx, method, "https://"+to.Address+target, bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			sum := sha256.Sum256(body)
			req.Header = remote.Sign(self.Key, Audience(to.ID), method, target, sum[:], p.now(), nonce)
			return client.Do(req)
		})
	}()
	return connection{peer: to, end: func() {
		cancel()
		<-over
	}}
}
