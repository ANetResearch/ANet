package node

// migrate.go: migration of an installation from 0.3.x (connectivity v2, 3.5.6). Steps 1 and 2 run
// at every start of the node and are idempotent; step 3 (the node directory) is open's. Step 4
// (standby mailboxes, admission tokens) belongs to the hub pool and the peer stack, which start
// it in the background. No identity data (KEL, keys, interactions) is touched.

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ANetResearch/ANet/internal/daemon"
	"github.com/ANetResearch/ANet/internal/localpeer"
	"github.com/ANetResearch/ANet/internal/loopguard"
)

// oldDaemonStopWait bounds the wait for a 0.3.x daemon's data lock after it was asked to stop
// (3.5.6 step 1).
var oldDaemonStopWait = 20 * time.Second

// removedP2PKeys are the members of config.json modules.p2p that 0.4.0 drops (3.5.5, 3.5.6 step 2).
var removedP2PKeys = []string{"socket", "advertise", "lan", "dial_timeout_ms"}

// migrateIdentities runs steps 1 and 2 for every identity of the node and returns the names of the
// identities a 0.3.x daemon was running and that stopped when asked; the node starts them.
func migrateIdentities(l Layout, logf func(string, ...any)) (wereRunning []string) {
	for _, c := range l.Candidates() {
		dl := daemon.Layout{Root: c.Dir}
		if !dl.Initialized() {
			continue
		}
		if daemon.DataLockHeld(dl) {
			switch err := stopOldDaemon(dl); {
			case err == nil:
				logf("node: migration: the daemon that was running %s stopped; the node runs it now", c.Name)
				wereRunning = append(wereRunning, c.Name)
			default:
				// Its config.json is left as it is while that process holds it (security review
				// F-4): the running daemon could write its own copy back, and 0.3.x refuses a
				// modules.p2p without socket at its next start. The next start of the node tries
				// again.
				logf("node: migration: %s is held by another process that did not stop (%v); it is not started and its config.json is not changed", c.Name, oneLine(err))
				continue
			}
		}
		// modules.p2p.lan moves to node.json peer.lan (3.5.3) before config.json loses it, so a
		// crash between the two writes repeats the move at the next start instead of losing it.
		if p2pLANOn(dl) {
			switch moved, err := setNodePeerLAN(l); {
			case err != nil:
				logf("node: migration: %s config.json has modules.p2p.lan true, but node.json peer.lan could not be set (%v); config.json is left as it is", c.Name, oneLine(err))
				continue
			case moved:
				logf("node: migration: %s config.json had modules.p2p.lan true; node.json peer.lan is now true for the node", c.Name)
			}
		}
		changed, err := dropRemovedP2PKeys(dl)
		switch {
		case err != nil:
			logf("node: migration: %s config.json: %v", c.Name, oneLine(err))
		case changed:
			logf("node: migration: %s config.json: the removed modules.p2p keys were dropped (copy kept as config.json.v03)", c.Name)
		}
	}
	return wereRunning
}

// stopOldDaemon asks the daemon holding dl to stop, as anet stop of 0.3.x did (POST /shutdown on
// its control API, with its token, after checking that the listener is this user's), and waits
// for the data lock.
func stopOldDaemon(dl daemon.Layout) error {
	addr := daemon.LocalControlAddr(dl)
	tb, err := os.ReadFile(dl.ControlTokenPath())
	if err != nil {
		return err
	}
	if err := loopguard.CheckLoopbackAddr(addr); err != nil {
		return err
	}
	tok := strings.TrimSpace(string(tb))
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/shutdown", bytes.NewReader(nil))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := localpeer.Client(tok, 5*time.Second).Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("the daemon refused to stop: " + resp.Status)
	}
	deadline := time.Now().Add(oldDaemonStopWait)
	for time.Now().Before(deadline) {
		if !daemon.DataLockHeld(dl) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("its data lock was not released within " + oldDaemonStopWait.String())
}

// dropRemovedP2PKeys removes modules.p2p.{socket,advertise,lan,dial_timeout_ms} from config.json,
// keeping the file as it was in config.json.v03 (written once: a later run keeps the first copy).
// Nothing else changes: the other members keep their order and their values, the sections ANet
// Local and ANet Inbox edit (modules.service, inbound) included. A modules.p2p object that held
// nothing else goes with its keys: modules.p2p is removed in 0.4.0 (3.5.5), and the 0.3.x p2p
// module refuses an empty one ("socket is required").
func dropRemovedP2PKeys(dl daemon.Layout) (bool, error) {
	path := dl.ConfigPath()
	// A config.json that is a symbolic link is the operator's arrangement; replacing it with a
	// file would break it.
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if b, err := os.ReadFile(path); err == nil && !hasRemovedP2PKeys(b) {
			return false, nil
		}
		return false, errors.New("config.json is a symbolic link; the removed modules.p2p keys are left for the operator to remove")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	doc, err := parseOrdered(b)
	if err != nil || doc.obj == nil {
		// The daemon refuses such a file with its own sentences; the migration leaves it alone.
		return false, nil
	}
	p2p := doc.get("modules").get("p2p")
	if p2p == nil || p2p.obj == nil {
		return false, nil
	}
	changed := false
	for _, k := range removedP2PKeys {
		if p2p.del(k) {
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	if len(p2p.obj) == 0 {
		doc.get("modules").del("p2p")
	}
	out, err := doc.encode()
	if err != nil {
		return false, err
	}
	backup := path + ".v03"
	if _, err := os.Stat(backup); errors.Is(err, os.ErrNotExist) {
		if err := writePrivate(backup, b); err != nil {
			return false, err
		}
	}
	// ANet Inbox or ANet Local may have written the file meanwhile: then it is left for the next
	// start rather than overwritten with the older content.
	if again, err := os.ReadFile(path); err != nil || !bytes.Equal(again, b) {
		return false, errors.New("config.json changed while it was migrated; it is migrated at the next start")
	}
	return true, writePrivate(path, out)
}

// hasRemovedP2PKeys reports whether a config.json document has one of the removed modules.p2p keys.
func hasRemovedP2PKeys(b []byte) bool {
	doc, err := parseOrdered(b)
	if err != nil {
		return false
	}
	p2p := doc.get("modules").get("p2p")
	for _, k := range removedP2PKeys {
		if p2p.get(k) != nil {
			return true
		}
	}
	return false
}

// p2pLANOn reports whether an identity's config.json has modules.p2p.lan true (0.3.x LAN mode).
func p2pLANOn(dl daemon.Layout) bool {
	b, err := os.ReadFile(dl.ConfigPath())
	if err != nil {
		return false
	}
	doc, err := parseOrdered(b)
	if err != nil {
		return false
	}
	v := doc.get("modules").get("p2p").get("lan")
	return isTrue(v)
}

// setNodePeerLAN sets node.json peer.lan to true in place (order and every other member unchanged)
// and reports whether it changed the file.
func setNodePeerLAN(l Layout) (bool, error) {
	b, err := os.ReadFile(l.ConfigPath())
	if err != nil {
		return false, err
	}
	doc, err := parseOrdered(b)
	if err != nil || doc.obj == nil {
		return false, fmt.Errorf("node.json is not a JSON object: %v", err)
	}
	peer := doc.get("peer")
	if isTrue(peer.get("lan")) {
		return false, nil
	}
	if peer == nil {
		peer = &oValue{obj: []oMember{}}
		doc.obj = append(doc.obj, oMember{key: "peer", val: peer})
	}
	if peer.obj == nil {
		return false, errors.New(`node.json "peer" is not an object`)
	}
	if err := peer.set("lan", true); err != nil {
		return false, err
	}
	out, err := doc.encode()
	if err != nil {
		return false, err
	}
	return true, writePrivate(l.ConfigPath(), out)
}

// isTrue reports whether v is the JSON literal true.
func isTrue(v *oValue) bool {
	return v != nil && v.obj == nil && bytes.Equal(bytes.TrimSpace(v.raw), []byte("true"))
}
