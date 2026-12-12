package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// The addr strings this peer returns from start. They are opaque to the
// driver (PROTOCOL.md): base64url of a small JSON object behind a prefix that
// names the kind and its version.
const (
	hubPrefix  = "anet-hub1:"
	peerPrefix = "anet1:"
)

// hubAddr is a relay's addr: the hub's base URL as the lab reaches it (the
// counting front of the relay role) and the hub's AID.
type hubAddr struct {
	URL string `json:"url"`
	AID string `json:"aid"`
}

// peerAddr is a peer's addr: the AID of its first identity, the AIDs of all
// its identities, and its home hub.
type peerAddr struct {
	AID    string   `json:"aid"`
	IDs    []string `json:"ids,omitempty"`
	Hub    string   `json:"hub"`
	HubAID string   `json:"hub_aid"`
}

var aidRe = regexp.MustCompile(`^[a-z0-9]{8,256}$`)

func validAID(s string) bool { return aidRe.MatchString(s) }

func validHubURL(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("not a hub base URL: %q", s)
	}
	return nil
}

func encodeToken(prefix string, v any) string {
	b, _ := json.Marshal(v)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

func decodeToken(prefix, s string, v any) error {
	rest, ok := strings.CutPrefix(s, prefix)
	if !ok {
		return fmt.Errorf("not an addr of this kind (want prefix %q)", prefix)
	}
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil {
		return fmt.Errorf("addr: %w", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("addr: %w", err)
	}
	return nil
}

func encodeHub(h hubAddr) string { return encodeToken(hubPrefix, h) }

func decodeHub(s string) (hubAddr, error) {
	var h hubAddr
	if err := decodeToken(hubPrefix, s, &h); err != nil {
		return h, err
	}
	if err := validHubURL(h.URL); err != nil {
		return h, err
	}
	if !validAID(h.AID) {
		return h, errors.New("addr: the hub AID is not valid")
	}
	return h, nil
}

func encodePeer(p peerAddr) string { return encodeToken(peerPrefix, p) }

func decodePeer(s string) (peerAddr, error) {
	var p peerAddr
	if err := decodeToken(peerPrefix, s, &p); err != nil {
		return p, err
	}
	if !validAID(p.AID) {
		return p, errors.New("addr: the AID is not valid")
	}
	for _, id := range p.IDs {
		if !validAID(id) {
			return p, errors.New("addr: an identity AID is not valid")
		}
	}
	if err := validHubURL(p.Hub); err != nil {
		return p, err
	}
	if !validAID(p.HubAID) {
		return p, errors.New("addr: the hub AID is not valid")
	}
	return p, nil
}

func netListen(network, addr string) (net.Listener, error) { return net.Listen(network, addr) }

func joinHostPort(ip string, port int) string { return net.JoinHostPort(ip, strconv.Itoa(port)) }

func splitHostPort(s string) (string, int, error) {
	h, p, err := net.SplitHostPort(s)
	if err != nil {
		return "", 0, err
	}
	n, err := strconv.Atoi(p)
	return h, n, err
}

// advertised is the address to put into a URL for a listener bound to ip:
// a wildcard address is reached through the loopback interface.
func advertised(ip string) string {
	switch ip {
	case "", "0.0.0.0":
		return "127.0.0.1"
	case "::":
		return "::1"
	}
	return ip
}
