package client

import (
	"testing"
	"time"

	"github.com/openabstractions/abstraction-identity/listen"
)

// The transport retains the timeout its caller supplied.
func TestClientsRetainCallerTimeout(t *testing.T) {
	endpoint := listen.FrameClient{Endpoint: "endpoint"}
	for name, got := range map[string]time.Duration{
		"reader":   NewWithTransport(endpoint).transport.Timeout,
		"editor":   NewEditorWithTransport(endpoint).transport.Timeout,
		"observer": NewObserverWithTransport(endpoint).transport.Timeout,
	} {
		if got != 0 {
			t.Fatalf("%s supplied a timeout of %v", name, got)
		}
	}
	if got := NewWithTransport(listen.FrameClient{Endpoint: "endpoint", Timeout: time.Second}).transport.Timeout; got != time.Second {
		t.Fatalf("an explicit timeout became %v", got)
	}
}

// An observation adds its wait to a caller's limit; a client without a limit
// keeps none.
func TestObserveCallLimitCoversItsWait(t *testing.T) {
	none := NewWithTransport(listen.FrameClient{Endpoint: "endpoint"}).transport
	if got := observeTransport(none, 25000).Timeout; got != 0 {
		t.Fatalf("a 25 s observation without a caller limit got %v", got)
	}
	caller := listen.FrameClient{Endpoint: "endpoint", Timeout: time.Minute}
	if got := observeTransport(caller, 25000).Timeout; got != time.Minute+25*time.Second {
		t.Fatalf("a caller's minute with a 25 s observation became %v", got)
	}
	if got := observeTransport(caller, 0).Timeout; got != time.Minute {
		t.Fatalf("a zero wait changed the caller's limit to %v", got)
	}
	if caller.Timeout != time.Minute {
		t.Fatal("deriving an observation's limit changed the client's own")
	}
}
