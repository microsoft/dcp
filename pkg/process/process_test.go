/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package process_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"

	int_testutil "github.com/microsoft/dcp/internal/testutil"
	"github.com/microsoft/dcp/pkg/testutil"
)

var log logr.Logger

func TestMain(m *testing.M) {
	log = testutil.NewLogForTesting("process-tests")
	os.Exit(m.Run())
}

func TestIsProcessGoneErr(t *testing.T) {
	t.Parallel()

	require.True(t, process.IsProcessGoneErr(fmt.Errorf("wrapped: %w", os.ErrProcessDone)))
	require.True(t, process.IsProcessGoneErr(fmt.Errorf("wrapped: %w", process.ErrorProcessNotFound)))
	require.True(t, process.IsProcessGoneErr(fmt.Errorf("wrapped: %w", process.ErrProcessIdentityMismatch)))
	require.True(t, process.IsProcessGoneErr(&process.ErrProcessNotFound{Pid: 1234}))
	require.False(t, process.IsProcessGoneErr(errors.New("process table unavailable")))
	require.False(t, process.IsProcessGoneErr(nil))
}

func TestRunCompleted(t *testing.T) {
	t.Parallel()

	delayToolDir, err := getDelayToolDir()
	require.NoError(t, err)

	executor := process.NewOSExecutor(log)
	defer executor.Dispose()
	testCtx, cancel := testutil.GetTestContext(t, 10*time.Second)
	defer cancel()

	exitInfoChan := make(chan process.ProcessExitInfo, 1)

	go func() {
		// The command will wait for 300 ms and then exit with code 12.
		cmd := exec.Command("./delay", "-d", "300ms", "-e", "12")
		cmd.Dir = delayToolDir
		exitCode, runErr := process.RunToCompletion(testCtx, executor, cmd)
		exitInfoChan <- process.ProcessExitInfo{
			ExitCode: exitCode,
			Err:      runErr,
			PID:      process.UnknownPID,
		}
	}()

	select {
	case <-testCtx.Done():
		t.Fatal("test timed out")
	case ei := <-exitInfoChan:
		require.NoError(t, ei.Err, "Program execution failed unexpectedly")
		require.Equal(t, int32(12), ei.ExitCode, "Program exit code was not captured properly")
	}
}

// Tests that process is terminated when the context passed to RunToCompletion() expires.
func TestRunToCompletionDeadlineExceeded(t *testing.T) {
	t.Parallel()

	delayToolDir, err := getDelayToolDir()
	require.NoError(t, err)

	executor := process.NewOSExecutor(log)
	defer executor.Dispose()

	// Start the process, but use a context that expires within 2 seconds.
	// If it takes more than 10 seconds to receive a notification that the process has exited,
	// it means the process was not terminated properly upon context cancellation.
	// We do not care about the timing so much as we care about the process being terminated at all.

	// Command returns on its own after 15 seconds. This prevents the test from hanging.
	cmd := exec.Command("./delay", "-d", "15s")
	cmd.Dir = delayToolDir
	start := time.Now()
	ctx, cancelFn := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelFn()

	_, err = process.RunToCompletion(ctx, executor, cmd)

	elapsed := time.Since(start)
	elapsedStr := osutil.FormatDuration(elapsed)
	require.True(t, errors.Is(err, context.DeadlineExceeded))
	if elapsed > 10*time.Second {
		t.Fatal("Process was not terminated timely, elapsed time was ", elapsedStr)
	}
}

// Verifies that RunWithTimeout returns cancellation after process startup without waiting for normal completion.
func TestRunWithTimeout(t *testing.T) {
	t.Parallel()

	testCtx, cancelTest := testutil.GetTestContext(t, 0)
	defer cancelTest()
	// Exit delivery stops once the executor's lifetime context ends, so the executor must outlive the test context
	// cancelled when the test returns.
	executor := int_testutil.NewTestProcessExecutor(context.WithoutCancel(testCtx))
	defer executor.Dispose()

	cmd := exec.Command("run-with-timeout-test")
	ctx, cancelRun := context.WithCancel(testCtx)
	defer cancelRun()
	runCallEndedCh := make(chan error, 1)

	go func() {
		_, runErr := process.RunWithTimeout(ctx, executor, cmd)
		runCallEndedCh <- runErr
	}()

	var started []*int_testutil.ProcessExecution
	require.NoError(t, wait.PollUntilContextCancel(testCtx, time.Millisecond, true, func(_ context.Context) (bool, error) {
		started = executor.FindAll([]string{"run-with-timeout-test"}, "", nil)
		return len(started) == 1, nil
	}))
	cancelRun()
	select {
	case runErr := <-runCallEndedCh:
		require.ErrorIs(t, runErr, context.Canceled)
	case <-testCtx.Done():
		t.Fatal("RunWithTimeout did not return after cancellation")
	}

	// The test executor ignores cancellation; report the exit that termination would produce so the
	// RunToCompletion call abandoned by RunWithTimeout returns.
	executor.SimulateProcessExit(t, started[0].PID, int_testutil.KilledProcessExitCode)
}

// Verifies that ProcessHandle.WallClockStartTime returns the wall-clock start time of a live process.
func TestProcessHandleWallClockStartTime(t *testing.T) {
	t.Parallel()

	delayToolDir, err := getDelayToolDir()
	require.NoError(t, err)

	// Command returns on its own after 10 seconds to prevent hanging
	cmd := exec.Command("./delay", "-d", "10s")
	cmd.Dir = delayToolDir
	process.DecoupleFromParent(cmd)

	err = cmd.Start()
	require.NoError(t, err, "could not start the 'delay' test program")

	now := time.Now()

	// Ensure cleanup
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}()

	pid := process.Uint32_ToPidT(uint32(cmd.Process.Pid))
	handle, handleErr := process.FindProcessHandle(pid)
	require.NoError(t, handleErr)
	creationTime, creationErr := handle.WallClockStartTime()
	require.NoError(t, creationErr)

	require.False(t, creationTime.IsZero(), "process start time should not be zero")

	// Verify the creation time is close to the current time
	// Allow up to 2 seconds of tolerance to account for system scheduling and timing variations
	require.True(t, osutil.Within(creationTime, now, 2*time.Second),
		"process creation time %v should be roughly equivalent to current time %v",
		creationTime, now)
}

// Verifies that ProcessHandle.WallClockStartTime converts a captured identity to a nonzero display time
// even after the process has exited and been waited on.
func TestProcessHandleWallClockStartTimeAfterExit(t *testing.T) {
	t.Parallel()

	delayToolDir, toolLaunchErr := getDelayToolDir()
	require.NoError(t, toolLaunchErr)

	cmd := exec.Command("./delay", "-d", "30s")
	cmd.Dir = delayToolDir
	require.NoError(t, cmd.Start())

	handle, handleErr := process.ProcessHandleFromCmd(cmd)
	require.NoError(t, handleErr)
	require.NoError(t, cmd.Process.Kill())
	waitErr := cmd.Wait()
	require.True(t, waitErr == nil || process.IsEarlyProcessExitError(waitErr))

	creationTime, creationErr := handle.WallClockStartTime()
	require.NoError(t, creationErr)
	require.False(t, creationTime.IsZero())
}

func TestFindProcessHandle(t *testing.T) {
	t.Parallel()

	ctx, cancel := testutil.GetTestContext(t, 30*time.Second)
	defer cancel()

	pe := process.NewOSExecutor(log)
	defer pe.Dispose()

	delayToolDir, dirErr := getDelayToolDir()
	require.NoError(t, dirErr)

	// The command returns on its own to prevent the test from leaking a process if it fails early.
	cmd := exec.Command("./delay", "-d", "10s")
	cmd.Dir = delayToolDir
	handle, startWaitForExit, startErr := pe.StartProcess(ctx, cmd, nil, process.CreationFlagEnsureKillOnDispose, nil)
	require.NoError(t, startErr, "could not start the 'delay' test program")
	startWaitForExit()

	foundHandle, findErr := pe.FindProcessHandle(handle.Pid)
	require.NoError(t, findErr)
	require.Equal(t, handle.Pid, foundHandle.Pid)
	require.False(t, foundHandle.IdentityTime.IsZero(), "identity time should be resolved for a running process")
	require.True(t, osutil.Within(foundHandle.IdentityTime, handle.IdentityTime, process.ProcessIdentityTimeMaximumDifference),
		"resolved identity time %v should match the identity time reported at start %v", foundHandle.IdentityTime, handle.IdentityTime)

	require.NoError(t, pe.StopProcess(ctx, handle))

	_, goneErr := pe.FindProcessHandle(handle.Pid)
	require.Error(t, goneErr)
	require.True(t, process.IsProcessGoneErr(goneErr), "error for a terminated process should satisfy IsProcessGoneErr, got %v", goneErr)
}

// Tests that process is terminated when the context that was used to start the process is manually cancelled.
func TestRunCancelled(t *testing.T) {
	t.Parallel()

	delayToolDir, err := getDelayToolDir()
	require.NoError(t, err)

	executor := process.NewOSExecutor(log)
	defer executor.Dispose()

	// Command returns on its own after 20 seconds. This prevents the test from hanging.
	exitInfoChan := make(chan process.ProcessExitInfo, 2)
	cmd := exec.Command("./delay", "-d", "20s")
	cmd.Dir = delayToolDir
	process.DecoupleFromParent(cmd)
	var onProcessExited process.ProcessExitHandlerFunc = func(pid process.Pid_t, exitCode int32, err error) {
		exitInfoChan <- process.ProcessExitInfo{
			ExitCode: exitCode,
			Err:      err,
			PID:      pid,
		}
	}

	ctx, cancelFn := context.WithCancel(context.Background())

	go func() {
		_, startWaitForExit, processStartErr := executor.StartProcess(ctx, cmd, onProcessExited, process.CreationFlagsNone, nil)
		startupNotification := process.NewProcessExitInfo()
		if processStartErr != nil {
			startupNotification.Err = processStartErr
			exitInfoChan <- startupNotification
			return
		} else {
			startWaitForExit()
			exitInfoChan <- startupNotification
		}
	}()

	// Wait for the process to start.
	exitInfo := <-exitInfoChan
	require.NoError(t, exitInfo.Err, "Process failed to start")

	// Sleep for a bit to make sure the process is fully started and responsive to signals.
	time.Sleep(2 * time.Second)

	start := time.Now()
	cancelFn()
	exitInfo = <-exitInfoChan
	elapsed := time.Since(start)
	elapsedStr := osutil.FormatDuration(elapsed)

	require.True(t, errors.Is(exitInfo.Err, context.Canceled))
	if elapsed > 2*time.Second {
		t.Fatal("Process was not terminated timely, elapsed time was ", elapsedStr)
	}
}

// Tests that children of a process are terminated when the parent process is terminated.
func TestChildrenTerminated(t *testing.T) {
	type testcase struct {
		description    string
		processStartFn func(t *testing.T, cmd *exec.Cmd, e process.Executor) process.ProcessHandle
	}

	testcases := []testcase{
		{"external start", func(t *testing.T, cmd *exec.Cmd, _ process.Executor) process.ProcessHandle {
			err := cmd.Start()
			require.NoError(t, err, "could not start the 'delay' test program")
			handle, handleErr := process.ProcessHandleFromCmd(cmd)
			require.NoError(t, handleErr)
			require.False(t, handle.IdentityTime.IsZero(), "process identity time should not be zero")
			return handle
		}},
		{"executor start, no wait", func(t *testing.T, cmd *exec.Cmd, e process.Executor) process.ProcessHandle {
			handle, _, err := e.StartProcess(context.Background(), cmd, nil, process.CreationFlagsNone, nil)
			require.NoError(t, err, "could not start the 'delay' test program")
			require.False(t, handle.IdentityTime.IsZero(), "process identity time should not be zero")
			return handle
		}},
		{"executor start with wait", func(t *testing.T, cmd *exec.Cmd, e process.Executor) process.ProcessHandle {
			handle, startWaitForProcessExit, err := e.StartProcess(context.Background(), cmd, nil, process.CreationFlagsNone, nil)
			require.NoError(t, err, "could not start the 'delay' test program")
			startWaitForProcessExit()
			require.False(t, handle.IdentityTime.IsZero(), "process identity time should not be zero")
			return handle
		}},
	}

	t.Parallel()

	delayToolDir, toolLaunchErr := getDelayToolDir()
	require.NoError(t, toolLaunchErr)

	// Using a shared executor to make sure that process stopping works no matter how it was started.
	executor := process.NewOSExecutor(log)

	for _, tc := range testcases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			testCtx, testCancel := testutil.GetTestContext(t, 30*time.Second)
			defer testCancel()

			// All commands will return on its own after 20 seconds. This prevents the test from launching a bunch of processes
			// that turn into zombies.
			cmd := exec.Command("./delay", "--delay=20s", "--child-spec=2,1")
			cmd.Dir = delayToolDir

			process.DecoupleFromParent(cmd)

			rootP := tc.processStartFn(t, cmd, executor)

			// We ask for launching two children, with a single (grand)child each,
			// for a total of 4 child processes, so the expected tree size is 5.
			int_testutil.EnsureProcessTree(t, rootP, 5, 10*time.Second)

			processTree, err := process.GetProcessTree(testCtx, rootP)
			require.NoError(t, err)

			err = executor.StopProcess(testCtx, rootP)
			require.NoError(t, err)

			// Wait up to 10 seconds for all processes to exit. This guarantees that the test will only pass if StopProcess()
			// actually works, and not because 'delay' instances exited on their own (after 20 seconds).
			ensureAllStopped(t, processTree, 10*time.Second)
		})
	}
}

// Ensures that children using CreationFlagEnsureKillOnDispose are terminated when the executor is disposed.
func TestChildrenTerminatedOnDispose(t *testing.T) {
	t.Parallel()

	delayToolDir, toolLaunchErr := getDelayToolDir()
	require.NoError(t, toolLaunchErr)

	executor := process.NewOSExecutor(log)

	// Command return on its own after 20 seconds, so that it does not end up as a zombie process.
	cmd := exec.Command("./delay", "--delay=20s")
	cmd.Dir = delayToolDir
	processExited := make(chan struct{})

	_, startWaitForProcessExit, startErr := executor.StartProcess(
		context.Background(),
		cmd,
		process.ProcessExitHandlerFunc(func(_ process.Pid_t, _ int32, err error) {
			require.True(t, err == nil || process.IsEarlyProcessExitError(err), "The process could not be tracked: %v", err)
			close(processExited)
		}),
		process.CreationFlagEnsureKillOnDispose,
		nil,
	)
	require.NoError(t, startErr)
	startWaitForProcessExit()

	executor.Dispose()

	select {
	case <-processExited:
		// Process exited as expected, so the test passes.
	case <-time.After(10 * time.Second):
		require.Fail(t, "Process did not exit within 10 seconds after Dispose() was called")
	}
}

func TestWatchCatchesProcessExit(t *testing.T) {
	t.Parallel()

	delayToolDir, toolLaunchErr := getDelayToolDir()
	require.NoError(t, toolLaunchErr)

	// Set a reasonable timeout that gives the wait polling time to see the delay process exit
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
	defer cancel()
	// All commands will return on its own after 10 seconds. This prevents the test from launching a bunch of processes
	// that turn into zombies.
	cmd := exec.CommandContext(ctx, "./delay", "--delay=10s", "--child-spec=2,1")
	cmd.Dir = delayToolDir
	process.DecoupleFromParent(cmd)
	err := cmd.Start()
	require.NoError(t, err)

	handle, handleErr := process.ProcessHandleFromCmd(cmd)
	require.NoError(t, handleErr)
	delayProc, err := process.FindWaitableProcess(handle)
	require.NoError(t, err)

	err = delayProc.Wait(ctx)
	require.NoError(t, err)
}

func TestContextCancelsWatch(t *testing.T) {
	t.Parallel()

	delayToolDir, toolLaunchErr := getDelayToolDir()
	require.NoError(t, toolLaunchErr)

	// Set a reasonable timeout that gives the wait polling time to see the delay process exit
	testCtx, testCancel := context.WithTimeout(context.Background(), time.Second*30)
	defer testCancel()

	// All commands will return on its own after 20 seconds. This prevents the test from launching a bunch of processes
	// that turn into zombies.
	cmd := exec.CommandContext(testCtx, "./delay", "--delay=20s", "--child-spec=2,1")
	cmd.Dir = delayToolDir
	process.DecoupleFromParent(cmd)
	err := cmd.Start()

	require.NoError(t, err, "command should start without error")

	handle, handleErr := process.ProcessHandleFromCmd(cmd)
	require.NoError(t, handleErr)
	delayProc, err := process.FindWaitableProcess(handle)
	require.NoError(t, err, "find process should succeed without error")

	waitCtx, waitCancel := context.WithTimeout(context.Background(), time.Second*5)
	defer waitCancel()

	err = delayProc.Wait(waitCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded, "call to wait should return a context cancelation error")

	select {
	case <-testCtx.Done():
		require.Fail(t, "test timed out")
	default:
	}
}

func getDelayToolDir() (string, error) {
	return int_testutil.GetTestToolDir("delay")
}
