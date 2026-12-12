package node

// config.go is node.json (connectivity v2, 3.5.3): the node's configuration. Unknown keys refuse
// the node's start with one sentence each (the UX-D3 rule of config.json). The node writes two
// values back: the control address it actually bound (clients take the address only from this
// file, SR-24) and the peer port it chose at its first start.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"sort"
	"strings"

	"crypto/rand"

	"github.com/ANetResearch/ANet/internal/anethome"
	"github.com/ANetResearch/ANet/internal/loopguard"
)

// Format is the node.json format string.
const Format = "anet-node/1"

// DefaultControlAddr is the node control API's default: the port below the identities' 39811 base
// (internal/daemon identities.go). When it is taken the node binds the next free port below it.
const DefaultControlAddr = "127.0.0.1:39810"

// controlPortFloor is the lowest port the node scans down to when the configured one is taken.
const controlPortFloor = 39710

// DefaultRelayMaxEnvelope is peer.relay_max_envelope's default (8 MiB, 4.4.3).
const DefaultRelayMaxEnvelope = 8 << 20

// maxEnvelope is the largest envelope a hub accepts (96 MiB); relay_max_envelope above it means
// nothing.
const maxEnvelope = 96 << 20

// Config is node.json.
type Config struct {
	Format      string     `json:"format"`
	ControlAddr string     `json:"control_addr"`
	Identities  Identities `json:"identities"`
	Hubs        HubsConfig `json:"hubs"`
	Push        PushConfig `json:"push"`
	Peer        PeerConfig `json:"peer"`
}

// HubsConfig is node.json hubs (3.3.2).
type HubsConfig struct {
	Prefer  []string `json:"prefer"`
	Exclude []string `json:"exclude"`
}

// PushConfig is node.json push.
type PushConfig struct {
	Enabled bool `json:"enabled"`
}

// PeerConfig is node.json peer.
type PeerConfig struct {
	Enabled          bool   `json:"enabled"`
	Port             uint16 `json:"port"`
	IPv6             bool   `json:"ipv6"`
	LAN              bool   `json:"lan"`
	PortMap          bool   `json:"portmap"`
	RelayMaxEnvelope uint64 `json:"relay_max_envelope"`
	PeerRelay        bool   `json:"peer_relay"`
}

// Identities is node.json identities: "all", or the names of the identities the node hosts when
// it starts; others start only on `anet up <name>`.
type Identities struct {
	All   bool
	Names []string
}

// MarshalJSON writes "all" or the list.
func (s Identities) MarshalJSON() ([]byte, error) {
	if s.All {
		return []byte(`"all"`), nil
	}
	if s.Names == nil {
		return []byte("[]"), nil
	}
	return json.Marshal(s.Names)
}

// UnmarshalJSON reads "all" or a list of identity names.
func (s *Identities) UnmarshalJSON(b []byte) error {
	var str string
	if json.Unmarshal(b, &str) == nil {
		if str != "all" {
			return fmt.Errorf(`"identities" is %q; it is "all" or a list of identity names`, str)
		}
		*s = Identities{All: true}
		return nil
	}
	var names []string
	if err := json.Unmarshal(b, &names); err != nil {
		return errors.New(`"identities" is neither "all" nor a list of identity names`)
	}
	*s = Identities{Names: names}
	return nil
}

// Includes reports whether the identity name is enabled.
func (s Identities) Includes(name string) bool {
	if s.All {
		return true
	}
	for _, n := range s.Names {
		if n == name {
			return true
		}
	}
	return false
}

// DefaultConfig is node.json as the node writes it at its first start.
func DefaultConfig() Config {
	return Config{
		Format:      Format,
		ControlAddr: DefaultControlAddr,
		Identities:  Identities{All: true},
		Hubs:        HubsConfig{Prefer: []string{}, Exclude: []string{}},
		Push:        PushConfig{Enabled: true},
		Peer: PeerConfig{
			Enabled:          true, // D10
			IPv6:             true,
			RelayMaxEnvelope: DefaultRelayMaxEnvelope,
		},
	}
}

// knownKeys is the closed key space of node.json, per object.
var knownKeys = map[string][]string{
	"":     {"format", "control_addr", "identities", "hubs", "push", "peer"},
	"hubs": {"prefer", "exclude"},
	"push": {"enabled"},
	"peer": {"enabled", "port", "ipv6", "lan", "portmap", "relay_max_envelope", "peer_relay"},
}

// ConfigRefusal is a node.json the node does not start with: one sentence per problem.
type ConfigRefusal struct {
	Path      string
	Sentences []string
}

func (r *ConfigRefusal) Error() string {
	return r.Path + ": " + strings.Join(r.Sentences, " ")
}

// LoadConfig reads node.json. A missing file is the default configuration (ok=false); a file that
// does not parse, has an unknown key or an invalid value is a *ConfigRefusal.
func LoadConfig(l Layout) (cfg Config, ok bool, err error) {
	b, err := os.ReadFile(l.ConfigPath())
	if errors.Is(err, os.ErrNotExist) {
		return DefaultConfig(), false, nil
	}
	if err != nil {
		return Config{}, false, err
	}
	cfg, err = ParseConfig(l.ConfigPath(), b)
	return cfg, err == nil, err
}

// ParseConfig decodes and checks node.json bytes. path names the file in the refusal.
func ParseConfig(path string, b []byte) (Config, error) {
	refuse := func(s ...string) error { return &ConfigRefusal{Path: path, Sentences: s} }
	doc, err := parseOrdered(b)
	if err != nil || doc.obj == nil {
		return Config{}, refuse("node.json is not a JSON object; correct it or remove it to start with the defaults.")
	}
	var sentences []string
	unknown := func(obj *oValue, section string) {
		if obj == nil || obj.obj == nil {
			return
		}
		allowed := map[string]bool{}
		for _, k := range knownKeys[section] {
			allowed[k] = true
		}
		for _, m := range obj.obj {
			if !allowed[m.key] {
				name := m.key
				if section != "" {
					name = section + "." + m.key
				}
				sentences = append(sentences, fmt.Sprintf("node.json has the key %q, which is not a node setting; remove it.", name))
			}
		}
	}
	unknown(doc, "")
	for _, sec := range []string{"hubs", "push", "peer"} {
		v := doc.get(sec)
		if v != nil && v.obj == nil {
			sentences = append(sentences, fmt.Sprintf("node.json %q is not an object.", sec))
			continue
		}
		unknown(v, sec)
	}
	if len(sentences) > 0 {
		return Config{}, refuse(sentences...)
	}
	cfg := DefaultConfig()
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, refuse(fmt.Sprintf("node.json has a value of the wrong type (%s).", jsonErrorText(err)))
	}
	if s := cfg.check(); len(s) > 0 {
		return Config{}, refuse(s...)
	}
	return cfg, nil
}

func jsonErrorText(err error) string {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		return fmt.Sprintf("%q must be %s", te.Field, te.Type)
	}
	return err.Error()
}

// check validates the values; one sentence per problem.
func (c Config) check() []string {
	var s []string
	if c.Format != Format {
		s = append(s, fmt.Sprintf("node.json \"format\" is %q; this anet reads %q.", c.Format, Format))
	}
	if err := loopguard.CheckLoopbackAddr(c.ControlAddr); err != nil {
		s = append(s, fmt.Sprintf("node.json \"control_addr\" %q is not a loopback address with a port; the node control API listens only on 127.0.0.1, localhost or [::1].", c.ControlAddr))
	}
	if !c.Identities.All {
		seen := map[string]bool{}
		for _, n := range c.Identities.Names {
			if !anethome.ValidName(n) {
				s = append(s, fmt.Sprintf("node.json \"identities\" names %q, which is not an identity name.", printable(n)))
			} else if seen[n] {
				s = append(s, fmt.Sprintf("node.json \"identities\" names %q twice.", n))
			}
			seen[n] = true
		}
	}
	for _, list := range []struct {
		key  string
		urls []string
	}{{"hubs.prefer", c.Hubs.Prefer}, {"hubs.exclude", c.Hubs.Exclude}} {
		for _, u := range list.urls {
			if !hubAPIURL(u) {
				s = append(s, fmt.Sprintf("node.json %q holds %q, which is not a hub API URL (https://host, no path).", list.key, printable(u)))
			}
		}
	}
	if c.Peer.RelayMaxEnvelope == 0 || c.Peer.RelayMaxEnvelope > maxEnvelope {
		s = append(s, fmt.Sprintf("node.json \"peer.relay_max_envelope\" is %d; it is between 1 and %d bytes.", c.Peer.RelayMaxEnvelope, maxEnvelope))
	}
	return s
}

// hubAPIURL reports an https:// URL with a host, no user info, no query and at most "/" as path.
func hubAPIURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.RawQuery == "" &&
		u.Fragment == "" && (u.Path == "" || u.Path == "/")
}

func printable(s string) string {
	if len(s) > 64 {
		s = s[:64]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, s)
}

// writeConfigDefault writes node.json with the defaults when it does not exist.
func writeConfigDefault(l Layout) error {
	if _, err := os.Stat(l.ConfigPath()); err == nil {
		return nil
	}
	b, err := json.MarshalIndent(DefaultConfig(), "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(l.ConfigPath(), append(b, '\n'))
}

// writeBack sets members of node.json in place (the order and every other member unchanged):
// control_addr, and peer.port when port is not 0.
func writeBack(l Layout, controlAddr string, port uint16) error {
	b, err := os.ReadFile(l.ConfigPath())
	if err != nil {
		return err
	}
	doc, err := parseOrdered(b)
	if err != nil || doc.obj == nil {
		return fmt.Errorf("node.json: cannot write back: %v", err)
	}
	if err := doc.set("control_addr", controlAddr); err != nil {
		return err
	}
	if port != 0 {
		peer := doc.get("peer")
		if peer == nil {
			peer = &oValue{obj: []oMember{}}
			doc.obj = append(doc.obj, oMember{key: "peer", val: peer})
		}
		if err := peer.set("port", port); err != nil {
			return err
		}
	}
	out, err := doc.encode()
	if err != nil {
		return err
	}
	return writePrivate(l.ConfigPath(), out)
}

// randomPeerPort picks the UDP port of the peer endpoint at the first start (3.5.3 peer.port):
// a random port in the dynamic range 49152-65535.
func randomPeerPort() uint16 {
	n, err := rand.Int(rand.Reader, big.NewInt(65535-49152+1))
	if err != nil {
		return 49152
	}
	return uint16(49152 + n.Int64())
}

// sortedNames returns the names of the map in order.
func sortedNames[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
