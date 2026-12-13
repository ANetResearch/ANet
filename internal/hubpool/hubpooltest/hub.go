package hubpooltest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ANetResearch/ANetCore/identity"
	"github.com/ANetResearch/ANetCore/relayauth"
)

// Request is one request the hub received.
type Request struct {
	Method, Path string
	Header       http.Header
	Body         []byte
}

// Hub is an in-memory hub: mailboxes, the push and watch channels, signed poll and ack with
// wait_ms, the anonymous status query, /v4/hubs, standby registrations and the publication routes.
type Hub struct {
	Self *identity.Controller
	Ch   *Channels

	mu       sync.Mutex
	agents   map[string][]identity.SignedEvent
	standby  map[string][]identity.SignedEvent
	rows     map[string][]Row
	nextID   uint64
	dacks    map[string][]byte // by handle
	rids     map[string]string // rid -> handle (rows queued with a watchable rid)
	ridAID   map[string]string
	floors   map[string]uint64
	sigs     map[string]bool
	notices  map[string][]byte
	waiters  map[string]chan struct{}
	requests []Request
	// HubsAnswer is the body of GET /v4/hubs (nil: 404).
	HubsAnswer []byte
	// Down, when set, answers every HTTP request 503 and refuses upgrades.
	Down bool
	// StandbyPosts, KeyPosts, KELPushes and Revokes count the publication routes; RevokedIDs
	// holds the revoked capability ids.
	StandbyPosts, KeyPosts, KELPushes, Revokes int
	RevokedIDs                                 []string
	// StandbyLeaves counts the standby leaves.
	StandbyLeaves int
	// RevokeStatus, when set, answers /mailbox/revoke with it.
	RevokeStatus int
	// StandbyStatus, when set, refuses /v4/mailbox/standby with it (reason standby_full).
	StandbyStatus int
	// Polls counts the signed polls; WaitPolls those with wait_ms.
	Polls, WaitPolls int
	// KELsGate, when set, holds GET /hub/kels until it is closed.
	KELsGate chan struct{}
}

// NewHub returns a hub with a fresh identity.
func NewHub(self *identity.Controller) *Hub {
	h := &Hub{Self: self, agents: map[string][]identity.SignedEvent{}, standby: map[string][]identity.SignedEvent{},
		rows: map[string][]Row{}, dacks: map[string][]byte{}, rids: map[string]string{}, ridAID: map[string]string{},
		floors: map[string]uint64{}, sigs: map[string]bool{}, notices: map[string][]byte{}, waiters: map[string]chan struct{}{}}
	h.Ch = NewChannels(h)
	return h
}

// Register registers aid at the hub with its KEL.
func (h *Hub) Register(kel []identity.SignedEvent) {
	st, err := identity.Replay(kel)
	if err != nil || len(st) == 0 {
		return
	}
	h.mu.Lock()
	h.agents[st[0].AID] = kel
	h.mu.Unlock()
}

// SetNotice sets the notice bytes the hub hands aid.
func (h *Hub) SetNotice(aid string, n []byte) {
	h.mu.Lock()
	h.notices[aid] = n
	h.mu.Unlock()
}

// Enqueue queues env for aid; rid and handle make it watchable (nil for none). It returns the id.
func (h *Hub) Enqueue(aid string, env, rid, handle []byte) uint64 {
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	h.rows[aid] = append(h.rows[aid], Row{ID: id, At: uint64(time.Now().UnixMilli()), Env: env})
	if rid != nil {
		h.rids[b64(rid)] = b64(handle)
		h.ridAID[b64(rid)+"|"+strconv.FormatUint(id, 10)] = aid
	}
	if w := h.waiters[aid]; w != nil {
		close(w)
		delete(h.waiters, aid)
	}
	h.mu.Unlock()
	h.Ch.Notify(aid)
	return id
}

// Pending is the ids queued for aid.
func (h *Hub) Pending(aid string) []uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []uint64
	for _, r := range h.rows[aid] {
		out = append(out, r.ID)
	}
	return out
}

// Requests returns the requests received so far.
func (h *Hub) Requests() []Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Request(nil), h.requests...)
}

// SetDown sets the hub down (503 to everything) or up.
func (h *Hub) SetDown(down bool) {
	h.mu.Lock()
	h.Down = down
	h.mu.Unlock()
}

// Locked runs f under the hub's lock (tests read counters with it).
func (h *Hub) Locked(f func(h *Hub)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f(h)
}

// ---- Backend ----

func (h *Hub) HubAID() string { return h.Self.AID() }

func (h *Hub) KEL(aid string) ([]identity.SignedEvent, bool, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if k, ok := h.agents[aid]; ok {
		return k, false, true
	}
	if k, ok := h.standby[aid]; ok {
		return k, true, true
	}
	return nil, false, false
}

func (h *Hub) Rows(aid string, after uint64, limit int) ([]Row, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Row
	for _, r := range h.rows[aid] {
		if r.ID > after {
			if len(out) == limit {
				return out, true
			}
			out = append(out, r)
		}
	}
	return out, false
}

func (h *Hub) Ack(aid string, items []AckItem) (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	acked, stored := 0, 0
	for _, it := range items {
		rows := h.rows[aid]
		for i, r := range rows {
			if r.ID == it.ID {
				h.rows[aid] = append(rows[:i:i], rows[i+1:]...)
				acked++
				break
			}
		}
		if it.Handle != nil {
			h.dacks[b64(it.Handle)] = it.DAck
			stored++
		}
	}
	return acked, stored
}

func (h *Hub) Notice(aid string) ([]byte, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.standby[aid]; ok {
		return nil, "not_witness"
	}
	return h.notices[aid], ""
}

func (h *Hub) Status(items []StatusItem, viaHub string) []StatusItem {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]StatusItem, len(items))
	for i, it := range items {
		out[i] = StatusItem{RID: it.RID, Handle: it.Handle, State: "unknown"}
		if d, ok := h.dacks[b64(it.Handle)]; ok {
			out[i].State, out[i].DAck = "done", d
			continue
		}
		key := b64(it.RID)
		for k, aid := range h.ridAID {
			if !strings.HasPrefix(k, key+"|") {
				continue
			}
			id, _ := strconv.ParseUint(strings.TrimPrefix(k, key+"|"), 10, 64)
			for _, r := range h.rows[aid] {
				if r.ID == id {
					out[i].State = "queued"
				}
			}
		}
	}
	return out
}

func (h *Hub) Got(rids [][]byte) {}

func (h *Hub) Floor(aid string, ts uint64, sig string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sigs[sig] {
		return "replayed"
	}
	if ts <= h.floors[aid] {
		return "ts_stale"
	}
	h.floors[aid] = ts
	h.sigs[sig] = true
	return ""
}

// ---- HTTP ----

// Handler is the hub's HTTP handler.
func (h *Hub) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /v4/push", h.Ch.PushHandler())
	mux.Handle("GET /v4/watch", h.Ch.WatchHandler())
	mux.HandleFunc("POST /relay/poll", h.hPoll)
	mux.HandleFunc("POST /relay/ack", h.hAck)
	mux.HandleFunc("POST /relay/status", h.hStatus)
	mux.HandleFunc("GET /v4/hubs", h.hHubs)
	mux.HandleFunc("POST /v4/mailbox/standby", h.hStandby)
	mux.HandleFunc("POST /v4/mailbox/standby:leave", h.hStandbyLeave)
	mux.HandleFunc("GET /hub/kels", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		gate := h.KELsGate
		h.mu.Unlock()
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		writeJSON(w, map[string]any{"hubs": []any{}})
	})
	mux.HandleFunc("GET /x402/issuance/head", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"seq": 1, "id": "head-1"})
	})
	mux.HandleFunc("POST /agents/{aid}/keys", h.hKeys)
	mux.HandleFunc("POST /agents/kel:push", h.hKELPush)
	mux.HandleFunc("POST /mailbox/revoke", h.hRevoke)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.mu.Lock()
		h.requests = append(h.requests, Request{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone(), Body: body})
		down := h.Down
		h.mu.Unlock()
		if down {
			refuse(w, 503, "overloaded", 0)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-ANet-Wire", "4")
	_ = json.NewEncoder(w).Encode(v)
}

// auth verifies a signed request against the registered (or given) KEL: the signer AID.
func (h *Hub) auth(w http.ResponseWriter, r *http.Request, action string, kel []identity.SignedEvent) (string, []byte, bool) {
	body, _ := io.ReadAll(r.Body)
	aid := r.Header.Get("X-ANet-AID")
	ts, err1 := strconv.ParseUint(r.Header.Get("X-ANet-TS"), 10, 64)
	seq, err2 := strconv.ParseUint(r.Header.Get("X-ANet-Seq"), 10, 64)
	sigHdr := r.Header.Get("X-ANet-Sig")
	sig, err3 := relayauth.DecodeSig(sigHdr)
	if aid == "" || err1 != nil || err2 != nil || err3 != nil {
		refuse(w, 401, "unauthorized", 0)
		return "", nil, false
	}
	if kel == nil {
		k, _, ok := h.KEL(aid)
		if !ok {
			refuse(w, 401, "unknown_aid", 0)
			return "", nil, false
		}
		kel = k
	}
	pre := relayauth.PreimageV2(action, aid, h.HubAID(), ts, r.Method, r.URL.RequestURI(), body)
	if err := identity.VerifyObject(kel, aid, seq, ts, pre, sig); err != nil {
		refuse(w, 401, "unauthorized", 0)
		return "", nil, false
	}
	if why := h.Floor(aid, ts, sigHdr); why != "" {
		refuse(w, 401, why, 0)
		return "", nil, false
	}
	return aid, body, true
}

func (h *Hub) hPoll(w http.ResponseWriter, r *http.Request) {
	aid, body, ok := h.auth(w, r, relayauth.ActionPoll, nil)
	if !ok {
		return
	}
	var req struct {
		Limit   int    `json:"limit"`
		AfterID uint64 `json:"after_id"`
		WaitMS  uint64 `json:"wait_ms"`
	}
	if json.Unmarshal(body, &req) != nil {
		refuse(w, 400, "bad_request", 0)
		return
	}
	h.mu.Lock()
	h.Polls++
	if req.WaitMS > 0 {
		h.WaitPolls++
	}
	h.mu.Unlock()
	if req.Limit <= 0 {
		req.Limit = 100
	}
	rows, more := h.Rows(aid, req.AfterID, req.Limit)
	if len(rows) == 0 && req.WaitMS > 0 {
		h.mu.Lock()
		if old := h.waiters[aid]; old != nil {
			close(old)
		}
		ch := make(chan struct{})
		h.waiters[aid] = ch
		h.mu.Unlock()
		t := time.NewTimer(time.Duration(min(req.WaitMS, 25000)) * time.Millisecond)
		select {
		case <-ch:
		case <-t.C:
		case <-r.Context().Done():
		}
		t.Stop()
		rows, more = h.Rows(aid, req.AfterID, req.Limit)
	}
	msgs := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		msgs = append(msgs, map[string]any{"id": row.ID, "envelope": b64(row.Env), "accepted_at": row.At})
	}
	out := map[string]any{"messages": msgs, "more": more}
	if n, ne := h.Notice(aid); n != nil {
		out["key_state_notice"] = b64(n)
	} else if ne != "" {
		out["key_state_notice_error"] = ne
	}
	writeJSON(w, out)
}

func (h *Hub) hAck(w http.ResponseWriter, r *http.Request) {
	aid, body, ok := h.auth(w, r, relayauth.ActionAck, nil)
	if !ok {
		return
	}
	var req struct {
		Items []struct {
			ID     uint64 `json:"id"`
			Handle string `json:"handle"`
			DAck   string `json:"dack"`
		} `json:"items"`
	}
	if json.Unmarshal(body, &req) != nil {
		refuse(w, 400, "bad_request", 0)
		return
	}
	var items []AckItem
	for _, it := range req.Items {
		ai := AckItem{ID: it.ID}
		if it.Handle != "" {
			ai.Handle, _ = unb64(it.Handle)
			ai.DAck, _ = unb64(it.DAck)
		}
		items = append(items, ai)
	}
	acked, stored := h.Ack(aid, items)
	writeJSON(w, map[string]any{"acked": acked, "stored": stored})
	h.Ch.PokeWatches()
}

func (h *Hub) hStatus(w http.ResponseWriter, r *http.Request) {
	for _, hd := range []string{"X-ANet-AID", "X-ANet-Sig"} {
		if r.Header.Get(hd) != "" {
			refuse(w, 400, "identity_headers_not_allowed", 0)
			return
		}
	}
	var req struct {
		Items []struct {
			RID    string `json:"rid"`
			Handle string `json:"handle"`
			ViaHub string `json:"via_hub"`
		} `json:"items"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		refuse(w, 400, "bad_request", 0)
		return
	}
	var items []StatusItem
	via := ""
	for _, it := range req.Items {
		rid, _ := unb64(it.RID)
		hd, _ := unb64(it.Handle)
		items = append(items, StatusItem{RID: rid, Handle: hd})
		via = it.ViaHub
	}
	out := []map[string]any{}
	for _, it := range h.Status(items, via) {
		m := map[string]any{"state": it.State}
		if it.State == "done" {
			m["dack"] = b64(it.DAck)
		}
		out = append(out, m)
	}
	writeJSON(w, map[string]any{"items": out})
}

func (h *Hub) hHubs(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	ans := h.HubsAnswer
	h.mu.Unlock()
	if ans == nil {
		refuse(w, 404, "not_found", 0)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(ans)
}

func (h *Hub) hStandby(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	st := h.StandbyStatus
	if st != 0 {
		h.StandbyPosts++
	}
	h.mu.Unlock()
	if st != 0 {
		refuse(w, st, "standby_full", 0)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var req struct {
		AID     string `json:"aid"`
		KEL     string `json:"kel"`
		Keys    string `json:"keys"`
		Notice  string `json:"notice"`
		PrevSeq uint64 `json:"prev_seq"`
	}
	if json.Unmarshal(raw, &req) != nil {
		refuse(w, 400, "bad_request", 0)
		return
	}
	kb, err := unb64(req.KEL)
	if err != nil {
		refuse(w, 400, "bad_request", 0)
		return
	}
	kel, err := identity.UnmarshalKEL(kb)
	if err != nil {
		refuse(w, 400, "bad_request", 0)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	aid, _, ok := h.auth(w, r, relayauth.ActionStandby, kel)
	if !ok || aid != req.AID {
		return
	}
	h.mu.Lock()
	h.standby[aid] = kel
	h.StandbyPosts++
	h.mu.Unlock()
	writeJSON(w, map[string]any{"status": "standby", "witness": "x", "exp": uint64(time.Now().Add(30 * 24 * time.Hour).UnixMilli())})
}

// DropStandby deletes aid's standby row as a hub that expired it would, and ends its push
// subscription with unknown_aid (3.1.3).
func (h *Hub) DropStandby(aid string) {
	h.mu.Lock()
	delete(h.standby, aid)
	h.mu.Unlock()
	h.Ch.EndSubscription(aid, "unknown_aid")
}

// hStandbyLeave deletes a standby row with its queued rows (3.3.6).
func (h *Hub) hStandbyLeave(w http.ResponseWriter, r *http.Request) {
	aidHdr := r.Header.Get(relayauth.HeaderAID)
	h.mu.Lock()
	kel, ok := h.standby[aidHdr]
	h.mu.Unlock()
	if !ok {
		refuse(w, 404, "unknown_aid", 0)
		return
	}
	aid, _, ok := h.auth(w, r, relayauth.ActionStandbyLeave, kel)
	if !ok {
		return
	}
	h.mu.Lock()
	pending := len(h.rows[aid])
	delete(h.standby, aid)
	delete(h.rows, aid)
	h.StandbyLeaves++
	h.mu.Unlock()
	writeJSON(w, map[string]any{"status": "left", "pending": pending})
}

// IsStandby reports whether aid holds a standby mailbox here.
func (h *Hub) IsStandby(aid string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.standby[aid]
	return ok
}

func (h *Hub) hKeys(w http.ResponseWriter, r *http.Request) {
	aid, _, ok := h.auth(w, r, relayauth.ActionKeys, nil)
	if !ok {
		return
	}
	if p, _ := url.PathUnescape(r.PathValue("aid")); p != aid {
		refuse(w, 401, "unauthorized", 0)
		return
	}
	h.mu.Lock()
	h.KeyPosts++
	h.mu.Unlock()
	writeJSON(w, map[string]any{"aid": aid, "keys_status": "ok"})
}

// hKELPush takes a key history. Like a rev 5 hub it answers unknown_aid for an AID not registered
// here (the body's aid), also a standby one, whose extension it takes silently.
func (h *Hub) hKELPush(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AID string `json:"aid"`
	}
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	_ = json.Unmarshal(raw, &body)
	aid := body.AID
	h.mu.Lock()
	h.KELPushes++
	_, registered := h.agents[aid]
	h.mu.Unlock()
	if aid != "" && !registered {
		refuse(w, 404, "unknown_aid", 0)
		return
	}
	writeJSON(w, map[string]any{"status": "ok"})
}

func (h *Hub) hRevoke(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	st := h.RevokeStatus
	h.mu.Unlock()
	if st != 0 {
		refuse(w, st, "internal", 0)
		return
	}
	_, body, ok := h.auth(w, r, relayauth.ActionRevoke, nil)
	if !ok {
		return
	}
	var req struct {
		CapIDs []string `json:"cap_ids"`
	}
	_ = json.Unmarshal(body, &req)
	h.mu.Lock()
	h.Revokes++
	h.RevokedIDs = append(h.RevokedIDs, req.CapIDs...)
	h.mu.Unlock()
	writeJSON(w, map[string]any{"revoked": len(req.CapIDs), "total": len(req.CapIDs)})
}

// Ctx is a background context for helpers.
var Ctx = context.Background()
