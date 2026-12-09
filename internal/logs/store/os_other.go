//go:build !linux && !darwin

package store

const openFlags = 0

// statfsFree is not known here: no disk floor applies.
func statfsFree(string) (free, total uint64, err error) { return 0, 0, nil }

// noSpace is not known here.
func noSpace(error) bool { return false }
