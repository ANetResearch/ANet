package hubpool

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/ANetResearch/ANetCore/relayauth"
)

// hubKey is the canonical form of a hub API URL: lowercase scheme and host, no default port, no
// trailing slash or path. Two spellings of one hub share a key.
func hubKey(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("hubpool: hub URL %q is not http or https", raw)
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("hubpool: hub URL %q has no host, or has user info, a query or a fragment", raw)
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	k := scheme + "://" + host
	if port != "" {
		k += ":" + port
	}
	return k + strings.TrimRight(u.EscapedPath(), "/"), nil
}

// hostOf is the host of a URL as log lines name a hub (never an AID).
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "a hub"
	}
	return u.Host
}

// defaultPushURLs are the push URLs of a hub without a record (a non-roster home hub, or before
// the first roster): the API host with /v4/push, wss for https and ws for http.
func defaultPushURLs(apiKey string) []string {
	u, err := url.Parse(apiKey)
	if err != nil {
		return nil
	}
	scheme := "wss"
	if u.Scheme == "http" {
		scheme = "ws"
	}
	return []string{scheme + "://" + u.Host + strings.TrimRight(u.EscapedPath(), "/") + PushPath}
}

// watchURLOf is the watch endpoint of a push URL: the same authority with /v4/watch (3.4.3).
func watchURLOf(pushURL string) string {
	return strings.TrimSuffix(pushURL, PushPath) + WatchPath
}

// authorityOf is the authority the node signs in a sub frame for the URL it dials (3.1.3): the
// lowercase host, followed by ":port" unless the port is 443. A ws:// URL (a hub under test or on
// a private network behind no TLS) is read with port 80 when none is written, as the hub reads
// its own http URLs.
func authorityOf(pushURL string) (string, error) {
	u, err := url.Parse(pushURL)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(u.Scheme) {
	case "wss":
		return relayauth.Authority(pushURL)
	case "ws":
		port := u.Port()
		if port == "" {
			port = "80"
		}
		host := u.Hostname()
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		return relayauth.Authority("wss://" + host + ":" + port + u.EscapedPath())
	}
	return "", fmt.Errorf("hubpool: push URL %q is not ws or wss", pushURL)
}

// sameAuthorityHost reports whether a push URL lies on the host of the API URL or of the relay
// URL of a roster entry (used to pin a hub's AID for a URL, 3.1.3).
func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}
