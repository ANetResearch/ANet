package main

// doctor_node.go: what anet doctor says about the node process (connectivity v2, 3.5): its
// node.json, whether it runs, and the service manager that restarts it after a failure.

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/ANetResearch/ANet/internal/daemon"
	"github.com/ANetResearch/ANet/internal/hubpool"
	"github.com/ANetResearch/ANet/internal/node"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// nodeChecks adds node.config, node.running and node.service.
func nodeChecks(add func(id, status, detail, hint string), layout daemon.Layout) {
	nl, _ := node.ForDataDir(layout.Root)
	_, present, err := node.LoadConfig(nl)
	var cr *node.ConfigRefusal
	switch {
	case errors.As(err, &cr):
		add("node.config", stFail, strings.Join(cr.Sentences, " "), "the node does not start with this node.json")
	case err != nil:
		add("node.config", stFail, err.Error(), "")
	case !present:
		add("node.config", stInfo, "no "+nl.ConfigPath()+" yet; the node writes it at its first start", "")
	default:
		add("node.config", stOK, nl.ConfigPath(), "")
	}
	var st *node.Status
	switch c, err := node.Dial(nl, 15*time.Second); {
	case errors.Is(err, node.ErrNotRunning):
		add("node.running", stInfo, "the node of "+nl.Root+" is not running", "anet up")
	case err != nil:
		add("node.running", stWarn, "the node holds its lock but cannot be reached: "+err.Error(), "anet logs")
	default:
		s, err := c.Status()
		if err != nil {
			add("node.running", stWarn, "the node holds its lock but does not answer: "+err.Error(), "anet logs")
			break
		}
		st = &s
		running := 0
		for _, id := range s.Identities {
			if id.State == node.StateRunning {
				running++
			}
		}
		add("node.running", stOK, fmt.Sprintf("pid %d, control %s, %d of %d identities running", s.PID, c.Addr(), running, len(s.Identities)), "")
		for _, id := range s.Identities {
			if id.State == node.StateFailed {
				add("node.identity."+id.Name, stWarn, id.Name+" failed: "+id.Reason, "anet up "+id.Name)
			}
		}
		peerCheck(add, s.Peer)
	}
	rosterCheck(add, nl.Dir())
	standbyQueueCheck(add, filepath.Join(layout.Root, "hubq"))
	if nl.Standalone {
		add("node.service", stInfo, "a node of a data directory outside the anet home runs without a service manager", "")
		return
	}
	sm := node.SelectServiceManager(nl)
	if sm == nil {
		add("node.service", stWarn, "no service manager runs the node ("+node.SupervisorEnv+"); it is not restarted after a fatal error", "")
		return
	}
	if ok, why := sm.Usable(); !ok {
		add("node.service", stWarn, sm.Kind()+" cannot run the node: "+why+"; it is not restarted after a fatal error", "")
		return
	}
	svc := sm.Check(node.ServiceName(nl.Root, accountHome()))
	extra := serviceEnvNote(st)
	switch {
	case st != nil && st.Supervisor == "":
		add("node.service", stWarn, "the node runs without "+sm.Kind()+" (started directly); it is not restarted after a fatal error",
			"anet stop --all && anet up")
	case svc.Restarts > 0:
		add("node.service", stWarn, fmt.Sprintf("%s %s: restarted %d times after a failure%s", sm.Kind(), svc.Name, svc.Restarts, extra), "anet logs")
	case svc.Active:
		add("node.service", stOK, sm.Kind()+" "+svc.Name+" ("+svc.Detail+")"+extra, "")
	default:
		add("node.service", stInfo, sm.Kind()+" "+svc.Name+" is not active; anet up starts it", "")
	}
}

// serviceEnvNote names the variables the running node's service manager was given through
// ANET_SERVICE_ENV (names only, never values), for the node.service line; "" when none.
func serviceEnvNote(st *node.Status) string {
	if st == nil || len(st.ServiceEnv) == 0 {
		return ""
	}
	return "; " + node.ServiceEnvList + " passes " + strings.Join(st.ServiceEnv, ", ")
}

// rosterCheck reports the hub roster the node holds (connectivity v2 3.4, rev 4): a roster that
// this binary's federation keys refused is a missed key transition, which only an update heals.
func rosterCheck(add func(id, status, detail, hint string), dir string) {
	st, err := hubpool.ReadHeldRoster(dir)
	switch {
	case err != nil:
		add("node.roster", stWarn, err.Error(), "the node fetches the roster again at its next start")
	case !st.Present:
	case st.KeyTransitionMissed:
		add("node.roster", stWarn, "roster key transition missed: the hubs serve a roster that this binary's federation keys do not verify; standby mailboxes and other hubs are not used",
			"anet update")
	case st.Provisional:
		add("node.roster", stInfo, "the hub roster is confirmed by one roster hub so far; the node asks a second one every 10 minutes", "")
	default:
		add("node.roster", stOK, "the hub roster is held and confirmed by two roster hubs", "")
	}
}

// standbyQueueCheck reports revocations a standby hub refused (connectivity v2 3.3.4): they stay
// pending, and envelopes that hub hands over under the revoked capabilities stay refused.
func standbyQueueCheck(add func(id, status, detail, hint string), dir string) {
	refused, err := hubpool.QueueRefusals(dir)
	if err != nil {
		add("standby.revocations", stWarn, err.Error(), "")
		return
	}
	for hub, why := range refused {
		add("standby.revocations", stWarn, "the standby hub "+hub+" refused a revocation ("+why+"); it stays pending and envelopes that hub hands over under the revoked capabilities are refused",
			"anet hub standby list; replace the standby with anet hub standby remove and add if it keeps refusing")
	}
}

// peerCheck adds node.peer: the peer endpoint's state, its endpoint and relay, open connections,
// and the relay admission token counters (connectivity v2 4.1.9, 4.3.2).
func peerCheck(add func(id, status, detail, hint string), p nodesvc.PeerSummary) {
	switch p.State {
	case "off":
		add("node.peer", stInfo, "peer-to-peer is off (node.json peer.enabled); every message goes through the hub", "")
		return
	case "unavailable":
		add("node.peer", stInfo, "this build has no peer endpoint; every message goes through the hub", "")
		return
	case "failed":
		add("node.peer", stWarn, "the peer endpoint did not start; every message goes through the hub", "anet logs")
		return
	}
	detail := fmt.Sprintf("endpoint %s, %d connections", p.Endpoint, p.Conns)
	if p.Relay != "" {
		detail += ", relay " + p.Relay
	} else {
		detail += ", no relay connected"
	}
	issued, redeemed, refused := p.Tokens["peer-token-issued"], p.Tokens["peer-token-redeemed"], p.Tokens["peer-token-refused"]
	if p.Tokens != nil {
		detail += fmt.Sprintf("; admission tokens issued %d, redeemed %d, refused %d", issued, redeemed, refused)
	}
	switch {
	case p.Tokens != nil && refused > 0 && redeemed == 0:
		add("node.peer", stWarn, detail+"; no relay hub has admitted this endpoint yet", "anet logs")
	case p.Relay == "":
		add("node.peer", stInfo, detail, "")
	default:
		add("node.peer", stOK, detail, "")
	}
}
