package node

import "github.com/ANetResearch/ANet/internal/daemon"

// The SI-5 key peer.lan (connectivity v2 3.5.3) lives in node.json; the daemon's policy read
// (anet init, anet doctor) asks the node package for it.
func init() { daemon.NodePeerLAN = peerLANOf }

// peerLANOf reads node.json peer.lan of the node that hosts the identity data directory root,
// false when node.json is absent or refused.
func peerLANOf(root string) bool {
	nl, _ := ForDataDir(root)
	cfg, ok, err := LoadConfig(nl)
	return err == nil && ok && cfg.Peer.LAN
}
