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
// exit or timeout closes the archive and joins the copy worker before returning.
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

type replayedArchive struct {
	io.Reader
	io.Closer
}

// SkipEmptyCopyArchive inspects the first tar header block of options.Archive and reports whether the archive has no
// entries, in which case it closes the archive and the copy should be skipped. Otherwise it replaces options.Archive
// with a reader that replays the inspected bytes before the rest of the archive and closes the original archive.
// Reading is bounded by ctx and the copy timeout; on failure the archive is closed.
func SkipEmptyCopyArchive(ctx context.Context, log logr.Logger, options *CopyFilesOptions) (bool, error) {
	if options.Archive == nil {
		return false, nil
	}
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = CopyFilesTimeout
	}
	inspectCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	archive := options.Archive
	stopClosing := context.AfterFunc(inspectCtx, func() { _ = archive.Close() })
	header := make([]byte, tarBlockSize)
	read, readErr := io.ReadFull(archive, header)
	if !stopClosing() {
		return false, inspectCtx.Err()
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return false, errors.Join(fmt.Errorf("inspect copy archive: %w", readErr), archive.Close())
	}
	header = header[:read]
	if read == 0 || (read == tarBlockSize && !slices.ContainsFunc(header, func(value byte) bool { return value != 0 })) {
		closeErr := archive.Close()
		if isCopyTeardownErr(closeErr) {
			closeErr = nil
		}
		log.Info("Skipping container copy of an archive with no entries", "Container", options.Container, "Destination", options.Destination)
		return true, closeErr
	}
	options.Archive = &replayedArchive{Reader: io.MultiReader(bytes.NewReader(header), archive), Closer: archive}
	return false, nil
}

func isCopyTeardownErr(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, io.ErrClosedPipe) ||
		isBrokenPipeErr(err)
}
