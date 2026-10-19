//go:build oa_identitytest

package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	config "github.com/openabstractions/abstraction-config/go"
	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/identitytest"
)

// boxConfigPeers are a boxed program and the same program outside every box,
// both of the account the host belongs to.
func boxConfigPeers(t *testing.T) (boxed, plain *identity.Peer) {
	t.Helper()
	image := filepath.Join(t.TempDir(), "app.exe")
	if err := os.WriteFile(image, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	peers := identitytest.New(t,
		identitytest.Facts{User: identity.User{Kind: "windows", SID: "fixture-owner", Container: identity.Container{Kind: "appcontainer", ID: "S-1-15-2-1-2-3-4-5-6-7", Box: "app/0123456789abcdef"}}, Path: image},
		identitytest.Facts{User: identity.User{Kind: "windows", SID: "fixture-owner"}, Path: image})
	return peers[0], peers[1]
}

// A box never replaces the person's settings, whatever rules name: editing
// them is an operator's act (box admission ruling §3 condition 2), and they
// name the job store, log file and log service that programs outside the
// box open (§3 condition 3). The unboxed program's edits apply as before.
func TestBoxedCallerCannotNameConfigLocations(t *testing.T) {
	isolated(t)
	h, _ := host(t, func(h *Host) { h.owner = "fixture-owner" })
	boxed, plain := boxConfigPeers(t)
	ctx := context.Background()
	revision := func() string {
		s, err := config.ReadUserStore(h.userStore, h.userPath)
		if err != nil {
			t.Fatal(err)
		}
		return s.Revision
	}
	typedRevision := func() string {
		s, err := config.ReadTypedUserStore(h.userStore, h.userPath)
		if err != nil {
			t.Fatal(err)
		}
		return s.Revision
	}
	outside := filepath.Join(t.TempDir(), "outside")

	refused, err := h.replaceUser(ctx, boxed, revision(), wire.UserSettings{LogSink: outside})
	if err != nil || refused.Outcome != wire.UserReplaceOutcomeForbidden {
		t.Fatalf("boxed editor@1 replacement = %+v, %v", refused, err)
	}
	if s, err := config.ReadUserStore(h.userStore, h.userPath); err != nil || s.Values.LogSink != "" {
		t.Fatalf("boxed replacement wrote %+v, %v", s.Values, err)
	}

	typed, err := h.replaceTypedUser(ctx, boxed, typedRevision(), []wire.Change{{Key: "nas_store", Set: &wire.Value{Kind: wire.ValueKindText, Text: outside}}})
	if err != nil || typed.Outcome != wire.ReplaceOutcomeNotPermitted || typed.Refusal == nil {
		t.Fatalf("boxed typed nas_store = %+v, %v", typed, err)
	}
	if s, err := config.ReadUserStore(h.userStore, h.userPath); err != nil || s.Values.NASStore != "" {
		t.Fatalf("boxed typed change wrote %+v, %v", s.Values, err)
	}

	other, err := h.replaceTypedUser(ctx, boxed, typedRevision(), []wire.Change{{Key: "messages_start_notes", Set: &wire.Value{Kind: wire.ValueKindBoolean, Boolean: true}}})
	if err != nil || other.Outcome != wire.ReplaceOutcomeNotPermitted {
		t.Fatalf("boxed typed change = %+v, %v", other, err)
	}

	applied, err := h.replaceTypedUser(ctx, plain, typedRevision(), []wire.Change{{Key: "nas_store", Set: &wire.Value{Kind: wire.ValueKindText, Text: outside}}})
	if err != nil || applied.Outcome != wire.ReplaceOutcomeApplied {
		t.Fatalf("unboxed typed nas_store = %+v, %v", applied, err)
	}
	replaced, err := h.replaceUser(ctx, plain, revision(), wire.UserSettings{LogSink: outside})
	if err != nil || replaced.Outcome != wire.UserReplaceOutcomeApplied || replaced.Snapshot.Values.LogSink != outside {
		t.Fatalf("unboxed editor@1 replacement = %+v, %v", replaced, err)
	}
}
