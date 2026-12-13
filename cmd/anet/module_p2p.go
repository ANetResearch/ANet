//go:build !no_p2p

package main

// Peer-to-peer delivery over the node's in-process peer stack (internal/peerlink, connectivity v2
// 4.1). The tag carries the same name as the module, so `-tags no_p2p` leaves the module, the
// stack, the token client and go-iroh out of the binary entirely; the node then reports peer as
// unavailable and the hub carries everything.

import (
	"context"
	"crypto/ed25519"
	"path/filepath"

	"github.com/ANetResearch/ANet/internal/node"
	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/peerlink"
	_ "github.com/ANetResearch/ANet/module/p2p"
)

func init() { peerOptions = p2pPeerOptions }

// p2pPeerOptions sets the node's peer stack, with its path cache in the node directory, a fresh
// stack for a restart of the endpoint (rotate-peer-key), and the start of the relay admission
// token client once the endpoint runs.
func p2pPeerOptions(nl node.Layout, o *node.Options) {
	newPeer := func() nodesvc.PeerStack {
		return peerlink.New(peerlink.WithPathCache(filepath.Join(nl.Dir(), "paths.cbor")))
	}
	o.Peer = newPeer()
	o.NewPeer = newPeer
	o.PeerStarted = startTokenClient
}

// startTokenClient runs the token client (4.3.2) when the hub pool provides the token hubs and
// fedroster's confirmed keys (D2); without them no token is requested. With peer-to-peer off it
// only withdraws the endpoint's admissions (security review L-2).
func startTokenClient(ctx context.Context, dir string, key ed25519.PrivateKey, hubs nodesvc.HubPool, enabled bool) nodesvc.PeerTokens {
	th, ok := hubs.(nodesvc.PeerTokenHubs)
	if !ok || key == nil {
		return nil
	}
	c := peerlink.NewTokenClient(peerlink.TokenConfig{Dir: dir, Key: key, Hubs: th})
	if !enabled {
		c.Disable()
	}
	c.Start(ctx)
	return c
}
