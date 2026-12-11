package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
)

// CFG-W1 on a share: a user file reached through \\localhost\C$\... is polled
// (WATCH-S2), Describe says polled, and each changed observation still names
// the one key another writer changed.
func TestTypedObserverNamesPolledAndChangedKeysOnAShare(t *testing.T) {
	requireProgramProof(t)
	local := filepath.Join(t.TempDir(), "config")
	if err := os.Mkdir(local, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(adminShare(t, local), "user.json")
	transport := mechanismTestHost(t, path)
	requireMechanism(t, transport, wire.MechanismPolled)
	requireChangedKeys(t, transport, path)
}

// adminShare is local's path through the machine's own administrative share.
func adminShare(t *testing.T, local string) string {
	t.Helper()
	abs, err := filepath.Abs(local)
	if err != nil {
		t.Fatal(err)
	}
	drive := filepath.VolumeName(abs)
	if len(drive) != 2 || drive[1] != ':' {
		t.Skipf("%s is on no drive letter", abs)
	}
	share := `\\localhost\` + strings.ToUpper(drive[:1]) + `$` + abs[len(drive):]
	if info, err := os.Stat(share); err != nil || !info.IsDir() {
		t.Skipf("the administrative share is not reachable: %v", err)
	}
	return share
}
