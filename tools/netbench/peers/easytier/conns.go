package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// conn is a dialled connection: a handle on one target's services. Every
// stream on it is its own TCP connection through the SOCKS5 server of
// easytier-core; the EasyTier links underneath belong to the mesh and stay
// up when a conn closes.
type conn struct {
	id     string
	target target
	dialAt time.Time
	urls   []string // listener URLs of the target this conn added as connectors

	mu       sync.Mutex
	streams  map[net.Conn]struct{}
	closed   bool
	path     string
	directAt time.Time // when the current direct period was first observed
}

func (c *conn) track(s net.Conn) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.streams[s] = struct{}{}
	return true
}

func (c *conn) untrack(s net.Conn) {
	c.mu.Lock()
	delete(c.streams, s)
	c.mu.Unlock()
	s.Close()
}

func (c *conn) closeStreams() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for s := range c.streams {
		s.Close()
	}
	c.streams = map[net.Conn]struct{}{}
}

func (c *conn) streamCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.streams)
}

func (c *conn) state() (path string, directAt time.Time, closed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.path, c.directAt, c.closed
}

// lookup finds an open conn by handle.
func (p *peer) lookup(id string) (*conn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.conns[id]
	if !ok {
		return nil, fmt.Errorf("unknown conn %q", id)
	}
	return c, nil
}

func timeoutOf(req *request, def time.Duration) time.Duration {
	if req.TimeoutMS != nil && *req.TimeoutMS > 0 {
		return time.Duration(*req.TimeoutMS * float64(time.Millisecond))
	}
	return def
}

// dial opens a conn to another peer's addr. The time runs until one empty
// E exchange has completed through EasyTier.
func (p *peer) dial(req *request) (result, error) {
	t0 := time.Now()
	if p.role != "peer" {
		return nil, errors.New("unsupported: a relay endpoint opens no connections")
	}
	t, err := parseAddr(req.Addr)
	if err != nil {
		return nil, err
	}
	deadline := t0.Add(timeoutOf(req, 15*time.Second))
	fresh := req.Fresh == nil || *req.Fresh

	var old []*conn
	var existing *conn
	p.mu.Lock()
	for id, c := range p.conns {
		if c.target.key() != t.key() {
			continue
		}
		if fresh {
			old = append(old, c)
			delete(p.conns, id)
		} else if existing == nil {
			existing = c
		}
	}
	p.mu.Unlock()
	for _, c := range old {
		p.release(c)
	}
	if existing != nil {
		if err := p.emptyExchange(t, deadline); err != nil {
			return nil, err
		}
		took := time.Since(t0)
		path, _, _ := existing.state()
		return result{"conn": existing.id, "ms": ms(took), "path": orUnknown(path)}, nil
	}

	urls := p.connectorURLs(t.urls)
	p.useConnectors(urls)
	if err := p.emptyExchange(t, deadline); err != nil {
		p.dropConnectors(urls)
		return nil, err
	}
	took := time.Since(t0)

	p.mu.Lock()
	p.nextConn++
	c := &conn{
		id:      "c" + strconv.Itoa(p.nextConn),
		target:  t,
		dialAt:  t0,
		urls:    urls,
		streams: map[net.Conn]struct{}{},
	}
	p.conns[c.id] = c
	p.mu.Unlock()
	if _, err := p.refresh(); err != nil {
		p.logf(levelWarn, "path after dial: %v", err)
	}
	c.mu.Lock()
	path := c.path
	if path == "direct" {
		// Direct at the first look: count it from the completed exchange,
		// not from the route query that followed it.
		c.directAt = t0.Add(took)
	}
	c.mu.Unlock()
	return result{"conn": c.id, "ms": ms(took), "path": orUnknown(path)}, nil
}

func orUnknown(path string) string {
	if path == "" {
		return "unknown"
	}
	return path
}

// emptyExchange opens an E stream to t and completes one empty frame
// before the deadline. Right after start the route to t may not have
// arrived yet, and easytier-core's SOCKS5 server then leaves a CONNECT
// pending rather than refusing it. Attempts therefore overlap: a new one
// starts every 250 ms while fewer than eight are pending, each is given up
// after 3 s, and the first to complete wins.
func (p *peer) emptyExchange(t target, deadline time.Time) error {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	results := make(chan error, 64)
	attempt := func() {
		actx, acancel := context.WithTimeout(ctx, 3*time.Second)
		defer acancel()
		results <- exchangeOnce(actx, p.socks, t)
	}
	go attempt()
	const gap = 250 * time.Millisecond
	pending := 1
	timer := time.NewTimer(gap)
	defer timer.Stop()
	var last error
	for {
		select {
		case err := <-results:
			pending--
			if err == nil {
				return nil
			}
			last = err
			if p.core.exited() {
				return fmt.Errorf("%s", p.core.exitReport())
			}
			if pending == 0 && ctx.Err() == nil {
				timer.Reset(50 * time.Millisecond)
			}
		case <-timer.C:
			if pending < 8 {
				go attempt()
				pending++
			}
			timer.Reset(gap)
		case <-ctx.Done():
			if last == nil {
				last = errors.New("no attempt completed")
			}
			return fmt.Errorf("timeout: no stream to %s: %v", t.key(), last)
		}
	}
}

// exchangeOnce opens one E stream and completes one empty frame.
func exchangeOnce(ctx context.Context, proxy string, t target) error {
	s, err := socksDial(ctx, proxy, t.vip, t.port)
	if err != nil {
		return err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, func() { s.Close() })
	defer stop()
	if _, err := s.Write([]byte{svcEcho, 0, 0, 0, 0}); err != nil {
		return err
	}
	var back [4]byte
	if _, err := io.ReadFull(s, back[:]); err != nil {
		return err
	}
	if binary.BigEndian.Uint32(back[:]) != 0 {
		return errors.New("empty echo frame came back with a length")
	}
	return nil
}

// openStream opens one stream on c, writes first (the service byte, when
// the caller does not send it later) and tracks the stream until release.
// A CONNECT that easytier-core refuses as unreachable or timed out is tried
// again, up to three attempts in all, and each retry is logged.
func (p *peer) openStream(c *conn, first []byte, timeout time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(timeout)
	var s net.Conn
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		var err error
		s, err = socksDial(ctx, p.socks, c.target.vip, c.target.port)
		cancel()
		if err == nil {
			break
		}
		var r *socksRefused
		if errors.As(err, &r) && r.transient() && attempt < 3 && time.Until(deadline) > time.Second {
			p.logf(levelWarn, "stream to %s, attempt %d: %v; trying again", c.target.key(), attempt, err)
			continue
		}
		return nil, err
	}
	if len(first) > 0 {
		if _, err := s.Write(first); err != nil {
			s.Close()
			return nil, err
		}
	}
	if !c.track(s) {
		s.Close()
		return nil, errors.New("conn closed")
	}
	return s, nil
}

// pathOf answers path with a fresh route query.
func (p *peer) pathOf(req *request) (result, error) {
	c, err := p.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	v, err := p.refresh()
	if err != nil {
		return nil, err
	}
	path, _, _ := c.state()
	var rtt any
	if ri, ok := v.byVIP[c.target.vip]; ok && ri.rttMS != nil {
		rtt = *ri.rttMS
	}
	return result{"path": orUnknown(path), "rtt_ms": rtt}, nil
}

// waitDirect waits until EasyTier reports a direct connection to the
// conn's target. A conn that is already direct answers with the time from
// its dial to the moment its direct path was first observed.
func (p *peer) waitDirect(req *request) (result, error) {
	t0 := time.Now()
	c, err := p.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	if path, at, _ := c.state(); path == "direct" {
		return result{"ms": ms(max(at.Sub(c.dialAt), 0))}, nil
	}
	p.fast.Add(1)
	defer p.fast.Add(-1)
	select {
	case p.kick <- struct{}{}:
	default:
	}
	deadline := t0.Add(timeoutOf(req, 15*time.Second))
	for {
		upd := p.updates()
		path, at, closed := c.state()
		if path == "direct" {
			return result{"ms": ms(max(at.Sub(t0), 0))}, nil
		}
		if closed {
			return nil, errors.New("conn closed")
		}
		rest := time.Until(deadline)
		if rest <= 0 {
			return nil, errors.New("timeout")
		}
		select {
		case <-upd:
		case <-time.After(rest):
		}
	}
}

// rtt measures count round trips of size bytes on one E stream.
func (p *peer) rtt(req *request) (result, error) {
	c, err := p.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	size, count := 64, 100
	if req.Size != nil {
		size = *req.Size
	}
	if req.Count != nil {
		count = *req.Count
	}
	if size < 0 || size > maxEchoFrame || count <= 0 {
		return nil, errors.New("size must be 0 to 64 MiB and count positive")
	}
	s, err := p.openStream(c, []byte{svcEcho}, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.untrack(s)
	frame := make([]byte, 4+size)
	binary.BigEndian.PutUint32(frame, uint32(size))
	fill(frame[4:])
	back := make([]byte, len(frame))
	interval := time.Duration(req.IntervalMS * float64(time.Millisecond))
	samples := make([]float64, 0, count)
	for i := range count {
		_ = s.SetDeadline(time.Now().Add(30 * time.Second))
		t := time.Now()
		if err := echoRound(s, frame, back); err != nil {
			return nil, fmt.Errorf("round trip %d: %v", i+1, err)
		}
		samples = append(samples, ms(time.Since(t)))
		if interval > 0 && i < count-1 {
			time.Sleep(interval)
		}
	}
	return result{"samples_ms": samples}, nil
}

// send writes bytes on one S stream and waits for the receiver's count.
func (p *peer) send(req *request) (result, error) {
	c, err := p.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	if req.Bytes == nil || *req.Bytes < 0 {
		return nil, errors.New("bytes must be given and not negative")
	}
	n := *req.Bytes
	chunk := 65536
	if req.Chunk != nil {
		chunk = *req.Chunk
	}
	if chunk <= 0 || chunk > 16<<20 {
		return nil, errors.New("chunk must be 1 byte to 16 MiB")
	}
	s, err := p.openStream(c, nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.untrack(s)
	buf := make([]byte, chunk)
	fill(buf)
	hdr := make([]byte, 9)
	hdr[0] = svcSink
	binary.BigEndian.PutUint64(hdr[1:], uint64(n))
	t0 := time.Now()
	if _, err := s.Write(hdr); err != nil {
		return nil, err
	}
	for rest := n; rest > 0; {
		w := int64(len(buf))
		if rest < w {
			w = rest
		}
		if _, err := s.Write(buf[:w]); err != nil {
			return nil, fmt.Errorf("after %d bytes: %v", n-rest, err)
		}
		rest -= w
	}
	var cnt [8]byte
	if _, err := io.ReadFull(s, cnt[:]); err != nil {
		return nil, fmt.Errorf("no count from the receiver: %v", err)
	}
	took := time.Since(t0)
	return result{"ms": ms(took), "bytes": int64(binary.BigEndian.Uint64(cnt[:]))}, nil
}

// hold opens the requested number of H streams on the conn and keeps them
// until close. Four opens run at a time: with sixteen, some CONNECTs through
// a shared node stalled until easytier-core's 10 s connect deadline on
// loopback; with four none did.
func (p *peer) hold(req *request) (result, error) {
	c, err := p.lookup(req.Conn)
	if err != nil {
		return nil, err
	}
	if req.Streams == nil || *req.Streams < 0 {
		return nil, errors.New("streams must be given and not negative")
	}
	m := *req.Streams
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		opened int
		last   error
	)
	sem := make(chan struct{}, 4)
	for range m {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			_, err := p.openStream(c, []byte{svcHold}, 30*time.Second)
			mu.Lock()
			if err != nil {
				last = err
			} else {
				opened++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if m > 0 && opened == 0 {
		return nil, fmt.Errorf("no stream opened: %v", last)
	}
	if opened < m {
		p.logf(levelWarn, "hold: %d of %d streams opened; last error: %v", opened, m, last)
	}
	return result{"open": opened}, nil
}

// closeConn closes a conn and its streams and drops its connectors.
func (p *peer) closeConn(req *request) (result, error) {
	p.mu.Lock()
	c, ok := p.conns[req.Conn]
	delete(p.conns, req.Conn)
	p.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown conn %q", req.Conn)
	}
	p.release(c)
	return result{}, nil
}

func (p *peer) release(c *conn) {
	c.closeStreams()
	p.dropConnectors(c.urls)
}

// fill writes pseudo-random bytes, so that no compression on the path can
// shrink the payload.
func fill(b []byte) {
	r := rand.New(rand.NewPCG(1, 2))
	for i := 0; i+8 <= len(b); i += 8 {
		binary.LittleEndian.PutUint64(b[i:], r.Uint64())
	}
	for i := len(b) &^ 7; i < len(b); i++ {
		b[i] = byte(r.Uint32())
	}
}

// connectorURLs picks the listener URLs of a target to add as connectors:
// those of this peer's transport, or all when none matches; none when
// opts.disable_p2p asks for relayed paths only.
func (p *peer) connectorURLs(urls []string) []string {
	if p.disableP2P {
		return nil
	}
	var mine, other []string
	for _, u := range urls {
		if p.ownURLs[u] {
			continue
		}
		if strings.HasPrefix(u, p.transport+"://") {
			mine = append(mine, u)
		} else {
			other = append(other, u)
		}
	}
	if len(mine) == 0 {
		return other
	}
	return mine
}

// useConnectors adds the target's listener URLs as EasyTier connectors, so
// that easytier-core opens a direct link to it besides its own traversal.
// The CLI calls run in the background; dial does not wait for them.
func (p *peer) useConnectors(urls []string) {
	if len(urls) == 0 {
		return
	}
	p.mu.Lock()
	for _, u := range urls {
		p.connectors[u]++
	}
	p.mu.Unlock()
	for _, u := range urls {
		go p.syncConnector(u)
	}
}

func (p *peer) dropConnectors(urls []string) {
	if len(urls) == 0 {
		return
	}
	p.mu.Lock()
	for _, u := range urls {
		if p.connectors[u]--; p.connectors[u] <= 0 {
			delete(p.connectors, u)
		}
	}
	p.mu.Unlock()
	for _, u := range urls {
		go p.syncConnector(u)
	}
}

// syncConnector makes easytier-core's connector list match the use count
// of one URL. Calls are serialised, so adds and removes cannot reorder.
func (p *peer) syncConnector(u string) {
	p.connOpMu.Lock()
	defer p.connOpMu.Unlock()
	p.mu.Lock()
	want, have, closing := p.connectors[u] > 0, p.added[u], p.closing
	p.mu.Unlock()
	if closing || want == have {
		return
	}
	op := "add"
	if !want {
		op = "remove"
	}
	if _, err := p.cli.run(5*time.Second, "connector", op, u); err != nil {
		p.mu.Lock()
		closing = p.closing
		p.mu.Unlock()
		if !closing {
			p.logf(levelWarn, "connector %s %s: %v", op, u, err)
		}
		return
	}
	p.mu.Lock()
	p.added[u] = want
	p.mu.Unlock()
	p.logf(levelDebug, "connector %s %s", op, u)
}

// updates returns a channel closed after the next route refresh.
func (p *peer) updates() <-chan struct{} {
	p.updMu.Lock()
	defer p.updMu.Unlock()
	return p.updCh
}

func (p *peer) broadcast() {
	p.updMu.Lock()
	close(p.updCh)
	p.updCh = make(chan struct{})
	p.updMu.Unlock()
}

// refresh queries the routes of easytier-core and updates the path of
// every conn, with a path event for every change.
func (p *peer) refresh() (routeView, error) {
	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()
	v, err := p.cli.peers(5 * time.Second)
	if err != nil {
		return v, err
	}
	seen := time.Now()
	p.mu.Lock()
	conns := make([]*conn, 0, len(p.conns))
	for _, c := range p.conns {
		conns = append(conns, c)
	}
	p.mu.Unlock()
	for _, c := range conns {
		path := "unknown"
		if ri, ok := v.byVIP[c.target.vip]; ok {
			path = "relay"
			if ri.direct {
				path = "direct"
			}
		}
		c.mu.Lock()
		prev := c.path
		c.path = path
		if path == "direct" && prev != "direct" {
			c.directAt = seen
		}
		c.mu.Unlock()
		if prev != "" && prev != path {
			p.event(map[string]any{"event": "path", "conn": c.id, "path": path})
		}
	}
	p.broadcast()
	return v, nil
}

// monitor refreshes paths while conns are open: every second, every 50 ms
// while a wait_direct request is pending, and at once when easytier-core
// logs a connection change.
func (p *peer) monitor() {
	for {
		interval := time.Second
		if p.fast.Load() > 0 {
			interval = 50 * time.Millisecond
		}
		select {
		case <-p.kick:
		case <-time.After(interval):
		}
		p.mu.Lock()
		closing, n := p.closing, len(p.conns)
		p.mu.Unlock()
		if closing {
			return
		}
		if n == 0 {
			continue
		}
		if _, err := p.refresh(); err != nil {
			p.logf(levelDebug, "route refresh: %v", err)
		}
	}
}
