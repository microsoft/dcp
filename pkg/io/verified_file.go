/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package io

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"

	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/randdata"
)

// OpenSHA256VerifiedFile copies a regular file into the DCP temporary directory while computing its SHA256, and
// returns the verified copy for reading, so later changes to the source cannot alter the content that was verified.
// Closing the returned file removes the copy.
func OpenSHA256VerifiedFile(ctx context.Context, source, expectedSHA256 string) (fs.File, error) {
	suffix, suffixErr := randdata.MakeRandomString(16)
	if suffixErr != nil {
		return nil, fmt.Errorf("name verified copy of %q: %w", source, suffixErr)
	}
	verified, createErr := CreateNewTempFile("verified-"+string(suffix), osutil.PermissionOnlyOwnerReadWrite)
	if createErr != nil {
		return nil, fmt.Errorf("create verified copy of %q: %w", source, createErr)
	}
	copied := &removeOnCloseFile{File: verified}
	if copyErr := CopySHA256VerifiedFile(ctx, source, expectedSHA256, verified); copyErr != nil {
		return nil, errors.Join(copyErr, copied.Close())
	}
	if _, rewindErr := verified.Seek(0, io.SeekStart); rewindErr != nil {
		return nil, errors.Join(fmt.Errorf("rewind verified copy of %q: %w", source, rewindErr), copied.Close())
	}
	return copied, nil
}

// CopySHA256VerifiedFile copies a regular file to destination while computing its SHA256, and returns an error if the
// copied content does not match expectedSHA256 (a hex digest, optionally prefixed with "sha256:"). The destination
// receives the content before it is verified, so callers must discard it when an error is returned.
func CopySHA256VerifiedFile(ctx context.Context, source, expectedSHA256 string, destination io.Writer) error {
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if cancellationErr := ctx.Err(); cancellationErr != nil {
		return cancellationErr
	}
	file, openErr := openVerifiedSourceFile(source)
	if openErr != nil {
		return openErr
	}
	defer file.Close()
	hash := sha256.New()
	if _, copyErr := io.Copy(io.MultiWriter(destination, hash), NewContextReader(readCtx, file, false)); copyErr != nil {
		return fmt.Errorf("copy file %q: %w", source, copyErr)
	}
	expected := strings.TrimSpace(expectedSHA256)
	if strings.HasPrefix(strings.ToLower(expected), "sha256:") {
		expected = expected[len("sha256:"):]
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if !strings.EqualFold(actual, expected) {
		return fmt.Errorf("SHA256 mismatch for %q: expected %s, got %s", source, expectedSHA256, actual)
	}
	return nil
}

// isVerifiedSourceFileMode accepts regular files and Windows reparse-backed regular files (ModeIrregular,
// such as OneDrive placeholders) while rejecting directories, symlinks, FIFOs, sockets, and devices.
func isVerifiedSourceFileMode(mode fs.FileMode) bool {
	return mode&(fs.ModeType&^fs.ModeIrregular) == 0
}

// removeOnCloseFile deletes its temporary file when closed.
type removeOnCloseFile struct {
	*os.File
	readMu    sync.RWMutex
	closeOnce sync.Once
	closeErr  error
}

func (file *removeOnCloseFile) Read(p []byte) (int, error) {
	file.readMu.RLock()
	defer file.readMu.RUnlock()
	return file.File.Read(p)
}

func (file *removeOnCloseFile) Close() error {
	file.closeOnce.Do(func() {
		// Close the file handle first so any concurrent Read unblocks promptly, then wait for
		// active reads to release the handle before removing the file (required on Windows).
		closeErr := file.File.Close()
		file.readMu.Lock()
		removeErr := os.Remove(file.Name())
		file.readMu.Unlock()
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
		file.closeErr = errors.Join(closeErr, removeErr)
	})
	return file.closeErr
}
