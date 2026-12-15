//go:build !windows

package deploy

import (
	"os"
	"syscall"
)

// processAlive reports whether pid names a process that is still there: the
// signal that asks nothing only fails when there is nobody to ask.
func processAlive(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Signal(syscall.Signal(0))
}
