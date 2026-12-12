//go:build !no_p2p

package node

// The p2p module of 0.3.9, linked into the tests as into the anet binary: an identity whose
// config.json has modules.p2p starts only when the module is compiled in (migration tests).
import _ "github.com/ANetResearch/ANet/module/p2p"

// p2pLinked says the p2p module is in this test binary.
const p2pLinked = true
