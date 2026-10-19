package client

import (
	"context"
	"net"
	"slices"
	"sync"
	"testing"

	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
	"github.com/openabstractions/abstraction-identity/listen"
)

// olderObserver is an observer@2 from before ObserveKeys: Observe answers
// from its script, and ObserveKeys is answered unknown_method by the
// dispatcher wrapper below.
type olderObserver struct {
	mu      sync.Mutex
	answers []wire.ConfigObservationV2
	cursors []string
	waits   []int64
}

func (o *olderObserver) Observe(cursor string, wait int64) (wire.ConfigObservationV2, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cursors, o.waits = append(o.cursors, cursor), append(o.waits, wait)
	if len(o.answers) == 0 {
		return wire.ConfigObservationV2{Outcome: wire.ObservationOutcomeV2Unchanged, Cursor: cursor}, nil
	}
	next := o.answers[0]
	o.answers = o.answers[1:]
	return next, nil
}

func (o *olderObserver) ObserveKeys([]string, string, int64) (wire.ConfigObservationV2, error) {
	panic("an older runtime has no ObserveKeys")
}

// withoutObserveKeys serves observer@2 as a runtime built before ObserveKeys:
// that method gets the generated dispatcher's unknown_method reply. The
// generated endpoint dispatches through ExchangeFrameContext when a service
// has it, so both entry points are wrapped.
type withoutObserveKeys struct {
	*wire.ConfigObserverV2Dispatcher
}

func (w withoutObserveKeys) ExchangeFrame(frame []byte) ([]byte, error) {
	return w.ExchangeFrameContext(context.Background(), frame)
}

func (w withoutObserveKeys) ExchangeFrameContext(ctx context.Context, frame []byte) ([]byte, error) {
	service, method, err := wire.ServiceMethod(frame)
	if err != nil {
		return nil, err
	}
	if method == "ObserveKeys" {
		return []byte(`{"version": 1, "service": "` + service + `", "method": "ObserveKeys", "ok": false, "payload": {"code": "unknown_method", "message": ""}}`), nil
	}
	return w.ConfigObserverV2Dispatcher.ExchangeFrameContext(ctx, frame)
}

// pipeClient serves each call in process through the generated endpoint
// dispatch and the production frame codec.
func pipeClient(t *testing.T, service wire.ServedService) *Client {
	t.Helper()
	var calls sync.WaitGroup
	t.Cleanup(calls.Wait)
	return NewWithTransport(listen.FrameClient{Dialer: func(context.Context, string) (net.Conn, error) {
		client, server := net.Pipe()
		calls.Add(1)
		go func() {
			defer calls.Done()
			defer server.Close()
			frame, err := listen.ReadFrameFrom(server, 1<<20)
			if err != nil {
				return
			}
			if reply, err := wire.ServeEndpoint(frame, "fixture-config", "", service); err == nil {
				_ = listen.WriteFrameTo(server, reply, 1<<20)
			}
		}()
		return client, nil
	}})
}

func contextSnapshot(families map[string]string) *wire.ReadResult {
	return &wire.ReadResult{Outcome: wire.ReadOutcomeRead, Entries: []wire.Entry{
		{Key: "model_context", Value: &wire.Value{Kind: wire.ValueKindTextMap, TextMap: families}},
		{Key: "nas_store", Value: &wire.Value{Kind: wire.ValueKindText, Text: "share"}},
	}}
}

// CFG-W19 fallback: against a runtime without ObserveKeys, the client follows
// Observe past changes to other keys and answers the named change alone.
func TestObserveKeysFallsBackToObserveFilteredOnChanged(t *testing.T) {
	older := &olderObserver{answers: []wire.ConfigObservationV2{
		{Outcome: wire.ObservationOutcomeV2Changed, Cursor: "c2", Snapshot: contextSnapshot(nil), Changed: []string{"nas_store"}},
		{Outcome: wire.ObservationOutcomeV2Changed, Cursor: "c3", Snapshot: contextSnapshot(map[string]string{"m": "4096"}), Changed: []string{"model_context", "nas_store"}},
	}}
	client := pipeClient(t, withoutObserveKeys{&wire.ConfigObserverV2Dispatcher{Handler: older}})
	names := []string{"model_context"}

	answer, err := client.ObserveTypedKeysContext(context.Background(), names, "c1", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if answer.Outcome != wire.ObservationOutcomeV2Changed || answer.Cursor != "c3" || !slices.Equal(answer.Changed, names) {
		t.Fatalf("fallback answered %s at %q changed %v, want model_context's change at c3", answer.Outcome, answer.Cursor, answer.Changed)
	}
	if answer.Snapshot == nil || len(answer.Snapshot.Entries) != 1 || answer.Snapshot.Entries[0].Key != "model_context" {
		t.Fatalf("fallback snapshot %v, want model_context alone", answer.Snapshot)
	}
	if !slices.Equal(older.cursors, []string{"c1", "c2"}) {
		t.Fatalf("Observe saw cursors %v, want c1 then the other key's c2", older.cursors)
	}

	// Only another key changes and the wait is spent: unchanged at the
	// current cursor, so the next call does not replay it.
	older.answers = []wire.ConfigObservationV2{{Outcome: wire.ObservationOutcomeV2Changed, Cursor: "c4", Snapshot: contextSnapshot(nil), Changed: []string{"nas_store"}}}
	quiet, err := client.ObserveTypedKeysContext(context.Background(), names, "c3", 0)
	if err != nil {
		t.Fatal(err)
	}
	if quiet.Outcome != wire.ObservationOutcomeV2Unchanged || quiet.Cursor != "c4" || quiet.Snapshot != nil {
		t.Fatalf("fallback answered %s at %q, want unchanged at c4", quiet.Outcome, quiet.Cursor)
	}

	// An observation that names no keys counts every key as changed.
	older.answers = []wire.ConfigObservationV2{{Outcome: wire.ObservationOutcomeV2Changed, Cursor: "c5", Snapshot: contextSnapshot(nil)}}
	first, err := client.ObserveTypedKeysContext(context.Background(), names, "", 0)
	if err != nil || first.Outcome != wire.ObservationOutcomeV2Changed || first.Cursor != "c5" || first.Changed != nil {
		t.Fatalf("fallback first read: %s at %q changed %v (%v)", first.Outcome, first.Cursor, first.Changed, err)
	}
}
