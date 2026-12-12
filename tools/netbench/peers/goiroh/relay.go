package main

// role "relay": go-iroh's embeddable relay server (package relayserver)
// served over HTTPS in this process, with a self-signed certificate
// generated at start. The certificate travels inside the relay addr, and
// peers trust it as their only root.
//
// go-iroh v0.6.1 has no QUIC address discovery (QAD) server: its relay
// command and package serve the relay protocol over HTTP(S) only. A relay
// started here therefore offers no QAD, and its addr carries no qad port.
// opts.relay_impl "iroh" runs peer-iroh's relay (Rust iroh-relay, with QAD)
// as a child process instead; see README.md.

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tmc/go-iroh/netaddr"
	"github.com/tmc/go-iroh/relayserver"
)

// relayOpts are the stack-specific options of role "relay".
type relayOpts struct {
	RelayHost  string   `json:"relay_host"`
	ClientRate *float64 `json:"client_rate"`
	RelayImpl  string   `json:"relay_impl"`
}

type goRelay struct {
	log    *slog.Logger
	srv    *http.Server
	ln     net.Listener
	tx, rx atomic.Int64 // TCP payload bytes on the relay's connections
	active atomic.Int64 // open TCP connections (relay clients and probes)
	rs     *relayserver.Server
}

func startRelay(req *request, logger *slog.Logger) (role, result, error) {
	var o relayOpts
	if len(req.Opts) > 0 && string(req.Opts) != "null" {
		if err := json.Unmarshal(req.Opts, &o); err != nil {
			return nil, nil, fmt.Errorf("opts: %w", err)
		}
	}
	switch o.RelayImpl {
	case "", "go":
	case "iroh":
		return startChildRelay(req, logger)
	default:
		return nil, nil, fmt.Errorf("opts.relay_impl %q: want \"go\" or \"iroh\"", o.RelayImpl)
	}
	listen := req.ListenIP
	if listen == "" {
		listen = "0.0.0.0"
	}
	ip, err := netip.ParseAddr(listen)
	if err != nil {
		return nil, nil, fmt.Errorf("listen_ip: %w", err)
	}
	port, err := intArg("port", req.Port, 0, 0, 65535)
	if err != nil {
		return nil, nil, err
	}
	rate, err := intArg("opts.client_rate", o.ClientRate, 0, 0, 1<<40)
	if err != nil {
		return nil, nil, err
	}
	host := o.RelayHost
	if host == "" {
		host = ip.String()
		if ip.IsUnspecified() {
			host = "127.0.0.1"
		}
	}
	ln, err := net.Listen("tcp", netip.AddrPortFrom(ip, uint16(port)).String())
	if err != nil {
		return nil, nil, fmt.Errorf("bind tcp: %w", err)
	}
	httpsPort := ln.Addr().(*net.TCPAddr).Port
	urlHost := host
	if a, err := netip.ParseAddr(host); err == nil && a.Is6() {
		urlHost = "[" + a.String() + "]"
	}
	u, err := netaddr.ParseRelayURL("https://" + urlHost + ":" + strconv.Itoa(httpsPort) + "/")
	if err != nil {
		ln.Close()
		return nil, nil, fmt.Errorf("relay url: %w", err)
	}
	cert, der, err := selfSigned(host)
	if err != nil {
		ln.Close()
		return nil, nil, fmt.Errorf("certificate: %w", err)
	}
	// Every endpoint is admitted; the per-client rate limit (64 MiB/s by
	// default in go-iroh) is off unless opts.client_rate sets one, as on
	// peer-iroh's relay, which configures no limits.
	rs := relayserver.NewWithOptions(
		relayserver.WithRelayURLs(u), // enables relay protocol v3
		relayserver.WithClientRate(rate),
	)
	r := &goRelay{log: logger, ln: ln, rs: rs}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"http/1.1"},
		MinVersion:   tls.VersionTLS12,
	}
	r.srv = &http.Server{
		Handler:           rs,
		TLSConfig:         tlsConf,
		TLSNextProto:      map[string]func(*http.Server, *tls.Conn, http.Handler){}, // HTTP/1.1 only
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          log.New(slogWriter{logger}, "", 0),
	}
	go func() {
		err := r.srv.Serve(tls.NewListener(countingListener{Listener: ln, r: r}, tlsConf))
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("relay server", "err", err)
		}
	}()
	addr := encodeRelay(relayAddr{url: u, caDER: der})
	logger.Info("relay ready", "url", u.String(), "https", ln.Addr().String(), "qad", "none (go-iroh has no QAD server)")
	return r, result{"peer_id": u.String(), "addr": addr}, nil
}

// selfSigned makes an ECDSA P-256 certificate for host, localhost and
// 127.0.0.1, valid for a day, signed by its own key. It is not a CA
// certificate: a peer trusts it directly as its root.
func selfSigned(host string) (tls.Certificate, []byte, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 63))
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "peer-goiroh relay"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, n := range []string{host, "localhost", "127.0.0.1"} {
		if a, err := netip.ParseAddr(n); err == nil {
			tmpl.IPAddresses = appendIP(tmpl.IPAddresses, net.IP(a.AsSlice()))
		} else {
			tmpl.DNSNames = appendName(tmpl.DNSNames, n)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}, der, nil
}

func appendIP(l []net.IP, ip net.IP) []net.IP {
	for _, x := range l {
		if x.Equal(ip) {
			return l
		}
	}
	return append(l, ip)
}

func appendName(l []string, n string) []string {
	for _, x := range l {
		if x == n {
			return l
		}
	}
	return append(l, n)
}

func (r *goRelay) stats() result {
	snap := r.rs.Snapshot()
	return result{
		"rss_kb":  rssKB(),
		"conns":   max(r.active.Load(), 0),
		"streams": 0,
		"wire":    map[string]int64{"tx": r.tx.Load(), "rx": r.rx.Load()},
		"relay": map[string]uint64{
			"clients_accepted":    snap["clients_accepted"],
			"datagrams_forwarded": snap["datagrams_forwarded"],
			"datagrams_dropped":   snap["datagrams_dropped"],
		},
	}
}

func (r *goRelay) shutdown() {
	snap := r.rs.Snapshot()
	r.log.Info("relay stopping", "clients_accepted", snap["clients_accepted"],
		"datagrams_forwarded", snap["datagrams_forwarded"], "datagrams_dropped", snap["datagrams_dropped"])
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = r.srv.Shutdown(ctx) // hijacked WebSocket connections are not waited for
	_ = r.srv.Close()
}

// countingListener counts the TCP payload bytes (TLS records included) and
// the open connections of the relay.
type countingListener struct {
	net.Listener
	r *goRelay
}

func (l countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.r.active.Add(1)
	return &countedConn{Conn: c, r: l.r}, nil
}

type countedConn struct {
	net.Conn
	r    *goRelay
	once sync.Once
}

func (c *countedConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.r.rx.Add(int64(n))
	return n, err
}

func (c *countedConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.r.tx.Add(int64(n))
	return n, err
}

func (c *countedConn) Close() error {
	c.once.Do(func() { c.r.active.Add(-1) })
	return c.Conn.Close()
}

// slogWriter sends the HTTP server's error log to the structured log.
type slogWriter struct{ l *slog.Logger }

func (w slogWriter) Write(p []byte) (int, error) {
	w.l.Debug("relay http", "msg", string(trimNL(p)))
	return len(p), nil
}

func trimNL(p []byte) []byte {
	for len(p) > 0 && (p[len(p)-1] == '\n' || p[len(p)-1] == '\r') {
		p = p[:len(p)-1]
	}
	return p
}

// childRelay is peer-iroh (the Rust iroh peer) running its relay role as a
// child of this process: the Rust iroh-relay server with QUIC address
// discovery. It is a diagnostic option, used to separate go-iroh's missing
// QAD server from the behaviour of go-iroh endpoints.
type childRelay struct {
	log  *slog.Logger
	cmd  *exec.Cmd
	in   io.WriteCloser
	mu   sync.Mutex
	next int
	wait map[int]chan map[string]any
	done chan struct{}
}

func startChildRelay(req *request, logger *slog.Logger) (role, result, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	bin := filepath.Join(filepath.Dir(self), "peer-iroh")
	if v := os.Getenv("PEER_GOIROH_RUST_RELAY"); v != "" {
		bin = v
	}
	cmd := exec.Command(bin, "--stdio", "--log-level", "info")
	cmd.Stderr = os.Stderr
	// The child dies with this process, whatever ends it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start %s: %w", bin, err)
	}
	c := &childRelay{log: logger, cmd: cmd, in: in, wait: map[int]chan map[string]any{}, done: make(chan struct{})}
	go func() {
		defer close(c.done)
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				continue
			}
			id, ok := m["id"].(float64)
			if !ok {
				continue
			}
			c.mu.Lock()
			ch := c.wait[int(id)]
			delete(c.wait, int(id))
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
		_ = cmd.Wait()
	}()
	args := map[string]any{"role": "relay", "listen_ip": req.ListenIP}
	if req.Port != nil {
		args["port"] = *req.Port
	}
	if len(req.Opts) > 0 {
		args["opts"] = req.Opts
	}
	res, err := c.call("start", args, 30*time.Second)
	if err != nil {
		c.shutdown()
		return nil, nil, fmt.Errorf("peer-iroh relay: %w", err)
	}
	logger.Info("rust relay ready", "pid", cmd.Process.Pid, "addr", res["addr"])
	return c, result{"peer_id": res["peer_id"], "addr": res["addr"], "relay_impl": "iroh"}, nil
}

func (c *childRelay) call(op string, args map[string]any, timeout time.Duration) (map[string]any, error) {
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan map[string]any, 1)
	c.wait[id] = ch
	c.mu.Unlock()
	m := map[string]any{"id": id, "op": op}
	for k, v := range args {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		if r["ok"] != true {
			return nil, fmt.Errorf("%v", r["error"])
		}
		delete(r, "id")
		delete(r, "ok")
		return r, nil
	case <-c.done:
		return nil, errors.New("peer-iroh exited")
	case <-time.After(timeout):
		return nil, errors.New("no answer")
	}
}

func (c *childRelay) stats() result {
	r, err := c.call("stats", nil, 10*time.Second)
	if err != nil {
		return result{"rss_kb": rssKB(), "conns": 0, "streams": 0, "wire": nil}
	}
	return result(r)
}

// shutdown stops the child: stop, then end of input, then its own PID.
func (c *childRelay) shutdown() {
	_, _ = c.call("stop", nil, 3*time.Second)
	_ = c.in.Close()
	select {
	case <-c.done:
	case <-time.After(3 * time.Second):
		_ = c.cmd.Process.Kill()
		<-c.done
	}
}
