package client

import (
	"context"
	"errors"
	"slices"
	"time"

	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
	"github.com/openabstractions/abstraction-identity/listen"
)

// ReadTypedContext returns service-effective entries. Explicit process changes
// use the generated OverlayConfigProcess helper after this call.
func (c *Client) ReadTypedContext(ctx context.Context, names []string) (wire.ReadResult, error) {
	if c.initErr != nil {
		return wire.ReadResult{}, c.initErr
	}
	if err := ctx.Err(); err != nil {
		return wire.ReadResult{}, err
	}
	return wire.NewConfigReaderV2Client(c.transport.WithContext(ctx)).Read(names)
}

func (c *Client) ObserveTypedContext(ctx context.Context, cursor string, waitMS int64) (wire.ConfigObservationV2, error) {
	if c.initErr != nil {
		return wire.ConfigObservationV2{}, c.initErr
	}
	if err := ctx.Err(); err != nil {
		return wire.ConfigObservationV2{}, err
	}
	return wire.NewConfigObserverV2Client(observeTransport(c.transport, waitMS).WithContext(ctx)).Observe(cursor, waitMS)
}

// ObserveTypedKeysContext observes the named keys alone through observer@2
// ObserveKeys (CFG-W19). A runtime without the method answers
// unknown_method, and this then follows Observe until a named key changes or
// the wait ends, answering what ObserveKeys would: the named keys alone, and
// unchanged with the latest cursor when only other keys changed.
func (c *Client) ObserveTypedKeysContext(ctx context.Context, names []string, cursor string, waitMS int64) (wire.ConfigObservationV2, error) {
	if c.initErr != nil {
		return wire.ConfigObservationV2{}, c.initErr
	}
	if err := ctx.Err(); err != nil {
		return wire.ConfigObservationV2{}, err
	}
	observation, err := c.observeKeys(ctx, names, cursor, waitMS)
	var serviceErr *wire.ServiceError
	if !errors.As(err, &serviceErr) || serviceErr.Code != wire.ServiceErrorCodeUnknownMethod {
		return observation, err
	}
	return c.observeKeysThroughObserve(ctx, names, cursor, waitMS)
}

// ObserveKeysWait is the longest wait ObserveKeys takes (wait_ms 30000). An
// ObserveKeys with it parks on a local service that offers parked waits
// (IPC-A5): it ends when a named key changes or ctx ends.
const ObserveKeysWait int64 = 30000

// observeKeys sends one ObserveKeys. ObserveKeysWait goes on its own kept
// session, which parks it when the service's hello offers parked waits; a
// service that keeps no session answers it on an ordinary call.
func (c *Client) observeKeys(ctx context.Context, names []string, cursor string, waitMS int64) (wire.ConfigObservationV2, error) {
	transport := observeTransport(c.transport, waitMS)
	if waitMS != ObserveKeysWait {
		return wire.NewConfigObserverV2Client(transport.WithContext(ctx)).ObserveKeys(names, cursor, waitMS)
	}
	session, err := transport.OpenSession(ctx)
	if errors.Is(err, listen.ErrNoSession) || errors.Is(err, listen.ErrServerUntrusted) {
		return wire.NewConfigObserverV2Client(transport.WithContext(ctx)).ObserveKeys(names, cursor, waitMS)
	}
	if err != nil {
		return wire.ConfigObservationV2{}, err
	}
	defer session.Close()
	return wire.NewConfigObserverV2Client(session).WithContext(ctx).ObserveKeys(names, cursor, waitMS)
}

// observeKeysThroughObserve is ObserveKeys over Observe, filtered on changed.
func (c *Client) observeKeysThroughObserve(ctx context.Context, names []string, cursor string, waitMS int64) (wire.ConfigObservationV2, error) {
	named := map[string]bool{}
	for _, name := range names {
		named[name] = true
	}
	end := time.Now().Add(time.Duration(waitMS) * time.Millisecond)
	for {
		wait := max(time.Until(end).Milliseconds(), 0)
		observation, err := c.ObserveTypedContext(ctx, cursor, wait)
		if err != nil {
			return observation, err
		}
		if observation.Outcome == wire.ObservationOutcomeV2Changed && observation.Changed != nil && !slices.ContainsFunc(observation.Changed, func(key string) bool { return named[key] }) {
			// Only other keys changed: move past them and keep waiting.
			cursor = observation.Cursor
			if wait > 0 && time.Until(end) > 0 {
				continue
			}
			return wire.ConfigObservationV2{Outcome: wire.ObservationOutcomeV2Unchanged, Cursor: cursor}, nil
		}
		return namedObservation(observation, named), nil
	}
}

// namedObservation narrows an observation to the named keys, as ObserveKeys
// answers it.
func namedObservation(observation wire.ConfigObservationV2, named map[string]bool) wire.ConfigObservationV2 {
	if observation.Snapshot != nil {
		narrowed := *observation.Snapshot
		narrowed.Entries = slices.DeleteFunc(slices.Clone(narrowed.Entries), func(entry wire.Entry) bool { return !named[entry.Key] })
		narrowed.Refused = slices.DeleteFunc(slices.Clone(narrowed.Refused), func(refused wire.KeyRefusal) bool { return !named[refused.Key] })
		narrowed.IgnoredFields, narrowed.IgnoredOmitted = nil, 0
		observation.Snapshot = &narrowed
	}
	if observation.Changed != nil {
		observation.Changed = slices.DeleteFunc(slices.Clone(observation.Changed), func(key string) bool { return !named[key] })
	}
	return observation
}
