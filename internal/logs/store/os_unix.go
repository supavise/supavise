//go:build linux || darwin

package store

import (
	"errors"
	"syscall"
)

// openFlags keep an open from following a symbolic link or waiting on a pipe.
const openFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// statfsFree reads the space unprivileged writers have left and the size of path's filesystem.
func statfsFree(path string) (free, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bs := uint64(st.Bsize)
	return uint64(st.Bavail) * bs, uint64(st.Blocks) * bs, nil
}

// noSpace reports a write that failed because the disk, or a quota, is full.
func noSpace(err error) bool { return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) }
