package daemon

// hubpool_standby.go: POST /hub-standby, the control route of anet hub standby (connectivity v2
// 3.3.2, 3.5.5). It changes config.json standby_hubs ("auto", or 0-2 roster hubs with the role
// mailbox) and, when the identity is attached to the node's hub pool, applies the change at once:
// a new standby is registered, one that is no longer a standby is drained and left.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// standbyApplyTimeout bounds the registrations and leaves of one change.
const standbyApplyTimeout = 2 * time.Minute

// standbyAnswer is the answer of POST /hub-standby.
type standbyAnswer struct {
	// StandbyHubs is config.json standby_hubs after the request: "auto" or the list.
	StandbyHubs any `json:"standby_hubs"`
	// Pool is false when the identity is not attached to a hub pool: a change applies at its
	// next start, and Standbys is empty.
	Pool     bool                    `json:"pool"`
	Standbys []nodesvc.StandbyLine   `json:"standbys"`
	Changes  []nodesvc.StandbyChange `json:"changes,omitempty"`
}

// hHubStandby is POST /hub-standby {"op": "list"|"add"|"remove"|"auto", "url"}.
func (d *Daemon) hHubStandby(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Op  string `json:"op"`
		URL string `json:"url"`
	}
	if err := readJSON(r, &req); err != nil {
		writeRefusal(w, http.StatusBadRequest, configInvalid("standby_hubs", ruleText("请求体不是 JSON 对象", "the request body is not a JSON object")))
		return
	}
	ctl, _ := d.poolView().(nodesvc.StandbyControl)
	url := strings.TrimRight(strings.TrimSpace(req.URL), "/")
	var changes []nodesvc.StandbyChange
	switch req.Op {
	case "", "list":
	case "add", "remove", "auto":
		if req.Op != "auto" {
			if !strings.HasPrefix(url, "https://") || checkHubURL(url) != nil {
				writeRefusal(w, http.StatusBadRequest, configInvalid("standby_hubs",
					ruleText("备用 hub 是一个 https:// 开头的 hub 地址", "a standby hub is a hub API URL starting with https://")))
				return
			}
		}
		if req.Op == "add" && ctl != nil {
			if err := ctl.CheckStandby(url); err != nil {
				writeRefusal(w, http.StatusBadRequest, configInvalid("standby_hubs", err.Error()))
				return
			}
		}
		var active []string
		if ctl != nil {
			for _, s := range ctl.Standbys() {
				active = append(active, s.URL)
			}
		}
		var next *StandbyHubs
		_, err := d.updateConfig(func(c *Config) error {
			n, err := editStandbyHubs(c.StandbyHubs, req.Op, url, active)
			if err != nil {
				return err
			}
			next = n
			c.StandbyHubs = n
			return nil
		}, func(c *Config) { c.StandbyHubs = next })
		var refuse standbyEditError
		switch {
		case errors.As(err, &refuse):
			writeRefusal(w, http.StatusBadRequest, configInvalid("standby_hubs", refuse.rule))
			return
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if ctl != nil {
			ctx, cancel := context.WithTimeout(d.ctx, standbyApplyTimeout)
			changes = ctl.ApplyStandbys(ctx)
			cancel()
		}
	default:
		writeRefusal(w, http.StatusBadRequest, configInvalid("standby_hubs",
			ruleText("操作是 list、add、remove 或 auto", "the operation is list, add, remove or auto")))
		return
	}
	out := standbyAnswer{StandbyHubs: "auto", Pool: ctl != nil, Standbys: []nodesvc.StandbyLine{}, Changes: changes}
	if s := d.config().StandbyHubs; s != nil && !s.Auto {
		out.StandbyHubs = append([]string{}, s.URLs...)
	}
	if ctl != nil {
		out.Standbys = append(out.Standbys, ctl.Standbys()...)
	}
	writeJSON(w, http.StatusOK, out)
}

// standbyEditError is a request the standby_hubs rules refuse.
type standbyEditError struct{ rule string }

func (e standbyEditError) Error() string { return e.rule }

// editStandbyHubs is standby_hubs after op: add appends url (an automatic choice becomes a list),
// remove takes it out (removing the automatic standby leaves an empty list: no standby), auto
// returns to the automatic choice. active are the identity's standby hubs now.
func editStandbyHubs(cur *StandbyHubs, op, url string, active []string) (*StandbyHubs, error) {
	auto := cur == nil || cur.Auto
	var list []string
	if !auto {
		list = append(list, cur.URLs...)
	}
	has := func(l []string) bool {
		return slices.ContainsFunc(l, func(u string) bool { return sameHub(u, url) })
	}
	switch op {
	case "auto":
		return nil, nil
	case "add":
		if has(list) {
			return &StandbyHubs{URLs: list}, nil
		}
		if len(list) == 2 {
			return nil, standbyEditError{ruleText("最多两个备用 hub；请先移除一个", "at most two standby hubs; remove one first")}
		}
		return &StandbyHubs{URLs: append(list, url)}, nil
	case "remove":
		if auto {
			if !has(active) {
				return nil, standbyEditError{fmt.Sprintf(ruleText("%s 不是本身份的备用 hub", "%s is not a standby hub of this identity"), url)}
			}
			return &StandbyHubs{URLs: []string{}}, nil
		}
		if !has(list) {
			return nil, standbyEditError{fmt.Sprintf(ruleText("%s 不在 standby_hubs 中", "%s is not in standby_hubs"), url)}
		}
		out := slices.DeleteFunc(list, func(u string) bool { return sameHub(u, url) })
		return &StandbyHubs{URLs: append([]string{}, out...)}, nil
	}
	return cur, nil
}
