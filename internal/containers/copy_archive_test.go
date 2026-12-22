/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package containers

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that CopyArchiveToCommand closes archives without entries without running the
// command, including an empty input stream, a tar archive with only its end-of-archive marker, and the archive DCP
// streams from an empty directory.
func TestCopyArchiveToCommandSkipsArchiveWithoutEntries(t *testing.T) {
	t.Parallel()
	var emptyTar bytes.Buffer
	require.NoError(t, tar.NewWriter(&emptyTar).Close())
	source := filepath.Join(t.TempDir(), "adapter")
	require.NoError(t, os.Mkdir(source, osutil.PermissionOnlyOwnerReadWriteTraverse))
	archives := map[string]func(context.Context) (io.ReadCloser, func() bool){
		"empty-stream": func(context.Context) (io.ReadCloser, func() bool) { return trackArchive(bytes.NewReader(nil)) },
		"end-of-archive": func(context.Context) (io.ReadCloser, func() bool) {
			return trackArchive(bytes.NewReader(emptyTar.Bytes()))
		},
		"empty-directory": func(ctx context.Context) (io.ReadCloser, func() bool) {
			return trackArchive(usvc_io.OpenDirectoryTar(ctx, source, "adapter", 0, 0, nil, osutil.DefaultUmaskBitmask))
		},
	}
	for name, openArchive := range archives {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, 0)
			defer cancel()
			archive, closed := openArchive(ctx)
			options := CopyFilesOptions{Container: "container", Destination: "/", Archive: archive}
			// A nil executor and command fail the test if the command is run.
			_, copyErr := CopyArchiveToCommand(ctx, nil, logr.Discard(), "CopyFiles", nil, options, nil)
			require.NoError(t, copyErr)
			require.True(t, closed())
		})
	}
}

// Verifies that CopyArchiveToCommand reports a failure of the archive producer rather than
// skipping the end-of-archive marker that the producer writes after the failure.
func TestCopyArchiveToCommandReportsFailedArchiveWithoutEntries(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	missingSource := filepath.Join(t.TempDir(), "missing")
	options := CopyFilesOptions{Container: "container", Destination: "/",
		Archive: usvc_io.OpenDirectoryTar(ctx, missingSource, "adapter", 0, 0, nil, osutil.DefaultUmaskBitmask)}

	_, copyErr := CopyArchiveToCommand(ctx, nil, logr.Discard(), "CopyFiles", nil, options, nil)
	require.ErrorIs(t, copyErr, fs.ErrNotExist)
}

// Verifies that inspectCopyArchive reports a producer failure, rather than skipping the archive as empty, whether it
// wraps io.ErrUnexpectedEOF and ends the header read or the read of the remaining archive after an all-zero header
// block, is a bare io.ErrUnexpectedEOF before any bytes, or is returned together with the bytes that complete an
// all-zero header block before the archive ends.
func TestInspectCopyArchiveReportsProducerShortReadFailures(t *testing.T) {
	t.Parallel()
	wrapped := fmt.Errorf("archive producer failed: %w", io.ErrUnexpectedEOF)
	completingErr := errors.New("archive producer failed")
	for name, testCase := range map[string]struct {
		archive     io.Reader
		producerErr error
	}{
		"header":      {archive: iotest.ErrReader(wrapped), producerErr: wrapped},
		"drain":       {archive: io.MultiReader(bytes.NewReader(make([]byte, tarBlockSize)), iotest.ErrReader(wrapped)), producerErr: wrapped},
		"bare-header": {archive: iotest.ErrReader(io.ErrUnexpectedEOF), producerErr: io.ErrUnexpectedEOF},
		"header-completion": {
			archive:     &dataWithErrorReader{data: make([]byte, tarBlockSize), err: completingErr},
			producerErr: completingErr,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, empty, inspectErr := inspectCopyArchive(context.Background(), testCase.archive, func() error { return nil })
			require.ErrorIs(t, inspectErr, testCase.producerErr)
			require.False(t, empty)
		})
	}
}

// dataWithErrorReader returns all of its data together with its error from its first read, and io.EOF afterwards.
type dataWithErrorReader struct {
	data []byte
	err  error
	read bool
}

func (reader *dataWithErrorReader) Read(buffer []byte) (int, error) {
	if reader.read {
		return 0, io.EOF
	}
	reader.read = true
	return copy(buffer, reader.data), reader.err
}

// Verifies that inspectCopyArchive closes an archive it fails to inspect and reports a failure to close it together
// with the inspection failure.
func TestInspectCopyArchiveReportsCloseFailure(t *testing.T) {
	t.Parallel()
	readErr, closeErr := errors.New("archive read failed"), errors.New("archive close failed")
	closed := false

	_, _, inspectErr := inspectCopyArchive(context.Background(), iotest.ErrReader(readErr), func() error {
		closed = true
		return closeErr
	})
	require.True(t, closed)
	require.ErrorIs(t, inspectErr, readErr)
	require.ErrorIs(t, inspectErr, closeErr)
}

// Verifies that CopyArchiveToCommand validates its options and closes the archive before inspecting it for entries.
func TestCopyArchiveToCommandValidatesBeforeSkippingArchive(t *testing.T) {
	t.Parallel()
	archive, closed := trackArchive(bytes.NewReader(nil))
	options := CopyFilesOptions{Destination: "/", Archive: archive}

	_, copyErr := CopyArchiveToCommand(context.Background(), nil, logr.Discard(), "CopyFiles", nil, options, nil)
	require.ErrorContains(t, copyErr, "container, absolute destination, and archive are required")
	require.True(t, closed())
}

// Verifies that inspectCopyArchive keeps an archive with entries, replaying the inspected header bytes so the copied
// archive is unchanged, without closing it.
func TestInspectCopyArchiveReplaysArchiveWithEntries(t *testing.T) {
	t.Parallel()
	var contents bytes.Buffer
	writer := tar.NewWriter(&contents)
	require.NoError(t, writer.WriteHeader(&tar.Header{Name: "adapter/", Typeflag: tar.TypeDir, Mode: 0o755}))
	require.NoError(t, writer.Close())
	archive, closed := trackArchive(bytes.NewReader(contents.Bytes()))

	inspected, empty, inspectErr := inspectCopyArchive(context.Background(), archive, archive.Close)
	require.NoError(t, inspectErr)
	require.False(t, empty)
	copied, readErr := io.ReadAll(inspected)
	require.NoError(t, readErr)
	require.Equal(t, contents.Bytes(), copied)
	require.False(t, closed())
}

// Verifies that inspectCopyArchive stops waiting for an archive that produces no data once its context is done, and
// returns only after the archive close started by the context has completed.
func TestInspectCopyArchiveRespectsContext(t *testing.T) {
	t.Parallel()
	reader, writer := io.Pipe()
	defer writer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var closed atomic.Bool
	closeArchive := sync.OnceValue(func() error {
		closeErr := reader.Close()
		// Delays completion of the close past the end of the blocked read it unblocks.
		time.Sleep(100 * time.Millisecond)
		closed.Store(true)
		return closeErr
	})

	_, empty, inspectErr := inspectCopyArchive(ctx, reader, closeArchive)
	require.ErrorIs(t, inspectErr, context.Canceled)
	require.False(t, empty)
	require.True(t, closed.Load())
}

type trackedArchive struct {
	io.ReadCloser
	closed atomic.Bool
}

func (archive *trackedArchive) Close() error {
	archive.closed.Store(true)
	return archive.ReadCloser.Close()
}

func trackArchive(reader io.Reader) (io.ReadCloser, func() bool) {
	readCloser, isReadCloser := reader.(io.ReadCloser)
	if !isReadCloser {
		readCloser = io.NopCloser(reader)
	}
	archive := &trackedArchive{ReadCloser: readCloser}
	return archive, archive.closed.Load
}
