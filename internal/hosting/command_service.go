/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package hosting

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/go-logr/logr"
	"github.com/microsoft/dcp/pkg/process"
)

type CommandServiceRunOptions uint32

const (
	// Forwards the command stderr, line by line, to the stderr of the current process.
	CommandServiceRunOptionShowStderr CommandServiceRunOptions = 0x1

	// Lets the command outlive the service context; Run returns when the context is cancelled.
	CommandServiceRunOptionDontTerminate CommandServiceRunOptions = 0x2

	// Used with CommandServiceRunOptionDontTerminate: after the service context is cancelled, Run waits for the process
	// to exit on its own instead of returning immediately. The caller is responsible for asking the process to exit.
	CommandServiceRunOptionWaitForExit CommandServiceRunOptions = 0x4
)

const (
	// forwardedOutputDrainTimeout is how long Run waits, after the command exits, for the output that the command
	// wrote before exiting to be forwarded.
	// Without this wait, DCP could report the service as stopped, and exit, while the final command output
	// (typically its shutdown diagnostics) is still buffered, losing that output.
	// The wait is bounded, so that a destination that stops accepting output (for example, a stderr pipe
	// whose reader is alive but no longer reading), or a descendant of the command that inherited the command output
	// and keeps running, cannot delay DCP shutdown indefinitely.
	forwardedOutputDrainTimeout = 2 * time.Second
)

// CommandService is a Service that runs an external command.
type CommandService struct {
	name     string
	cmd      *exec.Cmd
	executor process.Executor
	exitCode int32
	options  CommandServiceRunOptions
	log      logr.Logger

	// Destination for forwarded command stderr.
	stderr io.Writer

	// How long Run waits for forwarded output after the command exits (see forwardedOutputDrainTimeout).
	outputDrainTimeout time.Duration
}

func NewCommandService(name string, cmd *exec.Cmd, executor process.Executor, options CommandServiceRunOptions, log logr.Logger) *CommandService {
	svc := CommandService{
		name:               name,
		cmd:                cmd,
		exitCode:           process.UnknownExitCode,
		options:            options,
		log:                log,
		stderr:             os.Stderr,
		outputDrainTimeout: forwardedOutputDrainTimeout,
	}

	if executor == nil {
		svc.executor = process.NewOSExecutor(log)
	} else {
		svc.executor = executor
	}

	return &svc
}

func (s *CommandService) Name() string {
	return s.name
}

func (s *CommandService) Run(ctx context.Context) error {
	// Forwarding continues until the command exits, even if Run returns earlier (CommandServiceRunOptionDontTerminate),
	// so that the command output is not lost and the command never writes to a closed pipe.
	var stderrWriter io.Closer
	var stderrForwarded <-chan struct{}
	if (s.options & CommandServiceRunOptionShowStderr) != 0 {
		var forwardErr error
		stderrWriter, stderrForwarded, forwardErr = s.forwardOutput(&s.cmd.Stderr, s.stderr, "stderr")
		if forwardErr != nil {
			return forwardErr
		}
	}
	closeStderrWriter := func() {
		if stderrWriter != nil {
			_ = stderrWriter.Close()
		}
	}

	runCtx := ctx
	if (s.options & CommandServiceRunOptionDontTerminate) != 0 {
		runCtx = context.Background()
	}

	pic := make(chan process.ProcessExitInfo, 1)
	channelExitHandler := process.NewChannelProcessExitHandler(pic)
	peh := process.ProcessExitHandlerFunc(func(pid process.Pid_t, exitCode int32, err error) {
		// Once DCP closes its copy of the pipe write end, forwarding ends as soon as the pipe is drained,
		// unless a descendant of the command inherited the pipe and is still running.
		closeStderrWriter()
		channelExitHandler.OnProcessExited(pid, exitCode, err)
	})

	_, startWaitForProcessExit, startErr := s.executor.StartProcess(runCtx, s.cmd, peh, process.CreationFlagsNone, nil)
	if startErr != nil {
		closeStderrWriter()
		return startErr
	}

	startWaitForProcessExit()

	if (s.options & CommandServiceRunOptionDontTerminate) != 0 {
		select {
		case exitInfo := <-pic:
			s.awaitOutputForwarding(stderrForwarded)
			return s.recordExit(ctx, exitInfo)
		case <-ctx.Done():
			if (s.options & CommandServiceRunOptionWaitForExit) == 0 {
				return nil
			}
			exitInfo := <-pic
			s.awaitOutputForwarding(stderrForwarded)
			return s.recordExit(ctx, exitInfo)
		}
	} else {
		// Context cancel will force the process to exit, so we only need to wait for the latter
		// (and capture the result).
		exitInfo := <-pic
		s.awaitOutputForwarding(stderrForwarded)
		return s.recordExit(ctx, exitInfo)
	}
}

// forwardOutput makes the command write the given output stream to a new OS pipe and starts forwarding
// the pipe contents to dst. The returned writer, which is DCP's copy of the pipe write end, must be closed
// when the command exits, or fails to start.
// The returned channel is closed when everything written to the pipe has been forwarded.
func (s *CommandService) forwardOutput(cmdOutput *io.Writer, dst io.Writer, streamName string) (io.Closer, <-chan struct{}, error) {
	// os/exec passes a file to the command as is. For other writers, it copies the output with a goroutine that
	// Cmd.Wait() waits for, so a destination that stops accepting output, or a descendant of the command
	// that inherited the output, would keep the executor from reporting the command exit.
	// Other processes that DCP starts do not inherit the pipe: os.Pipe() sets close-on-exec on Unix,
	// and on Windows, os/exec makes a new process inherit only the handles that are passed to it.
	reader, writer, pipeErr := os.Pipe()
	if pipeErr != nil {
		return nil, nil, fmt.Errorf("could not create a pipe for %s %s: %w", s.name, streamName, pipeErr)
	}
	*cmdOutput = writer
	forwarded := make(chan struct{})
	go func() {
		defer close(forwarded)
		defer func() { _ = reader.Close() }()
		forwardLines(reader, dst, streamName, s.log.WithValues("Service", s.name))
	}()
	return writer, forwarded, nil
}

// awaitOutputForwarding waits until the output written by the exited command has been forwarded,
// or until the output drain timeout elapses. A nil channel means that no output is forwarded.
func (s *CommandService) awaitOutputForwarding(forwarded <-chan struct{}) {
	if forwarded == nil {
		return
	}

	timer := time.NewTimer(s.outputDrainTimeout)
	defer timer.Stop()

	select {
	case <-forwarded:
	case <-timer.C:
		// The forwarding goroutine keeps going until everything written to the pipe has been forwarded.
		s.log.V(1).Info("Timed out waiting for the command output to be forwarded, some of the output may be lost",
			"Service", s.name,
			"Timeout", s.outputDrainTimeout,
		)
	}
}

// recordExit captures the process exit code and reports an unexpected exit as a service failure.
// An exit that follows cancellation of the service context is expected and is not an error.
func (s *CommandService) recordExit(ctx context.Context, exitInfo process.ProcessExitInfo) error {
	s.exitCode = exitInfo.ExitCode
	if exitInfo.Err != nil {
		return exitInfo.Err
	}
	if exitInfo.ExitCode != 0 && ctx.Err() == nil {
		return fmt.Errorf("%s exited unexpectedly with exit code %d", s.name, exitInfo.ExitCode)
	}
	return nil
}

var _ Service = (*CommandService)(nil)
