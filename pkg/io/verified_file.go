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
	"os"
	"strings"

	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/randdata"
)

// OpenSHA256VerifiedFile copies a regular file into the DCP temporary directory while computing its SHA256, and
// returns the verified copy for reading, so later changes to the source cannot alter the content that was verified.
// Closing the returned reader removes the copy.
func OpenSHA256VerifiedFile(ctx context.Context, source, expectedSHA256 string) (io.ReadCloser, error) {
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if cancellationErr := ctx.Err(); cancellationErr != nil {
		return nil, cancellationErr
	}
	// Opening a FIFO blocks until a writer appears and cannot be cancelled, so reject special files first.
	sourceInfo, sourceStatErr := os.Stat(source)
	if sourceStatErr != nil {
		return nil, fmt.Errorf("inspect file %q: %w", source, sourceStatErr)
	}
	if !sourceInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("file %q is not a regular file", source)
	}
	file, openErr := OpenFileReadOnly(source)
	if openErr != nil {
		return nil, fmt.Errorf("open file %q: %w", source, openErr)
	}
	defer file.Close()
	info, statErr := file.Stat()
	if statErr != nil {
		return nil, fmt.Errorf("inspect file %q: %w", source, statErr)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("file %q is not a regular file", source)
	}
	suffix, suffixErr := randdata.MakeRandomString(16)
	if suffixErr != nil {
		return nil, fmt.Errorf("name verified copy of %q: %w", source, suffixErr)
	}
	verified, createErr := CreateNewTempFile("verified-"+string(suffix), osutil.PermissionOnlyOwnerReadWrite)
	if createErr != nil {
		return nil, fmt.Errorf("create verified copy of %q: %w", source, createErr)
	}
	copied := &removeOnCloseFile{File: verified}
	hash := sha256.New()
	if _, copyErr := io.Copy(io.MultiWriter(verified, hash), NewContextReader(readCtx, file, false)); copyErr != nil {
		return nil, errors.Join(fmt.Errorf("copy file %q: %w", source, copyErr), copied.Close())
	}
	expected := strings.TrimSpace(expectedSHA256)
	if strings.HasPrefix(strings.ToLower(expected), "sha256:") {
		expected = expected[len("sha256:"):]
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if !strings.EqualFold(actual, expected) {
		return nil, errors.Join(fmt.Errorf("SHA256 mismatch: expected %s, got %s", expectedSHA256, actual), copied.Close())
	}
	if _, rewindErr := verified.Seek(0, io.SeekStart); rewindErr != nil {
		return nil, errors.Join(fmt.Errorf("rewind verified copy of %q: %w", source, rewindErr), copied.Close())
	}
	return copied, nil
}

// removeOnCloseFile deletes its temporary file when closed.
type removeOnCloseFile struct {
	*os.File
}

func (file *removeOnCloseFile) Close() error {
	closeErr := file.File.Close()
	removeErr := os.Remove(file.Name())
	if errors.Is(removeErr, os.ErrNotExist) {
		removeErr = nil
	}
	return errors.Join(closeErr, removeErr)
}
