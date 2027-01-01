//go:build linux

package process

import (
	"context"
	"fmt"
	"io"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const killNotPermittedHelperEnv = "GO_KIT_PROCESS_KILL_NOT_PERMITTED_HELPER"

// TestKillNotPermittedHelper runs the service in a separate process that can start processes as a different user, but can't signal them
// It does nothing unless started by TestKillNotPermitted
func TestKillNotPermittedHelper(t *testing.T) {
	if os.Getenv(killNotPermittedHelperEnv) == "" {
		return
	}

	// Starts a process that runs for the given time, and stops the service right away
	run := func(t *testing.T, seconds string, graceTimeout time.Duration, onStart func()) (pid int, err error) {
		t.Helper()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// This stream never has data and never ends
		stdin, stdinWriter := io.Pipe()
		defer stdinWriter.Close() //nolint:errcheck

		errCh := startService(t, ctx,
			WithCommand("sleep", seconds),
			WithUser("54321"),
			WithGroup("54322"),
			WithWorkingDirectory("/"),
			WithStdin(stdin),
			WithShutdownGraceTimeout(graceTimeout),
			WithOnStart(func(_ context.Context, p int) {
				pid = p
				cancel()
				onStart()
			}),
		)
		err = waitForResult(t, errCh)
		return pid, err
	}

	// Signal 0 only checks if the process exists: the error is EPERM if it does, including when it exited but wasn't reaped, and ESRCH if it doesn't
	requireReaped := func(t *testing.T, pid int) {
		t.Helper()
		require.Eventually(t, func() bool {
			return syscall.Kill(pid, 0) == syscall.ESRCH //nolint:errorlint
		}, 5*time.Second, 10*time.Millisecond)
	}

	t.Run("returns an error if the process keeps running", func(t *testing.T) {
		pid, err := run(t, "1.5", 200*time.Millisecond, func() {})
		require.ErrorIs(t, err, syscall.EPERM)
		require.ErrorContains(t, err, "process 'sleep' could not be killed and may still be running")

		// The process is still there, and it's reaped when it exits
		err = syscall.Kill(pid, 0)
		require.ErrorIs(t, err, syscall.EPERM)
		requireReaped(t, pid)
	})

	t.Run("returns both errors if the start hook panics", func(t *testing.T) {
		pid, err := run(t, "1", 200*time.Millisecond, func() {
			panic("hook failed")
		})
		require.ErrorIs(t, err, syscall.EPERM)
		require.ErrorContains(t, err, "hook failed")
		requireReaped(t, pid)
	})

	t.Run("succeeds if the process exits on its own", func(t *testing.T) {
		start := time.Now()
		pid, err := run(t, "0.5", 5*time.Second, func() {})
		require.NoError(t, err)
		assert.Less(t, time.Since(start), 3*time.Second)
		requireReaped(t, pid)
	})

	fmt.Println("helper completed")
}

func TestKillNotPermitted(t *testing.T) {
	out := runHelperWithSetIDCaps(t, "TestKillNotPermittedHelper", killNotPermittedHelperEnv)
	assert.Contains(t, out, "helper completed")
}
