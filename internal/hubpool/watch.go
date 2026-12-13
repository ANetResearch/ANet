package hubpool

// watch.go: the watch channel, client side (3.2). One connection watches the versions of one row
// handed to one hub: the same items one /relay/status request carries. It is made on the
// anonymous side (no identity header, no TLS session shared with the signed side). The node sends
// got for each done item it processed; it closes the watch when the engine no longer needs it,
// and in any case at the deadline (15 minutes after the hand-over). A refused or failed watch is a
// fallback: the engine uses POST /relay/status on its schedule.

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/safego"
)

// watchHelloWait bounds the wait for the hello and the first frames.
const watchHelloWait = 10 * time.Second

// watchConn is one open watch.
type watchConn struct {
	p      *Pool
	m      *member
	ws     *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	status chan []nodesvc.WatchStatusItem
	done   chan struct{} // closed once the watch ended

	mu       sync.Mutex
	end      nodesvc.WatchEnd
	byNode   bool
	finished bool
}

var _ nodesvc.Watch = (*watchConn)(nil)

// openWatch dials the watch endpoint of the hub at req.Hub: each of its push authorities in
// order with /v4/watch, one attempt each.
func (p *Pool) openWatch(ctx context.Context, m *member, req nodesvc.WatchRequest) (*watchConn, error) {
	if len(req.Items) == 0 || len(req.Items) > hubapi.RelayStatusMaxItems {
		return nil, errors.New("hubpool: a watch carries 1 to 64 items")
	}
	key, err := hubKey(req.Hub)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	closed := p.closed || m.leaving
	p.mu.Unlock()
	if closed {
		return nil, nodesvc.ErrUnavailable
	}
	pinned := p.pinnedAID(key)
	items := make([]WatchItem, len(req.Items))
	for i, it := range req.Items {
		items[i] = WatchItem{RID: it.RID, Handle: it.Handle}
	}
	frame := watchFrame{T: "watch", Items: items, ViaHub: req.ViaHub}
	_, watchCh := channels()
	if _, err := encodeNodeFrame(watchCh, frame); err != nil {
		return nil, err
	}
	var lastErr error
	for _, pu := range p.pushURLsFor(key) {
		w, err := p.dialWatch(ctx, m, watchURLOf(pu), pinned, frame, req.Deadline)
		if err == nil {
			p.cnt.inc(cntWatchOpened)
			return w, nil
		}
		lastErr = err
	}
	p.cnt.inc(cntWatchRefused)
	if lastErr == nil {
		lastErr = errors.New("hubpool: no watch endpoint")
	}
	return nil, lastErr
}

func (p *Pool) dialWatch(ctx context.Context, m *member, wurl, pinned string, frame watchFrame, deadline time.Time) (*watchConn, error) {
	cl, _, err := p.httpc.sideFor(http.MethodGet, WatchPath, "", "", true)
	if err != nil {
		return nil, err
	}
	hdr := http.Header{}
	hdr.Set(hubapi.WireVersionHeader, strconv.Itoa(WireVersion))
	hdr.Set("User-Agent", p.httpc.userAgent)
	dctx, dcancel := context.WithTimeout(ctx, p.timing.Dial)
	defer dcancel()
	ws, _, err := websocket.Dial(dctx, wurl, &websocket.DialOptions{HTTPClient: cl, HTTPHeader: hdr,
		Subprotocols: []string{WatchSubprotocol}, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return nil, err
	}
	if ws.Subprotocol() != WatchSubprotocol {
		_ = ws.Close(closeNormal, "")
		return nil, errors.New("hubpool: the hub did not take the watch subprotocol")
	}
	ws.SetReadLimit(watchLimit)
	_, watchCh := channels()
	hctx, hcancel := context.WithTimeout(ctx, watchHelloWait)
	typ, msg, err := ws.Read(hctx)
	hcancel()
	if err != nil || typ != websocket.MessageText {
		_ = ws.Close(closeNormal, "")
		return nil, errors.New("hubpool: no hello on the watch")
	}
	t, _, err := decodeHubFrame(watchCh, msg)
	var hf watchHelloFrame
	if err != nil || t != "hello" || decodeInto(msg, &hf) != nil || hf.V != 4 {
		_ = ws.Close(closeBadFrame, "")
		return nil, errBadFrame
	}
	if pinned != "" && hf.Hub != pinned {
		p.cnt.inc(cntHelloMismatch)
		_ = ws.Close(closeBadFrame, "")
		return nil, errors.New("hubpool: watch hello from another hub")
	}
	b, err := encodeNodeFrame(watchCh, frame)
	if err != nil {
		_ = ws.Close(closeNormal, "")
		return nil, err
	}
	wctx, wcancel := context.WithTimeout(ctx, watchHelloWait)
	err = ws.Write(wctx, websocket.MessageText, b)
	wcancel()
	if err != nil {
		_ = ws.CloseNow()
		return nil, err
	}
	w := &watchConn{p: p, m: m, ws: ws, status: make(chan []nodesvc.WatchStatusItem, 8), done: make(chan struct{})}
	w.ctx, w.cancel = context.WithCancel(context.Background())
	if !deadline.IsZero() {
		w.ctx, w.cancel = context.WithDeadline(context.Background(), deadline)
	}
	p.mu.Lock()
	p.watches[w] = struct{}{}
	p.mu.Unlock()
	m.addWatch(w)
	safego.Go(p.ctx, "hubpool.watch", w.read)
	return w, nil
}

// read delivers status frames until the connection ends.
func (w *watchConn) read() {
	_, watchCh := channels()
	defer w.finish()
	safego.Go(w.p.ctx, "hubpool.watch.deadline", func() {
		<-w.ctx.Done()
		w.closeWith(closeNormal)
	})
	for {
		typ, msg, err := w.ws.Read(context.Background())
		if err != nil {
			w.mu.Lock()
			w.end.Code = int(websocket.CloseStatus(err))
			if w.end.Code < 0 {
				w.end.Code = 0
			}
			w.mu.Unlock()
			return
		}
		if typ != websocket.MessageText {
			w.closeWith(closeBadFrame)
			continue
		}
		t, _, err := decodeHubFrame(watchCh, msg)
		if err != nil {
			w.closeWith(closeBadFrame)
			continue
		}
		switch t {
		case "status":
			var f watchStatusFrame
			if decodeInto(msg, &f) != nil {
				w.closeWith(closeBadFrame)
				continue
			}
			items := make([]nodesvc.WatchStatusItem, len(f.Items))
			for i, it := range f.Items {
				items[i] = nodesvc.WatchStatusItem{RID: it.RID, State: it.State, DAck: it.DAck}
			}
			select {
			case w.status <- items:
			case <-w.ctx.Done():
			}
		case "err":
			// An error frame: the hub refused something of the watch; it stays open.
		default:
			w.closeWith(closeBadFrame)
		}
	}
}

// finish records the end, closes the status channel and forgets the watch.
func (w *watchConn) finish() {
	w.mu.Lock()
	if w.finished {
		w.mu.Unlock()
		return
	}
	w.finished = true
	code := w.end.Code
	switch {
	case code == closeHubNormal:
	case w.byNode && (code == closeNormal || code == 0):
	default:
		w.end.Fallback = true
	}
	if w.end.Fallback {
		w.p.cnt.inc(cntWatchRefused)
	}
	w.mu.Unlock()
	w.cancel()
	close(w.status)
	close(w.done)
	w.p.mu.Lock()
	delete(w.p.watches, w)
	w.p.mu.Unlock()
	w.m.dropWatch(w)
}

// Status delivers each status frame.
func (w *watchConn) Status() <-chan []nodesvc.WatchStatusItem { return w.status }

// Got confirms done items (got frames of at most 64 rids).
func (w *watchConn) Got(rids []string) {
	_, watchCh := channels()
	for len(rids) > 0 {
		n := min(len(rids), hubapi.RelayStatusMaxItems)
		b, err := encodeNodeFrame(watchCh, gotFrame{T: "got", RIDs: rids[:n]})
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), watchHelloWait)
		_ = w.ws.Write(ctx, websocket.MessageText, b)
		cancel()
		rids = rids[n:]
	}
}

// Close closes the watch with 1000.
func (w *watchConn) Close() { w.closeWith(closeNormal) }

func (w *watchConn) closeWith(code websocket.StatusCode) {
	w.mu.Lock()
	if code == closeNormal {
		w.byNode = true
	}
	w.mu.Unlock()
	safego.Go(w.p.ctx, "hubpool.watch.close", func() { _ = w.ws.Close(code, "") })
}

// End is how the watch ended (valid once Status is closed).
func (w *watchConn) End() nodesvc.WatchEnd {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.end
}

// waitWatchesEnded waits until each watch has ended (its close handshake done), at most limit.
func waitWatchesEnded(ws []*watchConn, limit time.Duration) {
	t := time.NewTimer(limit)
	defer t.Stop()
	for _, w := range ws {
		select {
		case <-w.done:
		case <-t.C:
			return
		}
	}
}

// closeWatchesSpread closes the watches one by one at uniformly random moments over spread
// (graceful stop, SR-22), and returns when all are closed or ctx ends.
func closeWatchesSpread(ctx context.Context, ws []*watchConn, spread time.Duration) {
	if len(ws) == 0 {
		return
	}
	at := make([]time.Duration, len(ws))
	for i := range at {
		at[i] = time.Duration(randFloat() * float64(spread))
	}
	order := make([]int, len(ws))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return at[order[a]] < at[order[b]] })
	start := time.Now()
	for _, i := range order {
		if d := at[i] - time.Since(start); d > 0 {
			t := time.NewTimer(d)
			select {
			case <-ctx.Done():
				t.Stop()
				for _, w := range ws {
					w.Close()
				}
				return
			case <-t.C:
			}
		}
		ws[i].Close()
	}
}
