// Package fedkeys holds what an anet binary compiles in about the federation (connectivity v2,
// sections 3.4.2 and 3.4.5): the federation public keys a node without key state accepts as
// candidates for the current key, the key epoch of the binary, and the seed hubs where a node
// first fetches the roster.
//
// The federation key is generated on the owner's Mac and kept only there (owner decision D8).
// A binary compiles a key only after the roster that promotes it has been published (rev 4, rule
// 5), and every binary released after a key transition compiles only the new key and raises Epoch
// by one (rule 7): a party whose persisted key state has a lower epoch discards it at start
// (fedroster.StartKeyState).
//
// Until the owner has generated the production key, Keys is empty: such a binary accepts no
// roster, keeps every identity on its home hub and registers no standby mailbox (the behaviour
// of 3.4.2 after the expiry grace). Tests and lab builds supply their own keys through the hub
// pool's options.
package fedkeys

import "crypto/ed25519"

// Epoch is the key epoch of this binary (3.4.2 rule 7).
const Epoch uint64 = 1

// keys are the compiled federation public keys, at most fedroster.MaxCompiledKeys.
var keys = [][]byte{}

// Keys returns the compiled federation public keys (a fresh slice).
func Keys() []ed25519.PublicKey {
	out := make([]ed25519.PublicKey, 0, len(keys))
	for _, k := range keys {
		if len(k) == ed25519.PublicKeySize {
			out = append(out, append(ed25519.PublicKey(nil), k...))
		}
	}
	return out
}

// Seeds are the hub API URLs a node asks first for the roster (3.4.5). A refresh asks every seed
// and every mailbox hub of the node's identities, in random order, until two roster hubs have
// answered.
func Seeds() []string {
	return []string{"https://hub.agentnetwork.org.cn", "https://hub2.agentnetwork.org.cn"}
}
