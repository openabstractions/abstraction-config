package service

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
	identity "github.com/openabstractions/abstraction-identity"
)

// appKeyHost is a typed host whose lookup supplies fixture-app.mode while
// declared holds, the way a kept application's Panel manifest supplies it.
func appKeyHost(t *testing.T) (*wire.ConfigReaderV2Client, *wire.ConfigEditorV2Client, *wire.ConfigObserverV2Client, string, *atomic.Bool) {
	t.Helper()
	declared := &atomic.Bool{}
	declared.Store(true)
	lookup := func(_ context.Context, key string) (wire.KeyDescriptor, bool) {
		if key != "fixture-app.mode" || !declared.Load() {
			return wire.KeyDescriptor{}, false
		}
		return wire.KeyDescriptor{Key: key, Kind: wire.ValueKindChoice, Choices: []string{"fast", "careful"},
			Default: &wire.Value{Kind: wire.ValueKindChoice, Choice: "fast"}, Description: "Mode", Group: "fixture-app",
			Apply: wire.ApplyModeLive, LowestLocation: wire.LocationUser}, true
	}
	grant := func(context.Context, *identity.Peer, string) error { return nil }
	logsDefault := func(string) (*wire.Value, error) { return &wire.Value{Kind: wire.ValueKindBytes, Bytes: 1 << 30}, nil }
	transport, _, path := typedTestHost(t, TypedOptions{ReadPolicy: grant, KeyLookup: lookup, DynamicDefault: logsDefault})
	return wire.NewConfigReaderV2Client(transport), wire.NewConfigEditorV2Client(transport), wire.NewConfigObserverV2Client(transport), path, declared
}

func noAppKey(t *testing.T, what string, entries []wire.Entry, refused []wire.KeyRefusal) {
	t.Helper()
	for _, entry := range entries {
		if strings.HasPrefix(entry.Key, "fixture-app.") {
			t.Fatalf("%s lists the app key %s", what, entry.Key)
		}
	}
	for _, refusal := range refused {
		if strings.HasPrefix(refusal.Key, "fixture-app.") {
			t.Fatalf("%s refuses the app key %s", what, refusal.Key)
		}
	}
}

// Ruling 2026-11-27 panel-declarations, ruling 1 on a real config host:
// Read(names), ObserveKeys and ReplaceUser serve an app key the lookup
// supplies, Describe, Read() and Observe serve the catalogue alone, and the
// key is unknown once the lookup stops supplying it.
func TestTypedAppKeyIsServedByNameAlone(t *testing.T) {
	reader, editor, observer, _, declared := appKeyHost(t)

	first, err := reader.Read([]string{"fixture-app.mode"})
	if err != nil || first.Outcome != wire.ReadOutcomeRead || len(first.Entries) != 1 || len(first.Refused) != 0 {
		t.Fatal(first, err)
	}
	if entry := first.Entries[0]; entry.Key != "fixture-app.mode" || entry.Value.Choice != "fast" || entry.Origin.State != wire.KeyState("default") {
		t.Fatal("an app key does not read its default", entry)
	}

	user, err := editor.ReadUser()
	if err != nil || user.Snapshot == nil {
		t.Fatal(user, err)
	}
	noAppKey(t, "ReadUser", user.Snapshot.Entries, nil)
	bad, err := editor.ReplaceUser(user.Snapshot.Revision, []wire.Change{{Key: "fixture-app.mode", Set: &wire.Value{Kind: wire.ValueKindChoice, Choice: "reckless"}}})
	if err != nil || bad.Outcome != wire.ReplaceOutcomeInvalid || len(bad.Refused) != 1 || bad.Refused[0].Reason != "out_of_range" {
		t.Fatal("an unknown choice was not refused", bad, err)
	}
	set, err := editor.ReplaceUser(user.Snapshot.Revision, []wire.Change{{Key: "fixture-app.mode", Set: &wire.Value{Kind: wire.ValueKindChoice, Choice: "careful"}}})
	if err != nil || set.Outcome != wire.ReplaceOutcomeApplied || set.Snapshot == nil {
		t.Fatal(set, err)
	}
	noAppKey(t, "ReplaceUser's snapshot", set.Snapshot.Entries, nil)
	read, err := reader.Read([]string{"fixture-app.mode", "messages_start_notes"})
	if err != nil || read.Outcome != wire.ReadOutcomeRead || len(read.Entries) != 2 {
		t.Fatal(read, err)
	}
	if entry := read.Entries[1]; entry.Key != "fixture-app.mode" || entry.Value.Choice != "careful" || entry.Origin.Location != wire.LocationUser {
		t.Fatal("an app key set by ReplaceUser does not read back with origin user", entry)
	}

	describe, err := reader.Describe()
	if err != nil || describe.Outcome != wire.ReadOutcomeRead || len(describe.Descriptors) != len(wire.ConfigKeyDescriptors()) {
		t.Fatal(describe, err)
	}
	for _, d := range describe.Descriptors {
		if strings.HasPrefix(d.Key, "fixture-app.") {
			t.Fatal("Describe lists an app key")
		}
	}
	whole, err := reader.Read(nil)
	if err != nil || whole.Outcome != wire.ReadOutcomeRead || len(whole.IgnoredFields) != 0 {
		t.Fatal(whole, err)
	}
	noAppKey(t, "Read()", whole.Entries, whole.Refused)
	observed, err := observer.Observe("", 0)
	if err != nil || observed.Outcome != wire.ObservationOutcomeV2Changed || observed.Snapshot == nil {
		t.Fatal(observed, err)
	}
	noAppKey(t, "Observe", observed.Snapshot.Entries, observed.Snapshot.Refused)

	named, err := observer.ObserveKeys([]string{"fixture-app.mode"}, "", 0)
	if err != nil || named.Outcome != wire.ObservationOutcomeV2Changed || named.Snapshot == nil || len(named.Snapshot.Entries) != 1 || named.Snapshot.Entries[0].Value.Choice != "careful" {
		t.Fatal("ObserveKeys does not serve an app key", named, err)
	}

	// The app is removed: its key reads as unknown, and an edit refuses it.
	declared.Store(false)
	gone, err := reader.Read([]string{"fixture-app.mode"})
	if err != nil || len(gone.Entries) != 0 || len(gone.Refused) != 1 || gone.Refused[0].Reason != wire.KeyRefusalReasonUnknownKey {
		t.Fatal("a removed app's key still reads", gone, err)
	}
	refused, err := editor.ReplaceUser(set.Snapshot.Revision, []wire.Change{{Key: "fixture-app.mode", Set: &wire.Value{Kind: wire.ValueKindChoice, Choice: "fast"}}})
	if err != nil || refused.Outcome != wire.ReplaceOutcomeInvalid || len(refused.Refused) != 1 || refused.Refused[0].Reason != "unknown_key" {
		t.Fatal("a removed app's key was written", refused, err)
	}
	unknown, err := observer.ObserveKeys([]string{"fixture-app.mode"}, "", 0)
	if err != nil || unknown.Snapshot == nil || len(unknown.Snapshot.Refused) != 1 || unknown.Snapshot.Refused[0].Reason != wire.KeyRefusalReasonUnknownKey {
		t.Fatal("ObserveKeys still serves a removed app's key", unknown, err)
	}
}

// A caller refused an app key reads not_granted whether or not the key is
// declared, and its refused names never reach the lookup: the answer tells
// it nothing about which apps are registered.
func TestTypedAppKeyRefusedCallerLearnsNothing(t *testing.T) {
	var looked atomic.Int32
	lookup := func(_ context.Context, key string) (wire.KeyDescriptor, bool) {
		looked.Add(1)
		return wire.KeyDescriptor{Key: key, Kind: wire.ValueKindBoolean, Default: &wire.Value{Kind: wire.ValueKindBoolean}, Description: "On",
			Group: "fixture-app", Apply: wire.ApplyModeLive, LowestLocation: wire.LocationUser}, key == "fixture-app.on"
	}
	refuse := func(_ context.Context, _ *identity.Peer, key string) error {
		if strings.Contains(key, ".") {
			return ErrKeyNotDesignated
		}
		return nil
	}
	transport, _, _ := typedTestHost(t, TypedOptions{ReadPolicy: refuse, KeyLookup: lookup})
	reader := wire.NewConfigReaderV2Client(transport)
	observer := wire.NewConfigObserverV2Client(transport)
	read, err := reader.Read([]string{"fixture-app.on", "fixture-app.off", "no_such_key"})
	if err != nil || len(read.Entries) != 0 || len(read.Refused) != 3 {
		t.Fatal(read, err)
	}
	reasons := map[string]wire.KeyRefusalReason{}
	for _, r := range read.Refused {
		reasons[r.Key] = r.Reason
	}
	if reasons["fixture-app.on"] != wire.KeyRefusalReasonNotGranted || reasons["fixture-app.off"] != wire.KeyRefusalReasonNotGranted || reasons["no_such_key"] != wire.KeyRefusalReasonUnknownKey {
		t.Fatal("a refused caller tells declared from undeclared app keys", reasons)
	}
	if _, err := observer.ObserveKeys([]string{"fixture-app.on"}, "", 0); err != nil {
		t.Fatal(err)
	}
	if n := looked.Load(); n != 0 {
		t.Fatalf("a refused caller's names reached the lookup %d times", n)
	}
}
