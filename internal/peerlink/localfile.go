package peerlink

// localfile.go: the CoreDet encoding of the node's two local peer files, paths.cbor (4.4.2) and
// admit.cbor (4.3.2). Both are integer-keyed maps with a closed key space, written and read through
// these helpers rather than keyasint structs because ANetCore's wire registry (v0.17.1) does not
// yet list them (CORE-S3); the bytes are the same either way. Neither file ever leaves the node.

import (
	"errors"
	"fmt"

	"github.com/ANetResearch/ANetCore/coredet"
	"github.com/fxamacker/cbor/v2"
)

// closedMap decodes b as a CoreDet map whose keys are all in keys (closed key space) and whose
// required keys (req) are present.
func closedMap(b []byte, keys []uint64, req ...uint64) (map[uint64]cbor.RawMessage, error) {
	var m map[uint64]cbor.RawMessage
	if err := coredet.UnmarshalStrict(b, &m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("not a map")
	}
	for k := range m {
		ok := false
		for _, a := range keys {
			ok = ok || k == a
		}
		if !ok {
			return nil, fmt.Errorf("key %d is not in the closed key space", k)
		}
	}
	for _, k := range req {
		if _, ok := m[k]; !ok {
			return nil, fmt.Errorf("key %d is missing", k)
		}
	}
	return m, nil
}

// field decodes m[k] strictly into v; an absent key leaves v as it is.
func field(m map[uint64]cbor.RawMessage, k uint64, v any) error {
	raw, ok := m[k]
	if !ok {
		return nil
	}
	return coredet.UnmarshalStrict(raw, v)
}

// listOf decodes m[k] as an array of raw items.
func listOf(m map[uint64]cbor.RawMessage, k uint64) ([]cbor.RawMessage, error) {
	var items []cbor.RawMessage
	if err := field(m, k, &items); err != nil {
		return nil, err
	}
	return items, nil
}
