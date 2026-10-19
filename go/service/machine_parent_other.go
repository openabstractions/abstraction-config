//go:build !windows

package service

func watchMachineParent(dir string) (machineDirectoryObservation, error) {
	return watchConfigFolder(dir)
}
