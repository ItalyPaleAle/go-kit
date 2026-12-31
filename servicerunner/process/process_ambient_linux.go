//go:build linux

package process

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
)

// Values from linux/prctl.h, which are not in the syscall package
const (
	prCapAmbient         = 47
	prCapAmbientIsSet    = 1
	prCapAmbientRaise    = 2
	prCapAmbientClearAll = 4
)

// Capabilities are stored in 64-bit sets
const maxCapabilities = 64

// startWithoutAmbientCaps calls start, making sure that the process it starts doesn't get the ambient capabilities of the current process
// When switching to a different user, the kernel clears them only if the current process is running as root
// (Otherwise, a process allowed to switch user with ambient capabilities, e.g. via AmbientCapabilities in a systemd unit, passes them on and the new process could use them to become root)
func startWithoutAmbientCaps(start func() error) error {
	// Each thread has its own capabilities, and the process gets those of the thread that starts it
	runtime.LockOSThread()

	caps, err := ambientCaps()
	if err != nil {
		runtime.UnlockOSThread()
		return fmt.Errorf("failed to get ambient capabilities: %w", err)
	}
	if len(caps) == 0 {
		defer runtime.UnlockOSThread()
		return start()
	}

	defer func() {
		// If the capabilities can't be restored, keep the thread locked so no other goroutine runs on it, and the thread ends with this goroutine
		// Otherwise, processes that other parts of the application start from this thread would randomly miss the capabilities
		rErr := raiseAmbientCaps(caps)
		if rErr == nil {
			runtime.UnlockOSThread()
		}
	}()

	_, err = prctlAmbient(prCapAmbientClearAll, 0)
	if err != nil {
		return fmt.Errorf("failed to clear ambient capabilities: %w", err)
	}

	return start()
}

// ambientCaps returns the ambient capabilities of the current thread
func ambientCaps() ([]uintptr, error) {
	var caps []uintptr
	for c := range uintptr(maxCapabilities) {
		isSet, err := prctlAmbient(prCapAmbientIsSet, c)
		if errors.Is(err, syscall.EINVAL) {
			// The kernel doesn't have this capability, nor any after it
			// Kernels older than 4.3 don't have ambient capabilities, and return this error for the first one
			break
		} else if err != nil {
			return nil, err
		}

		if isSet {
			caps = append(caps, c)
		}
	}

	return caps, nil
}

// raiseAmbientCaps adds to the ambient capabilities of the current thread
func raiseAmbientCaps(caps []uintptr) error {
	for _, c := range caps {
		_, err := prctlAmbient(prCapAmbientRaise, c)
		if err != nil {
			return err
		}
	}

	return nil
}

func prctlAmbient(op uintptr, capability uintptr) (bool, error) {
	res, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, prCapAmbient, op, capability, 0, 0, 0)
	if errno != 0 {
		return false, errno
	}

	return res == 1, nil
}
