package node

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain keeps the node's tests away from the real user's anet: a temporary home, anet home,
// runtime directory (the daemon pointer and registry of internal/daemon live there), cache and
// configuration, and never a service manager.
func TestMain(m *testing.M) {
	if code, ok := runTestHelper(); ok {
		os.Exit(code)
	}
	root, err := os.MkdirTemp("", "anet-node-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for _, d := range []string{"home", "run", "cache", "config"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	for k, v := range map[string]string{
		"HOME": filepath.Join(root, "home"), "XDG_RUNTIME_DIR": filepath.Join(root, "run"),
		"XDG_CACHE_HOME": filepath.Join(root, "cache"), "XDG_CONFIG_HOME": filepath.Join(root, "config"),
		"ANET_HOME": filepath.Join(root, "home", ".anet"), SupervisorEnv: "none", "ANET_LANG": "en",
	} {
		_ = os.Setenv(k, v)
	}
	_ = os.Unsetenv("ANET_DATA_DIR")
	_ = os.Unsetenv("ANET_ID")
	code := m.Run()
	_ = os.RemoveAll(root)
	os.Exit(code)
}
