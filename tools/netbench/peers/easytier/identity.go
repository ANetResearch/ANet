package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// defaultVNet is the virtual IPv4 network of a run unless opts.vnet names
// another. A /12 leaves 2^20 host addresses, so two seeds collide with a
// probability of about n²/2^21 for n peers (0.5 % at 100 peers).
const defaultVNet = "10.144.0.0/12"

// defaultNetwork is the EasyTier network name when opts.network is absent.
const defaultNetwork = "netbench"

// identity is everything a bench peer derives from its key seed.
type identity struct {
	seed       []byte
	privateKey string // base64 X25519 private key for secure mode
	publicKey  string // base64 X25519 public key, the peer_id in secure mode
	name       string // instance name and hostname: never the host's own name
}

// newIdentity derives the identity from key_seed (64 hexadecimal digits) or
// from 32 random bytes when the seed is absent.
func newIdentity(keySeed string) (identity, error) {
	var seed []byte
	if keySeed != "" {
		b, err := hex.DecodeString(keySeed)
		if err != nil || len(b) != 32 {
			return identity{}, fmt.Errorf("key_seed must be 64 hexadecimal digits")
		}
		seed = b
	} else {
		seed = make([]byte, 32)
		if _, err := rand.Read(seed); err != nil {
			return identity{}, err
		}
	}
	priv, err := ecdh.X25519().NewPrivateKey(derive(seed, "x25519"))
	if err != nil {
		return identity{}, err
	}
	return identity{
		seed:       seed,
		privateKey: base64.StdEncoding.EncodeToString(priv.Bytes()),
		publicKey:  base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()),
		name:       "nb-" + hex.EncodeToString(derive(seed, "name")[:5]),
	}, nil
}

// derive returns SHA-256 over a fixed label and the seed.
func derive(seed []byte, label string) []byte {
	h := sha256.New()
	h.Write([]byte("anet-netbench/easytier/" + label + "\x00"))
	h.Write(seed)
	return h.Sum(nil)
}

// defaultSecret is the network secret when opts.secret is absent. It is a
// public function of the network name: suitable for a lab run, not for any
// network that must keep outsiders out.
func defaultSecret(network string) string {
	sum := sha256.Sum256([]byte("anet-netbench/easytier/secret\x00" + network))
	return hex.EncodeToString(sum[:16])
}

// virtualIP chooses the peer's virtual IPv4 address: opts.vip when given
// (with or without a prefix length), otherwise a host address of vnet taken
// from the seed. The result carries the prefix length of vnet.
func virtualIP(vip, vnet string, seed []byte) (netip.Prefix, error) {
	if vnet == "" {
		vnet = defaultVNet
	}
	network, err := netip.ParsePrefix(vnet)
	if err != nil || !network.Addr().Is4() || network.Bits() > 30 {
		return netip.Prefix{}, fmt.Errorf("opts.vnet %q is not an IPv4 network of at least four addresses", vnet)
	}
	network = network.Masked()
	if vip != "" {
		if strings.Contains(vip, "/") {
			p, err := netip.ParsePrefix(vip)
			if err != nil || !p.Addr().Is4() {
				return netip.Prefix{}, fmt.Errorf("opts.vip %q is not an IPv4 address", vip)
			}
			return p, nil
		}
		a, err := netip.ParseAddr(vip)
		if err != nil || !a.Is4() {
			return netip.Prefix{}, fmt.Errorf("opts.vip %q is not an IPv4 address", vip)
		}
		return netip.PrefixFrom(a, network.Bits()), nil
	}
	hosts := uint32(1)<<(32-network.Bits()) - 2
	h := binary.BigEndian.Uint32(derive(seed, "vip")[:4])
	base := binary.BigEndian.Uint32(network.Addr().AsSlice())
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], base+1+h%hosts)
	return netip.PrefixFrom(netip.AddrFrom4(b), network.Bits()), nil
}

// target is a parsed peer addr: where its services are inside the network
// and, when the peer published them, its EasyTier listener URLs.
type target struct {
	vip  netip.Addr
	port int
	urls []string
}

const addrPrefix = "easytier:"

// formatAddr renders a peer addr: easytier:<vip>:<port>[;<url>,<url>...].
func formatAddr(vip netip.Addr, port int, urls []string) string {
	s := addrPrefix + vip.String() + ":" + strconv.Itoa(port)
	if len(urls) > 0 {
		s += ";" + strings.Join(urls, ",")
	}
	return s
}

// parseAddr reads an addr written by formatAddr.
func parseAddr(s string) (target, error) {
	rest, ok := strings.CutPrefix(s, addrPrefix)
	if !ok {
		return target{}, fmt.Errorf("addr %q is not an EasyTier bench peer address", s)
	}
	head, list, _ := strings.Cut(rest, ";")
	host, port, err := net.SplitHostPort(head)
	if err != nil {
		return target{}, fmt.Errorf("addr %q: %v", s, err)
	}
	vip, err := netip.ParseAddr(host)
	if err != nil || !vip.Is4() {
		return target{}, fmt.Errorf("addr %q: no virtual IPv4 address", s)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n <= 0 || n > 65535 {
		return target{}, fmt.Errorf("addr %q: bad service port", s)
	}
	t := target{vip: vip, port: n}
	for _, u := range strings.Split(list, ",") {
		if u = strings.TrimSpace(u); u != "" {
			t.urls = append(t.urls, u)
		}
	}
	return t, nil
}

// key identifies the services of a target, without its listener URLs.
func (t target) key() string { return t.vip.String() + ":" + strconv.Itoa(t.port) }

// listenerURLs renders one URL per scheme and advertised address.
func listenerURLs(schemes []string, hosts []string, port int) []string {
	var out []string
	for _, h := range hosts {
		for _, s := range schemes {
			out = append(out, s+"://"+net.JoinHostPort(h, strconv.Itoa(port)))
		}
	}
	return out
}

// advertisedHosts lists the addresses a peer publishes for its listeners:
// opts.advertise when given, else listen_ip when it names one address, else
// the host's up, non-loopback IPv4 addresses (at most eight), else
// 127.0.0.1.
func advertisedHosts(listenIP string, advertise []string) []string {
	if len(advertise) > 0 {
		return advertise
	}
	if ip := net.ParseIP(listenIP); ip != nil && !ip.IsUnspecified() {
		return []string{ip.String()}
	}
	var out []string
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil || n.IP.IsLinkLocalUnicast() || n.IP.IsLoopback() {
				continue
			}
			out = append(out, n.IP.String())
			if len(out) == 8 {
				return out
			}
		}
	}
	if len(out) == 0 {
		out = []string{"127.0.0.1"}
	}
	return out
}
