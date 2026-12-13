package hubpool

import (
	"sort"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// The peer stack's view of the pool (internal/peerlink, connectivity v2 4.1.5 and 4.3.2): the
// pool implements nodesvc.RosterRelayLister and nodesvc.PeerTokenHubs from the held roster, the
// attached identities' mailbox hubs and the token-key log. It keeps no rule of its own: the
// relay allowlist is the roster's relays, and a token key is usable only when fedroster's
// Confirmed holds.

var (
	_ nodesvc.RosterRelayLister = (*Pool)(nil)
	_ nodesvc.PeerTokenHubs     = (*Pool)(nil)
)

// RosterRelays is every relay URL of the held roster while it is usable, in roster order (the
// peer stack's relay allowlist, 4.1.5, SR-17); nil without a usable roster.
func (p *Pool) RosterRelays() []string {
	r := p.currentRoster()
	if r == nil {
		return nil
	}
	var out []string
	for _, e := range r.Hubs {
		if e.Relay != "" {
			out = append(out, e.Relay)
		}
	}
	return out
}

// TokenHubs is the roster hubs at which the node keeps its endpoint admitted (4.3.2 "Node
// behaviour"): each runs a relay and holds a mailbox of an attached identity, at home or as a
// standby whose registration the hub accepted. They come in roster order, each with those
// identities, by name, as the signers of its issuance requests. A home hub outside the roster is
// not one (3.4.5).
func (p *Pool) TokenHubs() []nodesvc.TokenHub {
	r := p.currentRoster()
	if r == nil {
		return nil
	}
	signers := map[string][]nodesvc.HubIdentity{}
	p.mu.Lock()
	names := make([]string, 0, len(p.members))
	for name := range p.members {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		m := p.members[name]
		if m.leaving {
			continue
		}
		keys := append([]string{m.homeKey}, m.registeredStandbyKeys()...)
		seen := map[string]bool{}
		for _, k := range keys {
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			signers[k] = append(signers[k], m.id)
		}
	}
	p.mu.Unlock()
	var out []nodesvc.TokenHub
	for _, e := range r.Hubs {
		if e.Relay == "" {
			continue
		}
		k, err := hubKey(e.API)
		if err != nil || len(signers[k]) == 0 {
			continue
		}
		out = append(out, nodesvc.TokenHub{AID: e.AID, API: e.API, Relay: e.Relay, Signers: signers[k]})
	}
	return out
}

// TokenKey is the token public key of hub for week kid when fedroster's Confirmed holds over the
// node's token-key log (4.3.2, 3.4.3 rev 4 F-4), and false otherwise.
func (p *Pool) TokenKey(hub string, kid uint64) ([]byte, bool) { return p.Confirmed(hub, kid) }

// currentRoster is the held roster while it is usable, else nil.
func (p *Pool) currentRoster() *heldRoster {
	p.mu.Lock()
	rs := p.roster
	p.mu.Unlock()
	if rs == nil {
		return nil
	}
	return rs.current()
}
