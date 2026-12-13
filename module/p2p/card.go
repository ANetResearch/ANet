//go:build !no_p2p

package p2p

import (
	"github.com/ANetResearch/ANet/module"
)

// CardInterfaces adds nothing to the network card (SSR-P1): the card is public, and an endpoint ID,
// relay URL or address in it would tell anyone who reads it how to reach this node. Locators travel
// only to contacts, in Grant key 7 of a contact peer capability (SSR-P2, SSR-D8).
func (m *Module) CardInterfaces(module.CardContext) []map[string]any { return nil }

// CardExtensions adds no extension.
func (m *Module) CardExtensions(module.CardContext) []map[string]any { return nil }

var _ module.CardContributor = (*Module)(nil)
