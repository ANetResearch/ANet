//go:build !no_p2p

// Package p2p is the peer-to-peer transport module: module.Transport over the node's peer stack
// (internal/peerlink, connectivity v2 4.1.2 and 4.4). The stack runs in the node process and is
// shared by every identity the node hosts; this module is one identity's view of it. It dials only
// the locator of the newest usable PeerCred the identity holds from the recipient (SSR-P3), and
// says a recipient is reachable only when the recipient can admit this node: the identity issued
// it a PeerCred of the node's current endpoint that it confirmed by dack (4.4.1, SR-13).
//
// Receiving needs nothing here: the node's peer dispatch hands an envelope for this identity to its
// receive pipeline directly (nodesvc.PeerIdentity.PeerReceive).
//
// The build tag no_p2p removes this package, internal/peerlink and go-iroh from the binary.
package p2p

import (
	"bytes"
	"context"
	"fmt"

	"github.com/ANetResearch/ANet/module"
)

const name = "p2p"

func init() {
	module.Register(name, func(raw []byte) (module.Module, error) {
		// The 0.3.x keys (socket, advertise, lan, dial_timeout_ms) are dropped by the migration and
		// refused as removed settings (config.go); peer-to-peer is set in node.json peer.*. Anything
		// else under modules.p2p is refused here.
		if t := bytes.TrimSpace(raw); len(t) != 0 && !bytes.Equal(t, []byte("{}")) && !bytes.Equal(t, []byte("null")) {
			return nil, fmt.Errorf("modules.p2p takes no settings in 0.4.0; peer-to-peer is configured in node.json peer.* (anet node peer)")
		}
		return &Module{}, nil
	})
}

// Module registers the peer transport.
type Module struct {
	tr *Transport
}

func (m *Module) Name() string { return name }

func (m *Module) Start(_ context.Context, h module.Host) error {
	th, ok := h.(module.TransportHost)
	if !ok {
		return fmt.Errorf("host does not accept transports")
	}
	m.tr = NewTransport(th)
	th.RegisterTransport(m.tr)
	return nil
}

func (m *Module) Stop(context.Context) error { return nil }
