package service

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
	configclient "github.com/openabstractions/abstraction-config/go/client"
	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
)

// parkedDeadline is the caller's own deadline in the parked ObserveKeys
// test. A timed wait ends there with an error; a parked one answers
// unchanged. Any length well under the 30 s wire maximum shows it.
const parkedDeadline = 200 * time.Millisecond

// An ObserveKeys of the wire maximum parks on the config host through the
// real client (IPC-A5, WATCH-W5): at the caller's own deadline it reads
// unchanged with no error, and a change to the named key wakes it.
func TestObserveKeysParksOnAKeptSession(t *testing.T) {
	requireProgramProof(t)
	path := filepath.Join(t.TempDir(), "config", "user.json")
	transport := mechanismTestHost(t, path, "model_context")
	self, err := identity.Self()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// A kept session needs the server's identity, as the runtime gives it.
	transport.Server = &listen.ServerExpectation{Principal: self, Program: program}
	settings := configclient.NewWithTransport(transport)
	names := []string{"model_context"}
	first, err := settings.ObserveTypedKeysContext(t.Context(), names, "", 0)
	if err != nil || first.Outcome != wire.ObservationOutcomeV2Changed {
		t.Fatal(first, err)
	}
	short, cancel := context.WithTimeout(t.Context(), parkedDeadline)
	defer cancel()
	quiet, err := settings.ObserveTypedKeysContext(short, names, first.Cursor, configclient.ObserveKeysWait)
	if err != nil || quiet.Outcome != wire.ObservationOutcomeV2Unchanged || quiet.Cursor != first.Cursor {
		t.Fatalf("a parked ObserveKeys at its caller's deadline: %s %q %v", quiet.Outcome, quiet.Cursor, err)
	}
	written := make(chan error, 1)
	go func() {
		time.Sleep(parkedDeadline)
		written <- writeReplacing(path, `{"model_context":{"qwen3.6-35b-a3b":"131072"}}`)
	}()
	woken, err := settings.ObserveTypedKeysContext(t.Context(), names, first.Cursor, configclient.ObserveKeysWait)
	if werr := <-written; werr != nil {
		t.Fatal(werr)
	}
	if err != nil || woken.Outcome != wire.ObservationOutcomeV2Changed || !slices.Equal(woken.Changed, names) {
		t.Fatalf("after model_context changed: %s %v %v", woken.Outcome, woken.Changed, err)
	}
}
