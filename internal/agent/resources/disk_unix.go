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
