package nodesvc

import "context"

// UnavailableHubPool is the hub pool of a binary without internal/hubpool: every identity keeps
// the 0.3.9 hub client of internal/daemon (Attach answers ErrUnavailable).
type UnavailableHubPool struct{}

var _ HubPool = UnavailableHubPool{}

func (UnavailableHubPool) Start(context.Context, HubPoolConfig) error { return nil }

func (UnavailableHubPool) Attach(context.Context, HubIdentity) (IdentityHubs, error) {
	return nil, ErrUnavailable
}

func (UnavailableHubPool) Detach(string) {}

func (UnavailableHubPool) Refresh(context.Context) error { return ErrUnavailable }

func (UnavailableHubPool) Status() HubPoolStatus { return HubPoolStatus{Hubs: []HubStatus{}} }

func (UnavailableHubPool) Relays() []Relay { return nil }

func (UnavailableHubPool) Close(context.Context) error { return nil }
