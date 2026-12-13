package main

import (
	"bufio"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// proxy is the front of the relay role: a reverse proxy on the lab address
// that forwards to the hub on 127.0.0.1, the way nginx fronts a production
// hub (it sets X-Real-IP, which the hub honours only from loopback). It
// counts every request per route and keeps a log of request times, so that
// a scenario can read the hub's request rate and the moment the hub
// committed an envelope (the answer to POST /relay/send) without changing
// the hub. Paths under /_netbench/ are the bench's own (admission) and are
// neither forwarded nor counted.
type proxy struct {
	rp    *httputil.ReverseProxy
	admin http.Handler
	log   *slog.Logger

	open atomic.Int64 // requests in progress (WebSocket upgrades included)
	in   atomic.Int64 // bytes received from clients
	out  atomic.Int64 // bytes sent to clients
	ws   wsCount      // upgraded connections, live

	wsBase map[string]int64 // ws at the start of the counting window

	mu     sync.Mutex
	since  time.Time
	routes map[string]*routeCount
	client map[string]int64
	events []event
	head   int // next slot when the ring is full
	full   bool
}

type routeCount struct {
	N   int64 `json:"n"`
	In  int64 `json:"in"`
	Out int64 `json:"out"`
}

// event is one finished request as the proxy saw it; times are Unix
// microseconds of the shared wall clock, so that they compare with the
// times other bench processes on the same host record.
type event struct {
	T0     int64  `json:"t0_us"`
	T1     int64  `json:"t1_us"`
	Route  string `json:"route"`
	Status int    `json:"status"`
	Client string `json:"client"`
	In     int64  `json:"in"`
	Out    int64  `json:"out"`
}

const (
	maxEvents = 200000
	maxRoutes = 512
)

func newProxy(upstream *url.URL, admin http.Handler, log *slog.Logger) *proxy {
	p := &proxy{admin: admin, log: log, since: time.Now(), routes: map[string]*routeCount{}, client: map[string]int64{}}
	p.rp = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(upstream)
			r.Out.Host = upstream.Host
			r.Out.Header.Del("X-Forwarded-For")
			r.Out.Header.Set("X-Real-IP", clientHost(r.In.RemoteAddr))
		},
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			MaxIdleConns:        1024,
			MaxIdleConnsPerHost: 1024,
			IdleConnTimeout:     90 * time.Second,
			DisableCompression:  true,
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Debug("hub unreachable", "path", r.URL.Path, "err", err)
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return p
}

func clientHost(remote string) string {
	h, _, err := net.SplitHostPort(remote)
	if err != nil {
		return remote
	}
	return h
}

// routeOf names a request by method and path, with every path segment that
// is an identifier (an AID, a hex or base64 token) replaced by {id}, so that
// requests about different agents count under one route.
func routeOf(method, path string) string {
	segs := strings.Split(path, "/")
	for i, s := range segs {
		if looksID(s) {
			segs[i] = "{id}"
		}
	}
	return method + " " + strings.Join(segs, "/")
}

func looksID(s string) bool {
	if strings.HasPrefix(s, "bafy") || len(s) >= 24 {
		return true
	}
	if len(s) < 16 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/_netbench/") {
		p.admin.ServeHTTP(w, r)
		return
	}
	t0 := time.Now()
	p.open.Add(1)
	defer p.open.Add(-1)
	route := routeOf(r.Method, r.URL.Path)
	client := clientHost(r.RemoteAddr)
	cw := &countWriter{ResponseWriter: w, status: http.StatusOK}
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		cw.ws = &p.ws
	}
	cw.out += headerBytes(r.Proto, "", nil) // the status line, approximately
	in := requestHeadBytes(r)
	var cr *countReader
	if r.Body != nil && r.Body != http.NoBody {
		cr = &countReader{rc: r.Body}
		r.Body = cr
	}
	defer func() {
		cw.out += headerBytes("", "", cw.Header())
		total := in + cw.hijackIn.Load()
		if cr != nil {
			total += cr.n // the request body (the envelope of POST /relay/send)
		}
		p.in.Add(total)
		p.out.Add(cw.out + cw.hijackOut.Load())
		p.record(event{T0: t0.UnixMicro(), T1: time.Now().UnixMicro(), Route: route, Status: cw.status,
			Client: client, In: total, Out: cw.out + cw.hijackOut.Load()})
	}()
	p.rp.ServeHTTP(cw, r)
}

func (p *proxy) record(e event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rc := p.routes[e.Route]
	if rc == nil {
		if len(p.routes) >= maxRoutes {
			e.Route = "other"
			if rc = p.routes["other"]; rc == nil {
				rc = &routeCount{}
				p.routes["other"] = rc
			}
		} else {
			rc = &routeCount{}
			p.routes[e.Route] = rc
		}
	}
	rc.N++
	rc.In += e.In
	rc.Out += e.Out
	if len(p.client) < 4096 || p.client[e.Client] > 0 {
		p.client[e.Client]++
	}
	if len(p.events) < maxEvents {
		p.events = append(p.events, e)
		return
	}
	p.events[p.head] = e
	p.head = (p.head + 1) % maxEvents
	p.full = true
}

// stats is what hub_stats answers; reset starts a new counting window.
func (p *proxy) stats(reset bool) result {
	p.mu.Lock()
	defer p.mu.Unlock()
	var total, in, out int64
	routes := make(map[string]routeCount, len(p.routes))
	for k, v := range p.routes {
		routes[k] = *v
		total += v.N
		in += v.In
		out += v.Out
	}
	clients := make(map[string]int64, len(p.client))
	for k, v := range p.client {
		clients[k] = v
	}
	res := result{
		"window_s": time.Since(p.since).Seconds(), "requests": total, "bytes_in": in, "bytes_out": out,
		"routes": routes, "clients": clients, "open": p.open.Load(),
	}
	now := p.ws.snapshot()
	res["websocket"] = wsDelta(now, p.wsBase)
	if reset {
		p.wsBase = now
		p.since = time.Now()
		p.routes = map[string]*routeCount{}
		p.client = map[string]int64{}
	}
	return res
}

// eventsSince returns the logged requests that ended at or after since (Unix
// microseconds) and whose route starts with prefix, in order of their end.
func (p *proxy) eventsSince(since int64, prefix string, limit int) []event {
	p.mu.Lock()
	all := p.events
	if p.full {
		all = append(append([]event(nil), p.events[p.head:]...), p.events[:p.head]...)
	} else {
		all = append([]event(nil), all...)
	}
	p.mu.Unlock()
	var out []event
	for _, e := range all {
		if e.T1 >= since && strings.HasPrefix(e.Route, prefix) {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].T1 < out[j].T1 })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func requestHeadBytes(r *http.Request) int64 {
	n := int64(len(r.Method) + len(r.URL.RequestURI()) + len(r.Proto) + 4)
	return n + headerBytes("", r.Host, r.Header)
}

func headerBytes(statusProto, host string, h http.Header) int64 {
	n := int64(0)
	if statusProto != "" {
		n += int64(len(statusProto) + 6)
	}
	if host != "" {
		n += int64(len("Host: ") + len(host) + 2)
	}
	for k, vs := range h {
		for _, v := range vs {
			n += int64(len(k) + len(v) + 4)
		}
	}
	return n + 2
}

type countReader struct {
	rc io.ReadCloser
	n  int64
}

func (c *countReader) Read(b []byte) (int, error) {
	n, err := c.rc.Read(b)
	c.n += int64(n)
	return n, err
}

func (c *countReader) Close() error { return c.rc.Close() }

// countWriter counts what goes back to the client. It passes Flush and
// Hijack through (server-sent events, WebSocket upgrades) and counts the
// bytes of a hijacked connection in both directions.
type countWriter struct {
	http.ResponseWriter
	status    int
	wrote     bool
	out       int64
	hijackIn  atomic.Int64
	hijackOut atomic.Int64
	ws        *wsCount // set for a WebSocket upgrade request
}

func (c *countWriter) WriteHeader(code int) {
	if !c.wrote {
		c.status = code
		c.wrote = true
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *countWriter) Write(b []byte) (int, error) {
	c.wrote = true
	n, err := c.ResponseWriter.Write(b)
	c.out += int64(n)
	return n, err
}

func (c *countWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *countWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(c.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	if c.status == http.StatusOK {
		c.status = http.StatusSwitchingProtocols
	}
	cc := &countConn{Conn: conn, in: &c.hijackIn, out: &c.hijackOut}
	if w := c.ws; w != nil {
		w.upgrades.Add(1)
		w.open.Add(1)
		cc.ws = w
		cc.rx = newWSFrames(false, &w.pingIn, &w.pongIn, &w.framesIn)
		cc.tx = newWSFrames(true, &w.pingOut, &w.pongOut, &w.framesOut)
	}
	// The server's reader may hold bytes the client sent after its request;
	// it is kept, and only writes go through the counting connection.
	return cc, bufio.NewReadWriter(rw.Reader, bufio.NewWriter(cc)), nil
}

func (c *countWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

type countConn struct {
	net.Conn
	in, out *atomic.Int64
	ws      *wsCount  // nil unless a WebSocket
	rx, tx  *wsFrames // frames from and to the client
	closed  atomic.Bool
}

func (c *countConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.in.Add(int64(n))
	if c.ws != nil && n > 0 {
		c.ws.bytesIn.Add(int64(n))
		c.rx.feed(b[:n]) // one reader goroutine per connection
	}
	return n, err
}

func (c *countConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.out.Add(int64(n))
	if c.ws != nil && n > 0 {
		c.ws.bytesOut.Add(int64(n))
		c.tx.feed(b[:n]) // one writer goroutine per connection
	}
	return n, err
}

func (c *countConn) Close() error {
	if c.ws != nil && c.closed.CompareAndSwap(false, true) {
		c.ws.open.Add(-1)
	}
	return c.Conn.Close()
}
