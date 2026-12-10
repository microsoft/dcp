/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package containers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"

	"github.com/go-logr/logr"

	"github.com/microsoft/dcp/pkg/process"
)

// CopyArchiveToCommand runs a container copy CLI command with an owned OS pipe on stdin so early CLI
// exit or timeout does not wait on a blocked archive reader.
func CopyArchiveToCommand(
	ctx context.Context,
	executor process.Executor,
	log logr.Logger,
	commandName string,
	cmd *exec.Cmd,
	options CopyFilesOptions,
	formatErr func(started bool, ctxErr error, exitCode int32, runErr error) error,
) (*bytes.Buffer, error) {
	if options.Container == "" || !path.IsAbs(options.Destination) || options.Archive == nil {
		return nil, fmt.Errorf("container, absolute destination, and archive are required")
	}
	timeout := options.Timeout
	if timeout == 0 {
		timeout = CopyFilesTimeout
	}
	if timeout <= 0 {
		return nil, fmt.Errorf("timeout for command %q must be positive", commandName)
	}
	effectiveCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if contextErr := effectiveCtx.Err(); contextErr != nil {
		return nil, contextErr
	}

	pipeReader, pipeWriter, pipeErr := os.Pipe()
	if pipeErr != nil {
		return nil, fmt.Errorf("create copy archive pipe: %w", pipeErr)
	}
	cmd.Stdin = pipeReader
	cmd.Stdout = new(bytes.Buffer)
	errBuf := new(bytes.Buffer)
	cmd.Stderr = errBuf

	pic := make(chan process.ProcessExitInfo, 1)
	peh := process.NewChannelProcessExitHandler(pic)
	log.V(1).Info("Running container copy command", "Command", cmd.String())
	_, startWaitForProcessExit, startErr := executor.StartProcess(effectiveCtx, cmd, peh, process.CreationFlagsNone, nil)
	if startErr != nil {
		_ = pipeReader.Close()
		_ = pipeWriter.Close()
		return errBuf, formatErr(false, effectiveCtx.Err(), process.UnknownExitCode, startErr)
	}
	// The child process owns its duplicated read end; closing the parent copy lets writes fail promptly on early CLI exit.
	_ = pipeReader.Close()
	startWaitForProcessExit()

	copyErrCh := make(chan error, 1)
	go func() {
		_, writeErr := io.Copy(pipeWriter, options.Archive)
		copyErrCh <- writeErr
		_ = pipeWriter.Close()
	}()

	exitInfo, received := <-pic
	_ = pipeWriter.Close()

	var copyErr error
	select {
	case copyErr = <-copyErrCh:
	default:
	}

	exitCode := exitInfo.ExitCode
	runErr := exitInfo.Err
	if !received {
		exitCode = process.UnknownExitCode
		runErr = fmt.Errorf("process exit notification channel closed without a result")
	}
	commandErr := formatErr(true, effectiveCtx.Err(), exitCode, runErr)
	if commandErr == nil && effectiveCtx.Err() != nil {
		commandErr = effectiveCtx.Err()
	}
	if commandErr != nil {
		if copyErr != nil && !isCopyTeardownErr(copyErr) {
			return errBuf, errors.Join(commandErr, fmt.Errorf("copy archive: %w", copyErr))
		}
		return errBuf, commandErr
	}
	if copyErr != nil && !isCopyTeardownErr(copyErr) {
		return errBuf, fmt.Errorf("copy archive: %w", copyErr)
	}
	return errBuf, nil
}

func isCopyTeardownErr(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, io.ErrClosedPipe) ||
		isBrokenPipeErr(err)
}
