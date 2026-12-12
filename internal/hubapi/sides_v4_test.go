package hubapi_test

import (
	"strings"
	"testing"

	"github.com/ANetResearch/ANetCore/wire"

	"github.com/ANetResearch/ANet/internal/hubapi"
)

// TestEveryV4RouteIsInTheTableWithItsSide is SR-23 item 2 for hub wire 4: every /v4/ route of the
// ANetCore registry that a node sends is in hubapi.Routes, on the side the registry gives it, and
// no /fed/ route (hub to hub) is in the table. A route the table lacks is refused before it is
// sent, so a new route cannot slip onto the wrong side by default.
func TestEveryV4RouteIsInTheTableWithItsSide(t *testing.T) {
	self, hub, _ := testAIDs(t)
	reg := wire.MustLoad()
	n := 0
	for _, ep := range reg.HubAPI.Endpoints {
		switch {
		case strings.HasPrefix(ep.Path, "/fed/"):
			if _, _, ok := hubapi.SideOf(ep.Method, ep.Path, self, hub, -1); ok {
				t.Errorf("%s %s is a hub-to-hub route, but the node's table holds it", ep.Method, ep.Path)
			}
			continue
		case !strings.HasPrefix(ep.Path, "/v4/"):
			continue
		}
		n++
		var want hubapi.Side
		switch ep.Side {
		case "signed":
			want = hubapi.SideSigned
		case "anonymous":
			want = hubapi.SideAnonymous
		default:
			t.Errorf("%s %s: registry side %q", ep.Method, ep.Path, ep.Side)
			continue
		}
		if _, side, ok := hubapi.SideOf(ep.Method, ep.Path, self, hub, -1); !ok || side != want {
			t.Errorf("%s %s: side %v (ok %v), the registry says %s", ep.Method, ep.Path, side, ok, ep.Side)
		}
	}
	if n < 10 {
		t.Fatalf("only %d /v4/ routes in the registry; the registry did not load the 0.4.0 routes", n)
	}
	// The table holds no /v4/ route the registry lacks.
	for _, r := range hubapi.Routes {
		if strings.HasPrefix(r.Path, "/v4/") && reg.Endpoint(r.Method, r.Path) == nil {
			t.Errorf("%s %s is in the table but not in the registry", r.Method, r.Path)
		}
	}
}
