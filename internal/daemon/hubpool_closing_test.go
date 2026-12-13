package daemon

import (
	"context"
	"errors"
	"testing"

	"github.com/ANetResearch/ANetCore/relayauth"

	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// Review R-4 note: Detach can keep an identity subscribed for a while after its daemon began to
// close; the pool's requests then fail cleanly: nothing is signed, no row is decided, no
// registration material is given.
func TestClosingDaemonSignsNothingForThePool(t *testing.T) {
	srv := newFakeHub(t)
	d := newPlainTestDaemon(t, srv.URL, false)
	pi := &poolIdentity{d: d}
	hubAID := fakeHubAt(t, srv.URL).self.AID()
	d.cancel()
	if _, err := pi.Sign(nodesvc.SignRequest{Action: relayauth.ActionPush, HubAID: hubAID, Method: "GET", PathAndQuery: "/v4/push", Body: []byte("x")}); !errors.Is(err, errIdentityClosing) {
		t.Fatalf("Sign on a closing daemon: %v", err)
	}
	dec, err := pi.Mail(context.Background(), nodesvc.MailItem{ID: 1, Env: []byte("env")})
	if err != nil || dec.Verdict != nodesvc.MailDefer {
		t.Fatalf("Mail on a closing daemon: %+v %v", dec, err)
	}
	if _, err := pi.StandbyMaterial(); !errors.Is(err, errIdentityClosing) {
		t.Fatalf("StandbyMaterial on a closing daemon: %v", err)
	}
	if _, err := pi.LiveRevocations(); !errors.Is(err, errIdentityClosing) {
		t.Fatalf("LiveRevocations on a closing daemon: %v", err)
	}
}
