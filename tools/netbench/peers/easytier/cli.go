package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// cliRunner runs easytier-cli against the RPC portal of this peer's
// easytier-core. At most two invocations run at a time.
type cliRunner struct {
	path string
	rpc  string // 127.0.0.1:<port>
	sem  chan struct{}
}

func newCLIRunner(path, rpc string) *cliRunner {
	return &cliRunner{path: path, rpc: rpc, sem: make(chan struct{}, 2)}
}

// json runs one subcommand with JSON output and returns standard output.
func (c *cliRunner) json(timeout time.Duration, args ...string) ([]byte, error) {
	return c.run(timeout, append([]string{"-o", "json"}, args...)...)
}

// run runs one subcommand.
func (c *cliRunner) run(timeout time.Duration, args ...string) ([]byte, error) {
	c.sem <- struct{}{}
	defer func() { <-c.sem }()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.path, append([]string{"-p", c.rpc}, args...)...)
	cmd.Env = childEnv()
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if i := strings.IndexByte(msg, '\n'); i >= 0 {
			msg = msg[:i]
		}
		return nil, fmt.Errorf("easytier-cli %s: %v: %s", strings.Join(args, " "), err, msg)
	}
	return out.Bytes(), nil
}

// flexInt reads a JSON integer written as a number or as a string, as
// easytier-cli mixes both.
type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" || s == "-" {
		*f = 0
		return nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		*f = flexInt(n)
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("not a number: %s", s)
	}
	*f = flexInt(v)
	return nil
}

// nodeInfo is the part of `easytier-cli node info` this program reads.
// The full output also holds the configuration, secrets included; it is
// never logged.
type nodeInfo struct {
	PeerID    flexInt  `json:"peer_id"`
	Listeners []string `json:"listeners"`
}

func (c *cliRunner) node(timeout time.Duration) (nodeInfo, error) {
	b, err := c.json(timeout, "node", "info")
	if err != nil {
		return nodeInfo{}, err
	}
	var n nodeInfo
	if err := json.Unmarshal(b, &n); err != nil {
		return nodeInfo{}, fmt.Errorf("easytier-cli node info: %v", err)
	}
	return n, nil
}

// peerConn is one live EasyTier connection to a directly connected peer.
type peerConn struct {
	ConnID string `json:"conn_id"`
	Tunnel struct {
		TunnelType string `json:"tunnel_type"`
	} `json:"tunnel"`
	Stats struct {
		RxBytes   flexInt `json:"rx_bytes"`
		TxBytes   flexInt `json:"tx_bytes"`
		LatencyUS flexInt `json:"latency_us"`
	} `json:"stats"`
	NoiseLocalKey string `json:"noise_local_static_pubkey"`
}

// peerEntry is one row of `easytier-cli -v -o json peer list`: the route
// to a member and, for a directly connected one, its connections.
type peerEntry struct {
	Route struct {
		PeerID      flexInt `json:"peer_id"`
		Hostname    string  `json:"hostname"`
		Cost        flexInt `json:"cost"`
		PathLatency flexInt `json:"path_latency"`
		IPv4        *struct {
			Address struct {
				Addr flexInt `json:"addr"`
			} `json:"address"`
		} `json:"ipv4_addr"`
	} `json:"route"`
	Peer *struct {
		PeerID flexInt    `json:"peer_id"`
		Conns  []peerConn `json:"conns"`
	} `json:"peer"`
}

// routeView is what this peer's easytier-core knows about each member,
// keyed by virtual IPv4 address.
type routeView struct {
	at     time.Time
	byVIP  map[netip.Addr]routeInfo
	linked bool       // at least one member or shared node is directly connected
	conns  []peerConn // every live connection of this node
}

// routeInfo is the route to one member.
type routeInfo struct {
	direct bool     // a live EasyTier connection to the member exists
	rttMS  *float64 // the connection's latency, or the route's path latency
	peerID int64
}

func (c *cliRunner) peers(timeout time.Duration) (routeView, error) {
	b, err := c.run(timeout, "-v", "-o", "json", "peer", "list")
	if err != nil {
		return routeView{}, err
	}
	var rows []peerEntry
	if err := json.Unmarshal(b, &rows); err != nil {
		return routeView{}, fmt.Errorf("easytier-cli peer list: %v", err)
	}
	v := routeView{at: time.Now(), byVIP: map[netip.Addr]routeInfo{}}
	for _, r := range rows {
		ri := routeInfo{peerID: int64(r.Route.PeerID)}
		if r.Peer != nil && len(r.Peer.Conns) > 0 {
			ri.direct = true
			v.linked = true
			best := -1.0
			for _, pc := range r.Peer.Conns {
				v.conns = append(v.conns, pc)
				if l := float64(pc.Stats.LatencyUS) / 1000; l > 0 && (best < 0 || l < best) {
					best = l
				}
			}
			if best > 0 {
				ri.rttMS = &best
			}
		}
		if !ri.direct && r.Route.PathLatency > 0 {
			l := float64(r.Route.PathLatency)
			ri.rttMS = &l
		}
		if r.Route.IPv4 == nil || r.Route.IPv4.Address.Addr == 0 {
			continue
		}
		var a [4]byte
		binary.BigEndian.PutUint32(a[:], uint32(r.Route.IPv4.Address.Addr))
		v.byVIP[netip.AddrFrom4(a)] = ri
	}
	return v, nil
}

// foreignConns lists the connections a shared node holds for foreign
// networks (`easytier-cli -o json peer list-foreign`).
func (c *cliRunner) foreignConns(timeout time.Duration) ([]peerConn, error) {
	b, err := c.json(timeout, "peer", "list-foreign")
	if err != nil {
		return nil, err
	}
	var nets map[string]struct {
		Peers []struct {
			Conns []peerConn `json:"conns"`
		} `json:"peers"`
	}
	if err := json.Unmarshal(b, &nets); err != nil {
		return nil, fmt.Errorf("easytier-cli peer list-foreign: %v", err)
	}
	var out []peerConn
	for _, n := range nets {
		for _, p := range n.Peers {
			out = append(out, p.Conns...)
		}
	}
	return out, nil
}
