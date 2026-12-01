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
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/process"
)

type CommandServiceRunOptions uint32

const (
	// Forwards the command stderr, line by line, to the stderr of the current process.
	CommandServiceRunOptionShowStderr CommandServiceRunOptions = 0x1

	// Lets the command outlive the service context; Run returns when the context is cancelled.
	CommandServiceRunOptionDontTerminate CommandServiceRunOptions = 0x2
)

const (
	// maxForwardedOutputBufferSize limits how much command output DCP buffers in memory while forwarding it.
	// When the buffer is full, command writes block until the destination accepts more output,
	// which is the same backpressure that the command would get from an OS pipe.
	maxForwardedOutputBufferSize = 1024 * 1024

	// forwardedOutputDrainTimeout is how long Run waits, after the command exits, for the output that the command
	// wrote before exiting to be forwarded.
	// Without this wait, DCP could report the service as stopped, and exit, while the final command output
	// (typically its shutdown diagnostics) is still buffered, losing that output.
	// The wait is bounded, so that a destination that stops accepting output (for example, a stderr pipe
	// whose reader is alive but no longer reading) cannot delay DCP shutdown indefinitely.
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
		stderrWriter, stderrForwarded = s.forwardOutput(&s.cmd.Stderr, s.stderr, "stderr")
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
		// The executor reports the exit after all command output has been copied to the output writer.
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
			return nil
		}
	} else {
		// Context cancel will force the process to exit, so we only need to wait for the latter
		// (and capture the result).
		exitInfo := <-pic
		s.awaitOutputForwarding(stderrForwarded)
		return s.recordExit(ctx, exitInfo)
	}
}

// forwardOutput makes the command write the given output stream to a new pipe and starts forwarding
// the pipe contents to dst. The returned writer must be closed when the command exits.
// The returned channel is closed when everything written to the pipe has been forwarded.
func (s *CommandService) forwardOutput(cmdOutput *io.Writer, dst io.Writer, streamName string) (io.Closer, <-chan struct{}) {
	reader, writer := usvc_io.NewBufferedPipeWithMaxSize(maxForwardedOutputBufferSize)
	*cmdOutput = writer
	forwarded := make(chan struct{})
	go func() {
		defer close(forwarded)
		defer func() { _ = reader.Close() }()
		forwardLines(reader, dst, streamName, s.log.WithValues("Service", s.name))
	}()
	return writer, forwarded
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
		// The forwarding goroutine keeps going until the destination accepts the remaining output.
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
