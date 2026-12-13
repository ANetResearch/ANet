package daemon

// node_status.go: what /status shows about the node that hosts this identity (connectivity v2,
// 3.5.5): anet status --json keeps every member clients read (aid, name, version, hub.url,
// hub.state, hub.message, hub_url) and adds "node" (pid, identities), "hubs" (per mailbox hub:
// role, state) and "peer" (enabled, endpoint ID, relay, open connections).

import (
	"context"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// nodeStatusMembers adds node, hubs and peer to a /status answer when a node hosts this daemon.
func (d *Daemon) nodeStatusMembers(ctx context.Context, out map[string]any) {
	if d.host == nil {
		return
	}
	s := d.host.Summary(ctx)
	out["node"] = s.Node
	out["peer"] = s.Peer
	out["hubs"] = d.statusHubs()
}

// statusHubs lists this identity's mailbox hubs: the hub pool's view while it carries the
// identity (home and standby hubs with state and transport), else the home hub, polled by the
// 0.3.9 relay loop of this package.
func (d *Daemon) statusHubs() []nodesvc.IdentityHub {
	if v := d.poolView(); v != nil {
		if hs := v.Hubs(); len(hs) > 0 {
			return hs
		}
	}
	hubs := []nodesvc.IdentityHub{}
	if u := d.config().HubURL; u != "" {
		hubs = append(hubs, nodesvc.IdentityHub{URL: u, Role: "home", State: nodesvc.HubUnknown, Transport: "poll"})
	}
	return hubs
}
