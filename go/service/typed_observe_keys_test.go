package service

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
)

// observeKeysWhile calls ObserveKeys for names and writes content to path
// 300 ms into the wait, the way another process writes the user file.
func observeKeysWhile(t *testing.T, observer *wire.ConfigObserverV2Client, path, content string, names []string, cursor string, waitMS int64) (wire.ConfigObservationV2, time.Duration) {
	t.Helper()
	written := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		written <- writeReplacing(path, content)
	}()
	started := time.Now()
	answer, err := observer.ObserveKeys(names, cursor, waitMS)
	elapsed := time.Since(started)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	return answer, elapsed
}

// requireNamedOnly fails unless the snapshot holds model_context alone.
func requireNamedOnly(t *testing.T, answer wire.ConfigObservationV2) {
	t.Helper()
	if answer.Snapshot == nil {
		t.Fatalf("%s carries no snapshot", answer.Outcome)
	}
	for _, entry := range answer.Snapshot.Entries {
		if entry.Key != "model_context" {
			t.Fatalf("the snapshot holds %s, which was not named", entry.Key)
		}
	}
	for _, refused := range answer.Snapshot.Refused {
		if refused.Key != "model_context" {
			t.Fatalf("the snapshot refuses %s, which was not named", refused.Key)
		}
	}
	if len(answer.Snapshot.Entries) != 1 {
		t.Fatalf("the snapshot holds %d entries, want model_context's", len(answer.Snapshot.Entries))
	}
}

// CFG-W19 on a real config host: an observer of model_context is not woken
// by a change to another key, answers unchanged with the current cursor at
// the wait's end, and is woken by a change to model_context.
func TestObserveKeysWakesOnlyForANamedKey(t *testing.T) {
	requireProgramProof(t)
	path := filepath.Join(t.TempDir(), "config", "user.json")
	observer := wire.NewConfigObserverV2Client(mechanismTestHost(t, path, "model_context"))
	names := []string{"model_context"}

	first, err := observer.ObserveKeys(names, "", 0)
	if err != nil || first.Outcome != wire.ObservationOutcomeV2Changed {
		t.Fatal(first, err)
	}
	requireNamedOnly(t, first)
	if first.Changed != nil {
		t.Fatalf("a first read names changed keys %v", first.Changed)
	}

	// Another key changes while the observer waits: it sleeps out its wait.
	quiet, elapsed := observeKeysWhile(t, observer, path, `{"messages_start_notes":true}`, names, first.Cursor, 3000)
	if quiet.Outcome != wire.ObservationOutcomeV2Unchanged || quiet.Snapshot != nil || quiet.Changed != nil {
		t.Fatalf("after another key changed: %s %v %v, want unchanged", quiet.Outcome, quiet.Snapshot, quiet.Changed)
	}
	if elapsed < 2500*time.Millisecond {
		t.Fatalf("another key's change woke the observer after %s", elapsed)
	}
	if quiet.Cursor == first.Cursor || quiet.Cursor == "" {
		t.Fatal("unchanged kept the old cursor; the next call would replay the other key's change")
	}
	// The current cursor is the revision Observe answers too.
	same, err := observer.Observe(quiet.Cursor, 0)
	if err != nil || same.Outcome != wire.ObservationOutcomeV2Unchanged {
		t.Fatalf("Observe of ObserveKeys' current cursor: %s %v, want unchanged", same.Outcome, err)
	}

	// model_context changes while the observer waits: it wakes at once.
	woken, elapsed := observeKeysWhile(t, observer, path, `{"messages_start_notes":true,"model_context":{"qwen3.6-35b-a3b":"131072"}}`, names, quiet.Cursor, 15000)
	if woken.Outcome != wire.ObservationOutcomeV2Changed || !slices.Equal(woken.Changed, names) {
		t.Fatalf("after model_context changed: %s changed %v", woken.Outcome, woken.Changed)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("model_context's change took %s to wake the observer", elapsed)
	}
	requireNamedOnly(t, woken)
	if got := woken.Snapshot.Entries[0].Value; got == nil || got.TextMap["qwen3.6-35b-a3b"] != "131072" {
		t.Fatalf("model_context reads %v", got)
	}
}

// CFG-W19: each method accepts the other's cursor, and the changed keys
// carry across them.
func TestObserveKeysAndObserveShareOneCursor(t *testing.T) {
	requireProgramProof(t)
	path := filepath.Join(t.TempDir(), "config", "user.json")
	observer := wire.NewConfigObserverV2Client(mechanismTestHost(t, path, "model_context"))
	names := []string{"model_context"}

	keys, err := observer.ObserveKeys(names, "", 0)
	if err != nil || keys.Outcome != wire.ObservationOutcomeV2Changed {
		t.Fatal(keys, err)
	}
	// Observe takes ObserveKeys' cursor and names the key that changed since.
	written := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		written <- writeReplacing(path, `{"nas_store":"first-share"}`)
	}()
	all, err := observer.Observe(keys.Cursor, 15000)
	if werr := <-written; werr != nil {
		t.Fatal(werr)
	}
	if err != nil || all.Outcome != wire.ObservationOutcomeV2Changed || !slices.Equal(all.Changed, []string{"nas_store"}) {
		t.Fatalf("Observe from ObserveKeys' cursor: %s changed %v %v", all.Outcome, all.Changed, err)
	}
	// ObserveKeys takes Observe's cursor: nothing named changed since.
	held, err := observer.ObserveKeys(names, all.Cursor, 0)
	if err != nil || held.Outcome != wire.ObservationOutcomeV2Unchanged || held.Cursor != all.Cursor {
		t.Fatalf("ObserveKeys from Observe's cursor: %s %v", held.Outcome, err)
	}
	// And a named change since Observe's cursor is named.
	woken, _ := observeKeysWhile(t, observer, path, `{"nas_store":"first-share","model_context":{"m":"4096"}}`, names, all.Cursor, 15000)
	if woken.Outcome != wire.ObservationOutcomeV2Changed || !slices.Equal(woken.Changed, names) {
		t.Fatalf("ObserveKeys from Observe's cursor after model_context changed: %s changed %v", woken.Outcome, woken.Changed)
	}
}

// ObserveKeys answers a name outside the catalogue as unknown_key. An empty
// list is refused by the codec or answered invalid.
func TestObserveKeysNamesBounds(t *testing.T) {
	requireProgramProof(t)
	path := filepath.Join(t.TempDir(), "config", "user.json")
	observer := wire.NewConfigObserverV2Client(mechanismTestHost(t, path, "model_context"))
	answer, err := observer.ObserveKeys([]string{"model_context", "no_such_key"}, "", 0)
	if err != nil || answer.Outcome != wire.ObservationOutcomeV2Changed || answer.Snapshot == nil {
		t.Fatal(answer, err)
	}
	if refused := answer.Snapshot.Refused; len(refused) != 1 || refused[0].Key != "no_such_key" || refused[0].Reason != wire.KeyRefusalReasonUnknownKey {
		t.Fatalf("refused %v, want no_such_key as unknown_key", refused)
	}
	if empty, err := observer.ObserveKeys(nil, "", 0); err == nil && empty.Outcome != wire.ObservationOutcomeV2Invalid {
		t.Fatalf("an empty name list answered %s", empty.Outcome)
	}
}
