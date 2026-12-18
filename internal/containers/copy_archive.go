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
	"slices"
	"sync"

	"github.com/go-logr/logr"

	"github.com/microsoft/dcp/pkg/process"
)

// CopyArchiveToCommand runs a container copy CLI command with an owned OS pipe on stdin so early CLI
// exit or timeout closes the archive and joins the copy worker before returning. An archive without entries, such as
// one created from an empty directory, has nothing to copy and some runtimes reject it, so it is consumed and closed
// without running the command.
func CopyArchiveToCommand(
	ctx context.Context,
	executor process.Executor,
	log logr.Logger,
	commandName string,
	cmd *exec.Cmd,
	options CopyFilesOptions,
	formatErr func(started bool, ctxErr error, exitCode int32, runErr error) error,
) (*bytes.Buffer, error) {
	if options.Archive == nil {
		return nil, fmt.Errorf("container, absolute destination, and archive are required")
	}
	closeArchive := sync.OnceValue(options.Archive.Close)
	defer func() { _ = closeArchive() }()

	if options.Container == "" || !path.IsAbs(options.Destination) {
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

	archive, empty, inspectErr := inspectCopyArchive(effectiveCtx, options.Archive, closeArchive)
	if inspectErr != nil {
		return new(bytes.Buffer), inspectErr
	}
	if empty {
		log.Info("Skipping container copy of an archive with no entries", "Container", options.Container, "Destination", options.Destination)
		return new(bytes.Buffer), closeArchive()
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
		_, writeErr := io.Copy(pipeWriter, archive)
		copyErrCh <- writeErr
		_ = pipeWriter.Close()
	}()

	exitInfo, received := <-pic
	// Closing both the pipe writer and the archive unblocks either side of io.Copy so the worker always exits before return.
	_ = pipeWriter.Close()
	closeErr := closeArchive()
	copyErr := <-copyErrCh

	if isCopyTeardownErr(copyErr) {
		copyErr = nil
	}
	if isCopyTeardownErr(closeErr) {
		closeErr = nil
	}
	archiveErr := copyErr
	if archiveErr == nil {
		archiveErr = closeErr
	} else if closeErr != nil && !errors.Is(closeErr, archiveErr) {
		archiveErr = errors.Join(archiveErr, closeErr)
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
	if archiveErr != nil {
		archiveErr = fmt.Errorf("copy archive: %w", archiveErr)
	}
	if commandErr != nil && archiveErr != nil {
		return errBuf, errors.Join(commandErr, archiveErr)
	}
	if commandErr != nil {
		return errBuf, commandErr
	}
	return errBuf, archiveErr
}

// tarBlockSize is the size of a tar header block. An uncompressed archive without entries ends before its first header,
// so its first block, if any, is part of the zero-filled end-of-archive marker.
const tarBlockSize = 512

// inspectCopyArchive reads the first tar header block of archive and reports whether the archive has no entries.
// An archive without entries is read to its end, so a failure of its producer is reported rather than mistaken for an
// empty archive. Otherwise it returns a reader that replays the inspected bytes before the rest of the archive.
// Reading is bounded by ctx, which closes the archive through closeArchive; closeArchive must be safe to call
// repeatedly and wait for an in-progress close, so that the close completes before this function returns. On failure
// the archive is closed, and a failure to close it is reported too.
func inspectCopyArchive(ctx context.Context, archive io.Reader, closeArchive func() error) (io.Reader, bool, error) {
	fail := func(cause, failure error) (io.Reader, bool, error) {
		closeErr := closeArchive()
		if closeErr != nil && !isCopyTeardownErr(closeErr) && !errors.Is(closeErr, cause) {
			failure = errors.Join(failure, closeErr)
		}
		return nil, false, failure
	}
	stopClosing := context.AfterFunc(ctx, func() { _ = closeArchive() })
	header := make([]byte, tarBlockSize)
	read, readErr := io.ReadFull(archive, header)
	header = header[:read]
	empty := read == 0 || (read == tarBlockSize && !slices.ContainsFunc(header, func(value byte) bool { return value != 0 }))
	var drainErr error
	if empty && readErr == nil {
		_, drainErr = io.Copy(io.Discard, archive)
	}
	if !stopClosing() {
		return fail(ctx.Err(), ctx.Err())
	}
	// io.ReadFull reports an archive that ends before a full header block with these unwrapped sentinels, returning
	// io.ErrUnexpectedEOF only once it has read some bytes; any other error, including io.ErrUnexpectedEOF before any
	// bytes or a producer error that wraps the sentinels, is a failure.
	if readErr != nil && readErr != io.EOF && (readErr != io.ErrUnexpectedEOF || read == 0) {
		return fail(readErr, fmt.Errorf("inspect copy archive: %w", readErr))
	}
	if drainErr != nil {
		return fail(drainErr, fmt.Errorf("inspect copy archive: %w", drainErr))
	}
	if empty {
		return nil, true, nil
	}
	return io.MultiReader(bytes.NewReader(header), archive), false, nil
}

func isCopyTeardownErr(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, io.ErrClosedPipe) ||
		isBrokenPipeErr(err)
}
