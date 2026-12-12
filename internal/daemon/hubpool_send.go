package daemon

// hubpool_send.go: sending while hubs fail (connectivity v2 3.3.4, A11 per attempt).
//
//   - The hub a send goes through: the node's hub pool chooses it (IdentityHubs.SendHub): the
//     home hub while it is up or degraded, else a standby, hubs.prefer or another roster mailbox
//     hub. A first contact needs a session at the home hub and waits while it is down.
//   - X-ANet-Home: the recipient's home hub (Grant key 3); after an attempt that ended with
//     home_unreachable, or while this node sees the recipient's home down, and when the grant in
//     use carries key 8 with entries, the next attempt names the recipient's first standby, then
//     the second, then the home again, round robin.
//   - Grant key 8 of the grants this identity issues is the pool's standby list; D3's
//     setIdentityHubs seam receives the pool's view (callIdentityHubsSeam).

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/ANetResearch/ANetCore/identity"
	"github.com/ANetResearch/ANetCore/seal"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/runtime/interactions"
)

// mboxFile is <data>/hubq/mbox_held.json: Grant key 8 of the contact capabilities this identity
// holds, by cap_id (caps_held has no column for it).
const mboxFile = "mbox_held.json"

// maxMboxHeld bounds mbox_held.json (as interactions.MaxHeldCaps bounds caps_held).
const maxMboxHeld = 4096

// errFirstContactWaits: a first contact needs a session at the home hub, which is down.
var errFirstContactWaits = errors.New("anet: the home hub is down; a first contact waits until it is reachable")

// mboxHeld is one held capability's key 8.
type mboxHeld struct {
	Issuer string   `json:"issuer"`
	Mbox   []string `json:"mbox"`
	Exp    uint64   `json:"exp"`
}

// failoverState is the daemon's state of 3.3.4: key 8 of held capabilities and the round robin
// of X-ANet-Home per recipient.
type failoverState struct {
	mu     sync.Mutex
	loaded bool
	held   map[string]mboxHeld // by base64url cap_id
	rr     map[string]int      // recipient AID -> index into [home, mbox...]
}

func (d *Daemon) mboxPath() string { return filepath.Join(d.layout.Root, hubqDir, mboxFile) }

func (f *failoverState) loadLocked(path string) {
	if f.loaded {
		return
	}
	f.loaded = true
	f.held, f.rr = map[string]mboxHeld{}, map[string]int{}
	if b, err := os.ReadFile(path); err == nil {
		var m map[string]mboxHeld
		if json.Unmarshal(b, &m) == nil {
			for k, v := range m {
				if validMbox(v.Mbox, "") {
					f.held[k] = v
				}
			}
		}
	}
}

// validMbox reports whether entries are 1-2 distinct AIDs, none equal to home.
func validMbox(entries []string, home string) bool {
	if len(entries) == 0 || len(entries) > 2 {
		return false
	}
	for i, a := range entries {
		if !identity.ValidAID(a) || a == home || (i == 1 && entries[0] == a) {
			return false
		}
	}
	return true
}

// noteHeldMbox keeps key 8 of a capability this identity now holds (a contact peer capability
// whose grant carried entries); a grant without entries forgets what an earlier one said.
func (d *Daemon) noteHeldMbox(h interactions.HeldCap) {
	if h.Scope != interactions.CapScopePeer || h.Class != seal.CapClassContact {
		return
	}
	f := &d.failover
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadLocked(d.mboxPath())
	key := hubapi.B64(h.CapID)
	if !validMbox(h.Mbox, h.Home) {
		if _, ok := f.held[key]; !ok {
			return
		}
		delete(f.held, key)
	} else {
		f.held[key] = mboxHeld{Issuer: h.Issuer, Mbox: append([]string(nil), h.Mbox...), Exp: h.CapExp}
	}
	f.saveLocked(d.mboxPath(), d.nowMS())
}

// saveLocked writes mbox_held.json without expired entries and within maxMboxHeld (the
// soonest-expiring go first).
func (f *failoverState) saveLocked(path string, now uint64) {
	for k, v := range f.held {
		if v.Exp < now {
			delete(f.held, k)
		}
	}
	if len(f.held) > maxMboxHeld {
		keys := make([]string, 0, len(f.held))
		for k := range f.held {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return f.held[keys[i]].Exp < f.held[keys[j]].Exp })
		for _, k := range keys[:len(keys)-maxMboxHeld] {
			delete(f.held, k)
		}
	}
	b, err := json.Marshal(f.held)
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(path), 0o700) == nil {
		_ = writeFileAtomic(path, b, 0o600)
	}
}

// mboxOf is key 8 of the capability an attempt goes under (nil for none, or a capability of
// another issuer).
func (d *Daemon) mboxOf(c *interactions.HeldCap, to string) []string {
	if c == nil || c.Issuer != to {
		return nil
	}
	f := &d.failover
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadLocked(d.mboxPath())
	m, ok := f.held[hubapi.B64(c.CapID)]
	if !ok || m.Issuer != to || m.Exp < d.nowMS() {
		return nil
	}
	return append([]string(nil), m.Mbox...)
}

// homeHint is X-ANet-Home for the next attempt to to (3.3.4 steps 2 and 3): the recipient's home,
// or, while the round robin has moved on, one of its standbys from mbox.
func (d *Daemon) homeHint(to, home string, mbox []string) string {
	if home == "" || len(mbox) == 0 {
		return home
	}
	f := &d.failover
	f.mu.Lock()
	idx := f.rr[to]
	f.mu.Unlock()
	if idx == 0 {
		if v := d.poolView(); v != nil && v.HubDown(home) {
			// This node sees the recipient's home down: start at its first standby.
			idx = 1
			f.mu.Lock()
			if f.rr == nil {
				f.rr = map[string]int{}
			}
			f.rr[to] = idx
			f.mu.Unlock()
		}
	}
	ring := append([]string{home}, mbox...)
	return ring[idx%len(ring)]
}

// noteSendOutcome moves the round robin for to after an attempt: home_unreachable moves it to the
// next hub of [home, mbox...]; an accepted envelope brings it back to the home.
func (d *Daemon) noteSendOutcome(to string, mbox []string, accepted bool, reason string) {
	f := &d.failover
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rr == nil {
		f.rr = map[string]int{}
	}
	switch {
	case accepted:
		delete(f.rr, to)
	case reason == "home_unreachable" && len(mbox) > 0:
		f.rr[to] = (f.rr[to] + 1) % (len(mbox) + 1)
	}
}

// sendHub is the hub URL an attempt goes through (3.3.4 step 1): the configured hub outside a
// pool; the pool's choice inside one.
func (d *Daemon) sendHub(kind uint64) (string, error) {
	hub := strings.TrimRight(d.config().HubURL, "/")
	v := d.poolView()
	if v == nil {
		return hub, nil
	}
	sh, ok := v.SendHub(kind == seal.AccessKindSession)
	if !ok {
		if kind == seal.AccessKindSession {
			return "", errFirstContactWaits
		}
		return hub, nil
	}
	return strings.TrimRight(sh.URL, "/"), nil
}

// reportSend feeds the outcome of one exchange with a pool hub into its health state.
func (d *Daemon) reportSend(hub string, status int) {
	if v := d.poolView(); v != nil {
		v.Report(hub, status != 0 && status < 500)
	}
}

// identityHubsSeam is D3's seam (daemon.setIdentityHubs, credential v2 key 8): the pool's view
// of this identity, nil when detached. It is called through an interface so that this package
// builds before and after D3's change.
type identityHubsSeam interface {
	setIdentityHubs(nodesvc.IdentityHubs)
}

func (d *Daemon) callIdentityHubsSeam(v nodesvc.IdentityHubs) {
	if s, ok := any(d).(identityHubsSeam); ok {
		s.setIdentityHubs(v)
	}
}
