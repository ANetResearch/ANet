package hubpool

import (
	"context"
	"errors"

	"github.com/ANetResearch/ANetCore/fedroster"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// identityView is the pool as one attached identity's daemon sees it.
type identityView struct{ m *member }

var _ nodesvc.IdentityHubs = (*identityView)(nil)

// Hubs lists the identity's mailbox hubs with role, state and transport.
func (v *identityView) Hubs() []nodesvc.IdentityHub {
	m := v.m
	out := []nodesvc.IdentityHub{v.hubLine(m.homeKey, roleHome)}
	for _, sb := range m.standbyList() {
		out = append(out, v.hubLine(sb.key, roleStandby))
	}
	return out
}

func (v *identityView) hubLine(key, role string) nodesvc.IdentityHub {
	line := nodesvc.IdentityHub{URL: key, Role: role, State: nodesvc.HubUnknown, Transport: transportNone}
	if h := v.m.p.hubByKey(key); h != nil {
		line.AID = h.pinned()
		line.State, _ = h.hl.snapshot()
		line.Transport = h.transportNow()
	}
	return line
}

// stateOf is the state of the hub at key, HubUnknown when the pool does not hold it.
func (p *Pool) stateOf(key string) nodesvc.HubState {
	if h := p.hubByKey(key); h != nil {
		s, _ := h.hl.snapshot()
		return s
	}
	return nodesvc.HubUnknown
}

// SendHub is the send-hub choice of 3.3.4 step 1.
func (v *identityView) SendHub(firstContact bool) (nodesvc.SendHub, bool) {
	m, p := v.m, v.m.p
	if p.stateOf(m.homeKey) != nodesvc.HubDown {
		return nodesvc.SendHub{URL: m.homeKey, AID: p.pinnedAID(m.homeKey), Role: roleHome}, true
	}
	if firstContact {
		// A first contact needs a session at the home hub (standbys offer none): it waits.
		return nodesvc.SendHub{}, false
	}
	p.mu.Lock()
	rs := p.roster
	p.mu.Unlock()
	if rs == nil {
		return nodesvc.SendHub{}, false
	}
	r := rs.current()
	if r == nil {
		// No usable roster: failover through non-home hubs stops (3.4.2, expiry).
		return nodesvc.SendHub{}, false
	}
	for _, sb := range m.standbyList() {
		if p.stateOf(sb.key) != nodesvc.HubDown {
			return nodesvc.SendHub{URL: sb.key, AID: sb.aid, Role: roleStandby}, true
		}
	}
	excluded := p.excludedKeys()
	for _, u := range p.cfg.Prefer {
		k, err := hubKey(u)
		if err != nil || k == m.homeKey || excluded[k] {
			continue
		}
		if e := r.entryByKey(k); e != nil && e.Has(fedroster.RoleMailbox) && p.stateOf(k) != nodesvc.HubDown {
			return nodesvc.SendHub{URL: k, AID: e.AID, Role: "prefer"}, true
		}
	}
	p.mu.Lock()
	var others []string
	for k := range p.hubs {
		others = append(others, k)
	}
	p.mu.Unlock()
	for _, k := range others {
		if k == m.homeKey || excluded[k] {
			continue
		}
		if e := r.entryByKey(k); e != nil && e.Has(fedroster.RoleMailbox) && p.stateOf(k) == nodesvc.HubUp {
			return nodesvc.SendHub{URL: k, AID: e.AID, Role: "other"}, true
		}
	}
	return nodesvc.SendHub{}, false
}

// HubDown reports whether the node sees the hub hubAID down.
func (v *identityView) HubDown(hubAID string) bool {
	if h := v.m.p.hubByAID(hubAID); h != nil {
		s, _ := h.hl.snapshot()
		return s == nodesvc.HubDown
	}
	return false
}

// Report feeds one HTTPS exchange of the daemon into the hub's health.
func (v *identityView) Report(hubURL string, ok bool) {
	k, err := hubKey(hubURL)
	if err != nil {
		return
	}
	if h := v.m.p.hubByKey(k); h != nil {
		h.https(ok)
	}
}

// Watch opens a watch for one handed row.
func (v *identityView) Watch(ctx context.Context, req nodesvc.WatchRequest) (nodesvc.Watch, error) {
	if v.m.ctx.Err() != nil {
		return nil, errors.New("hubpool: the identity is detached")
	}
	return v.m.p.openWatch(ctx, v.m, req)
}

// Publish queues a publication for every standby hub.
func (v *identityView) Publish(pub nodesvc.Publication) error { return v.m.publish(pub) }

// RevocationPending: a revocation of capID not yet confirmed by the standby hubAID.
func (v *identityView) RevocationPending(hubAID string, capID []byte) bool {
	return v.m.revocationPending(hubAID, capID)
}
