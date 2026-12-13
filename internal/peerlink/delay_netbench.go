//go:build netbench

package peerlink

import "time"

// A build with the tag netbench redeems at once after an issuance, so that a bench dial need not
// wait 10 to 60 minutes (8.3, rev 3 N-9). Never a release build.
const (
	redeemDelayMin time.Duration = 0
	redeemDelayMax time.Duration = 0
)
