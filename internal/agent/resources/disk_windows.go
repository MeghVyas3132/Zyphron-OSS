package resources

import "errors"

// DiskFree is not available: Windows gets the CLI only, the agent runs on Linux.
func (h ProcHost) DiskFree(string) (free, total uint64, err error) {
	return 0, 0, errors.New("not supported on Windows")
}

// Inodes is not available either.
func (h ProcHost) Inodes(string) (free, total uint64, err error) {
	return 0, 0, errors.New("not supported on Windows")
}
