//go:build !windows

/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package io

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func openVerifiedSourceFile(source string) (*os.File, error) {
	// Open non-blocking so a FIFO (including one swapped in concurrently) cannot block waiting for a writer.
	file, openErr := os.OpenFile(source, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if openErr != nil {
		return nil, fmt.Errorf("open file %q: %w", source, openErr)
	}
	info, statErr := file.Stat()
	if statErr != nil {
		return nil, errors.Join(fmt.Errorf("inspect file %q: %w", source, statErr), file.Close())
	}
	if !isVerifiedSourceFileMode(info.Mode()) {
		return nil, errors.Join(fmt.Errorf("file %q is not a regular file", source), file.Close())
	}
	rawConn, rawConnErr := file.SyscallConn()
	if rawConnErr != nil {
		return nil, errors.Join(fmt.Errorf("configure file %q: %w", source, rawConnErr), file.Close())
	}
	var setBlockErr error
	controlErr := rawConn.Control(func(fd uintptr) {
		setBlockErr = syscall.SetNonblock(int(fd), false)
	})
	if nonblockErr := errors.Join(controlErr, setBlockErr); nonblockErr != nil {
		return nil, errors.Join(fmt.Errorf("clear non-blocking mode on %q: %w", source, nonblockErr), file.Close())
	}
	return file, nil
}
