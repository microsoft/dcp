/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

// Package commandstreams provides shared subprocess stream checks for tests.
package commandstreams

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/wait"

	internal_testutil "github.com/microsoft/dcp/internal/testutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

type commandStreamExecutor struct {
	process.Executor
	tool      string
	arguments []string
	command   []string
	stdin     io.Reader
	stdout    *bytes.Buffer
	fail      bool
	deadline  time.Time
}

type trackedArchive struct {
	inner   io.ReadCloser
	closed  atomic.Bool
	inRead  atomic.Int32
	onRead  func()
}

func (archive *trackedArchive) Read(p []byte) (int, error) {
	archive.inRead.Add(1)
	defer archive.inRead.Add(-1)
	if archive.onRead != nil {
		archive.onRead()
	}
	return archive.inner.Read(p)
}

func (archive *trackedArchive) Close() error {
	archive.closed.Store(true)
	return archive.inner.Close()
}

// VerifyTarCopy checks owned-pipe stdin transfer, early-exit teardown, archive close ownership,
// copy arguments, and transfer deadlines without invoking a container runtime.
func VerifyTarCopy(t *testing.T, prefix []string, run func(context.Context, process.Executor, io.ReadCloser) error) {
	t.Helper()
	for _, name := range []string{"copy", "launch-failure", "caller-deadline", "early-exit-blocked-reader"} {
		t.Run(name, func(t *testing.T) {
			testCtx, cancel := testutil.GetTestContext(t, 0)
			defer cancel()
			ctx, cancelCopy := context.WithCancel(context.WithoutCancel(testCtx))
			defer cancelCopy()
			stopCancellation := context.AfterFunc(testCtx, cancelCopy)
			defer stopCancellation()
			if name == "caller-deadline" {
				deadlineCtx, cancelDeadline := context.WithTimeout(testCtx, time.Minute)
				defer cancelDeadline()
				ctx = deadlineCtx
			}
			tool, toolErr := internal_testutil.GetTestToolPath("delay")
			require.NoError(t, toolErr)
			owner := process.NewOSExecutor(logr.Discard())
			defer owner.Dispose()
			arguments := []string{"--echo-stdio"}
			if name == "early-exit-blocked-reader" {
				arguments = []string{"--delay", "1ms", "--exit-code", "1"}
			}
			executor := &commandStreamExecutor{Executor: owner, tool: tool, arguments: arguments, fail: name == "launch-failure"}
			var returned atomic.Bool
			var readAfterReturn atomic.Bool
			archive := &trackedArchive{
				inner: io.NopCloser(bytes.NewReader([]byte("tar archive payload"))),
				onRead: func() {
					if returned.Load() {
						readAfterReturn.Store(true)
					}
				},
			}
			var pipeWriter *io.PipeWriter
			if name == "early-exit-blocked-reader" {
				var pipeReader *io.PipeReader
				pipeReader, pipeWriter = io.Pipe()
				defer func() { _ = pipeWriter.Close() }()
				archive.inner = pipeReader
				// The archive stalls after its first header block, so a copy that inspects that block before
				// launching the CLI still launches it and observes its early exit while the archive is blocked.
				header := bytes.Repeat([]byte{'h'}, 512)
				go func() { _, _ = pipeWriter.Write(header) }()
			}
			before := time.Now()
			copyErr := run(ctx, executor, archive)
			returned.Store(true)
			require.True(t, archive.closed.Load(), "CopyFiles must close Archive before returning")
			require.Zero(t, archive.inRead.Load(), "CopyFiles must join its archive copy goroutine before returning")
			require.False(t, readAfterReturn.Load(), "CopyFiles must not read Archive after returning")
			switch name {
			case "launch-failure":
				require.ErrorContains(t, copyErr, "injected exec start failure")
			case "early-exit-blocked-reader":
				require.ErrorContains(t, copyErr, "non-zero exit code 1")
				_, writeErr := pipeWriter.Write([]byte("late"))
				require.ErrorIs(t, writeErr, io.ErrClosedPipe)
			default:
				require.NoError(t, copyErr)
				require.NotNil(t, executor.stdout)
				require.Equal(t, "tar archive payload", executor.stdout.String())
			}
			_, isFileStdin := executor.stdin.(*os.File)
			require.True(t, isFileStdin, "CopyFiles must pass an owned *os.File pipe to cmd.Stdin")
			if name == "caller-deadline" {
				deadline, found := ctx.Deadline()
				require.True(t, found)
				require.Equal(t, deadline, executor.deadline)
			} else {
				require.False(t, executor.deadline.Before(before.Add(10*time.Minute)))
				require.False(t, executor.deadline.After(time.Now().Add(10*time.Minute)))
			}
			expected := append(slices.Clone(prefix), "container", "cp", "-a=false", "-", "pinned-id:/workspace")
			require.Equal(t, prefix[0], strings.TrimSuffix(filepath.Base(executor.command[0]), ".exe"))
			require.Equal(t, expected[1:], executor.command[1:])
		})
	}
}

func (executor *commandStreamExecutor) StartProcess(
	ctx context.Context, cmd *exec.Cmd, handler process.ProcessExitHandler, flags process.ProcessCreationFlag, create process.SysCreateProcessFunc,
) (process.ProcessHandle, func(), error) {
	executor.command = slices.Clone(cmd.Args)
	executor.stdin = cmd.Stdin
	if stdoutBuf, ok := cmd.Stdout.(*bytes.Buffer); ok {
		executor.stdout = stdoutBuf
	}
	executor.deadline, _ = ctx.Deadline()
	if executor.fail {
		return process.ProcessHandle{}, nil, errors.New("injected exec start failure")
	}
	cmd.Path, cmd.Args, cmd.Err = executor.tool, append([]string{executor.tool}, executor.arguments...), nil
	return executor.Executor.StartProcess(ctx, cmd, handler, flags, create)
}

// VerifyCommandStreams checks a command-launch boundary using the shared delay tool instead of the real CLI.
// Run must append suffix to prefix; when stdinFlag is true it must insert --interactive between them only when stdin is supplied.
func VerifyCommandStreams(t *testing.T, prefix []string, stdinFlag bool, suffix []string,
	run func(context.Context, process.Executor, io.Reader, io.WriteCloser, io.WriteCloser) (<-chan int32, error),
) {
	t.Helper()
	waitExit := func(ctx context.Context, exits <-chan int32) int32 {
		t.Helper()
		select {
		case code, open := <-exits:
			require.True(t, open, "exit channel closed without a result")
			select {
			case _, stillOpen := <-exits:
				require.False(t, stillOpen, "exec must publish exactly one result")
			case <-ctx.Done():
				t.Fatal("attached exec did not close its result channel")
			}
			return code
		case <-ctx.Done():
			t.Fatal("attached exec did not finish")
			return 0
		}
	}
	for _, ending := range []string{"duplex", "cancel", "exit", "launch-failure", "output-only", "finite-input"} {
		t.Run(ending, func(t *testing.T) {
			t.Parallel()
			testCtx, testCancel := testutil.GetTestContext(t, 0)
			defer testCancel()
			ctx, cancel := context.WithCancel(testCtx)
			defer cancel()
			tool, toolErr := internal_testutil.GetTestToolPath("delay")
			require.NoError(t, toolErr)
			owner := process.NewOSExecutor(logr.Discard())
			t.Cleanup(owner.Dispose)
			executor := &commandStreamExecutor{Executor: owner, tool: tool,
				arguments: []string{"--delay", "1ms"}, fail: ending == "launch-failure"}
			if ending == "duplex" || ending == "cancel" || ending == "finite-input" {
				executor.arguments = []string{"--echo-stdio"}
			}
			input, writer, pipeErr := os.Pipe()
			require.NoError(t, pipeErr)
			defer input.Close()
			defer writer.Close()
			var source io.Reader = input
			if ending == "output-only" {
				source = nil
			} else if ending == "finite-input" {
				source = bytes.NewReader([]byte{0, '\r', '\n', 0xff})
			}
			stdout, stderr := testutil.NewBufferWriter(), testutil.NewBufferWriter()
			exits, launchErr := run(ctx, executor, source, stdout, stderr)
			if source == nil {
				require.Nil(t, executor.stdin)
			} else {
				require.Same(t, source, executor.stdin)
			}
			expected := slices.Clone(prefix)
			if stdinFlag && source != nil {
				expected = append(expected, "--interactive")
			}
			expected = append(expected, suffix...)
			require.Equal(t, prefix[0], strings.TrimSuffix(filepath.Base(executor.command[0]), ".exe"))
			require.Equal(t, expected[1:], executor.command[1:])
			if ending == "launch-failure" {
				require.ErrorContains(t, launchErr, "injected exec start failure")
				require.Nil(t, exits)
			} else {
				require.NoError(t, launchErr)
				if ending == "duplex" {
					stopInputCancellation := context.AfterFunc(testCtx, func() {
						_ = input.Close()
						_ = writer.Close()
					})
					defer stopInputCancellation()
					for _, payload := range [][]byte{
						{0, '\r', '\n', 0xff, 0x80},
						[]byte("second request\r\n"),
						bytes.Repeat([]byte{0, '\r', '\n', 0xff, 0x80}, 32768),
					} {
						before := len(stdout.Bytes())
						_, writeErr := writer.Write(payload)
						require.NoError(t, writeErr)
						require.NoError(t, wait.PollUntilContextCancel(testCtx, time.Millisecond, true, func(context.Context) (bool, error) {
							return len(stdout.Bytes()) == before+len(payload), nil
						}))
						require.Equal(t, payload, stdout.Bytes()[before:])
					}
					require.NoError(t, writer.Close())
				} else if ending == "cancel" {
					cancel()
				}
				code := waitExit(testCtx, exits)
				if ending != "cancel" {
					require.Zero(t, code)
				}
				if ending == "duplex" || ending == "finite-input" {
					require.Equal(t, "stdio echo ready\n", string(stderr.Bytes()))
				}
				if ending == "finite-input" {
					require.Equal(t, []byte{0, '\r', '\n', 0xff}, stdout.Bytes())
				}
			}
			_, statErr := input.Stat()
			require.NoError(t, statErr, "the input pipe remains caller-owned")
		})
	}
}
