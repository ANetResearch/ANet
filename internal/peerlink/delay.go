//go:build !netbench

package peerlink

import "time"

// The first redemption after an issuance follows after a uniformly random 10 to 60 minutes
// (4.3.2, rev 3 N-9), so that the hub cannot match a redemption to the issuance before it by time.
const (
	redeemDelayMin = 10 * time.Minute
	redeemDelayMax = 60 * time.Minute
)
