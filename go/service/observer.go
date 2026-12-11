package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	config "github.com/openabstractions/abstraction-config/go"
	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	watch "github.com/openabstractions/abstraction-watch/go"
)

// ObservationSource supplies invalidations for this host's selected provider,
// including external writes. It must return promptly, honor ctx, and supply an
// idempotent stop which joins its resources. Closing changes reports failure.
type ObservationSource func(context.Context) (changes <-chan struct{}, stop func(), err error)
type observationState struct {
	mu                           sync.Mutex
	serving, initialized, failed bool
	source                       ObservationSource
	epoch                        string
	gate                         *watch.Gate
	invalidated                  chan struct{}
	stop                         func()
	done                         chan struct{}
	typedGood                    map[string]typedGoodSnapshot
	// typedKeys holds per-key digests of recent observed snapshots, by
	// visibility and cursor payload, to name the keys a change touched.
	typedKeys map[string]map[string]string
	// mechanism is how the running source learns of change; empty while no
	// source runs or when the source declared nothing (CFG-W1).
	mechanism watch.Mechanism
}

// EnableObservation selects a matching trusted provider notification source.
// Configure before Serve. Injected stores have no implicit file notification.
func (h *Host) EnableObservation(source ObservationSource) error {
	h.observation.mu.Lock()
	defer h.observation.mu.Unlock()
	if h.observation.serving || h.observation.initialized {
		return errors.New("config: observation already serving")
	}
	h.observation.source = source
	return nil
}

// ObservationAvailable reports configured support and known source failure.
// Before first use this is configuration metadata, not a live readiness probe.
func (h *Host) ObservationAvailable() bool {
	h.observation.mu.Lock()
	defer h.observation.mu.Unlock()
	return h.ctx.Err() == nil && h.observation.source != nil && !h.observation.failed
}

// The service creates its user location's directory before observing, so an
// empty profile is observable at once (CFG-W6).
func configureFileObservation(h *Host) {
	path := h.userPath
	_ = h.EnableObservation(func(ctx context.Context) (<-chan struct{}, func(), error) {
		if e := os.MkdirAll(filepath.Dir(path), 0o700); e != nil {
			return nil, nil, e
		}
		return defaultFileObservation(ctx, path, h.withoutMachine, h.observationLog)
	})
}

// defaultFileObservation includes the first appearance of the administrator's
// configuration directory. Only an administrator may create it. Until then,
// the existing parent watch checks the exact directory without reading config.
func defaultFileObservation(ctx context.Context, userPath string, withoutMachine bool, report func(error)) (<-chan struct{}, func(), error) {
	user, err := config.WatchFile(userPath)
	machine := config.MachinePath()
	if err != nil || withoutMachine || machine == "" {
		return subscribed(user, err)
	}
	machineDir := filepath.Dir(machine)
	present := func() (bool, error) {
		info, err := os.Stat(machineDir)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return info.IsDir(), nil
	}
	return observeMachineDirectory(ctx, user, present, func(exact bool) (machineDirectoryObservation, error) {
		if exact {
			return watchConfigFolder(machine)
		}
		return watchMachineParent(machineDir)
	}, report)
}

func observeMachineDirectory(
	ctx context.Context,
	user *config.InvalidationSubscription,
	present func() (bool, error),
	arm func(exact bool) (machineDirectoryObservation, error),
	report func(error),
) (<-chan struct{}, func(), error) {
	var machine machineDirectoryObservation
	exact, armErr := present()
	if armErr == nil {
		machine, armErr = arm(exact)
	}
	ctx, cancel := context.WithCancel(ctx)
	changes, done := make(chan struct{}, 1), make(chan struct{})
	mechanism := user.Mechanism()
	if machine.mechanism == watch.Polled {
		mechanism = watch.Polled
	}
	declared.Store((<-chan struct{})(changes), mechanism)
	go func() {
		defer close(done)
		defer close(changes)
		defer func() {
			if machine.stop != nil {
				machine.stop()
			}
		}()
		signal := func() {
			select {
			case changes <- struct{}{}:
			default:
			}
		}
		var rearm observationRearm
		defer rearm.stop()
		var retryAt <-chan time.Time
		retry := func(err error) {
			if err != nil && report != nil {
				report(fmt.Errorf("config: machine directory notification unavailable; retrying: %w", err))
			}
			retryAt = rearm.schedule()
		}
		closeMachine := func() {
			machine.stop()
			machine = machineDirectoryObservation{}
		}
		// A directory may have appeared while its parent watcher armed.
		// Recheck after arming and again on each parent notification.
		parentUpdated := func() bool {
			available, err := present()
			if err != nil {
				closeMachine()
				retry(err)
			}
			return available
		}
		if armErr != nil {
			retry(armErr)
		} else if !exact && parentUpdated() {
			// The Config owner arms the exact directory before publishing
			// its recovered generation.
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case _, alive := <-machine.changes:
				switch {
				case !alive:
					closeMachine()
					retry(errors.New("machine notification ended"))
				case exact:
					signal()
				case parentUpdated():
					return
				}
			case <-retryAt:
				direct, err := present()
				if err != nil {
					retry(nil)
					continue
				}
				if exact && !direct {
					// The machine tier disappeared. Its old values must
					// be read again even if its parent cannot be watched.
					exact = false
					signal()
				}
				recovered, err := arm(direct)
				if err != nil {
					retry(nil)
					continue
				}
				machine = recovered
				retryAt = nil
				rearm.reset()
				recoveredMechanism := user.Mechanism()
				if machine.mechanism == watch.Polled {
					recoveredMechanism = watch.Polled
				}
				if recoveredMechanism != mechanism {
					return
				}
				if !direct && parentUpdated() {
					return
				}
				if machine.changes != nil {
					// The exact watch now covers the read that recovers
					// any edit made during the notification gap.
					if direct {
						signal()
					}
					exact = direct
				}
			case _, alive := <-user.Changes():
				if !alive {
					return
				}
				signal()
			}
		}
	}()
	return changes, func() {
		cancel()
		<-done
		declared.Delete((<-chan struct{})(changes))
		user.Close()
	}, nil
}

type machineDirectoryObservation struct {
	changes   <-chan struct{}
	stop      func()
	mechanism watch.Mechanism
}

func watchConfigFolder(path string) (machineDirectoryObservation, error) {
	subscription, err := config.WatchFile(path)
	if err != nil {
		return machineDirectoryObservation{}, err
	}
	return machineDirectoryObservation{
		changes:   subscription.Changes(),
		stop:      func() { subscription.Close() },
		mechanism: subscription.Mechanism(),
	}, nil
}

// FileObservation is the source for a host whose selected store is one file
// at path, such as a runtime's state-directory store. It creates the file's
// directory and reports native notification on it.
func FileObservation(path string) ObservationSource {
	return func(ctx context.Context) (<-chan struct{}, func(), error) {
		if e := os.MkdirAll(filepath.Dir(path), 0o700); e != nil {
			return nil, nil, e
		}
		return subscribed(config.WatchFile(path))
	}
}

func subscribed(subscription *config.InvalidationSubscription, e error) (<-chan struct{}, func(), error) {
	if e != nil {
		return nil, nil, e
	}
	changes := subscription.Changes()
	declared.Store(changes, subscription.Mechanism())
	return changes, func() { declared.Delete(changes); subscription.Close() }, nil
}

// declared maps the changes channel of each running file source to its
// mechanism, so a host learns it through the ObservationSource shape. A
// source of another kind declares nothing.
var declared sync.Map

func declaredMechanism(changes <-chan struct{}) watch.Mechanism {
	if m, ok := declared.Load(changes); ok {
		return m.(watch.Mechanism)
	}
	return ""
}

// observationMechanism is how this host's observer learns of change: none
// without a source, the running source's declaration, or empty when the
// source is not running or declared nothing. It starts the configured source,
// as Observe does.
func (h *Host) observationMechanism() watch.Mechanism {
	o := &h.observation
	o.mu.Lock()
	configured := o.source != nil
	o.mu.Unlock()
	if !configured {
		return watch.None
	}
	if !h.startObservation() {
		return ""
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failed {
		return ""
	}
	return o.mechanism
}

// PrepareObservation establishes the configured notification source before a
// runtime advertises readiness. The host owns its cleanup through Close.
func (h *Host) PrepareObservation() bool { return h.startObservation() }

// Invalidated is the current local notification generation. It carries no
// settings or authority. A consumer arms it before an authenticated read.
// Nil means there is no configured notification generation.
func (h *Host) Invalidated() <-chan struct{} {
	o := &h.observation
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.invalidated
}

func (o *observationState) advance() {
	o.gate.Advance()
	o.mu.Lock()
	defer o.mu.Unlock()
	close(o.invalidated)
	o.invalidated = make(chan struct{})
}

func (h *Host) startObservation() bool {
	o := &h.observation
	o.mu.Lock()
	defer o.mu.Unlock()
	// Close cancels before acquiring this mutex. A source already being started
	// publishes its cleanup under the same lock before Close can inspect it.
	if h.ctx.Err() != nil {
		return false
	}
	if o.source == nil {
		return false
	}
	if o.initialized {
		return !o.failed
	}
	o.initialized = true
	var epoch [16]byte
	if _, e := rand.Read(epoch[:]); e != nil {
		o.failed = true
		return false
	}
	o.epoch = hex.EncodeToString(epoch[:])
	o.gate = watch.NewGate(watch.DefaultWaiters)
	o.invalidated = make(chan struct{})
	changes, stop, initialErr := o.source(h.ctx)
	if initialErr != nil || changes == nil || stop == nil {
		if stop != nil {
			stop()
		}
		if initialErr == nil {
			initialErr = errors.New("source returned no changes")
		}
		o.failed = true
	} else {
		o.stop = stop
		o.mechanism = declaredMechanism(changes)
	}
	o.done = make(chan struct{})
	var restartChanges <-chan struct{}
	if h.typedOptions.RestartState != nil {
		_, restartChanges = h.typedOptions.RestartState.snapshot()
	}
	go func() {
		defer close(o.done)
		var rearm observationRearm
		defer rearm.stop()
		armed := time.Now()
		if initialErr != nil {
			h.observationLog(fmt.Errorf("config: cannot start watching the configuration; retrying: %w", initialErr))
			if changes = h.rearmObservation(&rearm); changes == nil {
				return
			}
			armed = time.Now()
		}
		for {
			select {
			case <-h.ctx.Done():
				return
			case <-restartChanges:
				_, restartChanges = h.typedOptions.RestartState.snapshot()
				o.advance()
			case _, ok := <-changes:
				if ok {
					o.advance()
					continue
				}
				// A source that ends again soon after rearming waits longer.
				if time.Since(armed) > rearmMaxDelay {
					rearm.reset()
				}
				if changes = h.rearmObservation(&rearm); changes == nil {
					return
				}
				armed = time.Now()
			}
		}
	}()
	return !o.failed
}

// Rearm delays between attempts to recreate the watched folder.
const (
	rearmFirstDelay = 50 * time.Millisecond
	rearmMaxDelay   = 5 * time.Second
)

// observationRearm applies the Config owner's delay to either a source
// that needs to be reopened or an optional machine directory watch.
type observationRearm struct {
	delay time.Duration
	timer *time.Timer
}

func (r *observationRearm) schedule() <-chan time.Time {
	if r.delay == 0 {
		r.reset()
	}
	if r.timer == nil {
		r.timer = time.NewTimer(r.delay)
	} else {
		r.timer.Reset(r.delay)
	}
	r.delay = min(2*r.delay, rearmMaxDelay)
	return r.timer.C
}

func (r *observationRearm) reset() { r.delay = rearmFirstDelay }

func (r *observationRearm) stop() {
	if r.timer != nil {
		r.timer.Stop()
	}
}

// rearmObservation runs when the source ends, typically because the watched
// configuration folder was deleted or moved. It stops the ended source, lets
// waiters reread, and starts the source again; the source recreates the folder.
// Each attempt waits delay first, which doubles up to rearmMaxDelay; on Windows
// a deleted folder stays pending until its last handle closes. Until a source
// starts the observation reports unavailable. It returns nil changes once
// the host closes.
func (h *Host) rearmObservation(rearm *observationRearm) <-chan struct{} {
	o := &h.observation
	o.mu.Lock()
	ended := o.stop
	o.mu.Unlock()
	if ended != nil {
		ended()
	}
	if h.ctx.Err() != nil {
		return nil
	}
	o.gate.Advance()
	if ended != nil {
		h.observationLog(errors.New("config: the configuration notification source ended; rearming it"))
	}
	reported := false
	for {
		select {
		case <-h.ctx.Done():
			return nil
		case <-rearm.schedule():
		}
		changes, stop, e := o.source(h.ctx)
		if e == nil && changes != nil && stop != nil {
			o.mu.Lock()
			if h.ctx.Err() != nil {
				o.mu.Unlock()
				stop()
				return nil
			}
			o.stop = stop
			o.mechanism = declaredMechanism(changes)
			wasFailed := o.failed
			o.failed = false
			o.mu.Unlock()
			// Changes made between the end and the new watch are read now.
			o.advance()
			h.observationLog(errors.New("config: watching the configuration folder again"))
			if wasFailed && h.OnObservationStopped != nil {
				h.OnObservationStopped()
			}
			return changes
		}
		if stop != nil {
			stop()
		}
		if !reported {
			reported = true
			o.mu.Lock()
			o.failed = true
			o.mu.Unlock()
			if e == nil {
				e = errors.New("source returned no changes")
			}
			h.observationLog(fmt.Errorf("config: cannot watch the configuration folder yet, retrying: %w", e))
			if h.OnObservationStopped != nil {
				h.OnObservationStopped()
			}
		}
	}
}

func (h *Host) observationLog(e error) {
	if h.OnError != nil && h.ctx.Err() == nil {
		h.OnError(e)
	}
}
func (h *Host) stopObservation() {
	o := &h.observation
	o.mu.Lock()
	stop, done := o.stop, o.done
	o.mu.Unlock()
	if stop != nil {
		stop()
	}
	if done != nil {
		<-done
	}
}
func observationRequest(overrides wire.RunOverrides, cursor string, waitMS int64) bool {
	if waitMS < 0 || waitMS > 30000 || len(cursor) > 512 || !utf8.ValidString(cursor) {
		return false
	}
	for _, v := range []string{overrides.NasStore, overrides.Store, overrides.LogSink, overrides.LogService} {
		if len(v) > 4096 || !utf8.ValidString(v) {
			return false
		}
	}
	return true
}
func observationBinding(overrides wire.RunOverrides) string {
	raw, _ := json.Marshal(overrides)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func (r *receiver) Observe(overrides wire.RunOverrides, cursor string, waitMS int64) (wire.ConfigObservation, error) {
	refusal := func(outcome wire.ConfigObservationOutcome) (wire.ConfigObservation, error) {
		return wire.ConfigObservation{Outcome: outcome, Cursor: cursor}, nil
	}
	if e := r.authorize(); e != nil {
		return wire.ConfigObservation{}, e
	}
	if !observationRequest(overrides, cursor, waitMS) {
		return refusal(wire.ConfigObservationOutcomeInvalid)
	}
	o := &r.host.observation
	o.mu.Lock()
	configured := o.source != nil
	o.mu.Unlock()
	if !configured {
		return refusal(wire.ConfigObservationOutcomeUnsupported)
	}
	if !r.host.startObservation() {
		return refusal(wire.ConfigObservationOutcomeUnavailable)
	}
	binding := observationBinding(overrides)
	if cursor != "" {
		parts := strings.Split(cursor, ":")
		if len(parts) != 3 || len(parts[0]) != 32 || len(parts[1]) != 64 || len(parts[2]) != 64 {
			return refusal(wire.ConfigObservationOutcomeInvalid)
		}
		for _, part := range parts {
			if _, e := hex.DecodeString(part); e != nil {
				return refusal(wire.ConfigObservationOutcomeInvalid)
			}
		}
		if parts[0] != o.epoch || parts[1] != binding {
			return refusal(wire.ConfigObservationOutcomeGap)
		}
	}
	var answer wire.ConfigObservation
	outcome, e := o.gate.Wait(r.call.WaitContext(), time.Duration(waitMS)*time.Millisecond, watch.Probe{
		Read: func() (bool, error) {
			snapshot, e := r.Read(overrides)
			if e != nil {
				return false, e
			}
			sum := sha256.Sum256(wire.Encode(&snapshot))
			next := o.epoch + ":" + binding + ":" + hex.EncodeToString(sum[:])
			answer = wire.ConfigObservation{Outcome: wire.ConfigObservationOutcomeSnapshot, Cursor: next, Snapshot: &snapshot}
			return next != cursor, nil
		},
		Recheck: r.authorize,
	})
	if e != nil {
		return wire.ConfigObservation{}, e
	}
	switch outcome {
	case watch.Answered:
		return answer, nil
	case watch.Unchanged:
		return refusal(wire.ConfigObservationOutcomeUnchanged)
	}
	return refusal(wire.ConfigObservationOutcomeUnavailable)
}
