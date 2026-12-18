/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package containers

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/testutil"
)

type trackedArchive struct {
	io.Reader
	closed bool
}

func (archive *trackedArchive) Close() error {
	archive.closed = true
	return nil
}

// Verifies that SkipEmptyCopyArchive skips and closes archives without entries, including an empty input stream and a
// tar archive with only its end-of-archive marker.
func TestSkipEmptyCopyArchiveSkipsArchiveWithoutEntries(t *testing.T) {
	t.Parallel()
	var emptyTar bytes.Buffer
	require.NoError(t, tar.NewWriter(&emptyTar).Close())
	for name, contents := range map[string][]byte{"empty-stream": nil, "end-of-archive": emptyTar.Bytes()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			archive := &trackedArchive{Reader: bytes.NewReader(contents)}
			options := CopyFilesOptions{Container: "container", Destination: "/", Archive: archive}
			skip, skipErr := SkipEmptyCopyArchive(context.Background(), logr.Discard(), &options)
			require.NoError(t, skipErr)
			require.True(t, skip)
			require.True(t, archive.closed)
		})
	}
}

// Verifies that SkipEmptyCopyArchive keeps an archive with entries, replaying the inspected header bytes so the copied
// archive is unchanged, and that closing the replacement closes the original archive.
func TestSkipEmptyCopyArchiveReplaysArchiveWithEntries(t *testing.T) {
	t.Parallel()
	var contents bytes.Buffer
	writer := tar.NewWriter(&contents)
	require.NoError(t, writer.WriteHeader(&tar.Header{Name: "adapter/", Typeflag: tar.TypeDir, Mode: 0o755}))
	require.NoError(t, writer.Close())
	archive := &trackedArchive{Reader: bytes.NewReader(contents.Bytes())}
	options := CopyFilesOptions{Container: "container", Destination: "/", Archive: archive}

	skip, skipErr := SkipEmptyCopyArchive(context.Background(), logr.Discard(), &options)
	require.NoError(t, skipErr)
	require.False(t, skip)
	copied, readErr := io.ReadAll(options.Archive)
	require.NoError(t, readErr)
	require.Equal(t, contents.Bytes(), copied)
	require.False(t, archive.closed)
	require.NoError(t, options.Archive.Close())
	require.True(t, archive.closed)
}

// Verifies that SkipEmptyCopyArchive skips the archive DCP streams from an empty directory, whose producer is still
// writing the end-of-archive marker when the archive is closed.
func TestSkipEmptyCopyArchiveSkipsEmptyDirectoryArchive(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	source := filepath.Join(t.TempDir(), "adapter")
	require.NoError(t, os.Mkdir(source, osutil.PermissionOnlyOwnerReadWriteTraverse))
	options := CopyFilesOptions{Container: "container", Destination: "/",
		Archive: usvc_io.OpenDirectoryTar(ctx, source, "adapter", 0, 0, nil, osutil.DefaultUmaskBitmask)}

	skip, skipErr := SkipEmptyCopyArchive(ctx, logr.Discard(), &options)
	require.NoError(t, skipErr)
	require.True(t, skip)
}

// Verifies that SkipEmptyCopyArchive stops waiting for an archive that produces no data once its context is done.
func TestSkipEmptyCopyArchiveRespectsContext(t *testing.T) {
	t.Parallel()
	reader, writer := io.Pipe()
	defer writer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	options := CopyFilesOptions{Container: "container", Destination: "/", Archive: reader}

	skip, skipErr := SkipEmptyCopyArchive(ctx, logr.Discard(), &options)
	require.ErrorIs(t, skipErr, context.Canceled)
	require.False(t, skip)
}
