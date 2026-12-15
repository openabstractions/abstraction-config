//go:build oa_identitytest

package service

import (
	"context"
	"errors"
	"testing"

	config "github.com/openabstractions/abstraction-config/go"
	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
	identity "github.com/openabstractions/abstraction-identity"
)

// A key edit policy refuses the whole replacement when it refuses one
// changed key, and leaves other keys to the edit rule.
func TestKeyEditPolicyGuardsOneKey(t *testing.T) {
	isolated(t)
	h, _ := host(t, func(h *Host) {
		h.owner = "fixture-owner"
		h.keyEditPolicy = func(_ context.Context, _ *identity.Peer, key string) error {
			if key == "storage.local_store_roots" {
				return errors.New("only the Panel changes this setting")
			}
			return nil
		}
	})
	_, plain := boxConfigPeers(t)
	ctx := context.Background()
	revision := func() string {
		s, err := config.ReadTypedUserStore(h.userStore, h.userPath)
		if err != nil {
			t.Fatal(err)
		}
		return s.Revision
	}
	roots := &wire.Value{Kind: wire.ValueKindTextMap, TextMap: map[string]string{"oa-picture": t.TempDir()}}
	refused, err := h.replaceTypedUser(ctx, plain, revision(), []wire.Change{
		{Key: "messages_start_notes", Set: &wire.Value{Kind: wire.ValueKindBoolean, Boolean: true}},
		{Key: "storage.local_store_roots", Set: roots}})
	if err != nil || refused.Outcome != wire.ReplaceOutcomeNotPermitted || refused.Refusal == nil {
		t.Fatalf("a guarded key = %+v, %v", refused, err)
	}
	applied, err := h.replaceTypedUser(ctx, plain, revision(), []wire.Change{
		{Key: "messages_start_notes", Set: &wire.Value{Kind: wire.ValueKindBoolean, Boolean: true}}})
	if err != nil || applied.Outcome != wire.ReplaceOutcomeApplied {
		t.Fatalf("an unguarded key = %+v, %v", applied, err)
	}
}
