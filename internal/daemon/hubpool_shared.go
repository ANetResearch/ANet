package daemon

// hubpool_shared.go: the anonymous answers every identity at a hub shares (idle cost per node,
// connectivity v2 3.1 and 8.4). GET /hub/kels (KEL H-16, read every HubKELSync) and GET
// /x402/issuance/head (PAY-S9, read every six hours) are unsigned and their answers do not
// depend on the caller: they name no identity and none of its contacts. While the node's hub
// pool carries this identity they come from the pool, which fetches each once per hub for every
// identity there; without a pool, or when the pool has no answer, the daemon asks as before.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// issuanceHeadPath is the hub's supply head (PAY-S9), read by the x402 module.
const issuanceHeadPath = "/x402/issuance/head"

// issuanceHeadShareAge is how old a shared supply head may be: the module reads it every six
// hours to learn whether a new epoch is published, so ten minutes delay that by little.
const issuanceHeadShareAge = 10 * time.Minute

// sharedFetch is the pool's shared fetch for this identity's home hub, nil without one.
func (d *Daemon) sharedFetch(hub string) nodesvc.SharedFetch {
	if !sameHub(hub, d.config().HubURL) {
		return nil
	}
	sf, _ := d.poolView().(nodesvc.SharedFetch)
	return sf
}

// sharedHubGet is GET route at hub as JSON: the pool's shared answer when it has one at most
// maxAge old (or fetches it for every identity at the hub), else the daemon's own request.
func (d *Daemon) sharedHubGet(ctx context.Context, hub, route string, maxAge time.Duration) (json.RawMessage, error) {
	if sf := d.sharedFetch(hub); sf != nil {
		if status, body, err := sf.SharedGet(ctx, route, maxAge); err == nil && status == http.StatusOK && json.Valid(body) {
			return body, nil
		}
	}
	var raw json.RawMessage
	if err := d.hubGet(ctx, hub, route, nil, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// sharedModuleGet answers a module's GET of a shared route from the pool (moduleHubDo); nil when
// the pool has no answer, and the request then goes out as before.
func (d *Daemon) sharedModuleGet(req *http.Request, hub, route string) *http.Response {
	if req.Method != http.MethodGet || route != issuanceHeadPath || req.URL.RawQuery != "" {
		return nil
	}
	sf := d.sharedFetch(hub)
	if sf == nil {
		return nil
	}
	status, body, err := sf.SharedGet(req.Context(), route, issuanceHeadShareAge)
	if err != nil || status != http.StatusOK {
		return nil
	}
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: h, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: req}
}
