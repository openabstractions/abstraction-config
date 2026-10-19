package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	casapi "github.com/openabstractions/abstraction-cas/go/api"
	config "github.com/openabstractions/abstraction-config/go"
	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	watch "github.com/openabstractions/abstraction-watch/go"
)

// CFG-W1 on a local folder: Describe names the platform's notification, and
// each changed observation names the one key another writer changed.
func TestTypedObserverNamesItsMechanismAndChangedKeysOnALocalFolder(t *testing.T) {
	requireProgramProof(t)
	path := filepath.Join(t.TempDir(), "config", "user.json")
	transport := mechanismTestHost(t, path)
	requireMechanism(t, transport, wire.Mechanism(watch.DirsDeclared()))
	requireChangedKeys(t, transport, path)
}

// mechanismTestHost serves a real config service whose user file is path,
// observed through FileObservation as the runtime does. It grants nas_store
// and messages_start_notes, and each granted key; every other key is a
// stable refusal.
func mechanismTestHost(t *testing.T, path string, granted ...string) listen.FrameClient {
	t.Helper()
	endpoint := listen.Endpoint(fmt.Sprintf("config-mechanism-%d-%d", os.Getpid(), serial.Add(1)))
	h, err := ListenWithStore(endpoint, casapi.BoundedFileStore{MaxBytes: config.MaxUserFileBytes}, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.OmitMachineRung(); err != nil {
		t.Fatal(err)
	}
	grant := func(_ context.Context, _ *identity.Peer, key string) error {
		if key == "nas_store" || key == "messages_start_notes" || slices.Contains(granted, key) {
			return nil
		}
		return errors.New("fixture key not granted")
	}
	if err := h.EnableTypedConfig(TypedOptions{ReadPolicy: grant}); err != nil {
		t.Fatal(err)
	}
	if err := h.EnableObservation(FileObservation(path)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- h.Serve(context.Background()) }()
	t.Cleanup(func() {
		h.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("config host did not stop")
		}
	})
	return listen.FrameClient{Endpoint: endpoint, Timeout: 20 * time.Second, MaxFrame: 1 << 20}
}

func requireMechanism(t *testing.T, transport listen.FrameClient, want wire.Mechanism) {
	t.Helper()
	described, err := wire.NewConfigReaderV2Client(transport).Describe()
	if err != nil || described.Outcome != wire.ReadOutcomeRead {
		t.Fatal(described.Outcome, err)
	}
	if described.Mechanism == nil || *described.Mechanism != want {
		t.Fatalf("Describe mechanism = %v, want %s", described.Mechanism, want)
	}
}

// requireChangedKeys writes the user file the way another process does and
// expects each observation to name exactly the key that write changed.
func requireChangedKeys(t *testing.T, transport listen.FrameClient, path string) {
	t.Helper()
	observer := wire.NewConfigObserverV2Client(transport)
	first, err := observer.Observe("", 0)
	if err != nil || first.Outcome != wire.ObservationOutcomeV2Changed || first.Snapshot == nil {
		t.Fatal(first, err)
	}
	if first.Changed != nil {
		t.Fatalf("a first read names changed keys %v; with no prior snapshot every key is new", first.Changed)
	}
	cursor := first.Cursor
	for _, step := range []struct {
		content string
		changed []string
	}{
		{`{"nas_store":"first-share"}`, []string{"nas_store"}},
		{`{"nas_store":"first-share","messages_start_notes":true}`, []string{"messages_start_notes"}},
		{`{"messages_start_notes":true}`, []string{"nas_store"}},
	} {
		// The write lands while Observe waits, so the source's signal wakes it.
		written := make(chan error, 1)
		go func() {
			time.Sleep(300 * time.Millisecond)
			written <- writeReplacing(path, step.content)
		}()
		answer, err := observer.Observe(cursor, observeWaitMillis)
		if err := <-written; err != nil {
			t.Fatal(err)
		}
		if err != nil {
			t.Fatal(err)
		}
		if answer.Outcome != wire.ObservationOutcomeV2Changed || answer.Snapshot == nil {
			t.Fatalf("after %s: outcome %s, want changed", step.content, answer.Outcome)
		}
		if !slices.Equal(answer.Changed, step.changed) {
			t.Fatalf("after %s: changed = %v, want %v", step.content, answer.Changed, step.changed)
		}
		cursor = answer.Cursor
	}
	quiet, err := observer.Observe(cursor, 0)
	if err != nil || quiet.Outcome != wire.ObservationOutcomeV2Unchanged || quiet.Changed != nil {
		t.Fatal(quiet, err)
	}
}

// observeWaitMillis is how long an Observe in these tests waits for a change;
// a write lands within a second of the start, leaving the rest as margin.
const observeWaitMillis = 15000

// writeReplacing replaces path in one rename, so no read sees a partial file.
// On a share the replace is denied while the observer's poll has path open,
// since SMB has no POSIX rename; the writer retries the denial for as long as
// an Observe in these tests waits, as OA's own cas writers do.
func writeReplacing(path, content string) error {
	temporary := path + ".writing"
	if err := os.WriteFile(temporary, []byte(content), 0o600); err != nil {
		return err
	}
	deadline := time.Now().Add(observeWaitMillis * time.Millisecond)
	for {
		err := os.Rename(temporary, path)
		if err == nil || !errors.Is(err, fs.ErrPermission) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(time.Millisecond)
	}
}
