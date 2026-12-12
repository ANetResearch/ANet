package main

// Opaque dial strings exchanged through the driver. Both formats are the
// ones peer-iroh (the Rust iroh peer) uses, so that an address or a relay of
// either peer can be given to the other:
//
//	peer:  iroh:?id=<endpoint id, hex>[&relay=<relay URL>][&ip=<socket address>]...
//	relay: iroh-relay:?url=<relay URL>[&qad=<UDP port>][&ca=<certificate, DER, hex>]
//
// Values are form-urlencoded.

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/tmc/go-iroh/key"
	"github.com/tmc/go-iroh/netaddr"
)

const (
	peerPrefix  = "iroh:?"
	relayPrefix = "iroh-relay:?"
)

func encodePeer(a netaddr.EndpointAddr) string {
	var b strings.Builder
	b.WriteString(peerPrefix)
	b.WriteString("id=")
	b.WriteString(a.ID.String())
	for _, u := range a.RelayURLs() {
		b.WriteString("&relay=")
		b.WriteString(url.QueryEscape(u.String()))
	}
	for _, ip := range a.IPAddrs() {
		b.WriteString("&ip=")
		b.WriteString(url.QueryEscape(ip.String()))
	}
	return b.String()
}

func parsePeer(s string) (netaddr.EndpointAddr, error) {
	q, ok := strings.CutPrefix(s, peerPrefix)
	if !ok {
		return netaddr.EndpointAddr{}, errors.New("not an iroh peer addr")
	}
	vals, err := url.ParseQuery(q)
	if err != nil {
		return netaddr.EndpointAddr{}, fmt.Errorf("peer addr: %w", err)
	}
	ids := vals["id"]
	if len(ids) != 1 {
		return netaddr.EndpointAddr{}, errors.New("addr has no id")
	}
	id, err := key.ParseEndpointID(ids[0])
	if err != nil {
		return netaddr.EndpointAddr{}, fmt.Errorf("bad id: %w", err)
	}
	var addrs []netaddr.TransportAddr
	for _, r := range vals["relay"] {
		u, err := netaddr.ParseRelayURL(r)
		if err != nil {
			return netaddr.EndpointAddr{}, fmt.Errorf("bad relay url: %w", err)
		}
		addrs = append(addrs, netaddr.RelayAddr{URL: u})
	}
	for _, ip := range vals["ip"] {
		ap, err := netip.ParseAddrPort(ip)
		if err != nil {
			return netaddr.EndpointAddr{}, fmt.Errorf("bad ip address: %w", err)
		}
		addrs = append(addrs, netaddr.IPAddr{Addr: ap})
	}
	return netaddr.NewEndpointAddr(id, addrs...), nil
}

// relayAddr is what a peer needs to use a relay started by this program.
type relayAddr struct {
	url     netaddr.RelayURL
	qadPort uint16 // UDP port of QUIC address discovery; 0 for none
	caDER   []byte // self-signed certificate, trusted as the only root
}

func encodeRelay(r relayAddr) string {
	var b strings.Builder
	b.WriteString(relayPrefix)
	b.WriteString("url=")
	b.WriteString(url.QueryEscape(r.url.String()))
	if r.qadPort != 0 {
		b.WriteString("&qad=")
		b.WriteString(strconv.Itoa(int(r.qadPort)))
	}
	if len(r.caDER) > 0 {
		b.WriteString("&ca=")
		b.WriteString(hex.EncodeToString(r.caDER))
	}
	return b.String()
}

// parseRelay reads a relay addr. A bare https:// or http:// URL is accepted
// as well; it is then verified against the system's roots.
func parseRelay(s string) (relayAddr, error) {
	if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") {
		u, err := netaddr.ParseRelayURL(s)
		if err != nil {
			return relayAddr{}, fmt.Errorf("bad relay url: %w", err)
		}
		return relayAddr{url: u}, nil
	}
	q, ok := strings.CutPrefix(s, relayPrefix)
	if !ok {
		return relayAddr{}, errors.New("not an iroh relay addr")
	}
	vals, err := url.ParseQuery(q)
	if err != nil {
		return relayAddr{}, fmt.Errorf("relay addr: %w", err)
	}
	var r relayAddr
	if v := vals.Get("url"); v == "" {
		return relayAddr{}, errors.New("relay addr has no url")
	} else if r.url, err = netaddr.ParseRelayURL(v); err != nil {
		return relayAddr{}, fmt.Errorf("bad relay url: %w", err)
	}
	if v := vals.Get("qad"); v != "" {
		p, err := strconv.ParseUint(v, 10, 16)
		if err != nil {
			return relayAddr{}, fmt.Errorf("bad qad port: %w", err)
		}
		r.qadPort = uint16(p)
	}
	if v := vals.Get("ca"); v != "" {
		if r.caDER, err = hex.DecodeString(strings.TrimSpace(v)); err != nil {
			return relayAddr{}, fmt.Errorf("bad ca: %w", err)
		}
	}
	return r, nil
}
