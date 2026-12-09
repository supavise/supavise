//go:build !linux && !darwin

package logs

import "os"

func openContract(path string) (*os.File, error) { return os.Open(path) }
