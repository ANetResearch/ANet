package hubpool

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ANetResearch/ANet/internal/hubpool/hubpooltest"
)

// GET /hub/kels and GET /x402/issuance/head are fetched once per hub for every identity there
// (idle cost per node): concurrent callers share one fetch, a copy within the caller's age
// serves, an older one is fetched again; other routes are refused.
func TestSharedGetOncePerHub(t *testing.T) {
	h := newTestHub(t)
	p := startPool(t, Options{}, true)
	var views []*identityView
	for _, name := range []string{"default", "beta", "gamma"} {
		id := newFakeID(t, name, h.url, h.HubAID())
		h.Register(id.c.KEL())
		views = append(views, attach(t, p, id).(*identityView))
	}
	reads := func(path string) int {
		n := 0
		for _, r := range h.Requests() {
			if r.Path == path {
				n++
			}
		}
		return n
	}
	var wg sync.WaitGroup
	for _, v := range views {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, body, err := v.SharedGet(context.Background(), "/hub/kels", 10*time.Minute)
			if err != nil || status != 200 || string(body) == "" {
				t.Errorf("SharedGet: %d %q %v", status, body, err)
			}
		}()
	}
	wg.Wait()
	if n := reads("/hub/kels"); n != 1 {
		t.Fatalf("/hub/kels read %d times for three identities", n)
	}
	for _, v := range views {
		if _, _, err := v.SharedGet(context.Background(), "/x402/issuance/head", 10*time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if n := reads("/x402/issuance/head"); n != 1 {
		t.Fatalf("/x402/issuance/head read %d times", n)
	}
	if _, _, err := views[0].SharedGet(context.Background(), "/hub/kels", 0); err != nil || reads("/hub/kels") != 2 {
		t.Fatalf("a copy older than the caller accepts was served (%v)", err)
	}
	if _, _, err := views[0].SharedGet(context.Background(), "/relay/status", time.Hour); err == nil {
		t.Fatal("a route outside the shared set was served")
	}
	if p.cnt.get(cntSharedFetch) != 3 || p.cnt.get(cntSharedHit) < 3 {
		t.Fatalf("counters %v", p.Counters())
	}
}

// Review S-2: a caller waits for a shared fetch only as long as its own context allows, the first
// caller too; the fetch goes on and its answer serves the callers after it.
func TestSharedGetKeepsTheCallersDeadline(t *testing.T) {
	h := newTestHub(t)
	gate := make(chan struct{})
	h.Locked(func(h *hubpooltest.Hub) { h.KELsGate = gate })
	p := startPool(t, Options{}, true)
	id := newFakeID(t, "default", h.url, h.HubAID())
	h.Register(id.c.KEL())
	v := attach(t, p, id).(*identityView)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, _, err := v.SharedGet(ctx, "/hub/kels", time.Minute); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SharedGet: %v, want the caller's deadline", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the first caller returned after %s, past its deadline", d)
	}
	close(gate)
	status, _, err := v.SharedGet(context.Background(), "/hub/kels", time.Minute)
	if err != nil || status != 200 {
		t.Fatalf("SharedGet after the gate: %d %v", status, err)
	}
	if p.cnt.get(cntSharedFetch) != 1 {
		t.Fatalf("fetched %d times; the running fetch should have served the second caller", p.cnt.get(cntSharedFetch))
	}
}
