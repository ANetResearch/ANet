package node

// services.go: the per-identity view of the node (nodesvc.IdentityHost), the peer stack's start,
// and the status documents of the control API (3.5.4) and of anet status --json (3.5.5).

import (
	"context"
	"crypto/ed25519"
	"encoding/base32"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ANetResearch/ANet/internal/daemon"
	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
	"github.com/ANetResearch/ANet/internal/version"
)

// identityHost is nodesvc.IdentityHost for one hosted identity.
type identityHost struct {
	n *Node
	h *hosted
}

var _ nodesvc.IdentityHost = (*identityHost)(nil)

func (ih *identityHost) Name() string          { return ih.h.name }
func (ih *identityHost) Hubs() nodesvc.HubPool { return ih.n.hubs }
func (ih *identityHost) AttachPeer(p nodesvc.PeerIdentity) {
	ih.n.adm.attach(ih.h.name, p, ih.h.ownerCtx(ih.n))
	ih.n.peerAdmission()
}
func (ih *identityHost) DetachPeer() {
	ih.n.adm.detach(ih.h.name)
	ih.n.peerAdmission()
}
func (ih *identityHost) PeerAdmissionChanged() {
	ih.n.adm.changed(ih.h.name)
	ih.n.peerAdmission()
}

func (ih *identityHost) Peer() nodesvc.PeerStack {
	if ih.n.peerStateNow() != "running" {
		return nil
	}
	return ih.n.peerNow()
}

func (ih *identityHost) Summary(context.Context) nodesvc.NodeSummary {
	return nodesvc.NodeSummary{Node: ih.n.brief(), Peer: ih.n.peerSummary()}
}

func (n *Node) setPeerState(s string) { n.peerState.Store(s) }

// peerStateNow is the peer endpoint's state; "" before startPeer.
func (n *Node) peerStateNow() string {
	s, _ := n.peerState.Load().(string)
	return s
}

// ownerCtx is a context carrying the identity's safego owner (security review F-6).
func (h *hosted) ownerCtx(n *Node) context.Context {
	h.mu.Lock()
	octx := h.octx
	h.mu.Unlock()
	if octx == nil {
		octx = safego.WithOwner(context.Background(), &identityOwner{n: n, h: h})
	}
	return octx
}

// peerAdmission tells a running peer stack that the admitted sets changed.
func (n *Node) peerAdmission() {
	if p := n.peerNow(); p != nil && n.peerStateNow() == "running" {
		p.Admission()
	}
}

// startPeer starts the peer endpoint when it is enabled and built in (3.5.3 peer.*, D10).
func (n *Node) startPeer() {
	peer, key := n.peerNow(), n.peerKeyNow()
	switch {
	case !n.cfg.Peer.Enabled:
		n.setPeerState("off")
		if key != nil && n.opts.PeerStarted != nil && n.tokensNow() == nil {
			// Withdraw-only: an admission left from when peer-to-peer was on is withdrawn.
			if t := n.opts.PeerStarted(n.ctx, n.l.Dir(), key, n.hubs, false); t != nil {
				n.tokens.Store(tokensBox{t})
			}
		}
		return
	case peer == nil:
		n.setPeerState("unavailable")
		return
	case key == nil:
		n.setPeerState("failed")
		return
	}
	relays := n.hubs.Relays()
	n.relayMu.Lock()
	n.relaysSet = relaysKey(relays)
	n.relayMu.Unlock()
	err := peer.Start(n.ctx, nodesvc.PeerConfig{
		Key: key, Relays: relays, HomeRelay: homeRelay(relays), Port: n.cfg.Peer.Port,
		IPv6: n.cfg.Peer.IPv6, LAN: n.cfg.Peer.LAN, PortMap: n.cfg.Peer.PortMap,
		RelayMaxEnvelope: n.cfg.Peer.RelayMaxEnvelope,
		AdmittedConn:     n.adm.conn, AdmittedPair: n.adm.pair, Inbound: n.adm.inbound,
		Events:    func(nodesvc.PeerEvent) {},
		IdleClose: 60 * time.Second, KeepAlive: 5 * time.Second, RetireRelay: 30 * time.Second,
		SpoolDir: n.spoolDir, RosterRelay: n.rosterRelay,
	})
	if err != nil {
		n.logf("node: peer endpoint: %v", oneLine(err))
		n.setPeerState("failed")
		return
	}
	n.setPeerState("running")
	if n.opts.PeerStarted != nil && n.tokensNow() == nil {
		if t := n.opts.PeerStarted(n.ctx, n.l.Dir(), key, n.hubs, true); t != nil {
			n.tokens.Store(tokensBox{t})
		}
	}
}

// peerNow is the current peer stack (nil without one).
func (n *Node) peerNow() nodesvc.PeerStack {
	n.peerMu.RLock()
	defer n.peerMu.RUnlock()
	return n.peer
}

// peerKeyNow is the current peer key (nil when peer.key is damaged).
func (n *Node) peerKeyNow() ed25519.PrivateKey {
	n.peerMu.RLock()
	defer n.peerMu.RUnlock()
	return n.peerKey
}

// tokensNow is the token client, nil while none runs.
func (n *Node) tokensNow() nodesvc.PeerTokens {
	if b, ok := n.tokens.Load().(tokensBox); ok {
		return b.t
	}
	return nil
}

// spoolDir is the data directory of the running identity whose AID is to: a large inbound envelope
// is spooled under it (4.1.7), so it shares that identity's disk and permissions. "" when none.
func (n *Node) spoolDir(to string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, h := range n.ids {
		h.mu.Lock()
		aid, root := h.aid, h.layout.Root
		h.mu.Unlock()
		if aid == to {
			return root
		}
	}
	return ""
}

// syncRelays gives the running peer stack the pool's relays when they differ from what it was
// last given (4.1.3). The pool announces a roster change (RelaysChanged); the relays also follow
// the hosted identities' mailbox hubs (an identity attached, a standby chosen), which the locator
// watch catches on its next tick.
func (n *Node) syncRelays() {
	p := n.peerNow()
	if p == nil || n.peerStateNow() != "running" {
		return
	}
	rs := n.hubs.Relays()
	k := relaysKey(rs)
	n.relayMu.Lock()
	same := k == n.relaysSet
	n.relaysSet = k
	n.relayMu.Unlock()
	if !same {
		p.SetRelays(rs, homeRelay(rs))
	}
}

// relaysKey is a relay list as one comparable string.
func relaysKey(rs []nodesvc.Relay) string {
	var b strings.Builder
	for _, r := range rs {
		fmt.Fprintf(&b, "%s|%s|%d|%t\n", r.URL, r.Hub, r.QADPort, r.Home)
	}
	return b.String()
}

// rosterRelay reports whether u is a relay of the held roster, when the hub pool can say (D2); a
// PeerCred may name any roster relay, not only the node's own (4.1.3, 4.2.4).
func (n *Node) rosterRelay(u string) bool {
	l, ok := n.hubs.(nodesvc.RosterRelayLister)
	if !ok {
		return false
	}
	for _, r := range l.RosterRelays() {
		if r == u {
			return true
		}
	}
	return false
}

// IdentityStatus is one identity in POST /node/status.
type IdentityStatus struct {
	Name        string          `json:"name"`
	AID         string          `json:"aid,omitempty"`
	State       string          `json:"state"`
	ControlAddr string          `json:"control_addr,omitempty"`
	DataDir     string          `json:"data_dir,omitempty"`
	Since       time.Time       `json:"since,omitempty"`
	Reason      string          `json:"reason,omitempty"`
	Panics      []safego.Record `json:"panics,omitempty"`
}

// Status is POST /node/status.
type Status struct {
	Version    string    `json:"version"`
	PID        int       `json:"pid"`
	Started    time.Time `json:"started"`
	Home       string    `json:"home"`
	Standalone bool      `json:"standalone"`
	Supervisor string    `json:"supervisor"`
	// ServiceEnv names the variables the service manager was given through ANET_SERVICE_ENV
	// (names only, never values; re-check R-2).
	ServiceEnv []string              `json:"service_env,omitempty"`
	Identities []IdentityStatus      `json:"identities"`
	Hubs       []nodesvc.HubStatus   `json:"hubs"`
	Peer       nodesvc.PeerSummary   `json:"peer"`
	Pool       nodesvc.HubPoolStatus `json:"-"`
}

func (n *Node) identityStatus(h *hosted) IdentityStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := IdentityStatus{Name: h.name, AID: h.aid, State: h.state, DataDir: h.layout.Root, Since: h.since, Reason: h.reason}
	if st.State == "" {
		st.State = StateStopped
	}
	if st.State == StateRunning || st.State == StateStarting || st.State == StateStopping {
		st.ControlAddr = daemon.LocalControlAddr(h.layout)
	}
	for _, p := range h.panics {
		p.Stack = "" // the stack is in node.log; the status says where and what
		st.Panics = append(st.Panics, p)
	}
	return st
}

// Status is the node's state now.
func (n *Node) Status() Status {
	n.mu.Lock()
	names := sortedNames(n.ids)
	hs := make([]*hosted, 0, len(names))
	for _, name := range names {
		hs = append(hs, n.ids[name])
	}
	n.mu.Unlock()
	st := Status{Version: version.V, PID: os.Getpid(), Started: n.started, Home: n.l.Root, Standalone: n.l.Standalone,
		Supervisor: n.opts.Supervisor, ServiceEnv: n.serviceEnv, Identities: []IdentityStatus{}}
	for _, h := range hs {
		st.Identities = append(st.Identities, n.identityStatus(h))
	}
	st.Pool = n.hubs.Status()
	st.Hubs = st.Pool.Hubs
	if st.Hubs == nil {
		st.Hubs = []nodesvc.HubStatus{}
	}
	st.Peer = n.peerSummary()
	return st
}

func (n *Node) brief() nodesvc.NodeBrief {
	b := nodesvc.NodeBrief{PID: os.Getpid(), Version: version.V, Started: n.started, Standalone: n.l.Standalone,
		Identities: []nodesvc.HostedIdentityRef{}}
	n.mu.Lock()
	names := sortedNames(n.ids)
	for _, name := range names {
		h := n.ids[name]
		h.mu.Lock()
		s := h.state
		h.mu.Unlock()
		b.Identities = append(b.Identities, nodesvc.HostedIdentityRef{Name: name, State: s})
	}
	n.mu.Unlock()
	return b
}

// endpointText is the endpoint ID as anet prints it: base32, lower case, no padding.
func endpointText(id nodesvc.EndpointID) string {
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(id[:]))
}

func (n *Node) peerSummary() nodesvc.PeerSummary {
	ps := nodesvc.PeerSummary{Enabled: n.cfg.Peer.Enabled, State: n.peerStateNow()}
	if ps.State == "" {
		ps.State = "unavailable"
	}
	if key := n.peerKeyNow(); key != nil && n.cfg.Peer.Enabled {
		var id nodesvc.EndpointID
		copy(id[:], key.Public().(ed25519.PublicKey))
		ps.Endpoint = endpointText(id)
	}
	if p := n.peerNow(); p != nil && n.peerStateNow() == "running" {
		if loc, ok := p.Local(); ok {
			ps.Relay = loc.Relay
			for _, a := range loc.Direct {
				ps.Direct = append(ps.Direct, a.String())
			}
		}
		ps.Conns = p.Stats().Conns
	}
	if b, ok := n.tokens.Load().(tokensBox); ok {
		ps.Tokens = b.t.Counters()
	}
	return ps
}

// tokensBox holds the token client in an atomic.Value (one concrete type).
type tokensBox struct{ t nodesvc.PeerTokens }
