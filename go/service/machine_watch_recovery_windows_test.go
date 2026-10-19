//go:build windows

package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	casapi "github.com/openabstractions/abstraction-cas/go/api"
	config "github.com/openabstractions/abstraction-config/go"
	"github.com/openabstractions/abstraction-identity/listen"
)

// Allow two Config source settle intervals for an unrelated native event.
const configWatchUnrelatedSettle = 250 * time.Millisecond
const configWatchProofBound = 5 * time.Second

var machineWatchSerial atomic.Uint64

func machineWatchFixture(t *testing.T, path string) *Host {
	t.Helper()
	endpoint := listen.Endpoint(fmt.Sprintf("oa5467-config-watch-%d-%d", os.Getpid(), machineWatchSerial.Add(1)))
	host, err := ListenWithStore(endpoint, casapi.BoundedFileStore{MaxBytes: config.MaxUserFileBytes}, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := host.Close(); err != nil {
			t.Error(err)
		}
	})
	return host
}

func TestDefaultFileObservationArmsTheFirstMachineDirectory(t *testing.T) {
	root := t.TempDir()
	programData := filepath.Join(root, "machine")
	if err := os.Mkdir(programData, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ProgramData", programData)
	t.Setenv("APPDATA", filepath.Join(root, "user"))
	host := machineWatchFixture(t, config.UserPath())
	configureFileObservation(host)
	if !host.PrepareObservation() {
		t.Fatal("notification source unavailable with no machine directory")
	}

	// Parent changes unrelated to the selected machine directory do not
	// invalidate settings.
	changed := host.Invalidated()
	if err := os.Mkdir(filepath.Join(programData, "unrelated"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), configWatchProofBound)
	defer cancel()
	pause := time.NewTimer(configWatchUnrelatedSettle)
	defer pause.Stop()
	select {
	case <-changed:
		t.Fatal("an unrelated directory advanced the Config generation")
	case <-pause.C:
	}

	machine := config.MachinePath()
	if err := os.Mkdir(filepath.Dir(machine), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(machine, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("{}")
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("first machine directory did not rearm the Config source")
	}

	// The recovery generation is emitted only after the direct machine
	// directory watcher is armed, including for an external in-place edit.
	changed = host.Invalidated()
	write("{\"logs_max_use\":1024}")
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("edit in the newly watched machine directory did not notify")
	}
}

func TestConfigInitialObservationFailureRearmsQuietly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	host := machineWatchFixture(t, path)
	var mayArm atomic.Bool
	var attempts atomic.Uint64
	if err := host.EnableObservation(func(ctx context.Context) (<-chan struct{}, func(), error) {
		attempts.Add(1)
		if !mayArm.Load() {
			return nil, nil, errors.New("synthetic original arm failure")
		}
		return FileObservation(path)(ctx)
	}); err != nil {
		t.Fatal(err)
	}
	if host.PrepareObservation() || host.ObservationAvailable() {
		t.Fatal("failed notification advertised readiness")
	}
	changed := host.Invalidated()
	if changed == nil {
		t.Fatal("no local generation to receive the recovery")
	}
	mayArm.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), configWatchProofBound)
	defer cancel()
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("native source did not rearm without a file edit")
	}
	if !host.ObservationAvailable() || attempts.Load() < 2 {
		t.Fatal("recovery generation preceded notification readiness")
	}
	prior := attempts.Load()
	quiet := time.NewTimer(configWatchUnrelatedSettle)
	defer quiet.Stop()
	select {
	case <-host.Invalidated():
		t.Fatal("recovered source generated another idle pulse")
	case <-quiet.C:
	}
	if attempts.Load() != prior {
		t.Fatal("the repaired native source continued retrying")
	}
}

func TestUnavailableMachineWatchPreservesUserAndRecovers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	host := machineWatchFixture(t, path)
	dir := filepath.Join(t.TempDir(), "machine")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	machine := filepath.Join(dir, "config.json")
	var mayArm atomic.Bool
	armed := make(chan struct{}, 1)
	reported := make(chan error, 1)
	parentFailed := make(chan struct{}, 1)
	if err := host.EnableObservation(func(ctx context.Context) (<-chan struct{}, func(), error) {
		user, err := config.WatchFile(path)
		if err != nil {
			return nil, nil, err
		}
		return observeMachineDirectory(ctx, user, func() (bool, error) {
			info, err := os.Stat(dir)
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return err == nil && info.IsDir(), err
		}, func(exact bool) (machineDirectoryObservation, error) {
			if !exact {
				select {
				case parentFailed <- struct{}{}:
				default:
				}
				return machineDirectoryObservation{}, errors.New("synthetic optional parent failure")
			}
			if !mayArm.Load() {
				return machineDirectoryObservation{}, errors.New("synthetic optional watch failure")
			}
			source, err := watchConfigFolder(machine)
			if err == nil {
				armed <- struct{}{}
			}
			return source, err
		}, func(err error) {
			select {
			case reported <- err:
			default:
			}
		})
	}); err != nil {
		t.Fatal(err)
	}
	if !host.PrepareObservation() {
		t.Fatal("optional machine watcher failure prevented user notification")
	}
	ctx, cancel := context.WithTimeout(t.Context(), configWatchProofBound)
	defer cancel()
	select {
	case <-reported:
	case <-ctx.Done():
		t.Fatal("degraded optional observation was not reported")
	}
	changed := host.Invalidated()
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("optional machine watcher failure detached the user file")
	}
	changed = host.Invalidated()
	mayArm.Store(true)
	select {
	case <-armed:
	case <-ctx.Done():
		t.Fatal("the already present machine directory did not rearm")
	}
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("recovering the machine watcher did not invalidate settings")
	}
	changed = host.Invalidated()
	if err := os.WriteFile(machine, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("an edit in the recovered machine directory did not notify")
	}
	changed = host.Invalidated()
	if err := os.Rename(dir, dir+"-moved"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-parentFailed:
	case <-ctx.Done():
		t.Fatal("the missing machine directory did not try its parent")
	}
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("failed parent watch hid the machine directory's disappearance")
	}
}

func TestNativeFileObservationRearmsAbsentAndReplacedDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "first", "second")
	path := filepath.Join(directory, "config.json")
	ctx, cancel := context.WithTimeout(t.Context(), configWatchProofBound)
	defer cancel()
	changes, stop, err := NativeFileObservation(path)(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	expectChange := func() {
		t.Helper()
		select {
		case _, ok := <-changes:
			if !ok {
				t.Fatal("account Config observation ended")
			}
		case <-ctx.Done():
			t.Fatal("account Config edit did not notify")
		}
	}
	writeExternally(t, path, `{"logs_max_use":1024}`)
	expectChange()
	if err := os.Rename(directory, filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	expectChange()
	writeExternally(t, path, `{"logs_max_use":2048}`)
	expectChange()
	if err := os.WriteFile(path, []byte(`{"logs_max_use":4096}`), 0600); err != nil {
		t.Fatal(err)
	}
	expectChange()
}
