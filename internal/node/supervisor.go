package node

// supervisor.go: the service manager the node of an anet home runs under (connectivity v2, 3.5.1,
// SR-14): a Go fatal error (concurrent map write, stack exhaustion, out of memory) ends the whole
// process and recover cannot stop it, so the node runs under a service manager that starts it
// again after any exit status but 0 (an operator's anet stop, or no identity left) and ExitConfig
// (a configuration a restart cannot change). anet up starts the node through it and anet doctor
// reports it.
//
//   - Linux: a transient systemd user service (systemd-run --user), Restart=on-failure,
//     RestartPreventExitStatus=78, nothing left installed after the node ends. systemd keeps the
//     values of the variables it is given in the transient unit file (under
//     /run/user/<uid>/systemd/transient) and shows them in systemctl --user show, so only the
//     fixed list serviceEnvKeep is given (security review F-1), plus the names an operator
//     lists in ANET_SERVICE_ENV.
//   - macOS: a launchd agent, KeepAlive {SuccessfulExit = false} with ThrottleInterval 10 s
//     (second review N-12 item 1: a plain KeepAlive would restart the node after anet stop). The
//     property list lives in the node directory and is loaded for the login session only.
//   - Windows: a scheduled task running the node through a restarting parent (RunRestarting),
//     which starts it again after a non-zero status (not 78), at most once per 10 s; the task's
//     own RestartOnFailure covers the parent.
//
// A standalone node (ANET_DATA_DIR naming a raw directory: tests and scripts) is never put under a
// service manager (N-12 item 2). ANET_SUPERVISOR=none turns it off; ANET_SUPERVISOR=systemd,
// launchd or schtasks selects one.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf16"
)

// Service manager kinds.
const (
	SupervisorSystemd  = "systemd"
	SupervisorLaunchd  = "launchd"
	SupervisorSchtasks = "schtasks"
)

// SupervisorEnv selects or turns off the service manager.
const SupervisorEnv = "ANET_SUPERVISOR"

// ServiceSpec is how the service manager runs the node.
type ServiceSpec struct {
	Name    string   // unit, label or task name (ServiceName)
	Home    string   // the anet home
	Exe     string   // the anet executable
	Args    []string // arguments after the executable
	WorkDir string
	Env     []string // the caller's environment, KEY=VALUE
}

// ServiceState is what the service manager says about the node's service.
type ServiceState struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Active    bool   `json:"active"`
	PID       int    `json:"pid,omitempty"`
	Restarts  int    `json:"restarts,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// ServiceManager runs the node of an anet home.
type ServiceManager interface {
	Kind() string
	// Usable reports whether the service manager can run the node now, and why not.
	Usable() (bool, string)
	// Start installs or updates what the service manager needs and starts the node.
	Start(spec ServiceSpec) error
	// Check reports the service's state.
	Check(name string) ServiceState
	// Remove takes the service off the service manager (anet uninstall); the node has ended.
	Remove(spec ServiceSpec) error
}

// runCmd runs a service manager's command; tests replace it.
var runCmd = func(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

// SelectServiceManager is the service manager for the node of l, or nil: none for a standalone
// node, none when ANET_SUPERVISOR is "none", else the one ANET_SUPERVISOR names or the platform's.
func SelectServiceManager(l Layout) ServiceManager {
	if l.Standalone {
		return nil
	}
	switch v := os.Getenv(SupervisorEnv); v {
	case "none", "off":
		return nil
	case SupervisorSystemd:
		return systemdManager{}
	case SupervisorLaunchd:
		return launchdManager{}
	case SupervisorSchtasks:
		return schtasksManager{}
	case "":
	default:
		return nil
	}
	switch runtime.GOOS {
	case "linux":
		return systemdManager{}
	case "darwin":
		return launchdManager{}
	case "windows":
		return schtasksManager{}
	}
	return nil
}

// ServiceName names the node's service: "anet-node" for the account's ~/.anet, and
// "anet-node-<first 8 bytes of SHA-256(home), hex>" for any other home, so that two homes never
// share a service.
func ServiceName(home, accountHome string) string {
	h := resolve(home)
	if accountHome != "" && h == resolve(filepath.Join(accountHome, ".anet")) {
		return "anet-node"
	}
	sum := sha256.Sum256([]byte(h))
	return "anet-node-" + hex.EncodeToString(sum[:8])
}

// NodeArgs are the arguments the service manager runs anet with: the node of the home, hosting
// its enabled identities and the one requested.
func NodeArgs(name, kind string) []string {
	return []string{"--id", name, "daemon", "--all", "--supervised=" + kind}
}

// serviceEnvKeep are the variables of the caller's environment the node gets under a service
// manager, which writes them down (a systemd transient unit file, a launchd property list): what
// the node needs to run, to find its files and to reach its hubs, and nothing that is a key or a
// token by its purpose. Proxy variables can carry a proxy's credentials; they are kept because the
// node cannot reach a hub behind such a proxy otherwise.
var serviceEnvKeep = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE",
	"LC_MESSAGES", "TZ", "TMPDIR", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME",
	"XDG_STATE_HOME", "SSL_CERT_FILE", "SSL_CERT_DIR", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "ALL_PROXY",
	"https_proxy", "http_proxy", "no_proxy", "all_proxy", "ANET_LANG"}

// ServiceEnvList names further variables for the node's service, comma separated, for an operator
// whose agents read a provider key from the environment. Their values are then held by the service
// manager as described above.
const ServiceEnvList = "ANET_SERVICE_ENV"

// serviceEnv is the environment of the node under a service manager: the variables of
// serviceEnvKeep and of ANET_SERVICE_ENV from the caller's environment, and ANET_HOME naming the
// home. Identity selectors and variables a service manager sets for its own children are never
// passed. ANET_SERVICE_ENV itself is passed with the names it actually added (names only), so that
// the node can say in node.log and in its status which variables it was given that way (re-check
// R-2).
func serviceEnv(env []string, home string) []string {
	keep := map[string]bool{}
	for _, k := range serviceEnvKeep {
		keep[k] = true
	}
	extra := map[string]bool{}
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == ServiceEnvList {
			for _, n := range strings.Split(v, ",") {
				if n = strings.TrimSpace(n); n != "" && !keep[n] {
					extra[n] = true
				}
			}
		}
	}
	out := []string{}
	var added []string
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" || k == ServiceEnvList || !(keep[k] || extra[k]) || dropEnv[k] || strings.HasPrefix(k, "LISTEN_") {
			continue
		}
		out = append(out, kv)
		if extra[k] {
			added = append(added, k)
		}
	}
	out = append(out, "ANET_HOME="+home)
	if len(added) > 0 {
		sort.Strings(added)
		out = append(out, ServiceEnvList+"="+strings.Join(added, ","))
	}
	return out
}

// ServiceEnvNames are the variable names a service-managed node was given through ANET_SERVICE_ENV
// (serviceEnv passes them in it), for node.log and the node's status; names only, never values. A
// node started directly, or under the Windows task (which does not choose the environment), has
// none.
func ServiceEnvNames(supervisor string, getenv func(string) string) []string {
	if supervisor != SupervisorSystemd && supervisor != SupervisorLaunchd {
		return nil
	}
	var names []string
	for _, n := range strings.Split(getenv(ServiceEnvList), ",") {
		if n = strings.TrimSpace(n); validEnvName(n) {
			names = append(names, n)
		}
	}
	return names
}

// validEnvName reports whether n is a portable environment variable name.
func validEnvName(n string) bool {
	if n == "" {
		return false
	}
	for i, c := range n {
		if !(c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// dropEnv are variables never passed to the node's service: identity selectors (the service
// names the home itself) and variables a service manager sets for its own children.
var dropEnv = map[string]bool{
	"ANET_HOME": true, "ANET_DATA_DIR": true, "ANET_ID": true,
	"NOTIFY_SOCKET": true, "INVOCATION_ID": true, "JOURNAL_STREAM": true, "MANAGERPID": true,
	"SYSTEMD_EXEC_PID": true, "WATCHDOG_PID": true, "WATCHDOG_USEC": true, "MAINPID": true,
	"XPC_SERVICE_NAME": true, "LAUNCH_JOB_LABEL": true,
}

// --- systemd ---------------------------------------------------------------------------------

type systemdManager struct{}

func (systemdManager) Kind() string { return SupervisorSystemd }

func (systemdManager) Usable() (bool, string) {
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return false, "systemd-run is not installed"
	}
	out, err := runCmd("systemctl", "--user", "is-system-running")
	state := strings.TrimSpace(string(out))
	switch {
	case state == "running" || state == "degraded" || state == "starting" || state == "initializing":
		return true, ""
	case err != nil && state == "":
		return false, "the systemd user manager does not answer: " + oneLine(err)
	}
	return false, "the systemd user manager is " + oneLine(fmt.Errorf("%s", state))
}

// systemdRunArgs is the systemd-run command line for spec and the environment systemd-run runs
// with. The values are not on the command line: -E NAME passes the value of NAME from systemd-run's
// own environment, and only the names of serviceEnv are given; systemd-run itself runs with the
// caller's environment (it reaches the user manager through it) and ANET_HOME.
func systemdRunArgs(spec ServiceSpec) (args []string, runEnv []string) {
	env := serviceEnv(spec.Env, spec.Home)
	// systemd-run takes each -E value from its own environment: the home, and ANET_SERVICE_ENV with
	// the names serviceEnv kept.
	runEnv = append(withoutNames(spec.Env, "ANET_HOME", "ANET_DATA_DIR", "ANET_ID", ServiceEnvList), "ANET_HOME="+spec.Home)
	for _, kv := range env {
		if strings.HasPrefix(kv, ServiceEnvList+"=") {
			runEnv = append(runEnv, kv)
		}
	}
	args = []string{"--user", "--unit=" + spec.Name, "--description=ANet node (" + spec.Home + ")", "--collect",
		"-p", "Restart=on-failure", "-p", "RestartSec=2", "-p", "RestartPreventExitStatus=78",
		"-p", "StartLimitIntervalSec=300", "-p", "StartLimitBurst=10", "-p", "TimeoutStopSec=45"}
	if spec.WorkDir != "" {
		args = append(args, "--working-directory="+spec.WorkDir)
	}
	names := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		args = append(args, "-E", k)
	}
	args = append(args, "--", spec.Exe)
	return append(args, spec.Args...), runEnv
}

// withoutNames is env without the named variables.
func withoutNames(env []string, names ...string) []string {
	out := make([]string, 0, len(env))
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

func (m systemdManager) Start(spec ServiceSpec) error {
	st := m.Check(spec.Name)
	if st.Active {
		return nil // starting, or running and about to answer
	}
	if st.Installed {
		// A unit left in a failed state (start limit reached) is reset so that it can run again.
		_, _ = runCmd("systemctl", "--user", "reset-failed", spec.Name+".service")
	}
	args, env := systemdRunArgs(spec)
	cmd := exec.Command("systemd-run", args...)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("systemd-run: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (systemdManager) Check(name string) ServiceState {
	st := ServiceState{Kind: SupervisorSystemd, Name: name + ".service"}
	out, err := runCmd("systemctl", "--user", "show", name+".service", "-p", "LoadState,ActiveState,SubState,MainPID,NRestarts")
	if err != nil {
		st.Detail = oneLine(err)
		return st
	}
	props := map[string]string{}
	for _, ln := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(ln), "="); ok {
			props[k] = v
		}
	}
	st.Installed = props["LoadState"] == "loaded"
	switch props["ActiveState"] {
	case "active", "activating", "reloading":
		st.Active = true
	}
	if props["SubState"] == "auto-restart" {
		st.Active = true
	}
	fmt.Sscan(props["MainPID"], &st.PID)
	fmt.Sscan(props["NRestarts"], &st.Restarts)
	st.Detail = props["ActiveState"] + "/" + props["SubState"]
	return st
}

// Remove clears a failed state of the transient unit (a unit that ended is collected already).
func (systemdManager) Remove(spec ServiceSpec) error {
	_, _ = runCmd("systemctl", "--user", "reset-failed", spec.Name+".service")
	return nil
}

// --- launchd ---------------------------------------------------------------------------------

type launchdManager struct{}

func (launchdManager) Kind() string { return SupervisorLaunchd }

func (launchdManager) Usable() (bool, string) {
	if _, err := exec.LookPath("launchctl"); err != nil {
		return false, "launchctl is not available"
	}
	return true, ""
}

// launchdLabel is the agent's label.
func launchdLabel(name string) string { return "org.anet0." + name }

// launchdPlist is the agent's property list: KeepAlive {SuccessfulExit = false} and a throttle,
// so that the node is started again after a failure and never after a normal end.
func launchdPlist(spec ServiceSpec, logPath string) []byte {
	esc := html.EscapeString
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + esc(launchdLabel(spec.Name)) + `</string>
	<key>ProgramArguments</key>
	<array>
`)
	for _, a := range append([]string{spec.Exe}, spec.Args...) {
		b.WriteString("\t\t<string>" + esc(a) + "</string>\n")
	}
	b.WriteString("\t</array>\n\t<key>EnvironmentVariables</key>\n\t<dict>\n")
	env := serviceEnv(spec.Env, spec.Home)
	sort.Strings(env)
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		b.WriteString("\t\t<key>" + esc(k) + "</key>\n\t\t<string>" + esc(v) + "</string>\n")
	}
	b.WriteString("\t</dict>\n")
	if spec.WorkDir != "" {
		b.WriteString("\t<key>WorkingDirectory</key>\n\t<string>" + esc(spec.WorkDir) + "</string>\n")
	}
	b.WriteString(`	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>ThrottleInterval</key>
	<integer>10</integer>
	<key>ProcessType</key>
	<string>Background</string>
	<key>StandardOutPath</key>
	<string>` + esc(logPath) + `</string>
	<key>StandardErrorPath</key>
	<string>` + esc(logPath) + `</string>
</dict>
</plist>
`)
	return []byte(b.String())
}

func (m launchdManager) Start(spec ServiceSpec) error {
	l := Layout{Root: spec.Home}
	path := filepath.Join(l.Dir(), "launchd.plist")
	want := launchdPlist(spec, filepath.Join(l.Dir(), "launchd.log"))
	target := fmt.Sprintf("gui/%d/%s", os.Getuid(), launchdLabel(spec.Name))
	have, _ := os.ReadFile(path)
	st := m.Check(spec.Name)
	if st.Installed && string(have) == string(want) {
		// Loaded and unchanged: a node that ended normally is started again on request.
		if _, err := runCmd("launchctl", "kickstart", target); err != nil {
			return fmt.Errorf("launchctl kickstart: %w", err)
		}
		return nil
	}
	if st.Installed {
		_, _ = runCmd("launchctl", "bootout", target)
	}
	if err := writePrivate(path, want); err != nil {
		return err
	}
	// Loaded for this login session only: the property list is not in ~/Library/LaunchAgents, so
	// the node does not start by itself at the next login.
	if out, err := runCmd("launchctl", "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), path); err != nil {
		return fmt.Errorf("launchctl bootstrap: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (launchdManager) Check(name string) ServiceState {
	st := ServiceState{Kind: SupervisorLaunchd, Name: launchdLabel(name)}
	out, err := runCmd("launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), launchdLabel(name)))
	if err != nil {
		st.Detail = "not loaded"
		return st
	}
	st.Installed = true
	for _, ln := range strings.Split(string(out), "\n") {
		ln = strings.TrimSpace(ln)
		if v, ok := strings.CutPrefix(ln, "pid = "); ok {
			fmt.Sscan(v, &st.PID)
			st.Active = st.PID > 0
		}
		// launchd counts every start in "runs" (a start by anet up after a normal end too), so
		// it gives no count of restarts after a failure; the last exit status is reported.
		if v, ok := strings.CutPrefix(ln, "state = "); ok {
			st.Detail = v + st.Detail
		}
		if v, ok := strings.CutPrefix(ln, "last exit code = "); ok {
			st.Detail += ", last exit code " + v
		}
	}
	return st
}

// Remove unloads the agent and deletes its property list.
func (launchdManager) Remove(spec ServiceSpec) error {
	_, _ = runCmd("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), launchdLabel(spec.Name)))
	err := os.Remove(filepath.Join(Layout{Root: spec.Home}.Dir(), "launchd.plist"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// --- Windows scheduled task ------------------------------------------------------------------

type schtasksManager struct{}

func (schtasksManager) Kind() string { return SupervisorSchtasks }

func (schtasksManager) Usable() (bool, string) {
	if _, err := exec.LookPath("schtasks"); err != nil {
		return false, "schtasks is not available"
	}
	return true, ""
}

// NodeHomeFlag is the hidden global flag naming the anet home of a node started by a scheduled
// task (it sets ANET_HOME for the process).
const NodeHomeFlag = "--node-home"

// RestartingFlag makes `anet daemon` the restarting parent of the node (Windows, RunRestarting).
const RestartingFlag = "--restart-on-failure"

// schtasksXML is the task definition: on demand (no trigger), one instance, no time limit, the
// action is the restarting parent, and the task's own RestartOnFailure for the parent.
func schtasksXML(spec ServiceSpec) []byte {
	esc := html.EscapeString
	args := make([]string, 0, len(spec.Args)+1)
	for _, a := range append(append([]string(nil), spec.Args...), RestartingFlag) {
		args = append(args, windowsQuote(a))
	}
	x := `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.4" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>ANet node (` + esc(spec.Home) + `)</Description>
  </RegistrationInfo>
  <Triggers />
  <Principals>
    <Principal id="Author">
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>false</StartWhenAvailable>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>true</Hidden>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <RestartOnFailure>
      <Interval>PT1M</Interval>
      <Count>3</Count>
    </RestartOnFailure>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>` + esc(spec.Exe) + `</Command>
      <Arguments>` + esc(strings.Join(args, " ")) + `</Arguments>
`
	if spec.WorkDir != "" {
		x += `      <WorkingDirectory>` + esc(spec.WorkDir) + `</WorkingDirectory>
`
	}
	x += `    </Exec>
  </Actions>
</Task>
`
	return []byte(x)
}

// windowsQuote quotes one argument for a Windows command line when it needs it, by the rules of
// CommandLineToArgvW: backslashes are literal except before a quote, so the ones before a quote
// and before the closing quote are doubled.
func windowsQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\':
			slashes++
			b.WriteByte(c)
		case '"':
			b.WriteString(strings.Repeat(`\`, slashes+1))
			b.WriteByte(c)
			slashes = 0
		default:
			slashes = 0
			b.WriteByte(c)
		}
	}
	b.WriteString(strings.Repeat(`\`, slashes))
	b.WriteByte('"')
	return b.String()
}

// utf16File is s as UTF-16LE with a byte order mark, the encoding schtasks /XML expects.
func utf16File(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2, 2+2*len(u))
	b[0], b[1] = 0xff, 0xfe
	for _, x := range u {
		b = append(b, byte(x), byte(x>>8))
	}
	return b
}

func (m schtasksManager) Start(spec ServiceSpec) error {
	// A task cannot set environment variables: the home is named on the command line instead
	// (the hidden global flag --node-home, which sets ANET_HOME for the process).
	if spec.Home != "" {
		spec.Args = append([]string{NodeHomeFlag, spec.Home}, spec.Args...)
	}
	xmlPath := filepath.Join(Layout{Root: spec.Home}.Dir(), "task.xml")
	if err := writePrivate(xmlPath, utf16File(string(schtasksXML(spec)))); err != nil {
		return err
	}
	if out, err := runCmd("schtasks", "/Create", "/F", "/TN", `\ANet\`+spec.Name, "/XML", xmlPath); err != nil {
		return fmt.Errorf("schtasks /Create: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := runCmd("schtasks", "/Run", "/TN", `\ANet\`+spec.Name); err != nil {
		return fmt.Errorf("schtasks /Run: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (schtasksManager) Check(name string) ServiceState {
	st := ServiceState{Kind: SupervisorSchtasks, Name: `\ANet\` + name}
	out, err := runCmd("schtasks", "/Query", "/TN", `\ANet\`+name, "/FO", "LIST")
	if err != nil {
		st.Detail = "not registered"
		return st
	}
	st.Installed = true
	for _, ln := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(ln), "Status:"); ok {
			st.Detail = strings.TrimSpace(v)
			st.Active = st.Detail == "Running"
		}
	}
	return st
}

// restartThrottle is the least time between two starts by RunRestarting; tests shorten it.
var restartThrottle = 10 * time.Second

// Remove deletes the scheduled task.
func (schtasksManager) Remove(spec ServiceSpec) error {
	if st := (schtasksManager{}).Check(spec.Name); !st.Installed {
		return nil
	}
	if out, err := runCmd("schtasks", "/Delete", "/F", "/TN", `\ANet\`+spec.Name); err != nil {
		return fmt.Errorf("schtasks /Delete: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// restartsAfter reports whether the node is started again after it ended with status code: after a
// failure only (3.5.1). A clean end is 0; a configuration refusal (ExitConfig) would fail again.
// The Windows task (RunRestarting) applies it as it is; systemd gets the same rule as
// Restart=on-failure with RestartPreventExitStatus=78, launchd as KeepAlive {SuccessfulExit =
// false} together with ServiceExitStatus.
func restartsAfter(code int) bool { return code != ExitOK && code != ExitConfig }

// ServiceExitStatus is the status the node process exits with for its end code under supervisor.
// launchd cannot be told that a configuration refusal is final (KeepAlive {SuccessfulExit = false}
// restarts every non-zero status, every 10 s), so there that end is reported as 0.
func ServiceExitStatus(code int, supervisor string) int {
	if code == ExitConfig && supervisor == SupervisorLaunchd {
		return ExitOK
	}
	return code
}

// RunRestarting runs the node as a child process (exe with args, the current environment) and
// starts it again after a non-zero exit status other than ExitConfig, at most once per 10 s; it
// returns the child's last status. It is the Windows task's action (SuccessfulExit = false).
func RunRestarting(exe string, args []string, logf func(string, ...any)) int {
	for {
		started := time.Now()
		cmd := exec.Command(exe, args...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, os.Stdout, os.Stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			code = 1
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			}
		}
		if !restartsAfter(code) {
			return code
		}
		logf("node: the node ended with status %d; starting it again", code)
		if d := time.Since(started); d < restartThrottle {
			time.Sleep(restartThrottle - d)
		}
	}
}
