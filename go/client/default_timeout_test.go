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

// The observation wrapper still supplies a margin for a positive wait.
// A longer transport limit or a zero wait keeps the base transport limit.
func TestObserveCallLimitCoversItsWait(t *testing.T) {
	short := NewWithTransport(listen.FrameClient{Endpoint: "endpoint"}).transport
	if got := observeTransport(short, 25000).Timeout; got != 25*time.Second+listen.DefaultFrameTimeout {
		t.Fatalf("a 25 s observation waits %v", got)
	}
	if got := observeTransport(short, 0).Timeout; got != 0 {
		t.Fatalf("a zero wait waits %v", got)
	}
	long := listen.FrameClient{Endpoint: "endpoint", Timeout: time.Minute}
	if got := observeTransport(long, 25000).Timeout; got != time.Minute {
		t.Fatalf("an explicit longer limit became %v", got)
	}
	if short.Timeout != 0 {
		t.Fatal("deriving an observation's limit changed the client's own")
	}
}
