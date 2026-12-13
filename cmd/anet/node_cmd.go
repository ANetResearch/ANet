package main

// node_cmd.go: the node process (connectivity v2, 3.5): `anet daemon` runs it, `anet up` starts it
// (through the service manager for an anet home, detached for a standalone data directory) and
// asks it to start an identity, `anet stop` asks it to stop one, and `anet node` shows it.
//
// The identities keep their own control APIs: every command that drives an identity, and ANet
// Inbox and ANet Local, work as before (config.json control_addr, control_token.txt, /status).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ANetResearch/ANet/internal/daemon"
	"github.com/ANetResearch/ANet/internal/hubpool"
	"github.com/ANetResearch/ANet/internal/node"
)

// nodeStartWait bounds the wait for a node that anet up started to answer.
const nodeStartWait = 20 * time.Second

// nodeEndWait bounds the wait for a node that ends (anet stop of its last identity, stop --all).
const nodeEndWait = 45 * time.Second

// extractNodeHome takes the hidden global flag --node-home <dir> in the first position (a node
// started by a Windows scheduled task, which cannot set environment variables) and sets ANET_HOME
// from it. Elsewhere on the command line the words are left to the command.
// peerOptions adds the node's peer stack to its options; module_p2p.go sets it in a build with
// peer-to-peer, and a build with the tag no_p2p keeps this one, which adds nothing.
var peerOptions = func(node.Layout, *node.Options) {}

func extractNodeHome(args []string) []string {
	if len(args) >= 2 && args[0] == node.NodeHomeFlag {
		_ = os.Setenv("ANET_HOME", args[1])
		_ = os.Unsetenv("ANET_DATA_DIR")
		_ = os.Unsetenv("ANET_ID")
		return args[2:]
	}
	return args
}

// runNodeDaemon is `anet daemon [--all]`: the node in the foreground, hosting the selected identity
// (and with --all every enabled one). A service manager runs it with --supervised=<kind>.
func runNodeDaemon(layout daemon.Layout, rest []string) int {
	_, flags := splitFlags(rest)
	if flags["restart-on-failure"] == "true" {
		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintln(os.Stderr, "daemon:", err)
			return 1
		}
		var args []string
		for _, a := range os.Args[1:] {
			if a != node.RestartingFlag {
				args = append(args, a)
			}
		}
		return node.RunRestarting(exe, args, log.Printf)
	}
	nl, name := node.ForDataDir(layout.Root)
	if err := refuseConfig(layout); err != nil {
		return node.ExitConfig
	}
	if _, _, err := node.LoadConfig(nl); err != nil {
		printNodeRefusal(err)
		return node.ExitConfig
	}
	// The selected identity is created on its first run, as anet daemon always did; the node
	// itself only starts identities that exist.
	if _, _, err := daemon.EnsureLayoutInit(layout); err != nil {
		fmt.Fprintln(os.Stderr, "daemon: init identity:", err)
		return 1
	}
	if lf, err := node.ProcessLog(nl); err == nil {
		log.SetOutput(lf)
		defer lf.Close()
	}
	sup := flags["supervised"]
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	opts := node.Options{
		Layout: nl, Requested: []string{name}, All: flags["all"] == "true", Supervisor: sup,
		// The hub pool (connectivity v2 3.3): push connections to the identities' mailbox hubs,
		// the roster under the compiled federation keys, standby mailboxes.
		Hubs: hubpool.New(hubpool.Options{}),
		// The banner (AID, control address) is for a terminal: under a service manager it would
		// go to the journal (security review F-9).
		Ready: func(n *node.Node) {
			if sup == "" {
				nodeBanner(n, name, true)
			}
		},
	}
	peerOptions(nl, &opts)
	code, err := node.Run(ctx, opts)
	if errors.Is(err, node.ErrRunning) {
		fmt.Fprintf(os.Stderr, "A node is already running for %s; start an identity in it with `anet up%s`.\n", nl.Root, stopHint(name))
		return 1
	}
	if err != nil {
		printNodeRefusal(err)
	}
	// launchd cannot be told that a configuration refusal is final: it would start the node
	// again every 10 s. Under launchd that end is reported as a normal one.
	if code == node.ExitConfig && sup == node.SupervisorLaunchd {
		code = 0
	}
	return code
}

// nodeBanner prints what `anet daemon` printed before the node: the selected identity's AID,
// control address and hub, or why it did not start.
func nodeBanner(n *node.Node, name string, foreground bool) {
	for _, id := range n.Status().Identities {
		if id.Name != name {
			continue
		}
		if id.State != node.StateRunning {
			fmt.Fprintf(os.Stderr, "daemon: %s did not start: %s\n", name, id.Reason)
			return
		}
		cfg, _ := daemon.LoadConfig(daemon.Layout{Root: id.DataDir})
		hub := cfg.HubURL
		if hub == "" {
			hub = "(not registered — run `anet hub-register <url>`)"
		}
		fmt.Printf("anet %s — aid=%s\n", daemon.Version, id.AID)
		fmt.Printf("  control %s · hub %s\n", cfg.ControlAddr, hub)
		fmt.Printf("  node %s (control %s)\n", n.Status().Home, n.ControlAddr())
		if foreground {
			fmt.Println("  running in the foreground — press Ctrl+C to stop.")
			fmt.Println("  tip: for a resident node that survives this shell, use `anet daemon --detach` (alias `anet up`)")
			fmt.Println("       instead of `&`; then use `anet hub-register` / `anet console` / `anet status` from anywhere.")
		}
	}
}

func printNodeRefusal(err error) {
	var cr *node.ConfigRefusal
	if errors.As(err, &cr) {
		for _, s := range cr.Sentences {
			fmt.Fprintln(os.Stderr, s)
		}
		return
	}
	fmt.Fprintln(os.Stderr, "daemon:", err)
}

// startDaemonDetached makes the identity of layout run: it starts the node when none runs for its
// home (which also migrates a 0.3.x installation, 3.5.6), then asks the node to start the identity
// and returns once the identity's control API answers. It writes nothing on stdout (`anet mcp`
// starts the node with it). wait bounds the wait for a node it started; dir is the node's working
// directory ("" for this process's).
func startDaemonDetached(layout daemon.Layout, wait time.Duration, dir string) error {
	nl, name := node.ForDataDir(layout.Root)
	if node.Running(nl) && localDaemonUp(layout) {
		return nil
	}
	// The node would refuse the same config.json; say why here, not after the wait.
	if err := refuseConfig(layout); err != nil {
		return err
	}
	if _, _, err := node.LoadConfig(nl); err != nil {
		printNodeRefusal(err)
		return errQuiet
	}
	// anet up <name> and anet id new <name> create the identity on first use, as before 0.4.0.
	if _, _, err := daemon.EnsureLayoutInit(layout); err != nil {
		return fmt.Errorf("init identity: %w", err)
	}
	c, err := ensureNode(nl, name, wait, dir)
	if err != nil {
		return err
	}
	if _, err := c.Start(name); err != nil {
		var ae *node.APIError
		if errors.As(err, &ae) && len(ae.Sentences) > 0 {
			for _, s := range ae.Sentences {
				fmt.Fprintln(os.Stderr, s)
			}
			return errQuiet
		}
		return fmt.Errorf("start %s: %w", name, err)
	}
	reportA2APortConflict(layout)
	return nil
}

// ensureNode returns a client of the running node of nl, starting the node when none runs: through
// the home's service manager when it can be used, else as a detached process.
func ensureNode(nl node.Layout, name string, wait time.Duration, dir string) (*node.Client, error) {
	// A running node answers; one that is ending (anet stop of its last identity a moment ago)
	// releases its lock, and a new one is started.
	deadline := time.Now().Add(wait)
	for node.Running(nl) {
		if c, err := node.Dial(nl, 15*time.Second); err == nil {
			if _, err := c.Status(); err == nil {
				return c, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the node of %s holds its lock but does not answer (see anet logs); stop it with anet stop --all", nl.Root)
		}
		time.Sleep(200 * time.Millisecond)
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate anet binary: %w", err)
	}
	if dir == "" {
		dir, _ = os.Getwd()
	}
	if sm := node.SelectServiceManager(nl); sm != nil {
		if ok, why := sm.Usable(); ok {
			spec := node.ServiceSpec{Name: node.ServiceName(nl.Root, accountHome()), Home: nl.Root, Exe: exe,
				Args: node.NodeArgs(name, sm.Kind()), WorkDir: nl.Root, Env: os.Environ()}
			if err := sm.Start(spec); err != nil {
				fmt.Fprintf(os.Stderr, "note: the node could not be started by %s (%v); starting it without a service manager\n", sm.Kind(), err)
			} else {
				return node.WaitAnswering(nl, wait, nil)
			}
		} else {
			fmt.Fprintf(os.Stderr, "note: %s cannot run the node (%s); it is started without a service manager, so nothing restarts it after a fatal error (anet doctor)\n", sm.Kind(), why)
		}
	}
	return spawnNode(nl, name, exe, wait, dir)
}

// spawnNode starts the node as a detached process (its own session) and waits for it to answer.
func spawnNode(nl node.Layout, name, exe string, wait time.Duration, dir string) (*node.Client, error) {
	if err := os.MkdirAll(nl.Root, 0o700); err != nil {
		return nil, err
	}
	logf, err := node.ProcessLog(nl)
	if err != nil {
		return nil, fmt.Errorf("open the node's log: %w", err)
	}
	defer logf.Close()
	args := []string{"daemon"}
	env := append([]string(nil), os.Environ()...)
	if nl.Standalone {
		env = append(env, "ANET_DATA_DIR="+nl.Root)
	} else {
		args = []string{"--id", name, "daemon", "--all"}
		env = append(withoutEnv(env, "ANET_DATA_DIR", "ANET_ID"), "ANET_HOME="+nl.Root)
	}
	c := exec.Command(exe, args...)
	c.Env = env
	c.Dir = dir
	c.Stdin = nil
	c.Stdout = logf
	c.Stderr = logf
	c.SysProcAttr = detachSysProcAttr()
	c, err = startDetached(c)
	if err != nil {
		return nil, fmt.Errorf("start the node: %w", err)
	}
	died := make(chan error, 1)
	go func() { died <- c.Wait() }()
	cl, err := node.WaitAnswering(nl, wait, died)
	if err != nil {
		if reason := lastLogLines(nl.LogPath(), 4); reason != "" {
			return nil, fmt.Errorf("the node did not start: %v\n%s\n(full log: %s)", err, reason, nl.LogPath())
		}
		return nil, fmt.Errorf("the node did not start: %w", err)
	}
	return cl, nil
}

// withoutEnv drops the named variables from env.
func withoutEnv(env []string, names ...string) []string {
	out := env[:0:0]
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, n := range names {
			drop = drop || k == n
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}

// stopViaNode stops the identity of layout in its node. ok=false when no node runs for it (the
// caller then tries a daemon of an earlier anet).
func stopViaNode(layout daemon.Layout) (ok bool, err error) {
	nl, name := node.ForDataDir(layout.Root)
	c, err := node.Dial(nl, 60*time.Second)
	if err != nil {
		return false, nil
	}
	_, exiting, err := c.Stop(name)
	if err != nil {
		return true, err
	}
	label := ""
	if name != "default" {
		label = " [" + name + "]"
	}
	if exiting {
		// The node ends with its last identity; wait so that a following anet up starts afresh.
		node.WaitEnded(nl, nodeEndWait)
	}
	fmt.Printf("anet daemon stopping%s (data dir %s preserved). Restart with `anet up%s`.\n", label, layout.Root, stopHint(name))
	return true, nil
}

// stopNode is `anet stop --all` for a running node: every identity, then the node.
func stopNode(nl node.Layout) (ok bool, err error) {
	c, err := node.Dial(nl, 60*time.Second)
	if err != nil {
		return false, nil
	}
	if err := c.Shutdown(); err != nil {
		return true, err
	}
	if !node.WaitEnded(nl, nodeEndWait) {
		return true, fmt.Errorf("the node of %s did not end within %s", nl.Root, nodeEndWait)
	}
	fmt.Printf("anet node stopped (%s).\n", nl.Root)
	return true, nil
}

// runNodeCommand is `anet node status|hubs [--refresh]|peer [--json]|rotate-peer-key`.
func runNodeCommand(layout daemon.Layout, rest []string) error {
	const use = "anet node status|hubs [--refresh]|peer [--json]|rotate-peer-key"
	pos, flags := splitFlags(rest)
	if len(pos) != 1 {
		return usageError{use}
	}
	nl, _ := node.ForDataDir(layout.Root)
	c, err := node.Dial(nl, 60*time.Second)
	if err != nil {
		return fmt.Errorf("no node is running for %s; start it with `anet up`", nl.Root)
	}
	var out map[string]any
	switch pos[0] {
	case "status":
		err = c.Do("/node/status", nil, &out)
	case "hubs":
		err = c.Do("/node/hubs", map[string]bool{"refresh": flags["refresh"] == "true"}, &out)
	case "peer":
		err = c.Do("/node/peer", nil, &out)
	case "rotate-peer-key":
		err = c.Do("/node/peer/rotate", nil, &out)
	default:
		return usageError{use}
	}
	if err != nil {
		return err
	}
	if flags["json"] == "true" {
		enc := json.NewEncoder(outW())
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	printNodeText(outW(), pos[0], out)
	return nil
}

// printNodeText is the human form of the node routes: one line per fact.
func printNodeText(w io.Writer, what string, out map[string]any) {
	switch what {
	case "status":
		fmt.Fprintf(w, "node      anet %v, pid %v, %v\n", out["version"], out["pid"], out["home"])
		if s, _ := out["supervisor"].(string); s != "" {
			fmt.Fprintf(w, "service   %s\n", s)
		} else {
			fmt.Fprintln(w, "service   none (not restarted after a fatal error; see anet doctor)")
		}
		ids, _ := out["identities"].([]any)
		for _, x := range ids {
			m, _ := x.(map[string]any)
			line := fmt.Sprintf("identity  %v  %v", m["name"], m["state"])
			if a, _ := m["control_addr"].(string); a != "" {
				line += "  control " + a
			}
			if r, _ := m["reason"].(string); r != "" {
				line += "  (" + printable(r, 300) + ")"
			}
			fmt.Fprintln(w, line)
		}
		if p, ok := out["peer"].(map[string]any); ok {
			fmt.Fprintf(w, "peer      %v", p["state"])
			if e, _ := p["endpoint_id"].(string); e != "" {
				fmt.Fprintf(w, "  endpoint %s", e)
			}
			fmt.Fprintln(w)
		}
	case "hubs":
		pool, _ := out["pool"].(map[string]any)
		if a, _ := pool["available"].(bool); !a {
			fmt.Fprintln(w, "hubs      each identity polls its home hub itself (no hub pool in this build)")
		}
		hubs, _ := pool["hubs"].([]any)
		if a, _ := pool["available"].(bool); a {
			if r, ok := pool["roster"].(map[string]any); ok {
				fmt.Fprintf(w, "roster    seq %v, %v hubs, valid %v\n", r["seq"], r["hubs"], r["valid"])
			} else {
				fmt.Fprintln(w, "roster    none held")
			}
			if len(hubs) == 0 {
				fmt.Fprintln(w, "hubs      no hub connection (no running identity has a hub)")
			}
		}
		for _, x := range hubs {
			m, _ := x.(map[string]any)
			fmt.Fprintf(w, "hub       %v  %v  %v\n", m["url"], m["state"], m["transport"])
		}
		if e, _ := out["refresh_error"].(string); e != "" {
			fmt.Fprintf(w, "refresh   %s\n", printable(e, 300))
		}
	case "rotate-peer-key":
		fmt.Fprintf(w, "endpoint  %v\n", out["endpoint_id"])
		fmt.Fprintln(w, "The peer key was replaced and the endpoint restarted. Contacts that hold this node's direct-delivery credential receive the new one now; the old endpoint is withdrawn at the relays.")
	case "peer":
		p, _ := out["peer"].(map[string]any)
		fmt.Fprintf(w, "peer      enabled %v, %v\n", p["enabled"], p["state"])
		if e, _ := p["endpoint_id"].(string); e != "" {
			fmt.Fprintf(w, "endpoint  %s\n", e)
		}
		if r, _ := p["relay"].(string); r != "" {
			fmt.Fprintf(w, "relay     %s\n", r)
		}
		if ds, _ := p["direct"].([]any); len(ds) > 0 {
			parts := make([]string, 0, len(ds))
			for _, d := range ds {
				parts = append(parts, fmt.Sprint(d))
			}
			fmt.Fprintf(w, "direct    %s\n", strings.Join(parts, " "))
		}
		fmt.Fprintf(w, "conns     %v\n", p["connections"])
		if tk, _ := p["tokens"].(map[string]any); tk != nil {
			fmt.Fprintf(w, "tokens    issued %v, redeemed %v, refused %v\n",
				num(tk["peer-token-issued"]), num(tk["peer-token-redeemed"]), num(tk["peer-token-refused"]))
		}
	}
}

// upAll is `anet up --all`: the node of the selected home with every enabled identity
// (node.json identities), each with the summary anet up prints.
func upAll(sel daemon.Layout) error {
	nl, name := node.ForDataDir(sel.Root)
	cfg, _, err := node.LoadConfig(nl)
	if err != nil {
		printNodeRefusal(err)
		return errQuiet
	}
	var names []string
	for _, c := range nl.Candidates() {
		if cfg.Identities.Includes(c.Name) && (daemon.Layout{Root: c.Dir}).Initialized() {
			names = append(names, c.Name)
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("no identities yet — create one with `anet id new <name>`")
	}
	if _, err := ensureNode(nl, name, nodeStartWait, ""); err != nil {
		return err
	}
	for _, n := range names {
		fmt.Printf("── %s ──\n", n)
		if err := runDaemonDetached(daemon.Layout{Root: nl.IdentityDir(n)}); err != nil {
			fmt.Fprintf(os.Stderr, "  %s: %v\n", n, err)
		}
	}
	return nil
}

// num prints a JSON number member, 0 when absent.
func num(v any) any {
	if v == nil {
		return 0
	}
	return v
}
