package config

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	watch "github.com/openabstractions/abstraction-watch/go"
)

// A machine's answer changes while programs are running. Two mechanisms report
// it to the config service, and they answer different halves of the question.
//
// An edit made through Save or Edit is announced here, exactly and at once,
// because this layer knows it happened. It reaches only this process.
//
// A file changed by anything else — a text editor, an installer, another
// machine writing to a share — is noticed by the shared directory source:
// the platform's own notification for a local folder, and a listing read
// every second for a folder on a remote or FUSE filesystem (WATCH-S2). It
// says that something moved and not what. The service rereads its bounded
// storage after either signal.

// settle is how long the directory must be still before a change is reported.
// A text editor writing a file produces several events and a subscriber wants
// one; below a tenth of a second nobody notices the delay, and above it a
// person who clicked a switch does.
const settle = 100 * time.Millisecond

var live struct {
	mu            sync.Mutex
	invalidations map[*InvalidationSubscription]bool
}

// announce is the service path: an edit this process made, told to this
// process's subscribers before the write has even reached the platform's
// notification. A subscriber that is not listening is not waited for, and with
// nobody subscribed nothing is read.
func announce() {
	live.mu.Lock()
	invalidations := make([]*InvalidationSubscription, 0, len(live.invalidations))
	for subscription := range live.invalidations {
		invalidations = append(invalidations, subscription)
	}
	live.mu.Unlock()
	for _, subscription := range invalidations {
		subscription.signal()
	}
}

// watchable is the directories a configuration file lives in, and only the ones
// that are there. A directory that does not exist yet cannot be watched, and a
// file appearing in one is therefore seen at the next Load rather than at once.
func watchable() []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range searchPaths() {
		d := filepath.Dir(s.path)
		if seen[d] {
			continue
		}
		seen[d] = true
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

// InvalidationSubscription reports possible changes without loading values.
// Services reread their selected bounded storage after a notification. Signals
// coalesce; they cover existing native watcher locations and in-process edits.
type InvalidationSubscription struct {
	changes chan struct{}
	done    chan struct{}
	source  *watch.DirSource
	once    sync.Once
	mu      sync.Mutex
	closed  bool
}

// WatchInvalidations reuses the shared directory source and edit announcements.
// The source polls a folder on a remote or FUSE filesystem, and every folder on
// a platform without directory notification, and declares it (WATCH-S2, CFG-W1).
func WatchInvalidations() (*InvalidationSubscription, error) {
	var files []string
	for _, s := range searchPaths() {
		files = append(files, s.path)
	}
	return watchDirs(watchable(), files)
}

// WatchFile reports possible changes of one configuration file, through the
// shared directory source on its directory and this process's edit announcements.
// The directory must exist; its owner creates it before watching.
func WatchFile(path string) (*InvalidationSubscription, error) {
	return watchDirs([]string{filepath.Dir(path)}, []string{path})
}

// watchDirs watches dirs through the shared debounced directory source and
// joins its settled changes with this process's edit announcements.
func watchDirs(dirs, files []string) (*InvalidationSubscription, error) {
	source, e := watch.NewDirSource(dirs, files, settle)
	if e != nil {
		return nil, e
	}
	s := &InvalidationSubscription{changes: make(chan struct{}, 1), done: make(chan struct{}), source: source}
	live.mu.Lock()
	if live.invalidations == nil {
		live.invalidations = map[*InvalidationSubscription]bool{}
	}
	live.invalidations[s] = true
	live.mu.Unlock()
	go func() {
		defer close(s.done)
		defer func() { s.mu.Lock(); s.closed = true; close(s.changes); s.mu.Unlock() }()
		for range source.Changes() {
			s.signal()
		}
	}()
	return s, nil
}
func (s *InvalidationSubscription) Changes() <-chan struct{} { return s.changes }

// Err is why Changes closed: nil after Close, otherwise the native source's
// cause, such as a watched directory that was deleted or moved.
func (s *InvalidationSubscription) Err() error { return s.source.Err() }

// Mechanism is how the directory source learns of change: native for a local
// folder where the platform notifies, polled for a remote or FUSE folder
// (WATCH-S1, WATCH-S2, CFG-W1).
func (s *InvalidationSubscription) Mechanism() watch.Mechanism { return s.source.Mechanism() }
func (s *InvalidationSubscription) signal() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.changes <- struct{}{}:
	default:
	}
}
func (s *InvalidationSubscription) Close() error {
	s.once.Do(func() {
		live.mu.Lock()
		delete(live.invalidations, s)
		live.mu.Unlock()
		s.source.Close()
		<-s.done
	})
	return nil
}
