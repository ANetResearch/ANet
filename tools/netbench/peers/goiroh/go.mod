module github.com/ANetResearch/ANet/tools/netbench/peers/goiroh

go 1.26.6

require github.com/tmc/go-iroh v0.6.1

require (
	filippo.io/edwards25519 v1.2.0 // indirect
	github.com/coder/websocket v1.8.14 // indirect
	github.com/klauspost/cpuid/v2 v2.0.9 // indirect
	github.com/quic-go/quic-go v0.66.0 // indirect
	golang.org/x/crypto v0.59.0 // indirect
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	lukechampine.com/blake3 v1.4.1 // indirect
)

// The go-iroh fork of ANet (github.com/ANetResearch/go-iroh, branch anet):
// v0.6.1 with ANet's patches, the transport the anet node uses
// (connectivity v2, 4.1); the peer throughput baseline B of 8.4 is timed
// with it.
replace github.com/tmc/go-iroh => github.com/ANetResearch/go-iroh v0.6.1-anet.2
