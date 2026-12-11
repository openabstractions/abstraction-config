package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	casapi "github.com/openabstractions/abstraction-cas/go/api"
	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
)

// appKeyDescriptors are the descriptors an application's kept Panel
// manifest yields (ruling 2026-11-27 panel-declarations, ruling 1).
func appKeyDescriptors() map[string]wire.KeyDescriptor {
	return map[string]wire.KeyDescriptor{
		"fixture-app.mode": {Key: "fixture-app.mode", Kind: wire.ValueKindChoice, Choices: []string{"fast", "careful"},
			Default: &wire.Value{Kind: wire.ValueKindChoice, Choice: "fast"}, Description: "Mode", Group: "fixture-app",
			Apply: wire.ApplyModeLive, LowestLocation: wire.LocationUser},
		"fixture-app.depth": {Key: "fixture-app.depth", Kind: wire.ValueKindInteger, Range: &wire.ValueRange{Min: 1, Max: 8},
			Default: &wire.Value{Kind: wire.ValueKindInteger, Integer: 2}, Description: "Depth", Group: "fixture-app",
			Apply: wire.ApplyModeLive, LowestLocation: wire.LocationUser, Lockable: true},
	}
}

// appKeySources is a user and machine record with a lookup the test can
// stop, the way an application's removal stops it.
func appKeySources(t *testing.T) (*TypedSources, *bool) {
	t.Helper()
	dir := t.TempDir()
	declared := true
	sources := &TypedSources{UserStore: casapi.BoundedFileStore{MaxBytes: MaxUserFileBytes}, UserPath: filepath.Join(dir, "user"), MachinePath: filepath.Join(dir, "machine")}
	sources.DynamicDefault = func(string) (*wire.Value, error) { return &wire.Value{Kind: wire.ValueKindBytes, Bytes: 1 << 30}, nil }
	sources.Lookup = func(key string) (wire.KeyDescriptor, bool) {
		d, ok := appKeyDescriptors()[key]
		return d, ok && declared
	}
	return sources, &declared
}

func trustAll(string) error { return nil }

func appKeyEntries(t *testing.T, sources *TypedSources, names ...string) []wire.Entry {
	t.Helper()
	asked := map[string]bool{}
	for _, name := range names {
		asked[name] = true
	}
	if names == nil {
		asked = nil
	}
	entries, err := sources.readKeysWithTrust(asked, trustAll)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func refusedFor(t *testing.T, err error, key, reason string) {
	t.Helper()
	var problem *KeyError
	if !errors.As(err, &problem) || problem.Key != key || problem.Reason != reason {
		t.Fatalf("%s: got %v, want %s", key, err, reason)
	}
}

func TestLookedUpKeyReadsWritesAndValidatesByName(t *testing.T) {
	sources, _ := appKeySources(t)
	if entry := typedEntry(t, appKeyEntries(t, sources, "fixture-app.mode"), "fixture-app.mode"); entry.Value.Choice != "fast" || entry.Origin.State != wire.KeyState("default") || entry.Origin.Location != wire.Location(0) {
		t.Fatal("an app key does not read its default", entry)
	}

	user, err := ReadTypedUserStore(sources.UserStore, sources.UserPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct {
		change wire.Change
		reason string
	}{
		{wire.Change{Key: "fixture-app.mode", Set: &wire.Value{Kind: wire.ValueKindText, Text: "fast"}}, "wrong_kind"},
		{wire.Change{Key: "fixture-app.mode", Set: &wire.Value{Kind: wire.ValueKindChoice, Choice: "reckless"}}, "out_of_range"},
		{wire.Change{Key: "fixture-app.depth", Set: &wire.Value{Kind: wire.ValueKindInteger, Integer: 9}}, "out_of_range"},
		{wire.Change{Key: "fixture-app.undeclared", Set: &wire.Value{Kind: wire.ValueKindBoolean, Boolean: true}}, "unknown_key"},
	} {
		refusedFor(t, sources.checkChangesWithTrust([]wire.Change{bad.change}, trustAll), bad.change.Key, bad.reason)
		_, applied, err := sources.ReplaceUser(user.Revision, []wire.Change{bad.change})
		refusedFor(t, err, bad.change.Key, bad.reason)
		if applied {
			t.Fatal("a refused change was applied", bad.change)
		}
	}

	set := []wire.Change{{Key: "fixture-app.mode", Set: &wire.Value{Kind: wire.ValueKindChoice, Choice: "careful"}}, {Key: "messages_start_notes", Set: &wire.Value{Kind: wire.ValueKindBoolean, Boolean: true}}}
	if err := sources.checkChangesWithTrust(set, trustAll); err != nil {
		t.Fatal(err)
	}
	after, applied, err := sources.ReplaceUser(user.Revision, set)
	if err != nil || !applied {
		t.Fatal(after, applied, err)
	}
	entry := typedEntry(t, appKeyEntries(t, sources, "fixture-app.mode"), "fixture-app.mode")
	if entry.Value.Choice != "careful" || entry.Origin.State != wire.KeyState("set") || entry.Origin.Location != wire.LocationUser || entry.Origin.Path != sources.UserPath {
		t.Fatal("an app key set by ReplaceUser does not read back from the user location", entry)
	}

	// A second edit rewrites the stored member, and the revision follows it.
	again, applied, err := sources.ReplaceUser(after.Revision, []wire.Change{{Key: "fixture-app.mode", Set: &wire.Value{Kind: wire.ValueKindChoice, Choice: "fast"}}})
	if err != nil || !applied || again.Revision == after.Revision {
		t.Fatal(again, applied, err)
	}
	if entry := typedEntry(t, appKeyEntries(t, sources, "fixture-app.mode"), "fixture-app.mode"); entry.Value.Choice != "fast" || entry.Origin.State != wire.KeyState("set") {
		t.Fatal("a second edit kept the first value", entry)
	}
}

func TestLookedUpKeyHonoursAMachineLockWhenLockable(t *testing.T) {
	sources, _ := appKeySources(t)
	if err := os.WriteFile(sources.UserPath, []byte(`{"fixture-app.depth":3,"fixture-app.mode":"careful"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sources.MachinePath, []byte(`{"fixture-app.depth":5,"fixture-app.mode":"fast"}`), 0600); err != nil {
		t.Fatal(err)
	}
	entries := appKeyEntries(t, sources, "fixture-app.depth", "fixture-app.mode")
	if locked := typedEntry(t, entries, "fixture-app.depth"); locked.Value.Integer != 5 || locked.Origin.State != wire.KeyState("locked") || locked.Origin.Location != wire.LocationMachine || len(locked.Origin.Shadowed) != 1 {
		t.Fatal("a lockable app key set on the machine is not locked", locked)
	}
	if open := typedEntry(t, entries, "fixture-app.mode"); open.Value.Choice != "careful" || open.Origin.State != wire.KeyState("set") || open.Origin.Location != wire.LocationUser {
		t.Fatal("an app key that is not lockable took the machine value over the user's", open)
	}
	refusedFor(t, sources.checkChangesWithTrust([]wire.Change{{Key: "fixture-app.depth", Set: &wire.Value{Kind: wire.ValueKindInteger, Integer: 4}}}, trustAll), "fixture-app.depth", "locked:machine")
	if err := sources.checkChangesWithTrust([]wire.Change{{Key: "fixture-app.mode", Set: &wire.Value{Kind: wire.ValueKindChoice, Choice: "fast"}}}, trustAll); err != nil {
		t.Fatal("an app key that is not lockable refused its edit", err)
	}
}

func TestLookedUpKeyStaysOutOfTheCatalogueAndOutlivesItsApplication(t *testing.T) {
	sources, declared := appKeySources(t)
	user, err := ReadTypedUserStore(sources.UserStore, sources.UserPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, applied, err := sources.ReplaceUser(user.Revision, []wire.Change{{Key: "fixture-app.mode", Set: &wire.Value{Kind: wire.ValueKindChoice, Choice: "careful"}}}); err != nil || !applied {
		t.Fatal(applied, err)
	}
	stored, err := os.ReadFile(sources.UserPath)
	if err != nil {
		t.Fatal(err)
	}

	// The whole catalogue and the user snapshot list catalogue keys alone,
	// and a kept app's stored key is no ignored field.
	whole, err := sources.readSnapshotWithTrust(nil, trustAll)
	if err != nil {
		t.Fatal(err)
	}
	if len(whole.Entries) != len(wire.ConfigKeyDescriptors()) || len(whole.IgnoredFields) != 0 {
		t.Fatal("a read of the whole catalogue lists an app key", whole)
	}
	user, err = ReadTypedUserStore(sources.UserStore, sources.UserPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range user.Entries {
		if strings.HasPrefix(entry.Key, "fixture-app.") {
			t.Fatal("ReadUser lists an app key", entry)
		}
	}

	// The app is removed: its key is unknown and its bytes stay.
	*declared = false
	if entries := appKeyEntries(t, sources, "fixture-app.mode"); len(entries) != 0 {
		t.Fatal("a removed app's key still reads", entries)
	}
	_, applied, err := sources.ReplaceUser(user.Revision, []wire.Change{{Key: "fixture-app.mode", Set: &wire.Value{Kind: wire.ValueKindChoice, Choice: "fast"}}})
	refusedFor(t, err, "fixture-app.mode", "unknown_key")
	if applied {
		t.Fatal("a removed app's key was written")
	}
	diagnosed, err := sources.readSnapshotWithTrust(nil, trustAll)
	if err != nil {
		t.Fatal(err)
	}
	if len(diagnosed.IgnoredFields) != 1 || diagnosed.IgnoredFields[0].NameExcerpt != "fixture-app.mode" || diagnosed.IgnoredFields[0].Reason != wire.IgnoredFieldReason("unknown_key") {
		t.Fatal("a removed app's stored key is not diagnosed as unknown", diagnosed.IgnoredFields)
	}
	if _, applied, err := sources.ReplaceUser(user.Revision, []wire.Change{{Key: "messages_start_notes", Set: &wire.Value{Kind: wire.ValueKindBoolean, Boolean: false}}}); err != nil || !applied {
		t.Fatal(applied, err)
	}
	kept, err := os.ReadFile(sources.UserPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stored), `"fixture-app.mode": "careful"`) || !strings.Contains(string(kept), `"fixture-app.mode": "careful"`) {
		t.Fatalf("a removed app's stored bytes did not survive an edit:\n%s\n%s", stored, kept)
	}

	// The app returns, and its stored value reads again.
	*declared = true
	if entry := typedEntry(t, appKeyEntries(t, sources, "fixture-app.mode"), "fixture-app.mode"); entry.Value.Choice != "careful" || entry.Origin.Location != wire.LocationUser {
		t.Fatal(entry)
	}
}

func TestACatalogueKeyWinsOverALookedUpKey(t *testing.T) {
	lookup := KeyLookup(func(key string) (wire.KeyDescriptor, bool) {
		return wire.KeyDescriptor{Key: key, Kind: wire.ValueKindBoolean, Default: &wire.Value{Kind: wire.ValueKindBoolean}, Apply: wire.ApplyModeLive}, true
	})
	d, ok := lookup.Descriptor("download.archive_folder")
	if !ok || d.Kind != wire.ValueKindText {
		t.Fatal("a looked-up key displaced the catalogue's descriptor", d)
	}
	// A looked-up descriptor without a valid default serves nothing.
	broken := KeyLookup(func(key string) (wire.KeyDescriptor, bool) {
		return wire.KeyDescriptor{Key: key, Kind: wire.ValueKindInteger, Range: &wire.ValueRange{Min: 1, Max: 2}, Default: &wire.Value{Kind: wire.ValueKindInteger, Integer: 9}, Apply: wire.ApplyModeLive}, true
	})
	if _, ok := broken.Descriptor("fixture-app.depth"); ok {
		t.Fatal("a descriptor whose default is out of range served")
	}
}
