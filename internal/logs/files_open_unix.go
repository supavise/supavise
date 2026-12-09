//go:build linux || darwin

package logs

import (
	"os"
	"syscall"
)

// openContract opens a file of the contract for reading. It refuses a symbolic link, and it does
// not wait for a writer when the path is a pipe.
func openContract(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
