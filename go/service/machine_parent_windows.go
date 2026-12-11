package service

import (
	"path/filepath"
	"sync"

	watch "github.com/openabstractions/abstraction-watch/go"
	"golang.org/x/sys/windows"
)

func watchMachineParent(dir string) (machineDirectoryObservation, error) {
	files, err := watchConfigFolder(dir)
	if err != nil || files.mechanism != watch.Native {
		return files, err
	}
	// Keep the existing source's remote/polled classification. Windows'
	// native file watcher does not report creation of child directories.
	defer files.stop()
	change, err := windows.FindFirstChangeNotification(filepath.Dir(dir), false, windows.FILE_NOTIFY_CHANGE_DIR_NAME)
	if err != nil {
		return machineDirectoryObservation{}, err
	}
	stop, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		//unchecked: keep the original event creation failure
		windows.FindCloseChangeNotification(change)
		return machineDirectoryObservation{}, err
	}
	changes, done := make(chan struct{}, 1), make(chan struct{})
	go func() {
		defer close(done)
		defer close(changes)
		handles := []windows.Handle{stop, change}
		for {
			event, err := windows.WaitForMultipleObjects(handles, false, windows.INFINITE)
			if err != nil || event != windows.WAIT_OBJECT_0+1 {
				return
			}
			if err := windows.FindNextChangeNotification(change); err != nil {
				return
			}
			select {
			case changes <- struct{}{}:
			default:
			}
		}
	}()
	var once sync.Once
	return machineDirectoryObservation{changes: changes, mechanism: watch.Native, stop: func() {
		once.Do(func() {
			//unchecked: the owned event is held until the waiter joins
			windows.SetEvent(stop)
			<-done
			//unchecked: joining has ended the use of both handles
			windows.CloseHandle(stop)
			//unchecked: joining has ended the use of both handles
			windows.FindCloseChangeNotification(change)
		})
	}}, nil
}
