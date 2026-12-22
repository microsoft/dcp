/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

// Package dcp defines rules shared by everything DCP launches.
package dcp

import "strings"

// SuppressedEnvVarPrefixes lists upper-case prefixes of environment variables that DCP never passes to launched programs.
var SuppressedEnvVarPrefixes = []string{
	"DEBUG_SESSION",
	"DCP_",
}

// IsSuppressedEnvVar reports whether the named variable matches a suppressed prefix. Pass ignoreCase
// when the target environment treats variable names case-insensitively (Windows host processes).
func IsSuppressedEnvVar(name string, ignoreCase bool) bool {
	if ignoreCase {
		name = strings.ToUpper(name)
	}
	for _, prefix := range SuppressedEnvVarPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}
