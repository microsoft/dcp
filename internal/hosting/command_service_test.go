/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package hosting

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/wait"

	internal_testutil "github.com/microsoft/dcp/internal/testutil"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

const (
	commandServiceTestName = "test-service"

	// The test executor hands out sequential PIDs starting at 1, and every test uses its own executor.
	firstTestProcessPID process.Pid_t = 1

	// How long tests watch for something that must not happen (for example, a blocked call returning).
	// The absence of an event can only be observed for a limited time, so a short, fixed period is used.
	absenceObservationPeriod = 200 * time.Millisecond

	// How much output a command writes to fill all buffers between the command and a forwarding destination
	// that does not accept output, so that the command blocks writing it.
	destinationBlockingOutputSize = 4 * maxForwardedLineSize

	// How long tests wait for a command to fill the buffers between the command and a forwarding destination
	// that does not accept output. The buffers cannot be observed, so the period is much longer than filling them takes.
	outputBufferFillPeriod = 500 * time.Millisecond

	// How long tests that run real processes can take. Starting a process can take seconds on a busy machine.
	realProcessTestTimeout = 30 * time.Second
)

// newTestCommandService creates a CommandService backed by an executor that never runs a real process.
func newTestCommandService(
	t *testing.T,
	executor process.Executor,
	options CommandServiceRunOptions,
) *CommandService {
	t.Helper()

	return NewCommandService(
		commandServiceTestName,
		exec.Command("dcp-command-service-test"),
		executor,
		options,
		logr.Discard(),
	)
}

// waitForTestProcessStart blocks until the service has started its process, so the test can
// simulate an exit for it.
func waitForTestProcessStart(t *testing.T, ctx context.Context, executor *internal_testutil.TestProcessExecutor) {
	t.Helper()

	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if _, found := executor.FindByPid(firstTestProcessPID); found {
			return
		}
		select {
		case <-ctx.Done():
			require.FailNow(t, "timed out waiting for the service process to start")
		case <-ticker.C:
		}
	}
}

func runCommandServiceAsync(svc *CommandService, ctx context.Context) <-chan error {
	runResult := make(chan error, 1)
	go func() {
		runResult <- svc.Run(ctx)
	}()
	return runResult
}

func Test_CommandService_CleanExitIsNotAnError(t *testing.T) {
	execCtx, cancelExecCtx := testutil.GetTestContext(t, hostingTestTimeout)
	defer cancelExecCtx()

	executor := internal_testutil.NewTestProcessExecutor(execCtx)
	defer executor.Dispose()

	svc := newTestCommandService(t, executor, 0)
	runResult := runCommandServiceAsync(svc, execCtx)

	waitForTestProcessStart(t, execCtx, executor)
	executor.SimulateProcessExit(t, firstTestProcessPID, 0)

	require.NoError(t, <-runResult)
}

// Test_CommandService_UnexpectedExitIsReported covers the failure that leaves DCP without the
// component the service was hosting: the process exits on its own with a non-zero code while the
// service is still supposed to be running.
func Test_CommandService_UnexpectedExitIsReported(t *testing.T) {
	execCtx, cancelExecCtx := testutil.GetTestContext(t, hostingTestTimeout)
	defer cancelExecCtx()

	executor := internal_testutil.NewTestProcessExecutor(execCtx)
	defer executor.Dispose()

	svc := newTestCommandService(t, executor, 0)
	runResult := runCommandServiceAsync(svc, execCtx)

	waitForTestProcessStart(t, execCtx, executor)
	executor.SimulateProcessExit(t, firstTestProcessPID, 1)

	runErr := <-runResult
	require.Error(t, runErr)
	require.ErrorContains(t, runErr, commandServiceTestName)
	require.ErrorContains(t, runErr, "exit code 1")
}

// Test_CommandService_ExitAfterCancellationIsNotAnError verifies that shutting DCP down does not
// report a failure. Terminating a process yields a non-zero exit code on most platforms, and that
// is the expected outcome once the service context is cancelled.
func Test_CommandService_ExitAfterCancellationIsNotAnError(t *testing.T) {
	execCtx, cancelExecCtx := testutil.GetTestContext(t, hostingTestTimeout)
	defer cancelExecCtx()

	executor := internal_testutil.NewTestProcessExecutor(execCtx)
	defer executor.Dispose()

	svcCtx, cancelSvcCtx := context.WithCancel(execCtx)
	defer cancelSvcCtx()

	svc := newTestCommandService(t, executor, 0)
	runResult := runCommandServiceAsync(svc, svcCtx)

	waitForTestProcessStart(t, execCtx, executor)
	cancelSvcCtx()
	executor.SimulateProcessExit(t, firstTestProcessPID, internal_testutil.KilledProcessExitCode)

	require.NoError(t, <-runResult)
}

// Test_CommandService_UnexpectedExitIsReportedWhenNotTerminated covers the same unexpected exit for
// services that outlive their context (CommandServiceRunOptionDontTerminate), which take a
// different path out of Run.
func Test_CommandService_UnexpectedExitIsReportedWhenNotTerminated(t *testing.T) {
	execCtx, cancelExecCtx := testutil.GetTestContext(t, hostingTestTimeout)
	defer cancelExecCtx()

	executor := internal_testutil.NewTestProcessExecutor(execCtx)
	defer executor.Dispose()

	svc := newTestCommandService(t, executor, CommandServiceRunOptionDontTerminate)
	runResult := runCommandServiceAsync(svc, execCtx)

	waitForTestProcessStart(t, execCtx, executor)
	executor.SimulateProcessExit(t, firstTestProcessPID, 3)

	runErr := <-runResult
	require.Error(t, runErr)
	require.ErrorContains(t, runErr, "exit code 3")
}

// Verifies that CommandService.Run with CommandServiceRunOptionWaitForExit does not return after context cancellation
// until the process has exited, so files held open by the process can be removed without retries once Run returns.
func Test_CommandService_WaitForExitReleasesProcessFiles(t *testing.T) {
	execCtx, cancelExecCtx := testutil.GetTestContext(t, hostingTestTimeout)
	defer cancelExecCtx()

	delayToolPath, toolErr := internal_testutil.GetTestToolPath("delay")
	require.NoError(t, toolErr)

	sessionDir := t.TempDir()
	readyFilePath := filepath.Join(sessionDir, "ready")
	heldFile, heldFileErr := usvc_io.CreateNewFile(filepath.Join(sessionDir, "held.log"), osutil.PermissionOnlyOwnerReadWrite)
	require.NoError(t, heldFileErr)

	cmd := exec.Command(delayToolPath, "--delay=3s", "--ready-file="+readyFilePath)
	cmd.Stdout = heldFile // The process holds the file open for its lifetime.

	executor := process.NewOSExecutor(logr.Discard())
	defer executor.Dispose()

	svc := NewCommandService(
		commandServiceTestName,
		cmd,
		executor,
		CommandServiceRunOptionDontTerminate|CommandServiceRunOptionWaitForExit,
		logr.Discard(),
	)
	svcCtx, cancelSvcCtx := context.WithCancel(execCtx)
	defer cancelSvcCtx()
	runResult := runCommandServiceAsync(svc, svcCtx)

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for _, statErr := os.Stat(readyFilePath); statErr != nil; _, statErr = os.Stat(readyFilePath) {
		select {
		case <-execCtx.Done():
			require.FailNow(t, "timed out waiting for the service process to start")
		case <-ticker.C:
		}
	}

	cancelSvcCtx()
	select {
	case runErr := <-runResult:
		require.NoError(t, runErr)
	case <-execCtx.Done():
		require.FailNow(t, "timed out waiting for the service to stop")
	}

	require.NoError(t, heldFile.Close())
	require.NoError(t, os.RemoveAll(sessionDir))
	require.Equal(t, int32(0), svc.exitCode, "the service should report the exit of its process")
}

// Test_CommandService_ProcessTrackingErrorIsReported verifies that a failure to observe the process
// exit is surfaced even though no exit code is available.
func Test_CommandService_ProcessTrackingErrorIsReported(t *testing.T) {
	execCtx, cancelExecCtx := testutil.GetTestContext(t, hostingTestTimeout)
	defer cancelExecCtx()

	trackingErr := errors.New("could not track the process")
	executor := &exitErrorExecutor{
		TestProcessExecutor: internal_testutil.NewTestProcessExecutor(execCtx),
		exitErr:             trackingErr,
	}
	defer executor.Dispose()

	svc := newTestCommandService(t, executor, 0)

	require.ErrorIs(t, svc.Run(execCtx), trackingErr)
}

// exitErrorExecutor reports process exit with an error instead of an exit code, which happens when
// the process could not be tracked to completion.
type exitErrorExecutor struct {
	*internal_testutil.TestProcessExecutor
	exitErr error
}

func (e *exitErrorExecutor) StartProcess(
	ctx context.Context,
	cmd *exec.Cmd,
	exitHandler process.ProcessExitHandler,
	creationFlags process.ProcessCreationFlag,
	sysCreateProcess process.SysCreateProcessFunc,
) (process.ProcessHandle, func(), error) {
	handle, startWaitForProcessExit, startErr := e.TestProcessExecutor.StartProcess(
		ctx,
		cmd,
		exitHandler,
		creationFlags,
		sysCreateProcess,
	)
	if startErr != nil {
		return handle, startWaitForProcessExit, startErr
	}

	return handle, func() {
		startWaitForProcessExit()
		exitHandler.OnProcessExited(handle.Pid, process.UnknownExitCode, e.exitErr)
	}, nil
}

var _ process.Executor = (*exitErrorExecutor)(nil)

// Verifies that CommandService forwards the command stderr to the configured destination,
// and keeps forwarding after Run returns for a service that outlives its context, until the command exits.
func Test_CommandService_ForwardsStderrUntilCommandExits(t *testing.T) {
	execCtx, cancelExecCtx := testutil.GetTestContext(t, hostingTestTimeout)
	defer cancelExecCtx()

	executor := internal_testutil.NewTestProcessExecutor(execCtx)
	defer executor.Dispose()

	svcCtx, cancelSvcCtx := context.WithCancel(execCtx)
	defer cancelSvcCtx()

	svc := newTestCommandService(t, executor, CommandServiceRunOptionShowStderr|CommandServiceRunOptionDontTerminate)
	stderrWrites := make(chan string, 10)
	svc.stderr = channelWriter(stderrWrites)

	runResult := runCommandServiceAsync(svc, svcCtx)
	waitForTestProcessStart(t, execCtx, executor)
	pe, found := executor.FindByPid(firstTestProcessPID)
	require.True(t, found)

	_, stderrWriteErr := pe.Cmd.Stderr.Write([]byte("err before cancel\n"))
	require.NoError(t, stderrWriteErr)
	requireForwarded(t, execCtx, stderrWrites, "err before cancel\n")

	cancelSvcCtx()
	require.NoError(t, <-runResult)

	_, stderrWriteErr = pe.Cmd.Stderr.Write([]byte("err after cancel"))
	require.NoError(t, stderrWriteErr, "command output must stay writable while the command runs")

	executor.SimulateProcessExit(t, firstTestProcessPID, 0)
	requireForwarded(t, execCtx, stderrWrites, "err after cancel"+string(osutil.LineSep()))
}

// Verifies that CommandService.Run, after the command exits, does not return until the output
// that the command wrote before exiting has been forwarded.
func Test_CommandService_RunWaitsForStderrForwarding(t *testing.T) {
	execCtx, cancelExecCtx := testutil.GetTestContext(t, hostingTestTimeout)
	defer cancelExecCtx()

	executor := internal_testutil.NewTestProcessExecutor(execCtx)
	defer executor.Dispose()

	svc := newTestCommandService(t, executor, CommandServiceRunOptionShowStderr)
	stderr := newBlockingWriter()
	defer stderr.unblock()
	svc.stderr = stderr
	// The test, rather than the drain timeout, decides when forwarding can complete.
	svc.outputDrainTimeout = hostingTestTimeout

	runResult := runCommandServiceAsync(svc, execCtx)
	waitForTestProcessStart(t, execCtx, executor)
	pe, found := executor.FindByPid(firstTestProcessPID)
	require.True(t, found)

	_, writeErr := pe.Cmd.Stderr.Write([]byte("final output\n"))
	require.NoError(t, writeErr)
	executor.SimulateProcessExit(t, firstTestProcessPID, 0)

	select {
	case <-stderr.writeStarted:
	case <-execCtx.Done():
		require.FailNow(t, "timed out waiting for the command output to be forwarded")
	}

	select {
	case <-runResult:
		require.FailNow(t, "Run returned before the command output was forwarded")
	case <-time.After(absenceObservationPeriod):
	}

	stderr.unblock()
	require.NoError(t, <-runResult)
	require.Equal(t, "final output\n", stderr.String())
}

// Verifies that CommandService.Run returns after the command exits even if the command output
// cannot be forwarded because the destination does not accept it.
func Test_CommandService_RunReturnsWhenStderrForwardingIsStuck(t *testing.T) {
	execCtx, cancelExecCtx := testutil.GetTestContext(t, hostingTestTimeout)
	defer cancelExecCtx()

	executor := internal_testutil.NewTestProcessExecutor(execCtx)
	defer executor.Dispose()

	svc := newTestCommandService(t, executor, CommandServiceRunOptionShowStderr)
	stderr := newBlockingWriter()
	defer stderr.unblock()
	svc.stderr = stderr
	svc.outputDrainTimeout = time.Millisecond

	runResult := runCommandServiceAsync(svc, execCtx)
	waitForTestProcessStart(t, execCtx, executor)
	pe, found := executor.FindByPid(firstTestProcessPID)
	require.True(t, found)

	_, writeErr := pe.Cmd.Stderr.Write([]byte("output that cannot be forwarded\n"))
	require.NoError(t, writeErr)
	executor.SimulateProcessExit(t, firstTestProcessPID, 0)

	select {
	case runErr := <-runResult:
		require.NoError(t, runErr)
	case <-execCtx.Done():
		require.FailNow(t, "Run did not return while the command output could not be forwarded")
	}
}

// Verifies that CommandService makes the command wait when its output is written faster than it can be forwarded,
// instead of buffering an unlimited amount of output in memory.
func Test_CommandService_ThrottlesCommandWhenStderrForwardingFallsBehind(t *testing.T) {
	execCtx, cancelExecCtx := testutil.GetTestContext(t, hostingTestTimeout)
	defer cancelExecCtx()

	executor := internal_testutil.NewTestProcessExecutor(execCtx)
	defer executor.Dispose()

	svc := newTestCommandService(t, executor, CommandServiceRunOptionShowStderr)
	stderr := newBlockingWriter()
	defer stderr.unblock()
	svc.stderr = stderr
	// Run must return only after all output has been forwarded, so that the output can be verified.
	svc.outputDrainTimeout = hostingTestTimeout

	runResult := runCommandServiceAsync(svc, execCtx)
	waitForTestProcessStart(t, execCtx, executor)
	pe, found := executor.FindByPid(firstTestProcessPID)
	require.True(t, found)

	// While the destination is blocked, the forwarder can hold at most one line buffer and one pipe buffer of output.
	line := strings.Repeat("a", 1023) + "\n"
	output := []byte(strings.Repeat(line, destinationBlockingOutputSize/len(line)))
	writeResult := make(chan error, 1)
	go func() {
		_, writeErr := pe.Cmd.Stderr.Write(output)
		writeResult <- writeErr
	}()

	select {
	case <-writeResult:
		require.FailNow(t, "the command output was buffered without limit while it could not be forwarded")
	case <-time.After(absenceObservationPeriod):
	}

	stderr.unblock()
	select {
	case writeErr := <-writeResult:
		require.NoError(t, writeErr)
	case <-execCtx.Done():
		require.FailNow(t, "the command output was not forwarded after the destination accepted it")
	}

	executor.SimulateProcessExit(t, firstTestProcessPID, 0)
	require.NoError(t, <-runResult)
	require.Equal(t, len(output), len(stderr.String()))
}

// Verifies that CommandService.Run reports the exit of a command while a descendant of the command,
// which inherited the forwarded command stderr, keeps running and holds the stderr pipe open.
func Test_CommandService_ReportsExitWhileDescendantHoldsStderr(t *testing.T) {
	execCtx, cancelExecCtx := testutil.GetTestContext(t, realProcessTestTimeout)
	defer cancelExecCtx()

	delayPath, delayPathErr := internal_testutil.GetTestToolPath("delay")
	require.NoError(t, delayPathErr)
	readyPath := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(delayPath, "--delay=10m", "--child-spec=1", "--hold-pipe", "--ready-file="+readyPath)

	executor := newStartReportingExecutor()
	// Registered before the cleanup that kills the delay child, so that it runs after it (cleanups run in reverse order).
	// On Windows, disposing the executor terminates the child asynchronously, and killing a terminating process fails.
	t.Cleanup(executor.Dispose)
	svc := NewCommandService(
		commandServiceTestName,
		cmd,
		executor,
		CommandServiceRunOptionShowStderr|CommandServiceRunOptionDontTerminate,
		logr.Discard(),
	)
	svc.stderr = io.Discard
	svc.outputDrainTimeout = time.Millisecond

	runResult := runCommandServiceAsync(svc, execCtx)
	root := executor.waitForStart(t, execCtx)
	child := waitForDelayChild(t, execCtx, root, readyPath)
	t.Cleanup(func() { killProcess(t, child) })

	killProcess(t, root)

	select {
	case runErr := <-runResult:
		require.ErrorContains(t, runErr, "exited unexpectedly")
	case <-execCtx.Done():
		require.FailNow(t, "Run did not report the command exit while a descendant of the command held its stderr open")
	}
}

// Verifies that CommandService.Run reports the exit of a command that is blocked writing to stderr,
// because the destination of the forwarded output does not accept it.
func Test_CommandService_ReportsExitWhileStderrForwardingIsBlocked(t *testing.T) {
	execCtx, cancelExecCtx := testutil.GetTestContext(t, realProcessTestTimeout)
	defer cancelExecCtx()

	delayPath, delayPathErr := internal_testutil.GetTestToolPath("delay")
	require.NoError(t, delayPathErr)
	cmd := exec.Command(delayPath, "--delay=10m", fmt.Sprintf("--stderr-bytes=%d", destinationBlockingOutputSize))

	executor := newStartReportingExecutor()
	defer executor.Dispose()
	svc := NewCommandService(commandServiceTestName, cmd, executor, CommandServiceRunOptionShowStderr, logr.Discard())
	stderr := newBlockingWriter()
	defer stderr.unblock()
	svc.stderr = stderr
	svc.outputDrainTimeout = time.Millisecond

	runResult := runCommandServiceAsync(svc, execCtx)
	root := executor.waitForStart(t, execCtx)
	select {
	case <-stderr.writeStarted:
	case <-execCtx.Done():
		require.FailNow(t, "timed out waiting for the command output to be forwarded")
	}
	time.Sleep(outputBufferFillPeriod)

	killProcess(t, root)

	select {
	case runErr := <-runResult:
		require.ErrorContains(t, runErr, "exited unexpectedly")
	case <-execCtx.Done():
		require.FailNow(t, "Run did not report the command exit while the command output could not be forwarded")
	}
}

// startReportingExecutor is an OS process executor that reports the result of every process start.
// When it is disposed, it stops the processes that it started, and their descendants, if they are still running,
// so that a failing test does not leave them behind.
type startReportingExecutor struct {
	process.Executor
	started chan processStartResult
}

// processStartResult is the result of a StartProcess call.
type processStartResult struct {
	handle process.ProcessHandle
	err    error
}

func newStartReportingExecutor() *startReportingExecutor {
	return &startReportingExecutor{
		Executor: process.NewOSExecutor(logr.Discard()),
		started:  make(chan processStartResult, 1),
	}
}

func (e *startReportingExecutor) StartProcess(
	ctx context.Context,
	cmd *exec.Cmd,
	exitHandler process.ProcessExitHandler,
	creationFlags process.ProcessCreationFlag,
	sysCreateProcess process.SysCreateProcessFunc,
) (process.ProcessHandle, func(), error) {
	handle, startWaitForProcessExit, startErr := e.Executor.StartProcess(
		ctx,
		cmd,
		exitHandler,
		creationFlags|process.CreationFlagEnsureKillOnDispose,
		sysCreateProcess,
	)
	e.started <- processStartResult{handle: handle, err: startErr}
	return handle, startWaitForProcessExit, startErr
}

// waitForStart returns the handle of the next process started by the executor.
func (e *startReportingExecutor) waitForStart(t *testing.T, ctx context.Context) process.ProcessHandle {
	t.Helper()

	select {
	case result := <-e.started:
		require.NoError(t, result.err, "the service process did not start")
		return result.handle
	case <-ctx.Done():
		require.FailNow(t, "timed out waiting for the service process to start")
		return process.ProcessHandle{}
	}
}

var _ process.Executor = (*startReportingExecutor)(nil)

// waitForDelayChild waits until the delay tool process identified by root has started its child process,
// and returns the child process handle. The delay tool must run with --child-spec=1 and --ready-file=readyPath options.
func waitForDelayChild(t *testing.T, ctx context.Context, root process.ProcessHandle, readyPath string) process.ProcessHandle {
	t.Helper()

	pollErr := wait.PollUntilContextCancel(ctx, 25*time.Millisecond, true, func(context.Context) (bool, error) {
		_, statErr := os.Stat(readyPath)
		if errors.Is(statErr, os.ErrNotExist) {
			return false, nil
		}
		return statErr == nil, statErr
	})
	require.NoError(t, pollErr, "the delay tool did not start its child process")

	tree, treeErr := process.GetProcessTree(ctx, root)
	require.NoError(t, treeErr)
	require.Len(t, tree, 2, "the delay tool must have exactly one child process")
	return tree[1]
}

// killProcess terminates the process immediately, without terminating its descendants.
// If the process is no longer running, killProcess does nothing.
func killProcess(t *testing.T, handle process.ProcessHandle) {
	t.Helper()

	osProcess, findErr := handle.OsProcess()
	if process.IsProcessGoneErr(findErr) {
		return
	}
	require.NoError(t, findErr)
	require.NoError(t, errors.Join(osProcess.Kill(), osProcess.Release()))
}

// channelWriter reports every write as a separate string.
type channelWriter chan<- string

func (w channelWriter) Write(p []byte) (int, error) {
	w <- string(p)
	return len(p), nil
}

// blockingWriter blocks all writes until unblock() is called, and records everything written to it.
type blockingWriter struct {
	// Closed when the first write starts.
	writeStarted chan struct{}

	unblocked   chan struct{}
	startOnce   sync.Once
	unblockOnce sync.Once
	contentLock sync.Mutex
	content     bytes.Buffer
}

func newBlockingWriter() *blockingWriter {
	return &blockingWriter{
		writeStarted: make(chan struct{}),
		unblocked:    make(chan struct{}),
	}
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.startOnce.Do(func() { close(w.writeStarted) })
	<-w.unblocked

	w.contentLock.Lock()
	defer w.contentLock.Unlock()
	return w.content.Write(p)
}

func (w *blockingWriter) unblock() {
	w.unblockOnce.Do(func() { close(w.unblocked) })
}

func (w *blockingWriter) String() string {
	w.contentLock.Lock()
	defer w.contentLock.Unlock()
	return w.content.String()
}

func requireForwarded(t *testing.T, ctx context.Context, writes <-chan string, expected string) {
	t.Helper()

	select {
	case actual := <-writes:
		require.Equal(t, expected, actual)
	case <-ctx.Done():
		require.FailNow(t, "timed out waiting for forwarded output", "Expected: %q", expected)
	}
}
