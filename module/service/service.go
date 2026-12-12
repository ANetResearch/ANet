//go:build !no_service

// Package service exposes an ordinary HTTP service as an ANet capability.
//
// This is the answer to the first question anyone asks: I have a service,
// how do I put it on the network? Until now there was none. The daemon
// could offer devices through ANetLink, or the three built-in modules, and
// nothing else — so the network could carry work between agents that
// already spoke ANet, and could not carry anything a person had written.
//
// A capability declared here is a URL. The daemon POSTs the call's
// arguments as JSON and reads the reply back; the service needs to know
// nothing about ANet, AIDs, receipts or CBOR. That is deliberate — asking
// people to adopt a protocol before they can try it is how a network stays
// empty.
//
// Trust is not the operator's to declare. A service that answers is a
// service that acknowledged (V1), and no configuration here can claim
// otherwise, because the daemon has no way to check whether the answer is
// correct — a caption is not verifiable by the machine that requested it.
// A service that CAN say more returns an `evidence` object and that is
// used instead, the same shape ANetLink puts on C1. Letting a config file
// assert V4 would make the trust axis a preference.
//
// What the service is told about the call travels in headers, never in the
// body, so a service written against the plain JSON contract keeps working:
//
//	Authorization: Bearer <token>   when token_file is set: the daemon proves
//	                                itself to the service
//	X-ANet-Caller: <AID>            the caller, only when the daemon
//	                                authenticated it (a relayed delegation)
//	X-ANet-Call: <id>               the interaction id
//	X-ANet-Capability: <id>         the capability being invoked
//	X-ANet-Via: <via>               only on a call the node made for an
//	                                agent as the caller (agent_tool)
//
// Two kinds of capability are not for the network (design v0.3.9 §A, §B;
// module.ServiceBackend). One marked "internal": true is the node's own: it
// is not listed among the capabilities, so no card, registration or peer
// ever sees it, and only the kernel calls it (inbound.admit asks such a
// capability whether a peer is admitted). One marked "agent_tool": true is
// an ordinary capability that an agent running for a peer may also call as
// that peer: X-ANet-Caller names the peer, X-ANet-Via says who made the
// call, and the service applies the peer's own rights and rate limits.
//
// The token matters because a service on 127.0.0.1 is reachable by every
// process on the host, including a local agent in the auto-reply sandbox
// (A2A-DESIGN §6). Without it the service cannot tell the daemon from
// anything else that can open a loopback socket, and X-ANet-Caller would be
// a header anyone could write.
//
// The token proves the daemon to the service; nothing on a loopback port
// proves the service to the daemon. While a service is down, another local
// user can take its port and receive the next call — the token, the
// caller's arguments — and answer in its place (an internal note N1). So a
// service lives on a Unix domain socket, the recommended and default form:
//
//	"url": "unix:///run/my-svc/backend.sock:/digest"
//
// and every connection is checked before anything is written to it: the
// socket's path must be one only trusted accounts can change, and the
// process listening on it must be the socket's owner, or the account
// expected_user names (a name or a uid; internal/backendconn). Where the
// platform cannot tell who listens, the socket is refused unless
// peer_check is "path-only". An http(s) URL needs allow_tcp: true, and a
// listener on loopback must then run as this daemon's user.
package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ANetResearch/ANetCore/effect"
	"github.com/ANetResearch/ANetCore/seal"
	"github.com/ANetResearch/ANetCore/tsir"

	"github.com/ANetResearch/ANet/internal/backendconn"
	"github.com/ANetResearch/ANet/internal/idlog"
	"github.com/ANetResearch/ANet/module"
	"github.com/ANetResearch/ANet/provider"
)

const name = "service"

func init() {
	module.Register(name, func(raw []byte) (module.Module, error) {
		if len(raw) == 0 {
			return nil, nil // compiled in, not configured
		}
		var cfg Config
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, err
		}
		if len(cfg.Capabilities) == 0 {
			return nil, fmt.Errorf("service: no capabilities declared")
		}
		rules, err := cfg.check()
		if err != nil {
			return nil, err
		}
		return &Module{cfg: cfg, rules: rules}, nil
	})
}

// check refuses a configuration before the node advertises anything from
// it. Every limit here is one the card or the transport would otherwise
// enforce later, where the failure is harder to trace back to this file.
func (cfg *Config) check() (backendconn.Rules, error) {
	rules, err := cfg.Policy.Resolve()
	if err != nil {
		return rules, fmt.Errorf("service: %w", err)
	}
	return rules, cfg.checkCaps(rules)
}

func (cfg *Config) checkCaps(rules backendconn.Rules) error {
	if cfg.TimeoutMS < 0 {
		return fmt.Errorf("service: timeout_ms must not be negative")
	}
	if cfg.TokenFile != "" {
		if _, err := tokenPath(cfg.TokenFile); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for i, c := range cfg.Capabilities {
		if c.ID == "" || c.URL == "" {
			return fmt.Errorf("service: capability %d needs both id and url", i)
		}
		if seen[c.ID] {
			return fmt.Errorf("service: capability %q declared twice", c.ID)
		}
		seen[c.ID] = true
		target, err := backendconn.Parse(c.URL)
		if err != nil {
			return fmt.Errorf("service: capability %q: %w", c.ID, err)
		}
		if err := rules.Admit(target); err != nil {
			return fmt.Errorf("service: capability %q: %w", c.ID, err)
		}
		u := target.URL
		if c.TimeoutMS < 0 {
			return fmt.Errorf("service: capability %q: timeout_ms must not be negative", c.ID)
		}
		if c.TokenFile != "" {
			if _, err := tokenPath(c.TokenFile); err != nil {
				return fmt.Errorf("service: capability %q: %w", c.ID, err)
			}
		}
		// A bearer token sent in cleartext to another host is a token given
		// to every hop on the way. A socket and loopback never leave the
		// machine; any other host is reached over https or not with a token.
		if cfg.tokenFileFor(&cfg.Capabilities[i]) != "" && !target.Unix() && u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
			return fmt.Errorf("service: capability %q: a token is only sent over https or to a loopback address, not to %s", c.ID, u.Host)
		}
		if len(c.Name) > provider.MaxSkillNameBytes {
			return fmt.Errorf("service: capability %q: name is %d bytes, limit %d", c.ID, len(c.Name), provider.MaxSkillNameBytes)
		}
		if len(c.Description) > provider.MaxSkillDescriptionBytes {
			return fmt.Errorf("service: capability %q: description is %d bytes, limit %d", c.ID, len(c.Description), provider.MaxSkillDescriptionBytes)
		}
		if len(c.Tags) > provider.MaxSkillTags {
			return fmt.Errorf("service: capability %q: %d tags, limit %d", c.ID, len(c.Tags), provider.MaxSkillTags)
		}
		for _, list := range [][]string{c.Tags, c.Examples, c.InputModes, c.OutputModes} {
			for _, v := range list {
				if strings.TrimSpace(v) == "" {
					return fmt.Errorf("service: capability %q: empty entry in tags, examples or modes", c.ID)
				}
			}
		}
		if err := c.checkKind(); err != nil {
			return fmt.Errorf("service: capability %q: %w", c.ID, err)
		}
	}
	return nil
}

// maxInputSchemaBytes bounds a capability's input_schema: it is handed to
// an agent with every list of its tools.
const maxInputSchemaBytes = 16 << 10

// checkKind refuses what internal, agent_tool and input_schema cannot say
// together: an internal capability is the node's own, so it is not also an
// agent's tool and has no price (nobody on the network calls it); an
// input_schema is a JSON object of at most maxInputSchemaBytes.
func (c *Capability) checkKind() error {
	if c.Internal && c.AgentTool {
		return errors.New(`"internal" and "agent_tool" exclude each other: an internal capability is called by this node only`)
	}
	if c.Internal && c.Price > 0 {
		return errors.New(`an "internal" capability is never called from the network and has no price`)
	}
	if len(c.InputSchema) == 0 {
		return nil
	}
	if len(c.InputSchema) > maxInputSchemaBytes {
		return fmt.Errorf("input_schema is %d bytes, limit %d", len(c.InputSchema), maxInputSchemaBytes)
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(c.InputSchema, &obj) != nil || obj == nil {
		return errors.New("input_schema must be a JSON Schema object")
	}
	return nil
}

// Config lists what this node offers and where each one lives.
type Config struct {
	Capabilities []Capability `json:"capabilities"`
	// Policy says who may be on the far side of the capabilities' URLs:
	// allow_tcp (http(s) URLs are refused without it), expected_user (the
	// account the services run as, a name or a uid; by default the owner
	// of the socket file), socket_group (a group trusted to write the
	// sockets' directory), peer_check ("path-only" where the platform
	// cannot tell who listens). It applies to every capability of the
	// module (internal/backendconn).
	backendconn.Policy
	// TimeoutMS bounds one call. A capability that hangs holds a
	// delegation open, and the requester is waiting on the other side of a
	// hub. A capability's own timeout_ms overrides it.
	TimeoutMS int `json:"timeout_ms,omitempty"`
	// TokenFile names a file whose first line is the bearer token sent to
	// every service of this module (Authorization: Bearer). A capability's
	// own token_file overrides it, so services run by different people
	// need not share one secret.
	//
	// The path must be absolute; $VAR and ${VAR} are expanded, so a systemd
	// credential can be named as "${CREDENTIALS_DIRECTORY}/token". The file
	// is read once at start and must not be readable by other users.
	TokenFile string `json:"token_file,omitempty"`
}

// Capability is one offering: an id the network calls, and a URL behind it:
// unix:///path/to/socket[:/request/path] (recommended), or http(s)://… with
// the module's allow_tcp.
type Capability struct {
	ID  string `json:"id"`
	URL string `json:"url"`
	// Price, when set, is what this capability costs in the hub's credit
	// units. Zero is free, and free means no 402 at all rather than a
	// price of nothing — a caller should not have to parse a payment
	// requirement to learn there is none.
	Price uint64 `json:"price,omitempty"`
	// Description is what a peer sees when deciding whether to call this.
	Description string `json:"description,omitempty"`
	// Protocol names what is on the far side, for the evidence record —
	// "http" unless the service is fronting something more specific.
	Protocol string `json:"protocol,omitempty"`

	// Name, Tags, Examples, InputModes and OutputModes describe the
	// capability as an A2A skill, together with Description
	// (provider.Described, A2A-DESIGN §10.2). They are what an A2A client
	// reads on this node's card; left empty, the card says only what the
	// id says. Publishing a skill does not make it callable: only
	// capabilities in inbound.public_capabilities reach the card.
	Name        string   `json:"name,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Examples    []string `json:"examples,omitempty"`
	InputModes  []string `json:"input_modes,omitempty"`
	OutputModes []string `json:"output_modes,omitempty"`

	// TimeoutMS overrides the module's timeout_ms for this capability. A
	// digest that takes more than two seconds is broken; a transcription
	// that takes two minutes is working. One bound cannot say both.
	TimeoutMS int `json:"timeout_ms,omitempty"`
	// TokenFile overrides the module's token_file for this capability.
	TokenFile string `json:"token_file,omitempty"`

	// Internal marks a capability this node calls only itself: it is not
	// among the capabilities the module offers, so it is on no card and in
	// no registration, and a call from the network finds no such
	// capability. The kernel reaches it through module.ServiceBackend, for
	// inbound.admit (design v0.3.9 §A).
	Internal bool `json:"internal,omitempty"`
	// AgentTool marks a capability that an agent running for a peer may
	// call as that peer (module.ServiceCaller, design v0.3.9 §B): the same
	// backend and token as a call from the network, with X-ANet-Caller and
	// X-ANet-Via set. Without it such a call is refused before anything is
	// sent.
	AgentTool bool `json:"agent_tool,omitempty"`
	// InputSchema is the JSON Schema of the capability's arguments, an
	// object; an agent is given it with the tool's description.
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// tokenFileFor is the token file that applies to c, or "".
func (cfg *Config) tokenFileFor(c *Capability) string {
	if c.TokenFile != "" {
		return c.TokenFile
	}
	return cfg.TokenFile
}

// defaultTimeout bounds a call when neither the capability nor the module
// sets timeout_ms.
const defaultTimeout = 2 * time.Minute

// timeoutFor is how long one call of c may take, and whether the operator
// set it (rather than it being the default).
func (cfg *Config) timeoutFor(c *Capability) (time.Duration, bool) {
	if c.TimeoutMS > 0 {
		return time.Duration(c.TimeoutMS) * time.Millisecond, true
	}
	if cfg.TimeoutMS > 0 {
		return time.Duration(cfg.TimeoutMS) * time.Millisecond, true
	}
	return defaultTimeout, false
}

// Module registers the declared capabilities.
type Module struct {
	cfg   Config
	rules backendconn.Rules
	// lg is the identity's logger (internal/idlog, from the context Start is given).
	lg atomic.Pointer[log.Logger]
	// backends maps a capability id to where its calls go and the client
	// that checks the far side before sending them.
	backends map[string]backend
	// tokens maps a capability id to the bearer token sent with its calls;
	// a capability without a token_file is absent.
	tokens map[string]string
}

// backend is where one capability's calls go.
type backend struct {
	url  string // the request URL: the configured one, or http://localhost/<path> for a socket
	cli  *http.Client
	unix bool // a unix:// capability: why it cannot be reached names this host's paths
}

func (m *Module) Name() string { return name }

func (m *Module) Start(ctx context.Context, h module.Host) error {
	m.lg.Store(idlog.From(ctx))
	// Each call carries its own deadline (timeoutFor), so the clients have
	// none: one client-wide bound would be the shortest or the longest
	// capability's, and wrong for the others. The clients follow no
	// redirect: a redirect would resend the call, headers and all, to a URL
	// the operator did not configure. One client per socket (and one for
	// TCP) keeps connections pooled.
	m.backends = map[string]backend{}
	clients := map[string]*http.Client{}
	for i := range m.cfg.Capabilities {
		c := &m.cfg.Capabilities[i]
		t, err := backendconn.Parse(c.URL)
		if err != nil { // checked at build; kept for a Module made otherwise
			return fmt.Errorf("service: capability %q: %w", c.ID, err)
		}
		key := "tcp"
		if t.Unix() {
			key = "unix:" + t.Socket
		}
		cli, ok := clients[key]
		if !ok {
			cli = m.rules.Client(t, 0)
			clients[key] = cli
		}
		m.backends[c.ID] = backend{url: t.URL.String(), cli: cli, unix: t.Unix()}
		if !t.Unix() {
			m.logger().Printf("service: %s is reached over TCP (%s, allow_tcp); a Unix socket (unix:///path) is the recommended form", c.ID, c.URL)
		}
	}
	m.tokens = map[string]string{}
	read := map[string]string{}
	for i := range m.cfg.Capabilities {
		c := &m.cfg.Capabilities[i]
		f := m.cfg.tokenFileFor(c)
		if f == "" {
			if strings.HasPrefix(c.URL, backendconn.SchemeUnix+"://") {
				m.logger().Printf("service: %s has no token_file; any process that can open the socket of %s can call it directly", c.ID, c.URL)
			} else if isLoopbackURL(c.URL) {
				m.logger().Printf("service: %s has no token_file; any process on this host can call %s directly", c.ID, c.URL)
			}
			continue
		}
		tok, ok := read[f]
		if !ok {
			var err error
			if tok, err = readToken(f); err != nil {
				return fmt.Errorf("service: capability %q: %w", c.ID, err)
			}
			read[f] = tok
		}
		m.tokens[c.ID] = tok
	}
	return h.Providers().Register(ctx, &svcProvider{m: m})
}

// minTokenBytes is the shortest token accepted. A token is a password the
// daemon presents on every call; a short one is guessable by anything on
// the host that can open a socket and try.
const minTokenBytes = 16

// tokenPath expands and checks a token_file value. A variable that is not
// set, or set to "", is an error rather than an empty string: outside
// systemd "${CREDENTIALS_DIRECTORY}/token" would otherwise name /token.
func tokenPath(raw string) (string, error) {
	var unset []string
	p := os.Expand(raw, func(k string) string {
		v, ok := os.LookupEnv(k)
		if !ok || v == "" {
			unset = append(unset, k)
		}
		return v
	})
	if len(unset) > 0 {
		return "", fmt.Errorf("service: token_file %q: %s is not set", raw, strings.Join(unset, ", "))
	}
	if p == "" || !filepath.IsAbs(p) {
		return "", fmt.Errorf("service: token_file %q must be an absolute path (after expanding variables)", raw)
	}
	return p, nil
}

// maxTokenFileBytes bounds what is read of a token file; a token is one
// short line.
const maxTokenFileBytes = 4096

// readToken reads a token file: its first line, trimmed. The mode is taken
// from the file that was opened, not from the path, so what was checked is
// what is read.
func readToken(raw string) (string, error) {
	p, err := tokenPath(raw)
	if err != nil {
		return "", err
	}
	f, err := os.Open(p)
	if err != nil {
		return "", fmt.Errorf("token_file: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("token_file: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("token_file %s is not a regular file", p)
	}
	if err := tokenFileAccess(p, fi); err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(f, maxTokenFileBytes))
	if err != nil {
		return "", fmt.Errorf("token_file: %w", err)
	}
	tok := string(b)
	if i := strings.IndexAny(tok, "\r\n"); i >= 0 {
		tok = tok[:i]
	}
	tok = strings.TrimSpace(tok)
	if len(tok) < minTokenBytes {
		return "", fmt.Errorf("token_file %s: token is %d bytes, at least %d required", p, len(tok), minTokenBytes)
	}
	for _, r := range tok {
		if r <= ' ' || r == 0x7f {
			return "", fmt.Errorf("token_file %s: token contains whitespace or control characters", p)
		}
	}
	return tok, nil
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && isLoopbackHost(u.Hostname())
}

func isLoopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func (m *Module) Stop(context.Context) error { return nil }

type svcProvider struct{ m *Module }

func (p *svcProvider) ID() string { return name }

func (p *svcProvider) Capabilities(context.Context) ([]string, error) {
	out := make([]string, 0, len(p.m.cfg.Capabilities))
	for _, c := range p.m.cfg.Capabilities {
		if c.Internal {
			continue // the node's own: never offered (design v0.3.9 §A)
		}
		out = append(out, c.ID)
	}
	sort.Strings(out)
	return out, nil
}

func (p *svcProvider) Describe(context.Context) (string, error) { return "", nil }

// Health reports the module up. It deliberately does not probe the
// services: a capability whose backend is down should fail when called,
// with the reason, rather than removing every capability on this node
// because one of them is restarting.
func (p *svcProvider) Health(context.Context) error { return nil }

func (p *svcProvider) Invoke(ctx context.Context, call provider.Call) (effect.Effect, error) {
	// An internal capability is not one the network can call: it answers
	// exactly as a capability this node does not have.
	target := p.capability(call.Capability)
	if target == nil {
		return effect.Effect{}, fmt.Errorf("service: no capability %q on this node", call.Capability)
	}

	body, err := requestBody(call)
	if err != nil {
		return effect.Effect{}, err
	}
	to, _ := p.m.cfg.timeoutFor(target)
	ctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	be, ok := p.m.backends[target.ID]
	if !ok {
		return effect.Effect{}, fmt.Errorf("service: capability %q was not started", target.ID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, be.url, bytes.NewReader(body))
	if err != nil {
		return effect.Effect{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := p.m.tokens[target.ID]; tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	// Only a caller the daemon authenticated is named: a call that came
	// through the relay (provider.Call.VerifiedCaller). A local call has
	// no caller, and its absence is how the service tells the two apart;
	// there is no other door, so no header says which door it was.
	if caller := call.VerifiedCaller(); caller != "" {
		req.Header.Set(HeaderCaller, caller)
	}
	if call.CallID != "" {
		req.Header.Set(HeaderCall, call.CallID)
	}
	req.Header.Set(HeaderCapability, target.ID)

	// Whether the request may have gone out decides what a transport error
	// means: before the transport had a connection for it the service
	// cannot have begun the call; from then on it may have
	// (provider.TrackSent).
	req, sent := provider.TrackSent(req)

	started := time.Now()
	resp, err := be.cli.Do(req)
	if err != nil {
		ev := &effect.Evidence{Protocol: protoOf(target), Requested: call.Capability,
			LatencyMS: time.Since(started).Milliseconds()}
		if sent() {
			// The call may have gone out and no answer came back: the
			// deadline passed while the request was being written or while
			// the service worked, or the connection dropped before the
			// reply. The effect may have happened, so neither "nothing was
			// attempted" nor "it failed" is true, and a requester told
			// either could run it twice (A2A-DESIGN §4.3).
			return effect.Effect{Status: effect.Unverified, Evidence: ev},
				fmt.Errorf("service %s: %w", call.Capability, provider.AnswerLost(err))
		}
		// The service could not be reached: no connection, a far side that
		// failed the checks (backendconn.ErrRefused: nothing was written to
		// it), or the deadline passed before a connection was had. Nothing
		// of the request was written. UNAVAILABLE, not FAILED: nothing was
		// attempted at the far end, and a requester deciding whether to
		// retry elsewhere needs that distinction.
		msg := fmt.Sprintf("service %s: %v", call.Capability, err)
		switch {
		case errors.Is(err, backendconn.ErrRefused):
			// Why it was refused names this host's paths and accounts; the
			// operator reads it here, the caller learns only that nothing
			// was sent.
			p.m.logger().Printf("service: %s: %v", call.Capability, err)
			msg = fmt.Sprintf("service %s: the backend did not pass this node's checks; nothing was sent to it", call.Capability)
		case be.unix:
			// A socket that is missing or not listened on: the error names
			// its path (a directory, often an account's), which is the
			// operator's to read, not the caller's.
			p.m.logger().Printf("service: %s: %v", call.Capability, err)
			msg = fmt.Sprintf("service %s: the backend cannot be reached (is the backend running?); nothing was sent to it", call.Capability)
		}
		return effect.Effect{
			Status:   effect.Unavailable,
			Message:  msg,
			Evidence: ev,
		}, nil
	}
	defer resp.Body.Close()
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes))
	latency := time.Since(started).Milliseconds()
	if rerr != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// The service took the call — it said so with a 2xx — and its
		// answer broke off: the deadline passed while the body was still
		// coming, or the connection dropped mid-reply. The same unknown
		// outcome as an answer that never started, not FAILED, which says
		// the effect did not happen (redteam F10, a reply lost after its
		// headers). A refusal's status is its answer whatever its body.
		ev := &effect.Evidence{Protocol: protoOf(target), Requested: call.Capability, LatencyMS: latency}
		return effect.Effect{Status: effect.Unverified, Evidence: ev},
			fmt.Errorf("service %s: HTTP %d, then %w", call.Capability, resp.StatusCode, provider.AnswerLost(rerr))
	}

	if resp.StatusCode == http.StatusGatewayTimeout || resp.StatusCode == http.StatusBadGateway {
		// A gateway in front of the service (a reverse proxy) answering for
		// it: 504, the service did not answer the proxy in time; 502, its
		// answer broke. Either way the call reached the service, which may
		// have acted — the same unknown outcome as an answer lost on this
		// side, not FAILED (redteam F10: a proxy_read_timeout shorter than
		// the service's work turns every slow call into "did not happen").
		reason := provider.ReasonConnectionLost
		if resp.StatusCode == http.StatusGatewayTimeout {
			reason = provider.ReasonTimeout
		}
		// What the gateway said stays in this node's log (T1 F-leak).
		p.m.logger().Printf("service: %s: HTTP %d from a gateway: %s", call.Capability, resp.StatusCode, snippet(raw))
		ev := &effect.Evidence{Protocol: protoOf(target), Requested: call.Capability, LatencyMS: latency}
		return effect.Effect{Status: effect.Unverified, Evidence: ev},
			fmt.Errorf("service %s: %w", call.Capability, &provider.OutcomeUnknownError{Reason: reason,
				Err: fmt.Errorf("HTTP %d from a gateway", resp.StatusCode)})
	}
	if refusal := refusalOf(resp, raw, call.Capability); refusal != nil {
		// The service said no to this call, or not now (CUX-F22). Its
		// words stay in this node's log; the requester gets the code.
		p.m.logger().Printf("service: %s: HTTP %d: %s", call.Capability, resp.StatusCode, snippet(raw))
		return effect.Effect{Status: effect.Unavailable, Evidence: &effect.Evidence{
			Protocol: protoOf(target), Requested: call.Capability, LatencyMS: latency}}, refusal
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// A 5xx, a redirect or anything else outside 2xx and the refusals
		// above: the service's own words (an error page, a stack trace, a
		// credential in a message) stay in this node's log, and the
		// requester gets the table's backend_failed, never the body.
		p.m.logger().Printf("service: %s: HTTP %d: %s", call.Capability, resp.StatusCode, snippet(raw))
		return effect.Effect{
			Status:   effect.Failed,
			Message:  fmt.Sprintf("service %s: backend_failed (HTTP %d)", call.Capability, resp.StatusCode),
			Evidence: &effect.Evidence{Protocol: protoOf(target), Requested: call.Capability, LatencyMS: latency},
		}, nil
	}

	var reply map[string]any
	if err := json.Unmarshal(raw, &reply); err != nil {
		p.m.logger().Printf("service: %s: reply is not a JSON object: %s", call.Capability, snippet(raw))
		return effect.Effect{
			Status:   effect.Failed,
			Message:  fmt.Sprintf("service %s: backend_failed (the reply is not a JSON object)", call.Capability),
			Evidence: &effect.Evidence{Protocol: protoOf(target), Requested: call.Capability, LatencyMS: latency},
		}, nil
	}

	ev := &effect.Evidence{
		Protocol: protoOf(target), Requested: call.Capability, NativeAck: true,
		LatencyMS: latency,
		// The answer is what the caller came for, so it travels as the
		// observed state — the only channel that can carry a string.
		ObservedState: string(raw),
		// V1 and no higher. The service answered; whether the answer is
		// right is not something this daemon can establish.
		VerifyTrust: 1,
	}
	// A service that can say more about how it knows is believed about
	// itself — the same latitude ANetLink's adapters have — except for
	// trust, which is capped at what was actually established.
	if declared, ok := reply["evidence"].(map[string]any); ok {
		applyDeclared(ev, declared)
	}

	return effect.Effect{
		Status:   effect.OK,
		Record:   &tsir.EffectRecord{Metrics: numbersIn(reply)},
		Evidence: ev,
	}, nil
}

const maxReplyBytes = 1 << 20

// reasonCodeRe is the form of a reason code (core CORE-K19).
var reasonCodeRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,29}$`)

// defaultRetryAfterS is the wait told for a 503 or 429 that names none.
const defaultRetryAfterS = 5

// requestBody is what a call sends (CUX-F21). Without files it is the
// args object, as it always was. With files it is
// {"args": {...}, "files": [{"name", "mime", "data_b64"}]}; the args hold
// no "$" key, which belong to the daemon.
func requestBody(call provider.Call) ([]byte, error) {
	args := map[string]any{}
	for k, v := range call.Args {
		if strings.HasPrefix(k, "$") {
			if len(call.Files) == 0 {
				return nil, fmt.Errorf("service: the call carries the reserved key %q", k)
			}
			continue
		}
		args[k] = v
	}
	if len(call.Files) == 0 {
		return json.Marshal(args)
	}
	type fileOut struct {
		Name    string `json:"name"`
		Mime    string `json:"mime"`
		DataB64 string `json:"data_b64"`
	}
	files := make([]fileOut, len(call.Files))
	for i, f := range call.Files {
		files[i] = fileOut{Name: f.Name, Mime: f.Mime, DataB64: base64.StdEncoding.EncodeToString(f.Data)}
	}
	return json.Marshal(struct {
		Args  map[string]any `json:"args"`
		Files []fileOut      `json:"files"`
	}{args, files})
}

// refusalOf maps a service's refusal (CUX-F22): 503 and 429 are
// UNAVAILABLE (reason busy) with the Retry-After rounded by
// seal.RetryBucket; any other 4xx is the code in {"error": "<code>"} when it
// has the form of CORE-K19 and backend_failed otherwise. Nil for any other
// status.
func refusalOf(resp *http.Response, raw []byte, capability string) *provider.RefusalError {
	switch {
	case resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests:
		wait := uint32(defaultRetryAfterS)
		if h := strings.TrimSpace(resp.Header.Get("Retry-After")); h != "" {
			wait = retryAfterSeconds(h, time.Now())
		}
		return &provider.RefusalError{Reason: "busy", RetryAfterS: seal.RetryBucket(wait, false, 0),
			Err: fmt.Errorf("service %s: HTTP %d", capability, resp.StatusCode)}
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		var v struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &v) == nil && reasonCodeRe.MatchString(v.Error) {
			return &provider.RefusalError{Reason: v.Error, Verbatim: true,
				Err: fmt.Errorf("service %s: HTTP %d", capability, resp.StatusCode)}
		}
		return &provider.RefusalError{Reason: "backend_failed",
			Err: fmt.Errorf("service %s: HTTP %d", capability, resp.StatusCode)}
	}
	return nil
}

// retryAfterSeconds reads a Retry-After value: delta-seconds or an HTTP
// date. Anything else, or a past date, is the default.
func retryAfterSeconds(h string, now time.Time) uint32 {
	if n, err := strconv.ParseUint(h, 10, 32); err == nil {
		return uint32(n)
	}
	if t, err := http.ParseTime(h); err == nil {
		if d := t.Sub(now); d > 0 {
			return uint32(min(d.Seconds()+1, float64(seal.MaxRetryAfterS)))
		}
	}
	return defaultRetryAfterS
}

// applyDeclared folds a service's own evidence in. Trust is taken as the
// lower of what it claims and what a plain HTTP answer establishes: a
// service asserting V4 over an unauthenticated POST is asserting something
// the transport cannot support, and believing it would make the trust axis
// decorative.
func applyDeclared(ev *effect.Evidence, declared map[string]any) {
	if s, ok := declared["observed_state"].(string); ok && s != "" {
		ev.ObservedState = s
	}
	if s, ok := declared["protocol"].(string); ok && s != "" {
		ev.Protocol = s
	}
	if s, ok := declared["quirk"].(string); ok && s != "" {
		ev.Quirk = s
	}
	if b, ok := declared["native_ack"].(bool); ok {
		ev.NativeAck = b
	}
}

// numbersIn lifts the reply's top-level numbers into metrics, which is
// what a TSIR acceptance predicate can evaluate. Nested objects are left
// in the observed state: flattening them would invent field names.
func numbersIn(reply map[string]any) map[string]float64 {
	out := map[string]float64{}
	for k, v := range reply {
		if f, ok := v.(float64); ok {
			out[k] = f
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func protoOf(c *Capability) string {
	if c.Protocol != "" {
		return c.Protocol
	}
	return "http"
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

var _ provider.CapabilityProvider = (*svcProvider)(nil)

// Price reports what a declared capability costs. Part of provider.Priced.
func (p *svcProvider) Price(capability string) (uint64, bool) {
	if c := p.capability(capability); c != nil && c.Price > 0 {
		return c.Price, true
	}
	return 0, false
}

var _ provider.Priced = (*svcProvider)(nil)

// AcceptsFiles says whether the capability takes the files of a call
// (CUX-F15). Every capability of this module does: the request body has a
// place for them (CUX-F21). Part of provider.FileReceiver.
func (p *svcProvider) AcceptsFiles(capability string) bool {
	return p.capability(capability) != nil
}

var _ provider.FileReceiver = (*svcProvider)(nil)

// Headers the module sets on every call. They are part of the contract
// with the services behind it, so they are fixed names, not configuration.
const (
	HeaderCaller     = "X-ANet-Caller"
	HeaderCall       = "X-ANet-Call"
	HeaderCapability = "X-ANet-Capability"
	// HeaderVia is set only on a call made for an agent as the caller
	// (CallAgentTool): who made it, for example "agent".
	HeaderVia = "X-ANet-Via"
)

// capability is the capability id that the network may call: a declared one
// that is not internal. Every lookup on behalf of a network call goes
// through it, so an internal capability has no price, files, skill or
// timeout anyone outside the node can learn.
func (p *svcProvider) capability(id string) *Capability {
	if c := p.m.declared(id); c != nil && !c.Internal {
		return c
	}
	return nil
}

// declared is the capability id as the configuration declares it, internal
// or not.
func (m *Module) declared(id string) *Capability {
	for i := range m.cfg.Capabilities {
		if m.cfg.Capabilities[i].ID == id {
			return &m.cfg.Capabilities[i]
		}
	}
	return nil
}

// SkillInfo describes a declared capability as an A2A skill, from its
// configuration. Part of provider.Described.
func (p *svcProvider) SkillInfo(capability string) (provider.SkillInfo, bool) {
	c := p.capability(capability)
	if c == nil {
		return provider.SkillInfo{}, false
	}
	si := provider.SkillInfo{
		Name: c.Name, Description: c.Description,
		Tags: c.Tags, Examples: c.Examples,
		InputModes: c.InputModes, OutputModes: c.OutputModes,
	}
	if si.Name == "" && si.Description == "" && len(si.Tags) == 0 && len(si.Examples) == 0 &&
		len(si.InputModes) == 0 && len(si.OutputModes) == 0 {
		return provider.SkillInfo{}, false
	}
	return si, true
}

var _ provider.Described = (*svcProvider)(nil)

// InvokeTimeout reports the bound the operator set for a capability. Part
// of provider.LongRunning.
//
// Without it the daemon's own bound applied on top of timeout_ms, and a
// capability configured for three minutes was stopped at one, with only
// the shorter of two limits ever visible. A capability whose bound is the
// default says nothing and gets the daemon's.
func (p *svcProvider) InvokeTimeout(capability string) (time.Duration, bool) {
	c := p.capability(capability)
	if c == nil {
		return 0, false
	}
	to, set := p.m.cfg.timeoutFor(c)
	if !set {
		return 0, false
	}
	return to, true
}

var _ provider.LongRunning = (*svcProvider)(nil)

// LocalPaths implements module.LocalPaths: the sockets of the capabilities
// and the token files, which a sandbox must never be able to open (K-5). A
// URL that is not a socket contributes only its token file.
func (m *Module) LocalPaths() []string {
	var out []string
	add := func(p string) {
		if p != "" {
			out = append(out, os.ExpandEnv(p))
		}
	}
	add(m.cfg.TokenFile)
	for i := range m.cfg.Capabilities {
		c := &m.cfg.Capabilities[i]
		add(c.TokenFile)
		if t, err := backendconn.Parse(c.URL); err == nil && t.Unix() {
			add(t.Socket)
		}
	}
	return out
}

var _ module.LocalPaths = (*Module)(nil)

// logger is the identity's logger: its daemon.log in a node, the standard logger otherwise.
func (m *Module) logger() *log.Logger {
	if l := m.lg.Load(); l != nil {
		return l
	}
	return log.Default()
}
