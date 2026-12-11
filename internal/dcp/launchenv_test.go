/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package dcp

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Verifies that IsSuppressedEnvVar matches suppressed prefixes exactly when case-sensitive and keeps other variables.
func TestIsSuppressedEnvVarMatchesPrefixesCaseSensitively(t *testing.T) {
	t.Parallel()

	require.True(t, IsSuppressedEnvVar("DCP_SESSION_FOLDER", false))
	require.True(t, IsSuppressedEnvVar("DEBUG_SESSION_PORT", false))
	require.False(t, IsSuppressedEnvVar("dcp_session_folder", false))
	require.False(t, IsSuppressedEnvVar("Debug_Session_Port", false))
	require.False(t, IsSuppressedEnvVar("PATH", false))
	require.False(t, IsSuppressedEnvVar("MY_DCP_VALUE", false))
	require.False(t, IsSuppressedEnvVar("", false))
}

// Verifies that IsSuppressedEnvVar matches suppressed prefixes regardless of case when ignoring case.
func TestIsSuppressedEnvVarMatchesPrefixesIgnoringCase(t *testing.T) {
	t.Parallel()

	require.True(t, IsSuppressedEnvVar("dcp_session_folder", true))
	require.True(t, IsSuppressedEnvVar("Debug_Session_Port", true))
	require.False(t, IsSuppressedEnvVar("MY_DCP_VALUE", true))
}
