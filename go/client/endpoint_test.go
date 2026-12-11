package client

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/openabstractions/abstraction-identity/listen"
)

// A client bound to no endpoint refuses every call before any I/O.
func TestEmptyEndpointRefusesBeforeIO(t *testing.T) {
	reader := NewWithTransport(listen.FrameClient{})
	editor := NewEditorWithTransport(listen.FrameClient{})
	observer := NewObserverWithTransport(listen.FrameClient{})
	dialed := false
	dial := func(context.Context, string) (net.Conn, error) {
		dialed = true
		return nil, errors.New("unexpected dial")
	}
	reader.transport.Dialer, editor.transport.Dialer, observer.transport.Dialer = dial, dial, dial
	if _, err := reader.Read(RunOverrides{}); err == nil {
		t.Fatal("reader read without an endpoint")
	}
	if _, err := editor.ReadUser(); err == nil {
		t.Fatal("editor read without an endpoint")
	}
	if _, err := observer.ObserveContext(context.Background(), RunOverrides{}, "", 0); err == nil {
		t.Fatal("observer observed without an endpoint")
	}
	if dialed {
		t.Fatal("a client without an endpoint dialed")
	}
}
