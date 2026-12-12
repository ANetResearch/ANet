//go:build no_p2p

package main

import "github.com/ANetResearch/ANet/internal/node"

// peerOptions leaves the node without a peer stack in a build with the tag no_p2p.
func peerOptions(node.Layout, *node.Options) {}
