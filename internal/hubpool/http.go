package hubpool

// http.go: the pool's HTTP clients (sealed-sender 4.3.11, SI-13). The pool keeps two sides, as
// the daemon does: the signed side for every request that names an identity (signed polls and
// acks, standby registrations, publications, and the push connection, 3.1.2) and the anonymous
// side for the rest (status queries, watch connections, roster and record reads). The two never
// share a connection, a TLS session ticket or a cookie; only the signed side keeps tickets. A
// request goes only on the side hubapi.Routes gives its route, and a request for the anonymous
// side that carries an identity header is refused before it is sent (transmit).

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ANetResearch/ANetCore/relayauth"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// WireVersion is the hub wire the pool speaks (X-ANet-Wire: 4 on every request, 3.1.2).
const WireVersion = 4

// Answer size limits by route (review M-5): a poll answer may carry one envelope of the hub's
// largest size (96 MiB, base64url), /v4/hubs is at most 2 MiB (3.4.4), every other answer the
// pool reads is small.
const (
	maxEnvelopeBytes = 96 << 20
	maxPollAnswer    = maxEnvelopeBytes/3*4 + 1<<20
	maxSmallAnswer   = 1 << 20
)

// errAnswerTooLarge: a hub answer above the limit of its route; it is not read further.
var errAnswerTooLarge = errors.New("hubpool: the hub's answer is larger than the route allows")

// answerLimit is the size limit of route's answers.
func answerLimit(route string) int64 {
	switch route {
	case hubapi.RelayPollPath:
		return maxPollAnswer
	case "/v4/hubs":
		return maxHubsAnswer
	case "/hub/kels":
		return 4 << 20 // up to 256 hub key histories
	}
	return maxSmallAnswer
}

// clients are the pool's HTTP clients: per side, one for ordinary requests and one for WebSocket
// upgrades (HTTP/1.1 only), the two of a side sharing its TLS session cache.
type clients struct {
	// rosterPinned reports whether the hub at an API URL is a roster hub (the pool sets it).
	rosterPinned         func(base string) bool
	signedHTTP, anonHTTP *http.Client
	signedWS, anonWS     *http.Client
	userAgent            string
}

func newClients(roots *x509.CertPool, userAgent string, dial func(ctx context.Context, network, addr string) (net.Conn, error)) *clients {
	cache := tls.NewLRUClientSessionCache(32)
	mk := func(sessions tls.ClientSessionCache, ws bool) *http.Client {
		t := http.DefaultTransport.(*http.Transport).Clone()
		if dial != nil {
			t.DialContext = dial
		}
		t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ClientSessionCache: sessions}
		if ws {
			// A WebSocket upgrade needs HTTP/1.1; no h2 is offered.
			t.ForceAttemptHTTP2 = false
			t.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
			t.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
		return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if userAgent == "" {
		userAgent = "anet"
	}
	return &clients{signedHTTP: mk(cache, false), signedWS: mk(cache, true), anonHTTP: mk(nil, false), anonWS: mk(nil, true), userAgent: userAgent}
}

// identityHeaders name an identity; none rides the anonymous side.
var identityHeaders = []string{hubapi.HeaderAID, hubapi.HeaderTS, hubapi.HeaderSeq, hubapi.HeaderSig, hubapi.HeaderSession, hubapi.HeaderMAC}

// errRouteSide is a request refused before it was sent: its route is not in hubapi.Routes, or it
// is on the wrong side, or it is anonymous and carries an identity header.
var errRouteSide = errors.New("hubpool: request refused before sending (hub route side)")

// sideFor checks a request against hubapi.Routes and returns its client.
func (c *clients) sideFor(method, route, self, hubAID string, ws bool) (*http.Client, hubapi.Side, error) {
	_, side, ok := hubapi.SideOf(method, route, self, hubAID, -1)
	if !ok {
		return nil, hubapi.SideNone, fmt.Errorf("%w: %s %s is not in hubapi.Routes", errRouteSide, method, route)
	}
	switch {
	case side == hubapi.SideSigned && ws:
		return c.signedWS, side, nil
	case side == hubapi.SideSigned:
		return c.signedHTTP, side, nil
	case ws:
		return c.anonWS, side, nil
	default:
		return c.anonHTTP, side, nil
	}
}

// reply is a hub answer as it came.
type reply struct {
	Status     int
	RetryAfter time.Duration
	Body       []byte
	Reason     string
}

// replyError is a non-2xx answer.
type replyError struct {
	route string
	rep   reply
}

func (e *replyError) Error() string {
	if e.rep.Reason != "" {
		return fmt.Sprintf("hub answered %d %s to %s", e.rep.Status, e.rep.Reason, e.route)
	}
	return fmt.Sprintf("hub answered %d to %s", e.rep.Status, e.route)
}

// statusOf is the HTTP status of an error from do (0 for a network failure).
func statusOf(err error) int {
	var re *replyError
	if errors.As(err, &re) {
		return re.rep.Status
	}
	return 0
}

// reasonOf is the reason code of an error from do.
func reasonOf(err error) string {
	var re *replyError
	if errors.As(err, &re) {
		return re.rep.Reason
	}
	return ""
}

// retryAfterOf is the Retry-After of an error from do.
func retryAfterOf(err error) time.Duration {
	var re *replyError
	if errors.As(err, &re) {
		return re.rep.RetryAfter
	}
	return 0
}

// transmit sends req on the side its route belongs to, with wire 4 and the fixed User-Agent and
// without cookies, and reads the answer. self is the identity a signed request names ("" for
// none), hubAID the hub's pinned AID.
func (c *clients) transmit(req *http.Request, route, self, hubAID string) (reply, error) {
	cl, side, err := c.sideFor(req.Method, route, self, hubAID, false)
	if err != nil {
		return reply{}, err
	}
	if side == hubapi.SideAnonymous {
		for _, h := range identityHeaders {
			if len(req.Header.Values(h)) > 0 {
				return reply{}, fmt.Errorf("%w: %s %s is anonymous and carries %s", errRouteSide, req.Method, route, h)
			}
		}
	}
	req.Header.Set(hubapi.WireVersionHeader, strconv.Itoa(WireVersion))
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Del("Cookie")
	resp, err := cl.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	limit := answerLimit(route)
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return reply{}, err
	}
	if int64(len(body)) > limit {
		return reply{}, errAnswerTooLarge
	}
	rep := reply{Status: resp.StatusCode, Body: body, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	if rep.Status < 200 || rep.Status >= 300 {
		rep.Reason, _ = hubapi.ParseErrorBody(body)
	}
	return rep, nil
}

// parseRetryAfter reads a Retry-After of delay seconds (0 when absent or unreadable), capped at
// one hour.
func parseRetryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return min(time.Duration(n)*time.Second, time.Hour)
}

// anonGet is a GET on the anonymous side, decoded into out on 200.
func (c *clients) anonGet(ctx context.Context, base, path string, out any) (reply, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return reply{}, err
	}
	route, _, _ := strings.Cut(path, "?")
	rep, err := c.transmit(req, route, "", "")
	if err != nil {
		return rep, err
	}
	if rep.Status != http.StatusOK {
		return rep, &replyError{route: route, rep: rep}
	}
	if out != nil {
		if err := json.Unmarshal(rep.Body, out); err != nil {
			return rep, fmt.Errorf("hubpool: the answer to %s does not read: %w", route, err)
		}
	}
	return rep, nil
}

// anonPost is a POST of JSON on the anonymous side.
func (c *clients) anonPost(ctx context.Context, base, path string, body, out any) (reply, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return reply{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+path, bytes.NewReader(raw))
	if err != nil {
		return reply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	rep, err := c.transmit(req, path, "", "")
	if err != nil {
		return rep, err
	}
	if rep.Status != http.StatusOK {
		return rep, &replyError{route: path, rep: rep}
	}
	if out != nil {
		if err := json.Unmarshal(rep.Body, out); err != nil {
			return rep, fmt.Errorf("hubpool: the answer to %s does not read: %w", path, err)
		}
	}
	return rep, nil
}

// signed sends one request signed by id for the hub hubAID (relayauth v2: action, both AIDs,
// time, method, target and the exact body), on the signed side. A ts_stale answer is signed
// again once above the floor the hub named (RC1), when the identity adopts it.
func (c *clients) signed(ctx context.Context, id nodesvc.HubIdentity, base, hubAID, action, method, path string, body, out any) (reply, error) {
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return reply{}, err
		}
	}
	return c.signedRaw(ctx, id, base, hubAID, action, method, path, raw, out)
}

func (c *clients) signedRaw(ctx context.Context, id nodesvc.HubIdentity, base, hubAID, action, method, path string, raw []byte, out any) (reply, error) {
	if hubAID == "" {
		return reply{}, errors.New("hubpool: no pinned AID for the hub")
	}
	target := strings.TrimRight(base, "/") + path
	u, err := url.Parse(target)
	if err != nil {
		return reply{}, err
	}
	for attempt := 0; ; attempt++ {
		sig, err := id.Sign(nodesvc.SignRequest{Action: action, HubAID: hubAID, Method: method, PathAndQuery: u.RequestURI(), Body: raw,
			HubURL: base, RosterPinned: c.rosterPinned != nil && c.rosterPinned(base)})
		if err != nil {
			return reply{}, err
		}
		var rd io.Reader
		if raw != nil {
			rd = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, rd)
		if err != nil {
			return reply{}, err
		}
		if raw != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set(hubapi.HeaderAID, sig.AID)
		req.Header.Set(hubapi.HeaderTS, strconv.FormatUint(sig.TS, 10))
		req.Header.Set(hubapi.HeaderSeq, strconv.FormatUint(sig.Seq, 10))
		req.Header.Set(hubapi.HeaderSig, sig.Sig)
		route, _, _ := strings.Cut(path, "?")
		rep, err := c.transmit(req, route, sig.AID, hubAID)
		if err != nil {
			return rep, err
		}
		if attempt == 0 && rep.Status == http.StatusUnauthorized && rep.Reason == "ts_stale" {
			var b struct {
				Floor uint64 `json:"floor"`
			}
			if json.Unmarshal(rep.Body, &b) == nil && b.Floor > 0 && id.NoteTSStale(hubAID, b.Floor) {
				continue
			}
		}
		if rep.Status < 200 || rep.Status >= 300 {
			return rep, &replyError{route: route, rep: rep}
		}
		if out != nil {
			if err := json.Unmarshal(rep.Body, out); err != nil {
				return rep, fmt.Errorf("hubpool: the answer to %s does not read: %w", route, err)
			}
		}
		return rep, nil
	}
}

// pushBody is the body of a sub frame's preimage (relayauth.PushBody).
func pushBody(nonce []byte, authority string) ([]byte, error) {
	return relayauth.PushBody(nonce, authority)
}

// exchangeOK is whether an HTTPS exchange counts as reaching the hub for its health state
// (3.3.4): an answer below 500. A 5xx answer, like no answer, is a failure.
func exchangeOK(err error) bool {
	if err == nil {
		return true
	}
	s := statusOf(err)
	return s != 0 && s < 500
}
