// peer-tcp is the baseline bench peer: plain TCP, one connection per
// stream, direct dialling only, no relay and no NAT traversal. It models
// the transport of today's tools/anetpeer, so that every candidate stack is
// compared with what ANet already has.
//
//	peer-tcp --stdio
package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type counters struct{ tx, rx atomic.Int64 }

var wire counters

// countConn counts the payload bytes this process moves on its sockets.
type countConn struct{ net.Conn }

func (c countConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	wire.rx.Add(int64(n))
	return n, err
}

func (c countConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	wire.tx.Add(int64(n))
	return n, err
}

type session struct {
	target  string
	opened  time.Time
	control net.Conn
	mu      sync.Mutex
	holds   []net.Conn
}

type state struct {
	mu       sync.Mutex
	ln       net.Listener
	peerID   string
	sessions map[string]*session
	nextConn int
	inbound  atomic.Int64
	streams  atomic.Int64
}

var st = &state{sessions: map[string]*session{}}

var out = struct {
	sync.Mutex
	w *bufio.Writer
}{w: bufio.NewWriter(os.Stdout)}

func reply(m map[string]any) {
	b, _ := json.Marshal(m)
	out.Lock()
	out.w.Write(append(b, '\n'))
	out.w.Flush()
	out.Unlock()
}

func main() {
	if len(os.Args) < 2 || os.Args[1] != "--stdio" {
		fmt.Fprintln(os.Stderr, "usage: peer-tcp --stdio")
		os.Exit(2)
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var req map[string]any
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		op, _ := req["op"].(string)
		if op == "stop" {
			reply(map[string]any{"id": req["id"], "ok": true})
			os.Exit(0)
		}
		go handle(req)
	}
}

func handle(req map[string]any) {
	id := req["id"]
	res, err := dispatch(req)
	if err != nil {
		reply(map[string]any{"id": id, "ok": false, "error": err.Error()})
		return
	}
	if res == nil {
		res = map[string]any{}
	}
	res["id"] = id
	res["ok"] = true
	reply(res)
}

func dispatch(req map[string]any) (map[string]any, error) {
	switch req["op"] {
	case "start":
		return start(req)
	case "dial":
		return dial(req)
	case "path":
		if _, err := sess(req); err != nil {
			return nil, err
		}
		return map[string]any{"path": "direct", "rtt_ms": nil}, nil
	case "wait_direct":
		s, err := sess(req)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ms": ms(time.Since(s.opened))}, nil
	case "rtt":
		return rtt(req)
	case "send":
		return send(req)
	case "hold":
		return hold(req)
	case "close":
		return closeSess(req)
	case "stats":
		return stats(), nil
	}
	return nil, fmt.Errorf("unknown op %v", req["op"])
}

func start(req map[string]any) (map[string]any, error) {
	if role, _ := req["role"].(string); role == "relay" {
		return nil, errors.New("unsupported")
	}
	ip, _ := req["listen_ip"].(string)
	if ip == "" {
		ip = "0.0.0.0"
	}
	port := int(numArg(req, "port", 0))
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	st.mu.Lock()
	st.ln = ln
	if seed, _ := req["key_seed"].(string); seed != "" {
		h := sha256.Sum256([]byte(seed))
		st.peerID = hex.EncodeToString(h[:8])
	} else {
		var b [8]byte
		_, _ = rand.Read(b[:])
		st.peerID = hex.EncodeToString(b[:])
	}
	st.mu.Unlock()
	go accept(ln)
	host := ip
	if host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	return map[string]any{"peer_id": st.peerID, "addr": "tcp://" + net.JoinHostPort(host, p)}, nil
}

func accept(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go serve(countConn{c})
	}
}

// serve answers one inbound stream: E echo, S sink, H hold.
func serve(c net.Conn) {
	defer c.Close()
	st.inbound.Add(1)
	defer st.inbound.Add(-1)
	var kind [1]byte
	if _, err := io.ReadFull(c, kind[:]); err != nil {
		return
	}
	switch kind[0] {
	case 'E':
		var hdr [4]byte
		buf := make([]byte, 0, 4096)
		for {
			if _, err := io.ReadFull(c, hdr[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint32(hdr[:])
			if int(n) > cap(buf) {
				buf = make([]byte, n)
			}
			buf = buf[:n]
			if _, err := io.ReadFull(c, buf); err != nil {
				return
			}
			if _, err := c.Write(append(hdr[:], buf...)); err != nil {
				return
			}
		}
	case 'S':
		var hdr [8]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint64(hdr[:])
		got, _ := io.CopyN(io.Discard, c, int64(n))
		binary.BigEndian.PutUint64(hdr[:], uint64(got))
		_, _ = c.Write(hdr[:])
	case 'H':
		_, _ = io.Copy(io.Discard, c)
	}
}

func target(addr string) (string, error) {
	t, ok := strings.CutPrefix(addr, "tcp://")
	if !ok {
		return "", fmt.Errorf("not a peer-tcp address: %q", addr)
	}
	return t, nil
}

func open(t string, kind byte, timeout time.Duration) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", t, timeout)
	if err != nil {
		return nil, err
	}
	cc := countConn{c}
	if _, err := cc.Write([]byte{kind}); err != nil {
		c.Close()
		return nil, err
	}
	return cc, nil
}

func echoOnce(c net.Conn, size int) error {
	buf := make([]byte, 4+size)
	binary.BigEndian.PutUint32(buf, uint32(size))
	if _, err := c.Write(buf); err != nil {
		return err
	}
	_, err := io.ReadFull(c, buf)
	return err
}

func dial(req map[string]any) (map[string]any, error) {
	addr, _ := req["addr"].(string)
	t, err := target(addr)
	if err != nil {
		return nil, err
	}
	timeout := time.Duration(numArg(req, "timeout_ms", 15000)) * time.Millisecond
	t0 := time.Now()
	c, err := open(t, 'E', timeout)
	if err != nil {
		return nil, err
	}
	if err := echoOnce(c, 0); err != nil {
		c.Close()
		return nil, err
	}
	d := time.Since(t0)
	st.mu.Lock()
	st.nextConn++
	h := "c" + strconv.Itoa(st.nextConn)
	st.sessions[h] = &session{target: t, opened: t0, control: c}
	st.mu.Unlock()
	return map[string]any{"conn": h, "ms": ms(d), "path": "direct"}, nil
}

func sess(req map[string]any) (*session, error) {
	h, _ := req["conn"].(string)
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.sessions[h]
	if s == nil {
		return nil, fmt.Errorf("no connection %q", h)
	}
	return s, nil
}

func rtt(req map[string]any) (map[string]any, error) {
	s, err := sess(req)
	if err != nil {
		return nil, err
	}
	size := int(numArg(req, "size", 64))
	count := int(numArg(req, "count", 100))
	gap := time.Duration(numArg(req, "interval_ms", 0)) * time.Millisecond
	c, err := open(s.target, 'E', 15*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	st.streams.Add(1)
	defer st.streams.Add(-1)
	samples := make([]float64, 0, count)
	for i := 0; i < count; i++ {
		t0 := time.Now()
		if err := echoOnce(c, size); err != nil {
			return nil, err
		}
		samples = append(samples, ms(time.Since(t0)))
		if gap > 0 {
			time.Sleep(gap)
		}
	}
	return map[string]any{"samples_ms": samples}, nil
}

func send(req map[string]any) (map[string]any, error) {
	s, err := sess(req)
	if err != nil {
		return nil, err
	}
	total := int64(numArg(req, "bytes", 0))
	chunk := int(numArg(req, "chunk", 65536))
	c, err := open(s.target, 'S', 15*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	st.streams.Add(1)
	defer st.streams.Add(-1)
	t0 := time.Now()
	var hdr [8]byte
	binary.BigEndian.PutUint64(hdr[:], uint64(total))
	if _, err := c.Write(hdr[:]); err != nil {
		return nil, err
	}
	buf := make([]byte, chunk)
	for left := total; left > 0; {
		n := int64(len(buf))
		if left < n {
			n = left
		}
		if _, err := c.Write(buf[:n]); err != nil {
			return nil, err
		}
		left -= n
	}
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return nil, err
	}
	return map[string]any{"ms": ms(time.Since(t0)), "bytes": binary.BigEndian.Uint64(hdr[:])}, nil
}

func hold(req map[string]any) (map[string]any, error) {
	s, err := sess(req)
	if err != nil {
		return nil, err
	}
	n := int(numArg(req, "streams", 1))
	opened := 0
	for i := 0; i < n; i++ {
		c, err := open(s.target, 'H', 15*time.Second)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.holds = append(s.holds, c)
		s.mu.Unlock()
		st.streams.Add(1)
		opened++
	}
	return map[string]any{"open": opened}, nil
}

func closeSess(req map[string]any) (map[string]any, error) {
	h, _ := req["conn"].(string)
	st.mu.Lock()
	s := st.sessions[h]
	delete(st.sessions, h)
	st.mu.Unlock()
	if s == nil {
		return nil, fmt.Errorf("no connection %q", h)
	}
	s.control.Close()
	s.mu.Lock()
	for _, c := range s.holds {
		c.Close()
		st.streams.Add(-1)
	}
	s.holds = nil
	s.mu.Unlock()
	return nil, nil
}

func stats() map[string]any {
	st.mu.Lock()
	conns := len(st.sessions)
	st.mu.Unlock()
	return map[string]any{
		"rss_kb":  rssKB(),
		"conns":   conns + int(st.inbound.Load()),
		"streams": st.streams.Load(),
		"wire":    map[string]any{"tx": wire.tx.Load(), "rx": wire.rx.Load()},
	}
}

func rssKB() any {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			f := strings.Fields(v)
			if len(f) > 0 {
				n, _ := strconv.Atoi(f[0])
				return n
			}
		}
	}
	return nil
}

func numArg(req map[string]any, k string, def float64) float64 {
	if v, ok := req[k].(float64); ok {
		return v
	}
	return def
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
