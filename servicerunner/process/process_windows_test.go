package process

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Returned by OpenProcess when there's no process with the given PID
const errInvalidParameter = syscall.Errno(87)

// requireProcessExited checks that the process has exited
func requireProcessExited(t *testing.T, pid int) {
	t.Helper()

	handle, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid)) //nolint:gosec
	if err != nil {
		require.ErrorIs(t, err, errInvalidParameter)
		return
	}
	defer syscall.CloseHandle(handle) //nolint:errcheck

	// A process that has exited can still be opened while something else has a handle to it
	event, err := syscall.WaitForSingleObject(handle, 0)
	require.NoError(t, err)
	require.Equal(t, uint32(syscall.WAIT_OBJECT_0), event, "process is still running")
}

func TestStop(t *testing.T) {
	// The process can't be sent any signal, so it doesn't matter which one is set
	for name, sig := range map[string]os.Signal{
		"default shutdown signal": defaultShutdownSignal,
		"custom shutdown signal":  syscall.SIGTERM,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			// The grace timeout is longer than waitForResult waits, so the test fails if the service doesn't kill the process right away
			pidCh := make(chan int, 1)
			stdout := &syncBuffer{}
			errCh := startService(t, ctx,
				helper(t, "wait"),
				WithStdout(stdout),
				WithShutdownSignal(sig),
				WithShutdownGraceTimeout(time.Minute),
				WithOnStart(func(_ context.Context, pid int) {
					pidCh <- pid
				}),
			)

			stdout.waitForCount(t, "ready", 1)
			cancel()

			// Killing the process is the normal way to stop it, so it's not an error
			err := waitForResult(t, errCh)
			require.NoError(t, err)
			assert.Equal(t, "ready\n", stdout.String())
			requireProcessExited(t, <-pidCh)
		})
	}
}

func TestUserNotSupported(t *testing.T) {
	_, err := NewService(WithCommand("foo"), WithUser("nobody"))
	require.Error(t, err)
	require.ErrorContains(t, err, "not supported on windows")

	_, err = NewService(WithCommand("foo"), WithGroup("nobody"))
	require.Error(t, err)
	require.ErrorContains(t, err, "not supported on windows")
}
