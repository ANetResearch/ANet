package node

// client.go: the node control API's client, for the CLI (anet up, stop, node, doctor) and for
// tests. A client sends the bearer token only to a node that is running (node.lock held: node.json
// survives a crash, and the address it names may then belong to another local process; second
// review N-12 item 4), only to the address node.json names as written by that node (never a
// default, SR-24), and only on a connection whose listener is verified to be this user's
// (internal/localpeer).

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ANetResearch/ANet/internal/daemon"
	"github.com/ANetResearch/ANet/internal/localpeer"
	"github.com/ANetResearch/ANet/internal/loopguard"
)

// Addr is the node's control address as node.json names it.
func (c *Client) Addr() string { return strings.TrimPrefix(c.base, "http://") }

// ErrNotRunning is a node that is not running (node.lock not held).
var ErrNotRunning = errors.New("anet: the node is not running")

// Running reports whether a process holds the node's lock.
func Running(l Layout) bool { return daemon.LockFileHeld(l.LockPath()) }

// Client is a connection to a running node's control API.
type Client struct {
	Layout  Layout
	base    string
	token   string
	timeout time.Duration
}

// Dial finds the running node of l. It reads nothing from the network: the checks are node.lock,
// node.json's control_addr (loopback) and the token file.
func Dial(l Layout, timeout time.Duration) (*Client, error) {
	if !Running(l) {
		return nil, ErrNotRunning
	}
	cfg, ok, err := LoadConfig(l)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotRunning // a node that runs has written node.json
	}
	if err := loopguard.CheckLoopbackAddr(cfg.ControlAddr); err != nil {
		return nil, fmt.Errorf("node.json control_addr: %w", err)
	}
	tok, err := ReadToken(l)
	if err != nil {
		return nil, fmt.Errorf("node control token: %w", err)
	}
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	return &Client{Layout: l, base: "http://" + cfg.ControlAddr, token: tok, timeout: timeout}, nil
}

// APIError is an answer other than 200.
type APIError struct {
	Status    int
	Code      string   `json:"code"`
	Message   string   `json:"error"`
	Sentences []string `json:"sentences"`
}

func (e *APIError) Error() string {
	if len(e.Sentences) > 0 {
		s := ""
		for i, x := range e.Sentences {
			if i > 0 {
				s += "\n"
			}
			s += x
		}
		return s
	}
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("the node answered %d", e.Status)
}

// Do posts body to path and decodes a 200 answer into out (when not nil).
func (c *Client) Do(path string, body, out any) error {
	if body == nil {
		body = struct{}{}
	}
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, c.base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := localpeer.Client(c.token, c.timeout).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		e := &APIError{Status: resp.StatusCode}
		_ = json.Unmarshal(raw, e)
		return e
	}
	if out != nil {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber() // numbers in a map[string]any print as they were sent
		return dec.Decode(out)
	}
	return nil
}

// Status is POST /node/status.
func (c *Client) Status() (Status, error) {
	var st Status
	err := c.Do("/node/status", nil, &st)
	return st, err
}

// Start is POST /node/identities/start.
func (c *Client) Start(name string) (IdentityStatus, error) {
	var out struct {
		Identity IdentityStatus `json:"identity"`
	}
	err := c.Do("/node/identities/start", map[string]string{"name": name}, &out)
	return out.Identity, err
}

// Stop is POST /node/identities/stop; exiting says the node ends because no identity runs.
func (c *Client) Stop(name string) (st IdentityStatus, exiting bool, err error) {
	var out struct {
		Identity IdentityStatus `json:"identity"`
		Exiting  bool           `json:"node_exiting"`
	}
	err = c.Do("/node/identities/stop", map[string]string{"name": name}, &out)
	return out.Identity, out.Exiting, err
}

// Shutdown is POST /node/shutdown.
func (c *Client) Shutdown() error { return c.Do("/node/shutdown", nil, nil) }

// WaitEnded waits until node.lock is free, for at most d.
func WaitEnded(l Layout, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if !Running(l) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// WaitAnswering waits until the node of l answers POST /node/status, for at most d, and returns
// its client. died, when not nil, ends the wait early (the process that was to become the node
// exited).
func WaitAnswering(l Layout, d time.Duration, died <-chan error) (*Client, error) {
	deadline := time.Now().Add(d)
	var last error = ErrNotRunning
	for time.Now().Before(deadline) {
		if c, err := Dial(l, 15*time.Second); err == nil {
			if _, err := c.Status(); err == nil {
				return c, nil
			} else {
				last = err
			}
		} else {
			last = err
		}
		select {
		case err := <-died:
			if Running(l) {
				died = nil // another start of the node won; wait for it
				continue
			}
			if err == nil {
				err = errors.New("the node process ended")
			}
			return nil, err
		case <-time.After(150 * time.Millisecond):
		}
	}
	return nil, fmt.Errorf("the node did not answer within %s: %v", d, last)
}
