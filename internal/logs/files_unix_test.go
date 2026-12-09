//go:build linux || darwin

package logs

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Each file is in a directory the other process writes: a reader takes a regular file there and
// nothing else. It does not follow a link out of the directory, and a pipe with no writer does not
// hold it.
func TestContractFileMustBeARegularFile(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	if err := WriteStatus(real, Status{Following: true}); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if s, err := ReadStatus(link); err == nil {
		t.Errorf("a symbolic link was followed: %+v", s)
	}
	if _, err := ReadControl(link); err == nil {
		t.Error("a symbolic link was followed for the control file")
	}

	fifo := filepath.Join(dir, "fifo.json")
	if err := syscall.Mkfifo(fifo, 0o640); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ReadStatus(fifo)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a pipe was accepted")
		}
	case <-time.After(5 * time.Second):
		// Let the blocked open go, so the goroutine ends with the test.
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
		t.Error("reading a pipe with no writer blocked")
	}
}
