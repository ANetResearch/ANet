// netbench is ANet-Network-Bench: it measures candidate peer-to-peer stacks
// for ANet through bench peers (PROTOCOL.md), on the loopback interface or
// in a lab of Linux network namespaces with emulated NATs and lossy links.
//
//	netbench build    [stack...]
//	netbench conform  -stack <name>
//	netbench run      -stacks a,b -scenarios connect,rtt,... [-lab nat] [-out file.json]
//	netbench report   results.json...
//	netbench lab      up|down|status|topologies|flap|blackhole
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ANetResearch/ANet/tools/netbench/internal/bench"
	"github.com/ANetResearch/ANet/tools/netbench/internal/lab"
	"github.com/ANetResearch/ANet/tools/netbench/internal/peer"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	// An interrupted run stops the peers it started (by the PIDs it
	// recorded) before it exits.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		s := <-sigs
		fmt.Fprintf(os.Stderr, "netbench: %v: stopping the peers of this run\n", s)
		peer.StopAll()
		os.Exit(130)
	}()
	var err error
	switch os.Args[1] {
	case "build":
		err = build(os.Args[2:])
	case "conform":
		err = conform(os.Args[2:])
	case "run":
		err = run(os.Args[2:])
	case "report":
		err = report(os.Args[2:])
	case "lab":
		err = labCmd(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "netbench:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  netbench build    [stack...]
  netbench conform  -stack <name>
  netbench run      -stacks a,b [-scenarios ...] [-lab <topology>] [-out file.json]
  netbench report   results.json...
  netbench lab      up|down|status|topologies|flap [d]|blackhole on|off

anet scenarios: push, idle-hub, failover, failover-7h, failover-3hub,
loss-dial, soak, relay-blackhole, p2p-matrix (peers/anet/README.md)`)
	os.Exit(2)
}

// root is the netbench directory (the one holding go.mod).
func root() string {
	if d := os.Getenv("NETBENCH_ROOT"); d != "" {
		return d
	}
	wd, _ := os.Getwd()
	for d := wd; d != "/"; d = filepath.Dir(d) {
		if b, err := os.ReadFile(filepath.Join(d, "go.mod")); err == nil && strings.Contains(string(b), "tools/netbench\n") {
			return d
		}
	}
	return wd
}

func binDir() string {
	if d := os.Getenv("NETBENCH_BIN"); d != "" {
		return d
	}
	return filepath.Join(root(), "bin")
}

func stacksAvailable() []string {
	ents, _ := os.ReadDir(filepath.Join(root(), "peers"))
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

func build(args []string) error {
	stacks := args
	if len(stacks) == 0 {
		stacks = stacksAvailable()
	}
	bin := binDir()
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return err
	}
	for _, s := range stacks {
		dir := filepath.Join(root(), "peers", s)
		var cmd *exec.Cmd
		if s == "tcp" {
			cmd = exec.Command("go", "build", "-o", filepath.Join(bin, "peer-tcp"), "./peers/tcp")
			cmd.Dir = root()
		} else {
			cmd = exec.Command("sh", filepath.Join(dir, "build.sh"))
			cmd.Dir = dir
		}
		cmd.Env = append(os.Environ(), "NETBENCH_BIN="+bin)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		fmt.Fprintf(os.Stderr, "build %s\n", s)
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("build %s: %w", s, err)
		}
	}
	return nil
}

func env(place bench.Place, opts map[string]any) *bench.Env {
	return &bench.Env{BinDir: binDir(), User: os.Getenv("USER"), Log: os.Stderr, Place: place, Opts: opts}
}

func conform(args []string) error {
	fs := flag.NewFlagSet("conform", flag.ExitOnError)
	stack := fs.String("stack", "", "stack to check")
	_ = fs.Parse(args)
	if *stack == "" {
		return errors.New("conform: -stack is required")
	}
	failed := bench.Conform(env(bench.Loopback, nil), *stack)
	if failed > 0 {
		return fmt.Errorf("%s: %d check(s) failed", *stack, failed)
	}
	fmt.Fprintf(os.Stderr, "%s: conforms\n", *stack)
	return nil
}

func ints(s string) ([]int, error) {
	var out []int
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	stacks := fs.String("stacks", "tcp", "comma-separated stacks")
	scen := fs.String("scenarios", strings.Join(bench.Scenarios, ","), "comma-separated scenarios")
	out := fs.String("out", "", "results file (default results/<time>.json)")
	warm := fs.Int("warm", 100, "warm dials")
	cold := fs.Int("cold", 20, "cold pairs")
	rtt := fs.Int("rtt", 200, "round trips")
	sizes := fs.String("sizes", "1MiB,100MiB,1GiB", "throughput sizes")
	neigh := fs.String("neighbors", "16,64,256", "idle scenario neighbour counts")
	idleFor := fs.Duration("idle", 2*time.Minute, "idle window for keep-alive traffic (0 skips it)")
	agents := fs.String("agents", "1,10,100", "agents scenario sizes")
	hops := fs.String("hops", "2,4,8", "multihop chain lengths")
	relayed := fs.String("relayed", "10MiB", "bytes sent in the relay scenario")
	timeout := fs.Duration("timeout", 15*time.Second, "dial timeout")
	wait := fs.Duration("wait", 30*time.Second, "how long to wait for a direct path")
	relayRuns := fs.Int("relay-runs", 5, "fresh endpoint pairs in the relay scenario")
	labTopo := fs.String("lab", "", "run in the namespace lab with this topology (see netbench lab)")
	optsJSON := fs.String("opts", "", "stack options as JSON, passed in every start")
	// The anet scenarios (push, idle-hub, failover, failover-7h,
	// failover-3hub, loss-dial, soak, relay-blackhole, p2p-matrix).
	messages := fs.Int("messages", 50, "push: messages with an immediate reply")
	noReply := fs.Int("late-replies", 5, "push: messages whose reply comes late (0 skips them)")
	noReplyDelay := fs.Duration("late-reply", 10*time.Second, "push: how late that reply comes")
	identities := fs.String("identities", "1,4,16", "idle-hub: identities per node")
	hubIdle := fs.Duration("hub-idle", time.Hour, "idle-hub: counting window")
	idleSettle := fs.Duration("idle-settle", 30*time.Second, "idle-hub: wait after the node is up, before counting")
	outage := fs.Duration("outage", time.Minute, "failover and failover-3hub: how long the home hub stays down")
	longOutage := fs.Duration("long-outage", 7*time.Hour, "failover-7h: how long the home hub stays down")
	probe := fs.Duration("probe", 5*time.Minute, "failover-7h: interval between probes")
	dials := fs.Int("dials", 30, "loss-dial: dials to the known peer")
	soakFor := fs.Duration("soak", 72*time.Hour, "soak: length of the run")
	soakEvery := fs.Duration("soak-every", time.Minute, "soak: interval between messages")
	soakChange := fs.Duration("soak-change", time.Hour, "soak: interval between network changes (lab)")
	pairs := fs.Int("pairs", 5, "p2p-matrix and relay-blackhole: fresh pairs")
	pairMsgs := fs.Int("pair-messages", 5, "p2p-matrix: messages per pair")
	matrixBytes := fs.String("matrix-bytes", "4MiB", "p2p-matrix: one larger message on the first pair (0 for none)")
	tpBytes := fs.String("tp-bytes", "4MiB", "peer-throughput: the payload (the acceptance size is 4MiB)")
	tpRuns := fs.Int("tp-runs", 3, "peer-throughput: calls, each with its own go-iroh baseline")
	retireWait := fs.Duration("retire-wait", 35*time.Second, "relay-blackhole: wait after the direct path, for the relay path's retirement")
	_ = fs.Parse(args)

	o := bench.Options{Warm: *warm, Cold: *cold, RTTCount: *rtt, IdleFor: *idleFor, Timeout: *timeout, Wait: *wait, PortBase: 39200, RelayRuns: *relayRuns,
		Messages: *messages, NoReply: *noReply, NoReplyDelay: *noReplyDelay, HubIdle: *hubIdle, IdleSettle: *idleSettle,
		Outage: *outage, Probe: *probe, Dials: *dials, SoakFor: *soakFor, SoakEvery: *soakEvery, SoakChange: *soakChange,
		Pairs: *pairs, PairMessages: *pairMsgs, RetireWait: *retireWait}
	if *noReply == 0 {
		o.NoReply = -1 // AnetDefaults leaves a negative count alone; the scenario skips them
	}
	var err error
	if o.IdentitySets, err = ints(*identities); err != nil {
		return err
	}
	if o.MatrixBytes, err = bench.ParseSize(*matrixBytes); err != nil {
		return err
	}
	if o.MatrixBytes == 0 {
		o.MatrixBytes = -1
	}
	if o.ThroughputBytes, err = bench.ParseSize(*tpBytes); err != nil {
		return err
	}
	o.ThroughputRuns = *tpRuns
	for _, s := range strings.Split(*sizes, ",") {
		n, err := bench.ParseSize(strings.TrimSpace(s))
		if err != nil {
			return err
		}
		o.Sizes = append(o.Sizes, n)
	}
	if o.Relayed, err = bench.ParseSize(*relayed); err != nil {
		return err
	}
	if o.Neighbors, err = ints(*neigh); err != nil {
		return err
	}
	if o.Agents, err = ints(*agents); err != nil {
		return err
	}
	if o.Hops, err = ints(*hops); err != nil {
		return err
	}
	var opts map[string]any
	if *optsJSON != "" {
		if err := json.Unmarshal([]byte(*optsJSON), &opts); err != nil {
			return fmt.Errorf("-opts: %w", err)
		}
	}
	place := bench.Place(bench.Loopback)
	mode := "loopback"
	var counter func(string, int) (float64, float64, error)
	var lc bench.LabCtl
	var labRate string
	var labCheck *lab.RateCheck
	if *labTopo != "" {
		t, err := lab.Load(*labTopo)
		if err != nil {
			return err
		}
		place = t.Place
		mode = "lab:" + *labTopo
		labRate, labCheck = t.Rate, t.RateCheck
		counter = t.Counters
		lc = t
	}
	e := env(place, opts)
	e.Counter = counter
	e.LabRate = labRate
	if lc != nil {
		e.Lab = lc
	}
	started, loadStart := time.Now().UTC(), loadAvg()
	for _, st := range strings.Split(*stacks, ",") {
		st = strings.TrimSpace(st)
		for _, sc := range strings.Split(*scen, ",") {
			sc = strings.TrimSpace(sc)
			fmt.Fprintf(os.Stderr, "== %s %s\n", st, sc)
			so := o
			if sc == "failover-7h" {
				so.Outage = *longOutage
			}
			so.AnetDefaults()
			if err := e.Run(st, sc, so); err != nil {
				fmt.Fprintf(os.Stderr, "   %s %s: %v\n", st, sc, err)
				e.Fail(st, sc, err)
			}
		}
	}
	if *out == "" {
		_ = os.MkdirAll(filepath.Join(root(), "results"), 0o755)
		*out = filepath.Join(root(), "results", started.Format("20060102-150405")+".json")
	}
	m := meta(started, mode, args)
	if labRate != "" {
		// The shaped rate of every uplink and what the self-check measured.
		m["lab_rate"], m["lab_rate_check"] = labRate, labCheck
	}
	if l := loadAvg(); l >= 0 && loadStart >= 0 {
		// Timing on a busy host is not comparable (campaign-anet.sh starts
		// only below 4): the 1-minute load average at the start and the end.
		m["load"] = []float64{loadStart, l}
	}
	doc := map[string]any{"meta": m, "rows": e.Rows()}
	b, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "results:", *out)
	return nil
}

// loadAvg is the 1-minute load average, or -1 where /proc/loadavg is missing.
func loadAvg() float64 {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return -1
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return -1
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return -1
	}
	return v
}

func meta(started time.Time, mode string, args []string) map[string]any {
	m := map[string]any{
		"started": started.Format(time.RFC3339), "finished": time.Now().UTC().Format(time.RFC3339),
		"mode": mode, "args": args, "go": runtime.Version(), "cpus": runtime.NumCPU(), "os": runtime.GOOS + "/" + runtime.GOARCH,
	}
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		m["kernel"] = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "model name"); ok {
				m["cpu"] = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(v), ":"))
				break
			}
		}
	}
	return m
}

func report(args []string) error {
	if len(args) == 0 {
		return errors.New("report: name one or more results files")
	}
	var rows []bench.Row
	var metas []map[string]any
	for _, f := range args {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var doc struct {
			Meta map[string]any `json:"meta"`
			Rows []bench.Row    `json:"rows"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		rows = append(rows, doc.Rows...)
		metas = append(metas, doc.Meta)
	}
	bench.WriteRST(os.Stdout, rows, metas)
	return nil
}

func labCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("lab: up <topology> [-rate 100mbit] | check [-bytes 16MiB] | down | status | topologies | flap [duration] | blackhole on|off")
	}
	switch args[0] {
	case "up":
		if len(args) < 2 {
			return errors.New("lab up <topology> [-rate 100mbit] [-check-bytes 16MiB]")
		}
		fs := flag.NewFlagSet("lab up", flag.ContinueOnError)
		rate := fs.String("rate", "", "shape every uplink to this rate in each direction (tc rate, e.g. 100mbit) and measure it")
		checkBytes := fs.String("check-bytes", "16MiB", "bytes per transfer of the rate check")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		n, err := bench.ParseSize(*checkBytes)
		if err != nil {
			return err
		}
		return lab.UpWith(args[1], *rate, n, os.Stderr)
	case "check":
		fs := flag.NewFlagSet("lab check", flag.ContinueOnError)
		size := fs.String("bytes", "16MiB", "bytes per transfer")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		n, err := bench.ParseSize(*size)
		if err != nil {
			return err
		}
		t, err := lab.Current()
		if err != nil {
			return err
		}
		c, err := t.CheckRate(n, os.Stderr)
		if err != nil {
			return err
		}
		if err := lab.SaveCheck(c); err != nil {
			return err
		}
		if !c.Pass {
			return errors.New(c.Note)
		}
		fmt.Fprintf(os.Stderr, "rate check passed: %s\n", c.Rate)
		return nil
	case "probe-listen", "probe-connect":
		// The two ends of one rate-check transfer (internal: started by
		// lab up and lab check inside the namespaces).
		if len(args) != 5 {
			return fmt.Errorf("lab %s <addr> send|recv <bytes> <timeout-seconds>", args[0])
		}
		n, err := strconv.ParseInt(args[3], 10, 64)
		if err != nil {
			return err
		}
		secs, err := strconv.Atoi(args[4])
		if err != nil {
			return err
		}
		if args[0] == "probe-listen" {
			return lab.ProbeListen(args[1], args[2], n, time.Duration(secs)*time.Second, os.Stdout)
		}
		return lab.ProbeConnect(args[1], args[2], n, time.Duration(secs)*time.Second, os.Stdout)
	case "down":
		return lab.Down(os.Stderr)
	case "status":
		return lab.Status(os.Stdout)
	case "stun":
		addr := "0.0.0.0:3478"
		if len(args) > 1 {
			addr = args[1]
		}
		return lab.ServeSTUN(addr, os.Stderr)
	case "topologies":
		for _, n := range lab.Names() {
			fmt.Println(n)
		}
		return nil
	case "flap", "blackhole":
		t, err := lab.Current()
		if err != nil {
			return err
		}
		if args[0] == "blackhole" {
			if len(args) < 2 || (args[1] != "on" && args[1] != "off") {
				return errors.New("lab blackhole on|off")
			}
			return t.Blackhole(args[1] == "on")
		}
		d := 10 * time.Second
		if len(args) > 1 {
			if d, err = time.ParseDuration(args[1]); err != nil {
				return err
			}
		}
		return t.Flap("peer", 0, d)
	}
	return fmt.Errorf("lab: unknown command %q", args[0])
}
