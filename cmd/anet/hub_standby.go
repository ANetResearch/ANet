package main

// hub_standby.go: anet hub standby list|add <url>|remove <url>|auto [--json] (connectivity v2
// 3.5.5): config.json standby_hubs, applied at once by the node's hub pool (POST /hub-standby).

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

const hubStandbyUse = "anet hub standby list|add <url>|remove <url>|auto [--json]"

// runHubCommand is `anet hub ...`; standby is its only subcommand.
func runHubCommand(c *client, rest []string) error { return runHubStandby(defaultHubCLI(), c, rest) }

func runHubStandby(h hubCLI, c *client, rest []string) error {
	pos, flags := splitFlags(rest)
	if len(pos) == 0 || pos[0] != "standby" {
		return usageError{hubStandbyUse}
	}
	pos = pos[1:]
	op, url := "list", ""
	if len(pos) > 0 {
		op = pos[0]
	}
	switch op {
	case "list", "auto":
		if len(pos) > 1 {
			return usageError{hubStandbyUse}
		}
	case "add", "remove":
		if len(pos) != 2 {
			return usageError{hubStandbyUse}
		}
		url = strings.TrimSpace(pos[1])
	default:
		return usageError{hubStandbyUse}
	}
	if op != "list" {
		// Registrations and leaves take a while on a slow link.
		c.timeout = max(c.timeout, 150*time.Second)
	}
	b, code, err := c.fetch("/hub-standby", map[string]any{"op": op, "url": url})
	if err != nil {
		return diagnoseNoDaemon(c.base, c.dataDir, err)
	}
	if code != 200 {
		return h.refusedBy(code, b)
	}
	var out standbyAnswer
	if err := json.Unmarshal(b, &out); err != nil {
		return fmt.Errorf("the daemon's answer does not read: %v", err)
	}
	if flags["json"] == "true" {
		var v any
		_ = json.Unmarshal(b, &v)
		enc := json.NewEncoder(h.stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	printStandby(h.stdout, out)
	for _, ch := range out.Changes {
		if ch.Error != "" {
			return errExit1
		}
	}
	return nil
}

// standbyAnswer is the answer of POST /hub-standby as this command reads it.
type standbyAnswer struct {
	StandbyHubs any  `json:"standby_hubs"`
	Pool        bool `json:"pool"`
	Standbys    []struct {
		URL        string `json:"url"`
		State      string `json:"state"`
		Registered bool   `json:"registered"`
	} `json:"standbys"`
	Changes []struct {
		URL     string `json:"url"`
		Action  string `json:"action"`
		Pending uint64 `json:"pending"`
		Error   string `json:"error"`
	} `json:"changes"`
}

// printStandby is the human form: one line per fact.
func printStandby(w io.Writer, out standbyAnswer) {
	switch v := out.StandbyHubs.(type) {
	case string:
		fmt.Fprintf(w, "standby_hubs  %s (one standby, chosen from the roster)\n", v)
	case []any:
		if len(v) == 0 {
			fmt.Fprintln(w, "standby_hubs  [] (no standby hub)")
		} else {
			urls := make([]string, 0, len(v))
			for _, u := range v {
				urls = append(urls, fmt.Sprint(u))
			}
			fmt.Fprintf(w, "standby_hubs  %s\n", strings.Join(urls, ", "))
		}
	}
	for _, ch := range out.Changes {
		switch {
		case ch.Error != "" && ch.Action == "left":
			fmt.Fprintf(w, "not left      %s: %s\n", ch.URL, printable(ch.Error, 300))
		case ch.Error != "":
			fmt.Fprintf(w, "not registered %s: %s\n", ch.URL, printable(ch.Error, 300))
		case ch.Action == "left" && ch.Pending > 0:
			fmt.Fprintf(w, "left          %s (%d deferred rows were deleted with the mailbox)\n", ch.URL, ch.Pending)
		case ch.Action == "left":
			fmt.Fprintf(w, "left          %s\n", ch.URL)
		default:
			fmt.Fprintf(w, "registered    %s\n", ch.URL)
		}
	}
	if !out.Pool {
		fmt.Fprintln(w, "standbys      this identity is not attached to a hub pool; the setting applies at its next start")
		return
	}
	if len(out.Standbys) == 0 {
		fmt.Fprintln(w, "standbys      none")
	}
	for _, s := range out.Standbys {
		reg := "registered"
		if !s.Registered {
			reg = "not registered yet"
		}
		fmt.Fprintf(w, "standby       %s  %s  %s\n", s.URL, s.State, reg)
	}
}
