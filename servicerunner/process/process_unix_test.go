//go:build unix

package process

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func shell(script string) Option {
	return WithCommand("sh", "-c", script)
}

// requireProcessExited checks that the process has exited and was reaped
func requireProcessExited(t *testing.T, pid int) {
	t.Helper()

	err := syscall.Kill(pid, 0)
	require.ErrorIs(t, err, syscall.ESRCH)
}

func TestStop(t *testing.T) {
	t.Run("stops gracefully when the context is canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		stdout := &syncBuffer{}
		errCh := startService(t, ctx,
			shell(`trap 'echo stopping; exit 0' TERM; echo ready; while :; do sleep 0.05; done`),
			WithStdout(stdout),
		)

		stdout.waitForCount(t, "ready", 1)
		cancel()

		err := waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Equal(t, "ready\nstopping\n", stdout.String())
	})

	t.Run("an exit status after the shutdown signal is not an error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		stdout := &syncBuffer{}
		errCh := startService(t, ctx,
			shell(`trap 'exit 3' TERM; echo ready; while :; do sleep 0.05; done`),
			WithStdout(stdout),
		)

		stdout.waitForCount(t, "ready", 1)
		cancel()

		err := waitForResult(t, errCh)
		require.NoError(t, err)
	})

	t.Run("kills the process after the grace timeout", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// The ignored signal is inherited by sleep too
		stdout := &syncBuffer{}
		errCh := startService(t, ctx,
			shell(`trap '' TERM; echo ready; while :; do sleep 0.05; done`),
			WithStdout(stdout),
			WithShutdownGraceTimeout(200*time.Millisecond),
		)

		stdout.waitForCount(t, "ready", 1)
		start := time.Now()
		cancel()

		err := waitForResult(t, errCh)
		require.Error(t, err)
		require.ErrorContains(t, err, "did not stop gracefully and was killed")
		assert.GreaterOrEqual(t, time.Since(start), 200*time.Millisecond)
	})

	t.Run("resumes a stopped process so it can handle the shutdown signal", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		stdout := &syncBuffer{}
		errCh := startService(t, ctx,
			shell(`trap 'echo stopping; exit 0' TERM; echo ready; kill -STOP $$; while :; do sleep 0.05; done`),
			WithStdout(stdout),
			WithShutdownGraceTimeout(2*time.Second),
		)

		// Give the shell time to stop itself, which it does right after printing
		stdout.waitForCount(t, "ready", 1)
		time.Sleep(100 * time.Millisecond)
		cancel()

		err := waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Equal(t, "ready\nstopping\n", stdout.String())
	})

	t.Run("sends a custom shutdown signal", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		stdout := &syncBuffer{}
		errCh := startService(t, ctx,
			shell(`trap 'echo got usr1; exit 0' USR1; echo ready; while :; do sleep 0.05; done`),
			WithStdout(stdout),
			WithShutdownSignal(syscall.SIGUSR1),
		)

		stdout.waitForCount(t, "ready", 1)
		cancel()

		err := waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Contains(t, stdout.String(), "got usr1")
	})

	t.Run("the shutdown signal reaches the process group", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// The background subshell gets the signal only if it's sent to the whole process group, not just to the shell
		stdout := &syncBuffer{}
		errCh := startService(t, ctx,
			shell(`(trap 'echo child stopping; exit 0' TERM; echo ready; while :; do sleep 0.05; done) & wait`),
			WithStdout(stdout),
		)

		stdout.waitForCount(t, "ready", 1)
		cancel()

		err := waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Contains(t, stdout.String(), "child stopping")
	})

	t.Run("cleans up background child processes when the leader exits on its own", func(t *testing.T) {
		dir := t.TempDir()
		pidFile := filepath.Join(dir, "child.pid")

		errCh := startService(t, t.Context(),
			shell(`sleep 60 </dev/null >/dev/null 2>&1 & echo $! > child.pid; exit 0`),
			WithWorkingDirectory(dir),
			WithRestart(RestartNever),
		)

		err := waitForResult(t, errCh)
		require.NoError(t, err)

		rawPid, err := os.ReadFile(pidFile) //nolint:gosec // Test-created path
		require.NoError(t, err)
		childPid, err := strconv.Atoi(strings.TrimSpace(string(rawPid)))
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			killErr := syscall.Kill(childPid, 0)
			return killErr != nil
		}, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("kills surviving group members that ignore SIGTERM after leader exits", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		dir := t.TempDir()
		pidFile := filepath.Join(dir, "child.pid")
		stdout := &syncBuffer{}

		errCh := startService(t, ctx,
			shell(`(trap '' TERM; exec sleep 60 </dev/null >/dev/null 2>&1) & echo $! > child.pid; trap 'exit 0' TERM; echo ready; while :; do sleep 0.05; done`),
			WithWorkingDirectory(dir),
			WithStdout(stdout),
			WithShutdownGraceTimeout(200*time.Millisecond),
		)

		stdout.waitForCount(t, "ready", 1)
		cancel()

		err := waitForResult(t, errCh)
		require.Error(t, err)
		require.ErrorContains(t, err, "did not stop gracefully and was killed")

		rawPid, err := os.ReadFile(pidFile) //nolint:gosec // Test-created path
		require.NoError(t, err)
		childPid, err := strconv.Atoi(strings.TrimSpace(string(rawPid)))
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			killErr := syscall.Kill(childPid, 0)
			return killErr != nil
		}, 2*time.Second, 10*time.Millisecond)
	})
}

func TestRunAsUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("Switching user requires running the tests as root")
	}

	t.Run("user in the database", func(t *testing.T) {
		nobody, err := user.Lookup("nobody")
		if err != nil {
			t.Skip("User 'nobody' doesn't exist")
		}

		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(),
			shell(`id -u; id -g`),
			WithRestart(RestartNever),
			WithStdout(stdout),
			WithUser("nobody"),
			WithWorkingDirectory("/"),
		)

		err = waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Equal(t, nobody.Uid+"\n"+nobody.Gid+"\n", stdout.String())
	})

	t.Run("numeric IDs not in the database", func(t *testing.T) {
		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(),
			shell(`id -u; id -g; id -G`),
			WithRestart(RestartNever),
			WithStdout(stdout),
			WithUser("54321"),
			WithGroup("54322"),
			WithWorkingDirectory("/"),
		)

		err := waitForResult(t, errCh)
		require.NoError(t, err)

		// No supplementary groups are inherited from the current process
		assert.Equal(t, "54321\n54322\n54322\n", stdout.String())
	})
}

func TestResolveCredential(t *testing.T) {
	root, err := user.LookupId("0")
	require.NoError(t, err)
	rootGroups, err := supplementaryGroups(root)
	require.NoError(t, err)
	rootGroup, err := user.LookupGroupId("0")
	require.NoError(t, err)

	tests := []struct {
		name    string
		user    string
		group   string
		want    *credential
		wantErr string
	}{
		{
			name: "no user or group",
			want: nil,
		},
		{
			name: "user by name",
			user: root.Username,
			want: &credential{Uid: 0, Gid: 0, Groups: rootGroups},
		},
		{
			name: "user by ID",
			user: "0",
			want: &credential{Uid: 0, Gid: 0, Groups: rootGroups},
		},
		{
			name:  "user with a different group",
			user:  "0",
			group: "54322",
			want: &credential{
				Uid: 0,
				Gid: 54322,
				Groups: slices.DeleteFunc(slices.Clone(rootGroups), func(g uint32) bool {
					return g == 0
				}),
			},
		},
		{
			name:  "numeric IDs not in the database",
			user:  "54321",
			group: "54322",
			want:  &credential{Uid: 54321, Gid: 54322},
		},
		{
			name:  "group by name only",
			group: rootGroup.Name,
			want:  &credential{Uid: uint32(os.Getuid()), Gid: 0}, //nolint:gosec
		},
		{
			name:    "numeric user not in the database without a group",
			user:    "54321",
			wantErr: "must be set with WithGroup",
		},
		{
			name:    "unknown user name",
			user:    "go-kit-no-such-user",
			wantErr: `failed to look up user "go-kit-no-such-user"`,
		},
		{
			name:    "unknown group name",
			group:   "go-kit-no-such-group",
			wantErr: `failed to look up group "go-kit-no-such-group"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cred, err := resolveCredential(tc.user, tc.group)
			if tc.wantErr != "" {
				require.Error(t, err)
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, cred)
		})
	}
}

// fakeSignal is an os.Signal that isn't a syscall.Signal
type fakeSignal struct{}

func (fakeSignal) String() string { return "fake" }
func (fakeSignal) Signal()        {}

func TestSignalValidation(t *testing.T) {
	t.Run("unsupported shutdown signal", func(t *testing.T) {
		_, err := NewService(WithCommand("foo"), WithShutdownSignal(fakeSignal{}))
		require.Error(t, err)
		require.ErrorContains(t, err, "unsupported shutdown signal: fake")
	})

	t.Run("unsupported parent death signal", func(t *testing.T) {
		_, err := NewService(WithCommand("foo"), WithParentDeathSignal(fakeSignal{}))
		require.Error(t, err)
		require.ErrorContains(t, err, "unsupported parent death signal: fake")
	})

	t.Run("nil parent death signal disables it", func(t *testing.T) {
		_, err := NewService(WithCommand("foo"), WithParentDeathSignal(nil))
		require.NoError(t, err)
	})
}
