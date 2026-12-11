//go:build windows

/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package io

import (
	"errors"
	"fmt"
	"os"
)

func openVerifiedSourceFile(source string) (*os.File, error) {
	sourceInfo, sourceStatErr := os.Stat(source)
	if sourceStatErr != nil {
		return nil, fmt.Errorf("inspect file %q: %w", source, sourceStatErr)
	}
	if !isVerifiedSourceFileMode(sourceInfo.Mode()) {
		return nil, fmt.Errorf("file %q is not a regular file", source)
	}
	file, openErr := OpenFileReadOnly(source)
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
	return file, nil
}
