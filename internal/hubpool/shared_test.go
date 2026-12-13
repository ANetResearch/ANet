package hubpool

import (
	"context"
	"sync"
	"testing"
	"time"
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
