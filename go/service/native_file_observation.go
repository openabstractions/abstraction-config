package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/openabstractions/abstraction-identity/fileid"
	"github.com/openabstractions/abstraction-watch/go"
)

// NativeFileObservation observes one local configuration file, with an
// ancestor watch while its directory is absent. It reads no settings and
// does not create missing directories. Callers still read typed Config.
func NativeFileObservation(path string) ObservationSource {
	return func(ctx context.Context) (<-chan struct{}, func(), error) {
		selected, err := armNativeConfigFile(ctx, path)
		if err != nil {
			return nil, nil, err
		}
		ctx, cancel := context.WithCancel(ctx)
		changes, done := make(chan struct{}, 1), make(chan struct{})
		go func() {
			defer close(done)
			defer close(changes)
			defer func() { selected.close() }()
			signal := func() {
				select {
				case changes <- struct{}{}:
				default:
				}
			}
			for {
				select {
				case <-ctx.Done():
					return
				case _, open := <-selected.direct.changes:
					if open {
						signal()
						continue
					}
					selected.direct.stop()
					selected.direct = machineDirectoryObservation{}
				case _, open := <-selected.parent.changes:
					if !open {
						selected.parent.stop()
						selected.parent = machineDirectoryObservation{}
					} else if place, err := configFilePlace(ctx, path); err == nil &&
						place.same(selected.place) && (!place.exact || selected.direct.changes != nil) {
						continue
					}
				}
				next, err := armNativeConfigFile(ctx, path)
				if err == nil {
					selected.close()
					selected = next
				}
				signal()
				if selected.direct.changes == nil && selected.parent.changes == nil {
					return
				}
			}
		}()
		return changes, func() { cancel(); <-done }, nil
	}
}

type nativeConfigPlace struct {
	dir   string
	info  os.FileInfo
	exact bool
}

func (p nativeConfigPlace) same(other nativeConfigPlace) bool {
	return p.dir == other.dir && p.exact == other.exact && os.SameFile(p.info, other.info)
}

func configFilePlace(ctx context.Context, path string) (nativeConfigPlace, error) {
	if !filepath.IsAbs(path) {
		return nativeConfigPlace{}, os.ErrInvalid
	}
	direct := filepath.Dir(path)
	for dir := direct; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err == nil {
			if !info.IsDir() {
				return nativeConfigPlace{}, os.ErrInvalid
			}
			if _, err := fileid.Resolve(ctx, fileid.Self, dir, fileid.Options{}); err != nil {
				return nativeConfigPlace{}, err
			}
			return nativeConfigPlace{dir: dir, info: info, exact: dir == direct}, nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(dir) == dir {
			return nativeConfigPlace{}, err
		}
	}
}

type nativeConfigSources struct {
	place          nativeConfigPlace
	direct, parent machineDirectoryObservation
}

func (s nativeConfigSources) close() {
	for _, watch := range []machineDirectoryObservation{s.direct, s.parent} {
		if watch.stop != nil {
			watch.stop()
		}
	}
}

func nativeConfigOnly(s machineDirectoryObservation, err error) machineDirectoryObservation {
	if err == nil && s.mechanism == watch.Native {
		return s
	}
	if s.stop != nil {
		s.stop()
	}
	return machineDirectoryObservation{}
}

func armNativeConfigFile(ctx context.Context, path string) (nativeConfigSources, error) {
	for ctx.Err() == nil {
		place, err := configFilePlace(ctx, path)
		if err != nil {
			return nativeConfigSources{}, err
		}
		sources := nativeConfigSources{place: place}
		parentEntry := place.dir
		if place.exact {
			sources.direct = nativeConfigOnly(watchConfigFolder(path))
		} else {
			relative, err := filepath.Rel(place.dir, filepath.Dir(path))
			if err != nil {
				return nativeConfigSources{}, err
			}
			child, _, _ := strings.Cut(relative, string(filepath.Separator))
			parentEntry = filepath.Join(place.dir, child)
		}
		if filepath.Dir(parentEntry) != parentEntry {
			sources.parent = nativeConfigOnly(watchMachineParent(parentEntry))
		}
		// Arm the new watches before rechecking the directory occurrence.
		// An edit in the gap is now either visible or queued as a notification.
		after, err := configFilePlace(ctx, path)
		if err != nil {
			sources.close()
			return nativeConfigSources{}, err
		}
		if !after.same(place) {
			sources.close()
			continue
		}
		if sources.direct.changes == nil && sources.parent.changes == nil {
			return nativeConfigSources{}, errors.New("native Config notification unavailable")
		}
		return sources, nil
	}
	return nativeConfigSources{}, ctx.Err()
}
