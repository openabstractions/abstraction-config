// Package client reads configuration through the installed per-user service.
// It does not import a provider, read configuration files, or start a fallback.
// Callers bind it through the facade's typed resolvers or hand it an explicit
// transport.
package client

import (
	"context"
	"errors"
	"time"

	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
	"github.com/openabstractions/abstraction-identity/listen"
)

// observeTransport is transport with a call limit that covers an
// observation's wait of waitMS milliseconds: the runtime's default call budget
// (ipc_default_call_budget_ms) plus that wait, whenever the transport's own
// limit is shorter (CFG-W12).
func observeTransport(transport listen.FrameClient, waitMS int64) listen.FrameClient {
	if limit := listen.DefaultFrameTimeout + time.Duration(waitMS)*time.Millisecond; waitMS > 0 && transport.Timeout < limit {
		transport.Timeout = limit
	}
	return transport
}

// emptyEndpointError is the refusal of a client bound to no endpoint.
func emptyEndpointError() error { return errors.New("config: empty endpoint") }

type Snapshot = wire.Snapshot
type RunOverrides = wire.RunOverrides
type Client struct {
	transport listen.FrameClient
	initErr   error
}

// NewWithTransport retains the caller's endpoint, server trust and waiting
// limits. A transport that names no timeout waits the runtime's default call
// budget.
func NewWithTransport(transport listen.FrameClient) *Client {
	c := &Client{transport: transport.WithDefaults(listen.DefaultFrameTimeout, 1<<20)}
	if transport.Endpoint == "" && transport.Dialer == nil {
		c.initErr = emptyEndpointError()
	}
	return c
}

// Read reads the effective snapshot with the caller's explicit run overrides.
// Empty values leave file answers intact. Overrides are configuration claims,
// not identity.
func (c *Client) Read(overrides RunOverrides) (Snapshot, error) {
	return c.ReadWithOverridesContext(context.Background(), overrides)
}

// ReadContext is Read bounded by ctx.
func (c *Client) ReadContext(ctx context.Context, overrides RunOverrides) (Snapshot, error) {
	return c.ReadWithOverridesContext(ctx, overrides)
}

// ReadWithOverridesContext uses ctx only for this operation.
func (c *Client) ReadWithOverridesContext(ctx context.Context, overrides RunOverrides) (Snapshot, error) {
	if c.initErr != nil {
		return Snapshot{}, c.initErr
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	return wire.NewConfigReaderClient(c.transport.WithContext(ctx)).Read(overrides)
}
