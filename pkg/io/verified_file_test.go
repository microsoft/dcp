/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package io

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/microsoft/dcp/pkg/osutil"
)

// Verifies that isVerifiedSourceFileMode accepts regular files and ModeIrregular placeholders while rejecting directories and special file types.
func TestIsVerifiedSourceFileMode(t *testing.T) {
	t.Parallel()
	require.True(t, isVerifiedSourceFileMode(0644))
	require.True(t, isVerifiedSourceFileMode(fs.ModeIrregular|0644))
	require.False(t, isVerifiedSourceFileMode(fs.ModeDir|0755))
	require.False(t, isVerifiedSourceFileMode(fs.ModeSymlink|0777))
	require.False(t, isVerifiedSourceFileMode(fs.ModeNamedPipe|0600))
	require.False(t, isVerifiedSourceFileMode(fs.ModeSocket|0600))
	require.False(t, isVerifiedSourceFileMode(fs.ModeDevice|0600))
	require.False(t, isVerifiedSourceFileMode(fs.ModeDevice|fs.ModeCharDevice|0600))
}

// Verifies that OpenSHA256VerifiedFile copies a regular file with matching digest and rejects directories.
func TestOpenSHA256VerifiedFileRegularAndDirectory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := t.TempDir()
	_, dirErr := OpenSHA256VerifiedFile(ctx, dir, "")
	require.ErrorContains(t, dirErr, "is not a regular file")

	payload := []byte("verified file payload")
	source := filepath.Join(dir, "payload.tar")
	require.NoError(t, os.WriteFile(source, payload, osutil.PermissionOnlyOwnerReadWrite))
	sum := sha256.Sum256(payload)

	verified, openErr := OpenSHA256VerifiedFile(ctx, source, hex.EncodeToString(sum[:]))
	require.NoError(t, openErr)
	defer func() { require.NoError(t, verified.Close()) }()
	copied, readErr := io.ReadAll(verified)
	require.NoError(t, readErr)
	require.Equal(t, payload, copied)
}
