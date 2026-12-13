package peerlink

import (
	"testing"

	"github.com/ANetResearch/ANetCore/coredet/coredettest"
	"github.com/fxamacker/cbor/v2"
)

// TestEveryStrictDecoderRefusesNullAndUndefined: every coredet.UnmarshalStrict site of the package
// refuses null and undefined (localfile.go: the closed maps of paths.cbor and admit.cbor; tokenplan.go: tokenplan.cbor).
func TestEveryStrictDecoderRefusesNullAndUndefined(t *testing.T) {
	probs, err := coredettest.Check(".", map[string]func() any{
		"closedMap &m":                        func() any { return new(map[uint64]cbor.RawMessage) },
		"listOf &items via field":             func() any { return new([]cbor.RawMessage) },
		"(*pathCache).load &v via field":      func() any { return new(uint64) },
		"(*pathCache).load &idb via field":    func() any { return new([]byte) },
		"(*pathCache).load &addr via field":   func() any { return new([]byte) },
		"(*pathCache).load &atMS via field":   func() any { return new(uint64) },
		"(*pathCache).load &rttMS via field":  func() any { return new(uint64) },
		"decodeAdmitFile &v via field":        func() any { return new(uint64) },
		"decodeAdmitFile &hub via field":      func() any { return new(string) },
		"decodeAdmitFile &ep via field":       func() any { return new([]byte) },
		"decodeAdmitFile &exp via field":      func() any { return new(uint64) },
		"decodeAdmitFile &ts via field":       func() any { return new(uint64) },
		"decodePlan &v via field":             func() any { return new(uint64) },
		"decodePlan &hub via field":           func() any { return new(string) },
		"decodePlan &e.issuedKID via field":   func() any { return new(uint64) },
		"decodePlan &e.plannedKID via field":  func() any { return new(uint64) },
		"decodePlan &e.issueAt via field":     func() any { return new(uint64) },
		"decodePlan &e.redeemAfter via field": func() any { return new(uint64) },
		"decodePlan &e.readmit via field":     func() any { return new(uint64) },
		"decodePlan &e.readmitExp via field":  func() any { return new(uint64) },
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range probs {
		t.Error(p)
	}
}
