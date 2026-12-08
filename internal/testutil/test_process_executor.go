/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package testutil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	std_slices "slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/slices"
)

type TestProcessExecutor struct {
	nextPID        int64
	Executions     []*ProcessExecution
	AutoExecutions []AutoExecution
	startBlocks    []*blockedProcessStart
	m              *sync.RWMutex
	lifetimeCtx    context.Context
}

type blockedProcessStart struct {
	criteria ProcessSearchCriteria
	started  chan struct{}
	release  chan struct{}
	entered  bool
}

const (
	NotFound              = -1
	KilledProcessExitCode = 137 // 128 + SIGKILL (9)
)

func NewTestProcessExecutor(lifetimeCtx context.Context) *TestProcessExecutor {
	return &TestProcessExecutor{
		m:           &sync.RWMutex{},
		lifetimeCtx: lifetimeCtx,
	}
}

func (e *TestProcessExecutor) Close() error {
	e.m.Lock()
	defer e.m.Unlock()

	var closeErrors error

	closeStoringError := func(w io.Writer) {
		if closer, ok := w.(io.Closer); ok {
			err := closer.Close()
			if err != nil && !errors.Is(err, os.ErrClosed) {
				closeErrors = errors.Join(closeErrors, err)
			}
		}
	}

	for _, pe := range e.Executions {
		closeStoringError(pe.Cmd.Stdout)
		closeStoringError(pe.Cmd.Stderr)
	}

	return closeErrors
}

func (e *TestProcessExecutor) Dispose() {
	e.Close()
}

// BlockStartProcess holds matching starts before recording them until released or their context is cancelled.
// The started channel closes when the first matching call enters; release removes the block and is idempotent.
func (e *TestProcessExecutor) BlockStartProcess(criteria ProcessSearchCriteria) (started <-chan struct{}, release func()) {
	criteria.Command = std_slices.Clone(criteria.Command)
	block := &blockedProcessStart{
		criteria: criteria,
		started:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	e.m.Lock()
	e.startBlocks = append(e.startBlocks, block)
	e.m.Unlock()

	return block.started, sync.OnceFunc(func() {
		e.m.Lock()
		e.startBlocks = std_slices.DeleteFunc(e.startBlocks, func(candidate *blockedProcessStart) bool {
			return candidate == block
		})
		e.m.Unlock()
		close(block.release)
	})
}

func (e *TestProcessExecutor) StartProcess(
	ctx context.Context,
	cmd *exec.Cmd,
	handler process.ProcessExitHandler,
	_ process.ProcessCreationFlag,
	_ process.SysCreateProcessFunc,
) (process.ProcessHandle, func(), error) {
	pid64 := atomic.AddInt64(&e.nextPID, 1)
	pid, err := process.Int64_ToPidT(pid64)
	if err != nil {
		return process.ProcessHandle{Pid: process.UnknownPID}, nil, err
	}

	e.m.Lock()
	defer e.m.Unlock()

	startTimestamp := time.Now()
	pe := ProcessExecution{
		Cmd:                cmd,
		PID:                pid,
		StartedAt:          startTimestamp,
		ExitHandler:        handler,
		StartWaitingCalled: false,
		Executor:           e,
	}

	// For testing purposes make sure that stdout and stderr are always captured.
	if cmd.Stdout == nil {
		cmd.Stdout = usvc_io.NopWriteCloser(new(bytes.Buffer))
	}
	if cmd.Stderr == nil {
		cmd.Stderr = usvc_io.NopWriteCloser(new(bytes.Buffer))
	}
	if handler != nil {
		pe.startWaitingChan = make(chan struct{})
	}

	var matchingBlocks []*blockedProcessStart
	for _, block := range e.startBlocks {
		if block.criteria.Matches(&pe) {
			if !block.entered {
				close(block.started)
				block.entered = true
			}
			matchingBlocks = append(matchingBlocks, block)
		}
	}
	if len(matchingBlocks) > 0 {
		e.m.Unlock()
		for _, block := range matchingBlocks {
			select {
			case <-ctx.Done():
			case <-block.release:
			}
		}
		e.m.Lock()
		if contextErr := ctx.Err(); contextErr != nil {
			return process.ProcessHandle{Pid: process.UnknownPID}, nil, fmt.Errorf("could not start process: %w", contextErr)
		}
		startTimestamp = time.Now()
		pe.StartedAt = startTimestamp
	}
	e.Executions = append(e.Executions, &pe)

	startWaitingForExit := func() {
		e.m.Lock()
		defer e.m.Unlock()
		i := e.findByPid(pid)
		if i == NotFound {
			return // This can happen if a test calls ClearHistory() before calling this function.
		}
		updatedPE := e.Executions[i]
		if !updatedPE.StartWaitingCalled {
			updatedPE.StartWaitingCalled = true
			if updatedPE.startWaitingChan != nil {
				close(updatedPE.startWaitingChan)
			}
		}
		e.Executions[i] = updatedPE
	}

	if autoExecutionErr := e.maybeAutoExecute(&pe); autoExecutionErr != nil {
		return process.ProcessHandle{Pid: process.UnknownPID}, nil, autoExecutionErr
	}

	return process.NewHandle(pid, startTimestamp), startWaitingForExit, nil
}

func (e *TestProcessExecutor) StartAndForget(cmd *exec.Cmd, _ process.ProcessCreationFlag) (process.ProcessHandle, error) {
	pid64 := atomic.AddInt64(&e.nextPID, 1)
	pid, err := process.Int64_ToPidT(pid64)
	if err != nil {
		return process.ProcessHandle{Pid: process.UnknownPID}, err
	}

	e.m.Lock()
	defer e.m.Unlock()

	startTimestamp := time.Now()
	pe := ProcessExecution{
		Cmd:                cmd,
		PID:                pid,
		StartedAt:          startTimestamp,
		StartWaitingCalled: false,
		Executor:           e,
	}

	// For testing purposes make sure that stdout and stderr are always captured.
	if cmd.Stdout == nil {
		cmd.Stdout = usvc_io.NopWriteCloser(new(bytes.Buffer))
	}
	if cmd.Stderr == nil {
		cmd.Stderr = usvc_io.NopWriteCloser(new(bytes.Buffer))
	}

	e.Executions = append(e.Executions, &pe)

	if autoExecutionErr := e.maybeAutoExecute(&pe); autoExecutionErr != nil {
		return process.ProcessHandle{Pid: process.UnknownPID}, autoExecutionErr
	}

	return process.NewHandle(pid, startTimestamp), nil
}

func (e *TestProcessExecutor) maybeAutoExecute(pe *ProcessExecution) error {
	if len(e.AutoExecutions) > 0 {
		for _, ae := range e.AutoExecutions {
			if ae.Condition.Matches(pe) {
				if ae.StartupError != nil {
					return ae.StartupError(pe)
				} else {
					eeChan := make(chan struct{})
					pe.ExecutionEnded = eeChan
					pe.Signal = make(chan syscall.Signal, 1)

					go func() {
						exitCode := ae.RunCommand(pe)
						close(eeChan)
						e.m.Lock()
						stopInitiated := pe.stopInitiated
						e.m.Unlock()
						if !stopInitiated {
							// RunCommand() "ended on its own" (as opposed to being triggered by StopProcess() or SimulateProcessExit()),
							// so we need to do the resource cleanup.
							stopProcessErr := e.stopProcessImpl(process.NewHandle(pe.PID, pe.StartedAt), exitCode)
							if stopProcessErr != nil && ae.StopError == nil {
								panic(fmt.Errorf("we should have an execution with PID=%d: %w", pe.PID, stopProcessErr))
							}
						}
					}()
					break
				}
			}
		}
	}

	return nil
}

// Called by the controller (via Executor interface)
func (e *TestProcessExecutor) StopProcess(ctx context.Context, handle process.ProcessHandle, _ ...process.ProcessStopOption) error {
	if contextErr := ctx.Err(); contextErr != nil {
		return contextErr
	}
	if handleErr := handle.Validate(); handleErr != nil {
		return handleErr
	}
	return e.stopProcessImpl(handle, KilledProcessExitCode)
}

func (e *TestProcessExecutor) CheckProcessRunning(handle process.ProcessHandle) error {
	if handleErr := handle.Validate(); handleErr != nil {
		return handleErr
	}
	e.m.RLock()
	defer e.m.RUnlock()

	i := e.findByPid(handle.Pid)
	if i == NotFound {
		return fmt.Errorf("no process with PID %d found: %w", handle.Pid, process.ErrorProcessNotFound)
	}

	execution := e.Executions[i]
	if !osutil.Within(handle.IdentityTime, execution.StartedAt, process.ProcessIdentityTimeMaximumDifference) {
		return fmt.Errorf("%w for PID %d: expected %s, actual %s",
			process.ErrProcessIdentityMismatch,
			handle.Pid,
			handle.IdentityTime.Format(osutil.RFC3339MiliTimestampFormat),
			execution.StartedAt.Format(osutil.RFC3339MiliTimestampFormat),
		)
	}
	if execution.Finished() {
		return fmt.Errorf("process with PID %d is not running: %w", handle.Pid, process.ErrorProcessNotFound)
	}

	return nil
}

// FindProcessHandle resolves a PID into a handle for a process this executor knows about,
// letting tests spoof discovery of processes that were not started by the code under test.
func (e *TestProcessExecutor) FindProcessHandle(pid process.Pid_t) (process.ProcessHandle, error) {
	e.m.RLock()
	defer e.m.RUnlock()

	i := e.findByPid(pid)
	if i == NotFound {
		return process.ProcessHandle{Pid: process.UnknownPID}, fmt.Errorf("no process with PID %d found: %w", pid, process.ErrorProcessNotFound)
	}

	execution := e.Executions[i]
	if execution.Finished() {
		return process.ProcessHandle{Pid: process.UnknownPID}, fmt.Errorf("process with PID %d is not running: %w", pid, process.ErrorProcessNotFound)
	}

	return process.NewHandle(pid, execution.StartedAt), nil
}

func (e *TestProcessExecutor) WaitProcess(ctx context.Context, handle process.ProcessHandle) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-e.lifetimeCtx.Done():
			return e.lifetimeCtx.Err()
		case <-timer.C:
			inspectErr := e.CheckProcessRunning(handle)
			if process.IsProcessGoneErr(inspectErr) {
				return nil
			}
			if inspectErr != nil {
				return inspectErr
			}
			timer.Reset(2 * time.Second)
		}
	}
}

// Called by tests to simulate a process exit with specific exit code.
func (e *TestProcessExecutor) SimulateProcessExit(t *testing.T, pid process.Pid_t, exitCode int32) {
	handle, handleErr := e.FindProcessHandle(pid)
	require.NoError(t, handleErr)
	err := e.stopProcessImpl(handle, exitCode)
	if err != nil {
		require.Failf(t, "invalid PID (test issue)", err.Error())
	}
}

// Finds all executions of a specific command.
// The command is identified by path to the executable and a subset of its arguments (the first N arguments).
// If lastArg parameter is not empty, it is matched against the last argument of the command.
// Last parameter is a function that is called to verify that the command is the one we are waiting for.
func (e *TestProcessExecutor) FindAll(
	command []string,
	lastArg string,
	cond ProcessSearchCriteriaCond,
) []*ProcessExecution {
	e.m.RLock()
	defer e.m.RUnlock()

	retval := make([]*ProcessExecution, 0)
	if len(command) == 0 {
		return retval
	}

	sc := ProcessSearchCriteria{
		Command: command,
		LastArg: lastArg,
		Cond:    cond,
	}

	for _, pe := range e.Executions {
		if sc.Matches(pe) {
			retval = append(retval, pe)
		}
	}

	return retval
}

func (e *TestProcessExecutor) FindByPid(pid process.Pid_t) (*ProcessExecution, bool) {
	e.m.RLock()
	defer e.m.RUnlock()

	i := e.findByPid(pid)
	if i == NotFound {
		return nil, false
	}
	return e.Executions[i], true
}

// Clears all execution history
func (e *TestProcessExecutor) ClearHistory() {
	e.m.Lock()
	defer e.m.Unlock()

	e.Executions = nil
	// The PID counter is not reset so that the clients continue to receive unique PIDs.
}

func (e *TestProcessExecutor) InstallAutoExecution(autoExecution AutoExecution) {
	e.m.Lock()
	defer e.m.Unlock()

	// Remove any previous AutoExecution that matches the same criteria.
	withoutExisting := slices.Select(e.AutoExecutions, func(existing AutoExecution) bool {
		return !autoExecution.Condition.Equals(&existing.Condition)
	})

	e.AutoExecutions = append(withoutExisting, autoExecution)
}

func (e *TestProcessExecutor) RemoveAutoExecution(sc ProcessSearchCriteria) {
	e.m.Lock()
	defer e.m.Unlock()

	e.AutoExecutions = slices.Select(e.AutoExecutions, func(ae AutoExecution) bool {
		return !sc.Equals(&ae.Condition)
	})
}

func (e *TestProcessExecutor) findByPid(pid process.Pid_t) int {
	for i, pe := range e.Executions {
		if pe.PID == pid {
			return i
		}
	}

	return NotFound
}

func (e *TestProcessExecutor) stopProcessImpl(handle process.ProcessHandle, exitCode int32) error {
	e.m.Lock()

	i := e.findByPid(handle.Pid)
	if i == NotFound {
		e.m.Unlock()
		return &process.ErrProcessNotFound{Pid: handle.Pid}
	}

	if !handle.IdentityTime.IsZero() {
		if !osutil.Within(handle.IdentityTime, e.Executions[i].StartedAt, process.ProcessIdentityTimeMaximumDifference) {
			e.m.Unlock()
			return fmt.Errorf("%w for PID %d: expected %s, actual %s",
				process.ErrProcessIdentityMismatch,
				handle.Pid,
				handle.IdentityTime.Format(osutil.RFC3339MiliTimestampFormat),
				e.Executions[i].StartedAt.Format(osutil.RFC3339MiliTimestampFormat),
			)
		}
	}

	pe := e.Executions[i]
	if pe.Finished() {
		e.m.Unlock()
		return nil
	}
	pe.stopInitiated = true

	if len(e.AutoExecutions) > 0 {
		for _, ae := range e.AutoExecutions {
			if !ae.Condition.Matches(pe) {
				continue
			}

			if ae.StopError != nil {
				e.m.Unlock()
				return ae.StopError(pe)
			}

			if pe.Signal != nil {
				pe.Signal <- syscall.SIGTERM
			}
		}
	}

	if pe.ExecutionEnded != nil {
		e.m.Unlock()
		<-pe.ExecutionEnded
		e.m.Lock()
	}

	pe.ExitCode = exitCode
	pe.EndedAt = time.Now()
	e.Executions[i] = pe

	if closer, ok := pe.Cmd.Stdout.(io.Closer); ok {
		_ = closer.Close()
	}
	if closer, ok := pe.Cmd.Stderr.(io.Closer); ok {
		_ = closer.Close()
	}

	if pe.ExitHandler != nil {
		go func() {
			select {
			case <-e.lifetimeCtx.Done():
				return
			case <-pe.startWaitingChan:
				pe.ExitHandler.OnProcessExited(handle.Pid, exitCode, nil)
			}
		}()
	}

	e.m.Unlock()
	return nil
}

var _ process.Executor = (*TestProcessExecutor)(nil)
