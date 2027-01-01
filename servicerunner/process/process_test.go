package process

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/italypaleale/go-kit/servicerunner"
)

// First argument that makes the test binary run one of the commands in runHelper instead of the tests
const helperArg = "go-kit-process-test-helper"

func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == helperArg {
		// Unlike os.Exit, this skips the exit hooks: the race detector's one waits for a second, and the one for code coverage can write to stderr
		syscall.Exit(runHelper(os.Args[2], os.Args[3:]))
	}

	m.Run()
}

// helper makes the service run the test binary itself with one of the commands in runHelper
// Unlike shell scripts, these commands work on every platform
func helper(t *testing.T, command string, args ...string) Option {
	t.Helper()

	exe, err := os.Executable()
	require.NoError(t, err)

	return WithCommand(exe, append([]string{helperArg, command}, args...)...)
}

// runHelper runs in the process started by the service, and returns its exit status
func runHelper(command string, args []string) int {
	switch command {
	case "exit":
		// Exits with the status in the first argument, after printing the second one if present
		if len(args) > 1 {
			fmt.Println(args[1])
		}
		return helperInt(args[0])
	case "succeed-on-run":
		// Fails until it has run as many times as the first argument, keeping the count in a file in the working directory
		data, _ := os.ReadFile("count")
		count := len(data) + 1
		err := os.WriteFile("count", bytes.Repeat([]byte("."), count), 0o600) //nolint:gosec // The path is constant
		if err != nil {
			return helperError(err)
		}
		if count < helperInt(args[0]) {
			return 1
		}
		return 0
	case "pid":
		fmt.Println(os.Getpid())
		return 1
	case "env":
		values := make([]string, len(args))
		for i, key := range args {
			values[i] = os.Getenv(key)
		}
		fmt.Println(strings.Join(values, "|"))
		return 0
	case "pwd":
		dir, err := os.Getwd()
		if err != nil {
			return helperError(err)
		}
		fmt.Println(dir)
		return 0
	case "output":
		fmt.Println("out")
		fmt.Fprintln(os.Stderr, "err")
		return 0
	case "cat":
		_, err := io.Copy(os.Stdout, os.Stdin)
		if err != nil {
			return helperError(err)
		}
		return 0
	case "read-line":
		fmt.Println("ready")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil {
			return helperError(err)
		}
		fmt.Print("got " + line)
		return 1
	case "wait":
		// Runs until it's stopped, with a limit so it's not left running forever if the test fails
		fmt.Println("ready")
		time.Sleep(time.Minute)
		return 0
	default:
		return helperError(fmt.Errorf("unknown command %q", command))
	}
}

func helperInt(arg string) int {
	n, err := strconv.Atoi(arg)
	if err != nil {
		return helperError(err)
	}
	return n
}

func helperError(err error) int {
	fmt.Fprintln(os.Stderr, "test helper:", err)
	return 100
}

// syncBuffer is a bytes.Buffer that is safe for concurrent use, since the output of the process is copied by a background goroutine
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	// Time of each write
	writes []time.Time
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.writes = append(b.writes, time.Now())
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Writes() []time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]time.Time(nil), b.writes...)
}

func (b *syncBuffer) waitForCount(t *testing.T, substr string, count int) {
	t.Helper()
	require.Eventually(t, func() bool {
		return strings.Count(b.String(), substr) >= count
	}, 5*time.Second, 5*time.Millisecond, "timed out waiting for %d occurrences of %q in %q", count, substr, b.String())
}

// startService runs the service in the background and returns a channel that receives its result
// The restart delay is shortened so tests don't wait, but options can override it
func startService(t *testing.T, ctx context.Context, opts ...Option) <-chan error {
	t.Helper()

	opts = append([]Option{
		WithLogger(slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))),
		WithRestartBackoff(5*time.Millisecond, 20*time.Millisecond),
	}, opts...)
	svc, err := NewService(opts...)
	require.NoError(t, err)

	errCh := make(chan error, 1)
	go func() {
		errCh <- svc(ctx)
	}()
	return errCh
}

func waitForResult(t *testing.T, errCh <-chan error) error {
	t.Helper()
	select {
	case err := <-errCh:
		return err
	case <-time.After(10 * time.Second):
		require.FailNow(t, "service did not return in time")
		return nil
	}
}

func TestCanceledBeforeStart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	stdout := &syncBuffer{}
	errCh := startService(t, ctx, helper(t, "exit", "0", "ran"), WithStdout(stdout))

	err := waitForResult(t, errCh)
	require.NoError(t, err)
	assert.Empty(t, stdout.String())
}

func TestRestart(t *testing.T) {
	t.Run("never, process succeeds", func(t *testing.T) {
		errCh := startService(t, t.Context(), helper(t, "exit", "0"), WithRestart(RestartNever))

		err := waitForResult(t, errCh)
		require.NoError(t, err)
	})

	t.Run("never, process fails", func(t *testing.T) {
		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(), helper(t, "exit", "3", "ran"), WithRestart(RestartNever), WithStdout(stdout))

		err := waitForResult(t, errCh)
		require.Error(t, err)
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(t, 3, exitErr.ExitCode())
		assert.Equal(t, "ran\n", stdout.String())
	})

	t.Run("on failure restarts until the process succeeds", func(t *testing.T) {
		// The counter file is in the working directory of the process
		dir := t.TempDir()
		errCh := startService(t, t.Context(),
			helper(t, "succeed-on-run", "3"),
			WithRestart(RestartOnFailure),
			WithWorkingDirectory(dir),
		)

		err := waitForResult(t, errCh)
		require.NoError(t, err)

		count, err := os.ReadFile(filepath.Join(dir, "count"))
		require.NoError(t, err)
		assert.Len(t, count, 3)
	})

	t.Run("always restarts after a successful exit", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		stdout := &syncBuffer{}
		errCh := startService(t, ctx, helper(t, "exit", "0", "ran"), WithStdout(stdout), WithRestartLimit(0))

		stdout.waitForCount(t, "ran", 3)
		cancel()

		err := waitForResult(t, errCh)
		require.NoError(t, err)
	})

	t.Run("the restart delay doubles at each restart", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		stdout := &syncBuffer{}
		errCh := startService(t, ctx,
			helper(t, "exit", "0", "ran"),
			WithStdout(stdout),
			WithRestartBackoff(20*time.Millisecond, 60*time.Millisecond),
			WithRestartLimit(0),
		)

		stdout.waitForCount(t, "ran", 5)
		cancel()

		err := waitForResult(t, errCh)
		require.NoError(t, err)

		// Only lower bounds are checked, as starting the process can take arbitrarily long on a busy machine
		writes := stdout.Writes()
		expectDelays := []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 60 * time.Millisecond, 60 * time.Millisecond}
		for i, expect := range expectDelays {
			assert.GreaterOrEqual(t, writes[i+1].Sub(writes[i]), expect, "delay before restart %d", i+1)
		}
	})

	t.Run("cancelling the context during the restart delay", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		stdout := &syncBuffer{}
		errCh := startService(t, ctx, helper(t, "exit", "0", "ran"), WithStdout(stdout), WithRestartBackoff(time.Hour, time.Hour))

		stdout.waitForCount(t, "ran", 1)
		cancel()

		err := waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Equal(t, "ran\n", stdout.String())
	})

	t.Run("does not restart when the process can't be started", func(t *testing.T) {
		errCh := startService(t, t.Context(), WithCommand("go-kit-process-test-command-does-not-exist"))

		err := waitForResult(t, errCh)
		require.Error(t, err)
		require.ErrorIs(t, err, exec.ErrNotFound)
		require.ErrorContains(t, err, "failed to start process")
	})
}

func TestRestartLimit(t *testing.T) {
	t.Run("gives up after the limit", func(t *testing.T) {
		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(),
			helper(t, "exit", "1", "ran"),
			WithStdout(stdout),
			WithRestart(RestartOnFailure),
			WithRestartLimit(2),
		)

		err := waitForResult(t, errCh)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrRestartLimitReached)
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(t, 1, exitErr.ExitCode())
		require.ErrorContains(t, err, "exited after being restarted 2 times in a row")

		// The first run, and then two restarts
		assert.Equal(t, 3, strings.Count(stdout.String(), "ran"))
	})

	t.Run("defaults to 5 restarts", func(t *testing.T) {
		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(), helper(t, "exit", "1", "ran"), WithStdout(stdout))

		err := waitForResult(t, errCh)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrRestartLimitReached)
		assert.Equal(t, 6, strings.Count(stdout.String(), "ran"))
	})

	t.Run("successful exits count too", func(t *testing.T) {
		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(), helper(t, "exit", "0", "ran"), WithStdout(stdout), WithRestartLimit(1))

		err := waitForResult(t, errCh)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrRestartLimitReached)
		assert.NotErrorAs(t, err, new(*exec.ExitError))
		assert.Equal(t, 2, strings.Count(stdout.String(), "ran"))
	})

	t.Run("a healthy run resets the count", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// Every run counts as healthy
		resetAfterAnyRun := func(o *options) {
			o.restartResetAfter = 0
		}

		stdout := &syncBuffer{}
		errCh := startService(t, ctx,
			helper(t, "exit", "1", "ran"),
			WithStdout(stdout),
			WithRestartLimit(1),
			resetAfterAnyRun,
		)

		stdout.waitForCount(t, "ran", 4)
		cancel()

		err := waitForResult(t, errCh)
		require.NoError(t, err)
	})

	t.Run("no limit", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		stdout := &syncBuffer{}
		errCh := startService(t, ctx, helper(t, "exit", "1", "ran"), WithStdout(stdout), WithRestartLimit(0))

		stdout.waitForCount(t, "ran", 10)
		cancel()

		err := waitForResult(t, errCh)
		require.NoError(t, err)
	})
}

func TestOnStart(t *testing.T) {
	t.Run("called with the PID at every start", func(t *testing.T) {
		var (
			mu   sync.Mutex
			pids []string
		)
		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(),
			helper(t, "pid"),
			WithStdout(stdout),
			WithRestartLimit(2),
			WithOnStart(func(_ context.Context, pid int) {
				mu.Lock()
				defer mu.Unlock()
				pids = append(pids, strconv.Itoa(pid))
			}),
		)

		err := waitForResult(t, errCh)
		require.ErrorIs(t, err, ErrRestartLimitReached)

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, pids, 3)
		assert.Equal(t, strings.Join(pids, "\n")+"\n", stdout.String())
	})

	t.Run("the context ends with the run", func(t *testing.T) {
		hookCtxCh := make(chan context.Context, 1)
		hookErrCh := make(chan error, 1)
		errCh := startService(t, t.Context(),
			helper(t, "exit", "0"),
			WithRestart(RestartNever),
			WithOnStart(func(ctx context.Context, _ int) {
				hookErrCh <- ctx.Err()
				hookCtxCh <- ctx
			}),
		)

		err := waitForResult(t, errCh)
		require.NoError(t, err)

		// The context was still active while the hook was running, and it's canceled once the process has exited
		err = <-hookErrCh
		require.NoError(t, err)
		hookCtx := <-hookCtxCh
		err = hookCtx.Err()
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("a panic stops the process", func(t *testing.T) {
		pidCh := make(chan int, 1)
		errCh := startService(t, t.Context(),
			helper(t, "wait"),
			WithOnStart(func(_ context.Context, pid int) {
				pidCh <- pid
				panic("boom")
			}),
		)

		err := waitForResult(t, errCh)
		require.Error(t, err)
		require.ErrorContains(t, err, "panicked: boom")
		requireProcessExited(t, <-pidCh)
	})
}

func TestEnvironment(t *testing.T) {
	t.Setenv("PROCESS_TEST_PARENT", "parent")
	t.Setenv("PROCESS_TEST_OVERRIDE", "parent")
	command := helper(t, "env", "PROCESS_TEST_PARENT", "PROCESS_TEST_OVERRIDE", "PROCESS_TEST_CHILD")

	t.Run("does not inherit the parent environment by default", func(t *testing.T) {
		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(), command,
			WithRestart(RestartNever),
			WithStdout(stdout),
			WithEnv("PROCESS_TEST_CHILD", "child"),
		)

		err := waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Equal(t, "||child\n", stdout.String())
	})

	t.Run("with the parent environment", func(t *testing.T) {
		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(), command, WithRestart(RestartNever), WithStdout(stdout), WithParentEnv())

		err := waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Equal(t, "parent|parent|\n", stdout.String())
	})

	t.Run("with the parent environment, adding and overriding variables", func(t *testing.T) {
		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(), command,
			WithRestart(RestartNever),
			WithStdout(stdout),
			WithParentEnv(),
			WithEnv("PROCESS_TEST_CHILD", "child"),
			WithEnv("PROCESS_TEST_OVERRIDE", "child"),
		)

		err := waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Equal(t, "parent|child|child\n", stdout.String())
	})
}

func TestWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	stdout := &syncBuffer{}
	errCh := startService(t, t.Context(), helper(t, "pwd"), WithRestart(RestartNever), WithStdout(stdout), WithWorkingDirectory(dir))

	err := waitForResult(t, errCh)
	require.NoError(t, err)

	// The same directory can have more than one path: it may be behind a symlink on macOS, or contain a short name on Windows
	expect, err := os.Stat(dir)
	require.NoError(t, err)
	got, err := os.Stat(strings.TrimSpace(stdout.String()))
	require.NoError(t, err)
	assert.True(t, os.SameFile(expect, got), "expected %q, got %q", dir, stdout.String())
}

func TestOutput(t *testing.T) {
	t.Run("stdout and stderr", func(t *testing.T) {
		stdout := &syncBuffer{}
		stderr := &syncBuffer{}
		errCh := startService(t, t.Context(),
			helper(t, "output"),
			WithRestart(RestartNever),
			WithStdout(stdout),
			WithStderr(stderr),
		)

		err := waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Equal(t, "out\n", stdout.String())
		assert.Equal(t, "err\n", stderr.String())
	})

	t.Run("output is discarded by default", func(t *testing.T) {
		errCh := startService(t, t.Context(), helper(t, "output"), WithRestart(RestartNever))

		err := waitForResult(t, errCh)
		require.NoError(t, err)
	})
}

func TestStdin(t *testing.T) {
	t.Run("from a reader", func(t *testing.T) {
		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(),
			helper(t, "cat"),
			WithRestart(RestartNever),
			WithStdin(strings.NewReader("hello\nworld\n")),
			WithStdout(stdout),
		)

		err := waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Equal(t, "hello\nworld\n", stdout.String())
	})

	t.Run("from a file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "input")
		err := os.WriteFile(path, []byte("from file\n"), 0o600)
		require.NoError(t, err)
		f, err := os.Open(path)
		require.NoError(t, err)
		defer f.Close() //nolint:errcheck

		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(), helper(t, "cat"), WithRestart(RestartNever), WithStdin(f), WithStdout(stdout))

		err = waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Equal(t, "from file\n", stdout.String())
	})

	t.Run("empty by default", func(t *testing.T) {
		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(), helper(t, "cat"), WithRestart(RestartNever), WithStdout(stdout))

		err := waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Empty(t, stdout.String())
	})

	t.Run("the end of the stream closes the input", func(t *testing.T) {
		pr, pw := io.Pipe()
		stdout := &syncBuffer{}
		errCh := startService(t, t.Context(), helper(t, "cat"), WithRestart(RestartNever), WithStdin(pr), WithStdout(stdout))

		_, err := pw.Write([]byte("streamed\n"))
		require.NoError(t, err)
		stdout.waitForCount(t, "streamed", 1)
		err = pw.Close()
		require.NoError(t, err)

		err = waitForResult(t, errCh)
		require.NoError(t, err)
		assert.Equal(t, "streamed\n", stdout.String())
	})

	t.Run("the stream is shared across restarts", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		pr, pw := io.Pipe()
		defer pw.Close() //nolint:errcheck

		stdout := &syncBuffer{}
		errCh := startService(t, ctx,
			helper(t, "read-line"),
			WithRestart(RestartOnFailure),
			WithStdin(pr),
			WithStdout(stdout),
		)

		// Each line is written once the run that should read it is up
		for i, line := range []string{"first", "second", "third"} {
			stdout.waitForCount(t, "ready", i+1)
			_, err := pw.Write([]byte(line + "\n"))
			require.NoError(t, err)
			stdout.waitForCount(t, "got "+line, 1)
		}

		cancel()
		err := waitForResult(t, errCh)
		require.NoError(t, err)
	})
}

func TestStdinPumpCarriesUnwrittenData(t *testing.T) {
	pump := newStdinPump(strings.NewReader("data"), slog.New(slog.DiscardHandler))
	defer pump.close()

	// The first run exits before taking its input, so the data goes to the next run
	pr, pw := io.Pipe()
	err := pr.Close()
	require.NoError(t, err)
	exited := make(chan struct{})
	pump.feed(pw, exited)
	assert.Equal(t, []byte("data"), pump.carry)

	pr, pw = io.Pipe()
	received := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(pr)
		received <- data
	}()
	pump.feed(pw, exited)
	assert.Equal(t, []byte("data"), <-received)
	assert.Empty(t, pump.carry)
}

func TestWithServiceRunner(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// The other service starts only once the process is running
	ready := servicerunner.NewReady()
	svc, err := NewService(
		helper(t, "wait"),
		WithOnStart(func(context.Context, int) {
			ready.Signal()
		}),
		WithLogger(slog.New(slog.DiscardHandler)),
	)
	require.NoError(t, err)

	// When the other service returns, the runner cancels the context, which stops the process
	var otherRan atomic.Bool
	other := ready.Await(func(ctx context.Context) error {
		otherRan.Store(true)
		return nil
	})

	err = servicerunner.NewServiceRunner(svc, other).Run(ctx)
	require.NoError(t, err)
	assert.True(t, otherRan.Load())
}
