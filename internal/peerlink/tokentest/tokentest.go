// Package tokentest is a test issuer of relay admission tokens: the three anonymous- and
// signed-side routes of connectivity v2 section 4.3.2 (POST /v4/peer/tokens, /v4/peer/admit,
// /v4/peer/withdraw) built on ANetCore peertoken, for the tests of the node's token client until
// ANetHub's own routes (work package H3) are available. Its seam is the HTTP interface only, so a
// test switches to a real hub by changing the URL.
//
// It checks what decides the client's behaviour: the week of the key, the quota of 4 per AID and
// week with the repeated-request rule (N-6), the spent set with the repeated-redemption rule (N-6),
// the ts window, the proofs of possession and the token output. It does not verify relayauth
// signatures (the client's signing goes through the identity's own signer, tested there); it
// records the signed headers it saw.
package tokentest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/ANetResearch/ANetCore/peertoken"
)

// Issuer is the test hub's token state.
type Issuer struct {
	HubAID string
	Master []byte
	Now    func() time.Time

	mu       sync.Mutex
	issued   map[string]int    // by AID|kid
	reqs     map[string]bool   // request hashes by AID|kid|hash
	spent    map[string][]byte // by kid|nonce: the endpoint
	admitted map[string]uint64 // by endpoint: exp
	Signers  []string          // X-ANet-AID of every issuance request
	Refuse   map[string]string // route -> reason to answer instead (tests)
	Hits     map[string]int    // route -> requests
	Conns    map[string]bool   // remote addresses seen per anonymous request
	// AdmitExp, when not 0, is the exp every admission answer names (a misbehaving hub, tests).
	AdmitExp uint64
}

// New returns an issuer for hubAID with a 32-byte master secret.
func New(hubAID string, master []byte) *Issuer {
	return &Issuer{HubAID: hubAID, Master: master, issued: map[string]int{}, reqs: map[string]bool{},
		spent: map[string][]byte{}, admitted: map[string]uint64{}, Refuse: map[string]string{}, Hits: map[string]int{},
		Conns: map[string]bool{}}
}

func (s *Issuer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Pub returns the token public key of week kid, as the hub record lists it.
func (s *Issuer) Pub(kid uint64) []byte {
	k, err := peertoken.DeriveKey(s.Master, kid)
	if err != nil {
		panic(err)
	}
	return k.Public()
}

// Admitted returns the admission expiry of endpoint (0 for none).
func (s *Issuer) Admitted(endpoint []byte) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.admitted[string(endpoint)]
}

// HitCount returns the requests to route.
func (s *Issuer) HitCount(route string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Hits[route]
}

func refuse(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"reason":"` + reason + `","error":"refused"}`))
}

var b64 = base64.RawURLEncoding

// ServeHTTP answers the three routes.
func (s *Issuer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.Hits[r.URL.Path]++
	reason := s.Refuse[r.URL.Path]
	s.mu.Unlock()
	if r.Method != http.MethodPost {
		refuse(w, 404, "not_found")
		return
	}
	if r.Header.Get("X-ANet-Wire") != "4" {
		refuse(w, 426, "wire_too_old")
		return
	}
	if reason != "" {
		status := 403
		switch reason {
		case "token_spent":
			status = 409
		case "token_quota", "rate_limited":
			status = 429
		case "token_kid", "bad_request", "ts_stale":
			status = 400
		}
		refuse(w, status, reason)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<10))
	if err != nil {
		refuse(w, 400, "bad_request")
		return
	}
	switch r.URL.Path {
	case "/v4/peer/tokens":
		s.tokens(w, r, body)
	case "/v4/peer/admit":
		s.admit(w, r, body)
	case "/v4/peer/withdraw":
		s.withdraw(w, r, body)
	default:
		refuse(w, 404, "not_found")
	}
}

func (s *Issuer) tokens(w http.ResponseWriter, r *http.Request, body []byte) {
	aid := r.Header.Get("X-ANet-AID")
	if aid == "" || r.Header.Get("X-ANet-Sig") == "" {
		refuse(w, 401, "unauthorized")
		return
	}
	var req struct {
		KID     uint64   `json:"kid"`
		Blinded []string `json:"blinded"`
	}
	if json.Unmarshal(body, &req) != nil {
		refuse(w, 400, "bad_request")
		return
	}
	kid := peertoken.KID(uint64(s.now().UnixMilli()))
	if req.KID != kid {
		refuse(w, 400, "token_kid")
		return
	}
	var bl [][]byte
	h := sha256.New()
	for _, e := range req.Blinded {
		b, err := b64.DecodeString(e)
		if err != nil {
			refuse(w, 400, "bad_request")
			return
		}
		bl = append(bl, b)
		h.Write(b)
	}
	k, _ := peertoken.DeriveKey(s.Master, kid)
	ev, proof, err := k.Evaluate(bl)
	if err != nil {
		refuse(w, 400, "bad_request")
		return
	}
	key := aid + "|" + strconv.FormatUint(kid, 10)
	hk := key + "|" + string(h.Sum(nil))
	s.mu.Lock()
	s.Signers = append(s.Signers, aid)
	if !s.reqs[hk] {
		if s.issued[key]+len(bl) > peertoken.WeeklyQuota {
			s.mu.Unlock()
			refuse(w, 429, "token_quota")
			return
		}
		s.issued[key] += len(bl)
		s.reqs[hk] = true
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(peertoken.IssueAnswerBody(kid, ev, proof))
}

func (s *Issuer) admit(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.Header.Get("X-ANet-AID") != "" {
		refuse(w, 400, "identity_headers_not_allowed")
		return
	}
	var req struct {
		Endpoint string `json:"endpoint"`
		TS       uint64 `json:"ts"`
		KID      uint64 `json:"kid"`
		Nonce    string `json:"nonce"`
		Out      string `json:"out"`
		Pop      string `json:"pop"`
	}
	if json.Unmarshal(body, &req) != nil {
		refuse(w, 400, "bad_request")
		return
	}
	ep, e1 := b64.DecodeString(req.Endpoint)
	nonce, e2 := b64.DecodeString(req.Nonce)
	out, e3 := b64.DecodeString(req.Out)
	pop, e4 := b64.DecodeString(req.Pop)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || peertoken.CheckEndpoint(ep) != nil {
		refuse(w, 400, "bad_request")
		return
	}
	now := uint64(s.now().UnixMilli())
	if req.TS+5*60*1000 < now || req.TS > now+5*60*1000 {
		refuse(w, 400, "ts_stale")
		return
	}
	cur := peertoken.KID(now)
	if req.KID != cur && req.KID+1 != cur {
		refuse(w, 400, "token_kid")
		return
	}
	sk := strconv.FormatUint(req.KID, 10) + "|" + string(nonce)
	s.mu.Lock()
	prev, spent := s.spent[sk]
	s.mu.Unlock()
	if !peertoken.VerifyAdmit(ep, s.HubAID, req.TS, nonce, pop) {
		refuse(w, 403, "pop_invalid")
		return
	}
	if spent && string(prev) != string(ep) {
		refuse(w, 409, "token_spent")
		return
	}
	k, _ := peertoken.DeriveKey(s.Master, req.KID)
	if !k.VerifyFinalize(nonce, out) {
		refuse(w, 403, "token_invalid")
		return
	}
	hour := uint64(time.Hour / time.Millisecond)
	exp := (now + 7*24*hour + hour - 1) / hour * hour
	s.mu.Lock()
	if s.AdmitExp != 0 {
		exp = s.AdmitExp
	}
	if spent {
		exp = s.admitted[string(ep)]
	} else {
		s.spent[sk] = ep
		s.admitted[string(ep)] = exp
	}
	s.Conns[r.RemoteAddr] = true
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"admitted":true,"exp":` + strconv.FormatUint(exp, 10) + `}`))
}

func (s *Issuer) withdraw(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.Header.Get("X-ANet-AID") != "" {
		refuse(w, 400, "identity_headers_not_allowed")
		return
	}
	var req struct {
		Endpoint string `json:"endpoint"`
		TS       uint64 `json:"ts"`
		Pop      string `json:"pop"`
	}
	if json.Unmarshal(body, &req) != nil {
		refuse(w, 400, "bad_request")
		return
	}
	ep, e1 := b64.DecodeString(req.Endpoint)
	pop, e2 := b64.DecodeString(req.Pop)
	if e1 != nil || e2 != nil || !peertoken.VerifyWithdraw(ep, s.HubAID, req.TS, pop) {
		refuse(w, 403, "pop_invalid")
		return
	}
	s.mu.Lock()
	delete(s.admitted, string(ep))
	s.Conns[r.RemoteAddr] = true
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"admitted":false}`))
}
