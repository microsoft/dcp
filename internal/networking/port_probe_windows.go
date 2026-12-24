//go:build windows

/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package networking

import (
	"errors"

	"golang.org/x/sys/windows"
)

// IsPortUnavailableError reports whether binding a port failed because the port itself is occupied or forbidden.
// Windows reports ports in excluded port ranges as access denied.
func IsPortUnavailableError(err error) bool {
	return errors.Is(err, windows.WSAEADDRINUSE) || errors.Is(err, windows.WSAEACCES)
}
