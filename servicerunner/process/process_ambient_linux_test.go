//go:build linux

package process

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const ambientCapsHelperEnv = "GO_KIT_PROCESS_AMBIENT_CAPS_HELPER"

// Prints the permitted, effective, and ambient capabilities of the process that runs it
const printCapsScript = `echo $(grep -E '^Cap(Prm|Eff|Amb):' /proc/self/status | cut -f 2)`

// TestAmbientCapsHelper runs the service in a separate process that isn't root and has ambient capabilities
// It does nothing unless started by TestAmbientCaps
func TestAmbientCapsHelper(t *testing.T) {
	if os.Getenv(ambientCapsHelperEnv) == "" {
		return
	}

	// Capabilities belong to threads, so everything must run on the same one to check that the service restores them
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	run := func(name string, opts ...Option) error {
		fmt.Print(name + ": ")
		svc, err := NewService(append([]Option{
			shell(printCapsScript),
			WithRestart(RestartNever),
			WithStdout(os.Stdout),
			WithLogger(slog.New(slog.DiscardHandler)),
		}, opts...)...)
		require.NoError(t, err)
		return svc(t.Context())
	}

	err := run("same user")
	require.NoError(t, err)
	err = run("other user", WithUser("54321"), WithGroup("54322"))
	require.NoError(t, err)
	err = run("other group", WithGroup("54322"))
	require.NoError(t, err)
	err = run("failed start", WithUser("54321"), WithGroup("54322"), WithCommand("/go-kit-no-such-command"))
	require.ErrorIs(t, err, os.ErrNotExist)
	fmt.Println()
	err = run("same user again")
	require.NoError(t, err)
}

// runHelperWithSetIDCaps runs a test in a separate process that isn't root, but can switch user because it has CAP_SETUID and CAP_SETGID as ambient capabilities
// This is what a systemd unit with User= and AmbientCapabilities=CAP_SETUID CAP_SETGID does
// It returns the output of the process, and skips the current test if it's not running as root
func runHelperWithSetIDCaps(t *testing.T, name string, env string) string {
	t.Helper()

	if os.Geteuid() != 0 {
		t.Skip("Setting ambient capabilities requires running the tests as root")
	}

	// The path in os.Args is in a folder that only root can access
	cmd := exec.Command("/proc/self/exe", "-test.run=^"+name+"$") //nolint:gosec // Runs the test binary itself
	cmd.Env = append(os.Environ(), env+"=1")
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential:  &syscall.Credential{Uid: 65534, Gid: 65534},
		AmbientCaps: []uintptr{6, 7},
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "output: %s", out)

	return string(out)
}

func TestAmbientCaps(t *testing.T) {
	out := runHelperWithSetIDCaps(t, "TestAmbientCapsHelper", ambientCapsHelperEnv)

	const (
		setIDCaps = "00000000000000c0 00000000000000c0 00000000000000c0"
		noCaps    = "0000000000000000 0000000000000000 0000000000000000"
	)
	lines := strings.Split(out, "\n")
	require.GreaterOrEqual(t, len(lines), 5, "output: %s", out)
	assert.Equal(t, []string{
		"same user: " + setIDCaps,
		"other user: " + noCaps,
		"other group: " + noCaps,
		"failed start: ",
		"same user again: " + setIDCaps,
	}, lines[:5])
}
