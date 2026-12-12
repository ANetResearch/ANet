//go:build no_p2p

package node

// p2pLinked says the p2p module is in this test binary: not in a no_p2p build, where a config.json
// with modules.p2p is refused (as by such a build of 0.3.9).
const p2pLinked = false
