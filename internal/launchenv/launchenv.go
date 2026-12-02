/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

// Package launchenv defines environment variable rules shared by everything DCP launches.
package launchenv

import "strings"

// SuppressedVarPrefixes lists upper-case prefixes of environment variables that DCP never passes to launched programs.
var SuppressedVarPrefixes = []string{
	"DEBUG_SESSION",
	"DCP_",
}

// IsSuppressedVar reports whether the named variable matches a suppressed prefix, ignoring case.
func IsSuppressedVar(name string) bool {
	upperName := strings.ToUpper(name)
	for _, prefix := range SuppressedVarPrefixes {
		if strings.HasPrefix(upperName, prefix) {
			return true
		}
	}
	return false
}
