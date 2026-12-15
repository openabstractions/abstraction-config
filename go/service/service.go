// Package service hosts existing configuration reads for the service account.
// Callers supply run overrides; the host's environment is never their run rung.
package service

import (
	"context"
	"errors"
	casapi "github.com/openabstractions/abstraction-cas/go/api"
	config "github.com/openabstractions/abstraction-config/go"
	wire "github.com/openabstractions/abstraction-config/go/abstraction/config"
	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	"os/user"
	"sync"
)

type Host struct {
	observation observationState
	calls       listen.CallAdmission
	listener    listen.Listener
	owner       string
	load        func(map[string]string) (config.Config, error)
	userPath    string
	userStore   casapi.Store
	// withoutMachine leaves the machine rung unread; see OmitMachineRung.
	withoutMachine bool
	editPolicy     EditPolicy
	keyEditPolicy  KeyEditPolicy
	typedOptions   TypedOptions
	ctx            context.Context
	cancel         context.CancelFunc
	closeOnce      sync.Once
	workers        sync.WaitGroup
	OnError        func(error)
	// OnStopped is called when admission stops, before active calls drain.
	// Assign it before Serve. It must return promptly.
	OnStopped func()
	// OnObservationStopped reports a failed notification source. Assign before
	// PrepareObservation or Serve; the callback runs outside observation locks.
	OnObservationStopped func()
}

func Listen(endpoint string) (*Host, error) {
	h, e := ListenWithStore(endpoint, casapi.BoundedFileStore{MaxBytes: config.MaxUserFileBytes}, config.UserPath())
	if e != nil {
		return nil, e
	}
	configureFileObservation(h)
	return h, nil
}

// ListenWithStore selects service-owned mutable state. The store must implement
// atomic compare/set and be safe for concurrent calls. No client selects it.
func ListenWithStore(endpoint string, store casapi.Store, userPath string) (*Host, error) {
	if store == nil || userPath == "" {
		return nil, errors.New("config service: user storage required")
	}

	owner, err := user.Current()
	if err != nil {
		return nil, err
	}
	if owner.Uid == "" {
		return nil, errors.New("config service: current principal unavailable")
	}
	listener, err := listen.ListenFramed(endpoint, listen.Program)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Host{listener: listen.SessionsWithParkedWait(listener, listen.SessionOptions{MaxSessions: 64}), owner: owner.Uid, userStore: store, userPath: userPath, ctx: ctx, cancel: cancel}, nil
}
func (h *Host) Close() error {
	var err error
	h.closeOnce.Do(func() { h.cancel(); err = h.listener.Close(); h.stopObservation() })
	return err
}
func (h *Host) Serve(ctx context.Context) error {
	h.observation.mu.Lock()
	if h.observation.serving {
		h.observation.mu.Unlock()
		return errors.New("config: host already served")
	}
	h.observation.serving = true
	h.calls = listen.NewCallAdmission(64)
	h.observation.mu.Unlock()
	stop := context.AfterFunc(ctx, func() { h.Close() })
	defer stop()
	defer h.workers.Wait()
	defer func() {
		if h.OnStopped != nil {
			h.OnStopped()
		}
	}()
	defer h.Close()
	for {
		connection, err := h.listener.Accept()
		if err != nil {
			if ctx.Err() != nil || h.ctx.Err() != nil {
				return nil
			}
			return err
		}
		release, admitted := h.calls.Take(connection)
		if !admitted {
			continue
		}
		h.workers.Add(1)
		go func() {
			defer h.workers.Done()
			defer release()
			defer connection.Close()
			requestContext, cancel := context.WithCancel(h.ctx)
			defer cancel()
			call, err := listen.ReceiveFramed(requestContext, connection, listen.Program, 1<<20)
			if call != nil {
				defer call.Close()
			}
			if err == nil {
				// Each check of this call ends at the caller's timeout_ms or hang-up.
				timed, timedDone := wire.CallContext(requestContext, call.Frame)
				defer timedDone()
				receiver := &receiver{host: h, call: call, ctx: timed}
				typed := &typedReceiver{receiver: receiver}
				observer := &wire.ConfigObserverV2Dispatcher{Handler: typed}
				// A parked ObserveKeys (IPC-A5) waits on the caller's kept
				// session with no end of its own (WATCH-W5).
				observer.ParkedObserveKeys = func(_ context.Context, timeoutMs *int64) (wire.ConfigObserverV2, error) {
					if _, err := call.AdmitParkedWait(h.ctx, timeoutMs, 0); err != nil {
						return nil, err
					}
					return parkedReceiver(h, call), nil
				}
				var reply []byte
				if _, _, parked, perr := wire.ParkedServiceMethod(call.Frame); perr == nil && parked {
					reply, err = observer.ExchangeFrameContext(listen.DispatchContext(requestContext, call), call.Frame)
				} else {
					reply, err = wire.ServeEndpointContext(listen.CallContext(call), call.Frame, "openabstractions", "",
						&wire.ConfigReaderDispatcher{Handler: receiver},
						&wire.ConfigEditorDispatcher{Handler: receiver},
						&wire.ConfigObserverDispatcher{Handler: receiver},
						&wire.ConfigReaderV2Dispatcher{Handler: typed},
						&wire.ConfigEditorV2Dispatcher{Handler: typed},
						observer)
				}
				if err == nil {
					err = call.Reply(reply)
				}
			}
			if err != nil && h.OnError != nil && h.ctx.Err() == nil {
				h.OnError(err)
			}
		}()
	}
}

type receiver struct {
	host *Host
	call *listen.FramedCall
	ctx  context.Context
	// parked is an admitted parked ObserveKeys on a kept local session.
	parked bool
}

func (r *receiver) Read(overrides wire.RunOverrides) (wire.Snapshot, error) {
	if err := r.authorize(); err != nil {
		return wire.Snapshot{}, err
	}
	overridesMap := map[string]string{"ABSTRACTION_NAS_STORE": overrides.NasStore, "ABSTRACTION_STORE": overrides.Store, "ABSTRACTION_LOG": overrides.LogSink, "ABSTRACTION_LOG_SERVICE": overrides.LogService}
	var c config.Config
	var err error
	if r.host.load != nil {
		c, err = r.host.load(overridesMap)
	} else {
		machine := config.MachinePath()
		if r.host.withoutMachine {
			machine = ""
		}
		c, err = config.LoadWithSources(r.host.userStore, r.host.userPath, machine, overridesMap)
	}
	if err != nil {
		return wire.Snapshot{}, &wire.ServiceError{Code: "storage_unavailable", Message: "configuration could not be read"}
	}
	origin := func(key string) wire.Origin { o := c.Origin(key); return wire.Origin{Rung: o.Rung, Path: o.Path} }
	off := c.Off
	if off == nil {
		off = map[string]string{}
	}
	return wire.Snapshot{NasStore: c.NASStore, Store: c.Store, LogSink: c.LogSink, LogService: c.LogService, Off: off, Stamp: c.Stamp(), Origins: wire.Origins{NasStore: origin("nas_store"), Store: origin("store"), LogSink: origin("log_sink"), LogService: origin("log_service"), Off: origin("off")}}, nil
}

func (r *receiver) authorize() error {
	p, err := r.call.Peer()
	if err != nil {
		return &wire.ServiceError{Code: "caller_unavailable", Message: "caller identity could not be rechecked"}
	}
	return r.host.authorizePeer(p)
}

func (h *Host) authorizePeer(p *identity.Peer) error {
	// A negative POSIX uid names no account and is refused here as in every
	// other service (identity ID-C7).
	s, err := identity.SubjectOf(p, identity.Need{User: listen.Program.User})
	if err != nil && !errors.Is(err, identity.ErrNoAccount) {
		return &wire.ServiceError{Code: "identity_required", Message: "kernel user identity required"}
	}
	if err != nil || s.Account != h.owner {
		return &wire.ServiceError{Code: "wrong_user", Message: "configuration service belongs to another user"}
	}

	return nil
}

// parkedReceiver answers one admitted parked ObserveKeys under the host's
// own lifetime; the session's close or an event ends its wait.
func parkedReceiver(h *Host, call *listen.FramedCall) wire.ConfigObserverV2 {
	return &typedReceiver{receiver: &receiver{host: h, call: call, ctx: h.ctx, parked: true}}
}
