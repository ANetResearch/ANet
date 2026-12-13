package main

// attack.go is the sending side of the joint run's attack sections
// (A2A-DESIGN SI-4, SI-10, §17):
//
//	anetfixture seal       --home DIR --hub URL [--recipient-hub URL] --to AID [--type message|delegate] [--ix ID] [--text T]
//	                       [--as AID] [--kel self|claimed] [--no-msg-id] [--metadata JSON]
//	anetfixture relay-send --to AID --envelope B64|@FILE [--home DIR --hub URL [--recipient-home HUBAID]]
//	                       [--peer-key FILE --peer-at ENDPOINT@IP:PORT]
//
// seal builds a sealed envelope exactly as a daemon would (seal.Seal, the
// recipient's key set from the hub, verified), except that it lets the
// caller claim someone else's AID as the inner sender. That is the attack
// the hub cannot see: a first contact's session authenticates who POSTed the
// envelope to its own hub, not who the sealed inner message says it is from,
// so only the receiving
// daemon's steps 6 and 7 stand between a registered stranger and a message
// that claims to come from an allowed peer.
//
// relay-send delivers envelope bytes, sealed by anyone, on the paths a
// daemon uses: POST /relay/send as a first contact of --home (a session it
// opens with its relayauth v2 signature, the send under the session's MAC),
// and the peer link (connectivity v2 4.1): a go-iroh connection made with the
// node peer key in --peer-key (a node's peer.key) to the endpoint and direct
// address in --peer-at, with the same responder a node runs. The receiving
// node admits the connection only when one of its identities admits that
// endpoint, so the key of a stranger's node is refused before any envelope is
// read, and the key of a contact's node reaches the receive pipeline, which
// judges the envelope as it judges one from the hub. Given both paths it hands
// the same bytes to both at the same moment, which is SI-10's "one envelope
// over p2p and the hub is processed once". The same envelope sent again is a
// replay; the hub has no way to refuse it and is not asked to.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ANetResearch/ANetCore/coredet"
	"github.com/ANetResearch/ANetCore/delegation"
	"github.com/ANetResearch/ANetCore/evidence"
	"github.com/ANetResearch/ANetCore/identity"
	"github.com/ANetResearch/ANetCore/peerwire"
	"github.com/ANetResearch/ANetCore/relayauth"
	"github.com/ANetResearch/ANetCore/seal"
	"github.com/ANetResearch/ANetCore/tsir"

	"github.com/ANetResearch/ANet/internal/daemon"
	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
	"github.com/ANetResearch/ANet/internal/peerlink"
)

// fixtureLifetimeMS is exp - ts of what seal builds. Shorter than a
// daemon's 14 days: a joint run replays within minutes, and a test envelope
// that stays deliverable for two weeks outlives the run that made it.
const fixtureLifetimeMS = 24 * 3600 * 1000

// httpc bounds every hub call the fixture makes.
var httpc = &http.Client{Timeout: 20 * time.Second}

// hubGetJSON GETs hub+path and decodes a 200 JSON answer into out.
func hubGetJSON(hub, path string, out any) error {
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(hub, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set(hubapi.WireVersionHeader, strconv.Itoa(hubapi.WireVersion))
	resp, err := httpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hub %s: %d %s", path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return json.Unmarshal(b, out)
}

// hubAIDOf asks a hub for its AID, which relay v2 signs over.
func hubAIDOf(hub string) (string, error) {
	var id hubapi.HubIdentity
	if err := hubGetJSON(hub, "/hub/identity", &id); err != nil {
		return "", fmt.Errorf("learn the hub's identity: %w", err)
	}
	if id.AID == "" {
		return "", fmt.Errorf("hub %s served no AID", hub)
	}
	return id.AID, nil
}

// published is an AID's KEL and key set as its hub serves them.
type published struct {
	kel     []identity.SignedEvent
	kelRaw  []byte
	keysRaw []byte
	set     *seal.EncKeySet
}

// fetchPublished reads aid's KEL and signed key set from the hub and checks
// them the way a sending daemon does (§3.5 step 1): the KEL replays to aid
// and the key set is signed under it and names aid. An attack that failed
// because the hub served the wrong keys would fail for the wrong reason.
func fetchPublished(hub, aid string, now uint64) (*published, error) {
	var kr hubapi.KeysResponse
	if err := hubGetJSON(hub, "/agents/"+url.PathEscape(aid)+"/keys", &kr); err != nil {
		return nil, fmt.Errorf("keys of %s: %w", aid, err)
	}
	keysRaw, err1 := hubapi.DecodeB64(kr.KeySet, -1)
	kelRaw, err2 := hubapi.DecodeB64(kr.KEL, -1)
	if err1 != nil || err2 != nil {
		return nil, fmt.Errorf("hub served unreadable keys for %s", aid)
	}
	kel, err := seal.ParseKEL(kelRaw)
	if err != nil {
		return nil, fmt.Errorf("KEL of %s: %w", aid, err)
	}
	signed, err := seal.UnmarshalSignedEncKeySet(keysRaw)
	if err != nil {
		return nil, fmt.Errorf("key set of %s: %w", aid, err)
	}
	set, err := seal.VerifyEncKeySet(signed, aid, kel, now)
	if err != nil {
		return nil, fmt.Errorf("key set of %s does not verify: %w", aid, err)
	}
	return &published{kel: kel, kelRaw: kelRaw, keysRaw: keysRaw, set: set}, nil
}

// publishedNotice is the witness notice of aid's KEL tip as its hub
// publishes it with the agent (GET /agents/{aid}: {"agent": {…, "key_state_notice"}, "reviews": […]}).
func publishedNotice(hub, aid string) ([]byte, error) {
	var w struct {
		Agent struct {
			KeyStateNotice string `json:"key_state_notice"`
		} `json:"agent"`
	}
	if err := hubGetJSON(hub, "/agents/"+url.PathEscape(aid), &w); err != nil {
		return nil, fmt.Errorf("the witness notice of %s: %w", aid, err)
	}
	v := w.Agent
	if v.KeyStateNotice == "" {
		return nil, fmt.Errorf("the hub publishes no witness notice for %s: a receiver would refuse the envelope at step 6½", aid)
	}
	n, err := hubapi.DecodeB64(v.KeyStateNotice, -1)
	if err != nil || len(n) > seal.MaxNoticeBytes {
		return nil, fmt.Errorf("the hub served an unreadable witness notice for %s", aid)
	}
	return n, nil
}

// randomID is prefix + 32 hex characters.
func randomID(prefix string) string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// cmdSeal prints one sealed envelope, base64, on stdout; the interaction id
// and the message id go to stderr ("ix: …", "mid: …").
//
// --as claims another inner sender. The envelope is still signed with
// --home's key — the attacker has no other — and --kel says which KEL the
// inner carries: "self" (the attacker's own, so step 6 finds that it
// replays to another AID: from-mismatch) or "claimed" (the claimed
// sender's, fetched from the hub, so step 6 passes and step 7 finds a
// signature the claimed key did not make: bad-sig). The attached key set
// is the claimed sender's in both cases; it is advisory (step 8) and
// checked only after the signature.
func cmdSeal(args []string) error {
	fs := flag.NewFlagSet("seal", flag.ExitOnError)
	home := fs.String("home", "", "daemon data dir of the signer")
	hub := fs.String("hub", "", "hub URL the sender's (and a claimed sender's) keys are read from, and the recipient's unless --recipient-hub names another")
	recipientHub := fs.String("recipient-hub", "", "hub URL of the recipient's own hub, when it is not --hub: a hub serves the key sets of its own agents only")
	to := fs.String("to", "", "recipient AID")
	typ := fs.String("type", "message", "message (anet.message/1, a ChatMsg) or delegate (anet.delegate/1, a goal)")
	ix := fs.String("ix", "", "interaction id; required for a message, fresh for a delegate when empty")
	text := fs.String("text", "", "message body, or the delegate's goal")
	as := fs.String("as", "", "inner sender to claim (default: the signer itself)")
	kelOf := fs.String("kel", "self", "inner KEL: self (the signer's) or claimed (the claimed sender's, from the hub)")
	noMsgID := fs.Bool("no-msg-id", false,
		"leave ChatMsg.MsgID empty, so only the envelope's replay record (from, mid) tells two copies apart")
	metadata := fs.String("metadata", "",
		"a message's ChatMsg.Metadata, a JSON object (e.g. an x402 payment-submitted with its payload)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *hub == "" || *to == "" {
		return fmt.Errorf("--hub and --to are required")
	}
	meta, err := messageMetadata(*metadata)
	if err != nil {
		return err
	}
	c, err := load(*home)
	if err != nil {
		return err
	}
	from := c.AID()
	if *as != "" {
		from = *as
	}
	if meta != nil && *typ != "message" && *typ != seal.TypeMessage {
		return fmt.Errorf("--metadata is a message's; a delegate carries none here")
	}
	now := uint64(time.Now().UnixMilli())

	var body []byte
	var innerType string
	switch *typ {
	case "message", seal.TypeMessage:
		innerType = seal.TypeMessage
		if *ix == "" {
			return fmt.Errorf("--ix is required for a message: it names the interaction it belongs to")
		}
		cm := &delegation.ChatMsg{Kind: delegation.ChatText, Body: *text, Metadata: meta}
		if !*noMsgID {
			cm.MsgID = randomID("msg_")
		}
		if body, err = cm.Marshal(); err != nil {
			return err
		}
	case "delegate", seal.TypeDelegate:
		innerType = seal.TypeDelegate
		if *ix == "" {
			*ix = randomID("ix_")
		}
		goal := *text
		if goal == "" {
			goal = "fixture task"
		}
		// Signed by the signer, whatever --as claims: nobody but the
		// claimed sender can sign as the claimed sender, which is the
		// point of the exercise.
		// The task binding every delegation of this version carries (a nonce, the requester's commitment and
		// the key its review will be signed with): a TaskDoc without one is refused as a bad request.
		ctxs, err := taskBindingContexts(from)
		if err != nil {
			return err
		}
		td := &tsir.TaskDoc{Version: tsir.VersionPair{Major: 1},
			Tasks: []tsir.Task{{Intent: tsir.Intent{Summary: goal, Body: goal}, Contexts: ctxs}}}
		if err := td.Sign(c); err != nil {
			return err
		}
		doc, err := coredet.Marshal(td)
		if err != nil {
			return err
		}
		if body, err = (&delegation.DelegateReq{TaskDoc: doc, Envelope: td.Envelope, InteractionID: *ix}).Marshal(); err != nil {
			return err
		}
	default:
		return fmt.Errorf("--type %q: want message or delegate", *typ)
	}

	rhub := *hub
	if *recipientHub != "" {
		rhub = *recipientHub
	}
	recipient, err := fetchPublished(rhub, *to, now)
	if err != nil {
		return err
	}
	key, err := seal.SelectKey(recipient.set, now)
	if err != nil {
		return fmt.Errorf("no usable key for %s: %w", *to, err)
	}
	sender, err := fetchPublished(*hub, from, now)
	if err != nil {
		return err
	}

	var kel []byte
	var seq uint64
	switch *kelOf {
	case "self":
		if kel, err = identity.MarshalKEL(c.KEL()); err != nil {
			return err
		}
		seq = c.CurrentSeq()
	case "claimed":
		if from == c.AID() {
			return fmt.Errorf("--kel claimed needs --as naming another AID")
		}
		kel = sender.kelRaw
		seq = sender.kel[len(sender.kel)-1].Event.Seq
	default:
		return fmt.Errorf("--kel %q: want self or claimed", *kelOf)
	}
	// The declared key state is part of what is signed, and Seal checks
	// the signer reports the seq the inner declares. Under a claimed KEL
	// the declared seq is the claimed sender's, so the receiver checks the
	// signature against that sender's current key and finds it is not.
	sign := func(pre []byte) ([]byte, uint64) {
		sig, _ := c.Sign(pre)
		return sig, seq
	}
	// The witness notice of the KEL the inner carries (KEL D-50, inner key
	// 11): for its own KEL the one the node holds, as its daemon would carry
	// it; for a claimed KEL the claimed sender's, as its hub publishes it —
	// what an attacker who saw any of its messages has too — so the receiver
	// meets the forgery at step 7, where it is one. Without a notice a
	// receiver refuses the envelope at step 6½ whatever else it holds, which
	// is not the attack being made: the fixture says so instead.
	var notice []byte
	switch *kelOf {
	case "self":
		if notice = daemon.StoredNotice(daemon.NewLayout(*home), c.KEL()); notice == nil {
			return fmt.Errorf("the node at %s holds no witness notice for its key history: join a hub that witnesses it first", *home)
		}
	default:
		if notice, err = publishedNotice(*hub, from); err != nil {
			return err
		}
	}
	inner := &seal.SealedInner{From: from, KeyStateSeq: seq, To: *to, Type: innerType, IX: *ix,
		MID: seal.NewMID(), TS: now, Exp: now + fixtureLifetimeMS, Body: body, KEL: kel, Keys: sender.keysRaw,
		Notices: [][]byte{notice}}
	env, _, err := seal.Seal(inner, key, sign, seal.SealOpts{})
	if err != nil {
		return err
	}
	// A fixture holds no delivery credential, so what it seals is a first
	// contact (outer key 7, kind 0). The session a hub wants for one is not
	// in the envelope but on the request that carries it, opened by whoever
	// posts these bytes (see postRelay).
	if env, err = seal.SetAccess(env, &seal.Access{Kind: seal.AccessKindSession}); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "ix: %s\nmid: %s\n", *ix, hex.EncodeToString(inner.MID))
	fmt.Println(base64.StdEncoding.EncodeToString(env))
	return nil
}

// taskBindingContexts is the binding a daemon puts into the TaskDoc of a new delegation (PAY-V6): a fresh nonce,
// requester_commit over the requester's AID and a fresh salt, and the public key of a review key.
func taskBindingContexts(requester string) ([]tsir.Context, error) {
	var nb [16]byte
	rsalt := make([]byte, evidence.RSaltSize)
	if _, err := rand.Read(nb[:]); err != nil {
		return nil, err
	}
	if _, err := rand.Read(rsalt); err != nil {
		return nil, err
	}
	commit, err := evidence.RequesterCommit(requester, rsalt)
	if err != nil {
		return nil, err
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return (&delegation.TaskBinding{Nonce: base64.RawURLEncoding.EncodeToString(nb[:]),
		RequesterCommit: commit, ReviewKey: pub}).Contexts()
}

// messageMetadata checks --metadata: empty, or one JSON object, returned
// compacted. It is how scripts/scenario.sh sends a payment message as the
// requester itself, with terms its daemon would never sign (an amount
// below the quote, another payee), to see the provider's merchant check
// refuse them (A2A-DESIGN §8.4). The receiver reads ChatMsg.Metadata as a
// JSON object; anything else would be refused for being malformed, which
// is not the refusal under test.
func messageMetadata(v string) ([]byte, error) {
	if strings.TrimSpace(v) == "" {
		return nil, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(v), &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("--metadata must be a JSON object: %v", err)
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(v)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// readEnvelope takes the --envelope value: base64, or @FILE holding it.
func readEnvelope(v string) ([]byte, error) {
	if strings.HasPrefix(v, "@") {
		b, err := os.ReadFile(v[1:])
		if err != nil {
			return nil, err
		}
		v = string(b)
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, fmt.Errorf("--envelope is empty")
	}
	env, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil, fmt.Errorf("--envelope is not standard base64: %w", err)
	}
	return env, nil
}

// v2Headers returns the relayauth v2 headers for one request (A2A-DESIGN
// §3.7), in a fixed order: the signature covers the action, the signer, the
// hub's AID, the time, and a hash of the method, the request target as sent
// and the exact body bytes. The wire version header rides along because a
// hub answers 426 to a write or a /relay/* request without it.
func v2Headers(c *identity.Controller, hubAID, action, method, requestURI string, body []byte) [][2]string {
	ts := uint64(time.Now().UnixMilli())
	sig, seq := c.Sign(relayauth.PreimageV2(action, c.AID(), hubAID, ts, method, requestURI, body))
	return [][2]string{
		{relayauth.HeaderAID, c.AID()},
		{relayauth.HeaderTS, strconv.FormatUint(ts, 10)},
		{relayauth.HeaderSeq, strconv.FormatUint(seq, 10)},
		{relayauth.HeaderSig, relayauth.EncodeSig(sig)},
		{hubapi.WireVersionHeader, strconv.Itoa(hubapi.WireVersion)},
	}
}

// hubOutcome is what the hub answered to one /relay/send: the status, and
// queued or duplicate with the rid, or the refusal's reason and sentence.
type hubOutcome struct {
	Code   int    `json:"code"`
	Status string `json:"status,omitempty"`
	RID    string `json:"rid,omitempty"`
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
}

// p2pOutcome is what the receiving node answered to one delivery over the
// peer link: OK for an ack, which it gives once its receive pipeline decided
// (accepted, a duplicate or refused); Code is the LinkAnswer code otherwise
// (nack, busy, bad, unknown_to), and Error says why nothing was answered
// (the connection was refused, no route).
type p2pOutcome struct {
	OK    bool   `json:"ok"`
	DAck  bool   `json:"dack,omitempty"`
	Code  uint64 `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}

// fixtureSession is a first-contact session the fixture opened at a hub.
type fixtureSession struct {
	sid, key []byte
}

// openSession opens a first-contact session as c (POST /relay/session,
// relayauth session; core L7): a one-time key, the session key the hub
// sealed to it.
func openSession(c *identity.Controller, hub, hubAID string) (*fixtureSession, error) {
	esk, epk, err := relayauth.NewSessionKey()
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(hubapi.SessionRequest{EPK: hubapi.B64(epk)})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(hub, "/")+hubapi.RelaySessionPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for _, h := range v2Headers(c, hubAID, relayauth.ActionSession, req.Method, req.URL.RequestURI(), body) {
		req.Header.Set(h[0], h[1])
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the hub did not open a session: %d %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var ans hubapi.SessionResponse
	if err := json.Unmarshal(b, &ans); err != nil {
		return nil, err
	}
	sid, _, enc, ct, err := ans.Decode()
	if err != nil {
		return nil, err
	}
	k, err := relayauth.OpenSessionKey(esk, hubAID, sid, enc, ct)
	if err != nil {
		return nil, err
	}
	return &fixtureSession{sid: sid, key: k}, nil
}

// sendsUnderSession is whether a send with this access goes under a first-contact session: kind 0 (and an
// envelope with no access, which a hub refuses anyway) does, kind 1 does not.
func sendsUnderSession(a *seal.Access) bool {
	return a == nil || a.Kind == seal.AccessKindSession
}

// postRelay sends env in one POST /relay/send as a first contact of c (the
// envelope's access is kind 0, cmdSeal): a session opened for it, the
// envelope as the body, its outer key 7 in X-ANet-Access and the session's
// MAC over the request.
func postRelay(c *identity.Controller, hub, hubAID, to, recipientHome string, env []byte) *hubOutcome {
	outer, err := seal.ParseOuter(env)
	if err != nil {
		return &hubOutcome{Error: "not an envelope: " + err.Error()}
	}
	if outer.To != to {
		return &hubOutcome{Error: fmt.Sprintf("the envelope is to %s, not --to %s", outer.To, to)}
	}
	access, err := coredet.Marshal(outer.Access)
	if err != nil {
		return &hubOutcome{Error: err.Error()}
	}
	// A first contact (access kind 0) goes under a session of its own; an envelope sent under a delivery
	// credential (kind 1: what a node sends to a peer it has a conversation with, and what a captured
	// envelope of one is) carries none: the hub refuses a session on it.
	var sess *fixtureSession
	if sendsUnderSession(outer.Access) {
		if sess, err = openSession(c, hub, hubAID); err != nil {
			return &hubOutcome{Error: err.Error()}
		}
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(hub, "/")+hubapi.RelaySendPath, bytes.NewReader(env))
	if err != nil {
		return &hubOutcome{Error: err.Error()}
	}
	req.Header.Set("Content-Type", hubapi.EnvelopeContentType)
	req.Header.Set(hubapi.HeaderAccess, hubapi.B64(access))
	if recipientHome != "" {
		// The hint of the recipient's home hub (a hub AID) a first contact to an agent of another hub carries;
		// the session MAC covers it.
		req.Header.Set(hubapi.HeaderHome, recipientHome)
	}
	if sess != nil {
		ts := uint64(time.Now().UnixMilli())
		mac, err := relayauth.SessionMAC(sess.key, sess.sid, ts, req.Method, req.URL.RequestURI(), recipientHome, env)
		if err != nil {
			return &hubOutcome{Error: err.Error()}
		}
		req.Header.Set(hubapi.HeaderSession, relayauth.EncodeSessionID(sess.sid))
		req.Header.Set(hubapi.HeaderTS, strconv.FormatUint(ts, 10))
		req.Header.Set(hubapi.HeaderMAC, relayauth.EncodeMAC(mac))
	}
	req.Header.Set(hubapi.WireVersionHeader, strconv.Itoa(hubapi.WireVersion))
	resp, err := httpc.Do(req)
	if err != nil {
		return &hubOutcome{Error: err.Error()}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	out := &hubOutcome{Code: resp.StatusCode}
	if resp.StatusCode == http.StatusOK {
		var ans hubapi.RelaySendResponse
		_ = json.Unmarshal(b, &ans)
		out.Status, out.RID = ans.Status, ans.RID
		return out
	}
	if out.Reason, out.Error = hubapi.ParseErrorBody(b); out.Error == "" {
		out.Error = strings.TrimSpace(string(b))
	}
	return out
}

// parsePeerAt reads ENDPOINT@IP:PORT: the endpoint ID as anet node peer prints it (base32,
// lower case, no padding) and one direct address of that node.
func parsePeerAt(at string) (nodesvc.Locator, error) {
	id, addr, ok := strings.Cut(at, "@")
	if !ok {
		return nodesvc.Locator{}, fmt.Errorf("--peer-at %q: want ENDPOINT@IP:PORT", at)
	}
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(id))
	if err != nil || len(raw) != len(nodesvc.EndpointID{}) {
		return nodesvc.Locator{}, fmt.Errorf("--peer-at: %q is not an endpoint ID", id)
	}
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return nodesvc.Locator{}, fmt.Errorf("--peer-at: %v", err)
	}
	l := nodesvc.Locator{Profile: 1, Direct: []netip.AddrPort{ap}}
	copy(l.ID[:], raw)
	return l, nil
}

// readPeerKey reads a node's peer.key (ANetCore peerwire, strict).
func readPeerKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f, err := peerwire.UnmarshalPeerKeyFile(b)
	if err != nil {
		return nil, err
	}
	return f.PrivateKey(), nil
}

// deliverPeer hands the envelope over the peer link, as the node whose key it holds would: a
// fresh endpoint with that key and the private ranges allowed (the joint run's nodes share one
// host), one delivery, then the endpoint closes. A variable so that the unit test can stand in.
var deliverPeer = func(key ed25519.PrivateKey, to nodesvc.Locator, toAID string, env []byte) *p2pOutcome {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st := peerlink.New()
	err := st.Start(ctx, nodesvc.PeerConfig{Key: key, LAN: true,
		AdmittedConn: func(nodesvc.EndpointID) bool { return false }, // it receives nothing
		AdmittedPair: func(nodesvc.EndpointID, string) bool { return false },
		Inbound: func(context.Context, nodesvc.EndpointID, string, []byte) ([]byte, error) {
			return nil, errors.New("not receiving")
		},
		Events: func(nodesvc.PeerEvent) {},
	})
	if err != nil {
		return &p2pOutcome{Error: err.Error()}
	}
	defer st.Close()
	dack, _, err := st.Deliver(ctx, to, toAID, env)
	if err != nil {
		if code, ok := peerlink.AnswerCode(err); ok {
			return &p2pOutcome{Code: code, Error: err.Error()}
		}
		return &p2pOutcome{Error: err.Error()}
	}
	return &p2pOutcome{OK: true, DAck: len(dack) > 0}
}

// errPathFailed makes the exit status say a path did not take the envelope;
// the JSON on stdout says which and why.
var errPathFailed = errors.New("a delivery path did not take the envelope (see the JSON on stdout)")

// cmdRelaySend delivers one envelope and prints what each path answered as
// one JSON line: {"hub":{"code":200,"status":"queued","id":7},"p2p":{"ok":true}}.
//
// With both --hub and --peer-key the two deliveries are prepared first and then
// released together, so the receiving daemon sees the same bytes from two
// transports as close to the same moment as two processes can arrange.
// The hub copy still waits in the mailbox until the next poll; the exact
// interleaving is covered by the daemon's unit tests, this proves the
// deployed binaries agree.
func cmdRelaySend(args []string) error {
	fs := flag.NewFlagSet("relay-send", flag.ExitOnError)
	home := fs.String("home", "", "daemon data dir of the hub sender (opens the first-contact session; must be registered at --hub)")
	hub := fs.String("hub", "", "hub URL: POST /relay/send there")
	peerKey := fs.String("peer-key", "", "a node's peer.key: deliver over the peer link too, as that node's endpoint")
	peerAt := fs.String("peer-at", "", "ENDPOINT@IP:PORT of the receiving node (anet node peer --json: endpoint_id, direct)")
	to := fs.String("to", "", "recipient AID")
	recipientHome := fs.String("recipient-home", "", "AID of the recipient's home hub when it is not --hub (X-ANet-Home)")
	envArg := fs.String("envelope", "", "the envelope, standard base64, or @FILE holding it")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *to == "" {
		return fmt.Errorf("--to is required")
	}
	if *hub == "" && *peerKey == "" {
		return fmt.Errorf("--hub, --peer-key or both: there is no path to deliver on")
	}
	if (*peerKey == "") != (*peerAt == "") {
		return fmt.Errorf("--peer-key and --peer-at go together")
	}
	env, err := readEnvelope(*envArg)
	if err != nil {
		return err
	}
	var pkey ed25519.PrivateKey
	var ploc nodesvc.Locator
	if *peerKey != "" {
		if pkey, err = readPeerKey(*peerKey); err != nil {
			return err
		}
		if ploc, err = parsePeerAt(*peerAt); err != nil {
			return err
		}
	}
	var c *identity.Controller
	var hubAID string
	if *hub != "" {
		if c, err = load(*home); err != nil {
			return err
		}
		if hubAID, err = hubAIDOf(*hub); err != nil {
			return err
		}
	}

	var out struct {
		Hub *hubOutcome `json:"hub,omitempty"`
		P2P *p2pOutcome `json:"p2p,omitempty"`
	}
	release := make(chan struct{})
	var wg sync.WaitGroup
	if *hub != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-release
			out.Hub = postRelay(c, *hub, hubAID, *to, *recipientHome, env)
		}()
	}
	if pkey != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-release
			out.P2P = deliverPeer(pkey, ploc, *to, env)
		}()
	}
	close(release)
	wg.Wait()

	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	if (out.Hub != nil && out.Hub.Code != http.StatusOK) || (out.P2P != nil && !out.P2P.OK) {
		return errPathFailed
	}
	return nil
}
