//go:build !windows

/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package containers

import (
	"errors"
	"syscall"
)

func isBrokenPipeErr(err error) bool {
	return errors.Is(err, syscall.EPIPE)
}
