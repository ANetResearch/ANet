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
// Tests and lab builds supply their own keys through the hub pool's options.
package fedkeys

import "crypto/ed25519"

// Epoch is the key epoch of this binary (3.4.2 rule 7).
const Epoch uint64 = 1

// keys are the compiled federation public keys, at most fedroster.MaxCompiledKeys. The federation
// key was generated on the owner's Mac on 2026-12-13; its public key is
// chiKW_AgFJeL3FJeaChmuP2CBCqLQis__9_PGrOAEqU (base64url), SHA-256
// 17785c3decb8734ac0f5faf5732c4d4882ebeb5f4effbef9a9857926c7e0f354.
var keys = [][]byte{{
	0x72, 0x18, 0x8a, 0x5b, 0xf0, 0x20, 0x14, 0x97, 0x8b, 0xdc, 0x52, 0x5e, 0x68, 0x28, 0x66, 0xb8,
	0xfd, 0x82, 0x04, 0x2a, 0x8b, 0x42, 0x2b, 0x3f, 0xff, 0xdf, 0xcf, 0x1a, 0xb3, 0x80, 0x12, 0xa5,
}}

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
