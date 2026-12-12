package daemon

// official.go marks the agents the anet project runs (A2A-DESIGN §15).
//
// The one source is the official manifest built into this binary
// (internal/official): signed with the release key, verified once at start,
// and asked by AID each time an agent is shown. The mark appears under the
// key "anet.official" in /agents/list and /agents/card (anet find, MCP
// list_agents, get_agent_card) and, through module.RemoteAgent, in the
// local A2A interface's agent list and proxy cards.
//
// It is a label. Nothing on the admission, trust, payment or delivery path
// reads it: an official agent is reached, admitted and paid exactly like
// any other, and a peer's being official opens nothing on this node. Nor
// does the manifest reach the hub, or give the hub admin plane any channel
// to this node or to the official agents.

import (
	"time"

	"github.com/ANetResearch/ANet/internal/official"
	"github.com/ANetResearch/ANet/module"
)

// loadOfficials verifies the embedded manifest. One that does not verify
// marks no one, and says so once; one that has expired is kept (it may
// only look expired because this clock is wrong) and marks no one until
// the clock or the binary changes.
func (d *Daemon) loadOfficials() {
	m, err := official.Embedded()
	if err != nil {
		d.logger().Printf("anet: the official-agent manifest built into this binary does not verify (%v); no agent will be marked official", err)
		return
	}
	if err := m.CheckFresh(d.now()); err != nil {
		d.logger().Printf("anet: %v; no agent is marked official until then", err)
	}
	d.officials.Store(m)
}

// IsOfficial reports whether aid is an agent the anet project runs: listed,
// by that exact AID, in the verified official manifest, which has not
// expired. A name, a card or a hub's word never makes an agent official.
func (d *Daemon) IsOfficial(aid string) bool {
	_, ok := d.officials.Load().Lookup(aid, d.now())
	return ok
}

// now is nowMS as a time.
func (d *Daemon) now() time.Time { return time.UnixMilli(int64(d.nowMS())) }

// officialSays is what the verified manifest says of aid: the name and the
// capability ids it lists for that exact AID, and whether it lists it. The
// agent list matches a search for an official agent without a card against
// this, never against what a hub wrote of it [redteam:F39].
func (d *Daemon) officialSays(aid string) (name string, caps []string, ok bool) {
	e, ok := d.officials.Load().Lookup(aid, d.now())
	return e.Name, e.Caps, ok
}

// markOfficial sets ra.Official from ra.AID.
func (d *Daemon) markOfficial(ra *module.RemoteAgent) { ra.Official = d.IsOfficial(ra.AID) }
