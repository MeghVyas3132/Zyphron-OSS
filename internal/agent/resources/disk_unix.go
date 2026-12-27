//go:build !windows

package resources

import "syscall"

// DiskFree is the space available to unprivileged users on path's filesystem.
func (h ProcHost) DiskFree(path string) (free, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bs := uint64(st.Bsize) //nolint:gosec,unconvert // int64 on Linux, uint32 elsewhere
	return uint64(st.Bavail) * bs, uint64(st.Blocks) * bs, nil
}

// Inodes is how many files path's filesystem can still hold (total 0 where it
// has no fixed number, such as btrfs).
func (h ProcHost) Inodes(path string) (free, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	return uint64(st.Ffree), uint64(st.Files), nil //nolint:gosec,unconvert // the types differ by platform
}
