//go:build anet_testhooks

package node

// testhooks.go: built only with the anet_testhooks tag, for the test that a fatal error of the
// node process is followed by a restart by the service manager (connectivity v2, 8.1). A release
// build has none of it.

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/ANetResearch/ANet/internal/safego"
)

// FatalTriggerFile in the node directory makes a node of a test build die of a Go fatal error
// (stack overflow, which recover cannot stop) within a second; the file is removed first.
const FatalTriggerFile = "test-fatal"

func init() {
	testHookRunning = func(n *Node) {
		safego.Go(n.ctx, "node.testhook", func() {
			p := filepath.Join(n.l.Dir(), FatalTriggerFile)
			for {
				select {
				case <-n.ctx.Done():
					return
				case <-time.After(200 * time.Millisecond):
				}
				if _, err := os.Stat(p); err != nil {
					continue
				}
				_ = os.Remove(p)
				n.logf("node: test hook: fatal error on request")
				debug.SetMaxStack(1 << 20)
				recurse(0)
			}
		})
	}
}

//go:noinline
func recurse(i int) int {
	var pad [256]byte
	pad[i%256] = byte(i)
	return recurse(i+1) + int(pad[0])
}
