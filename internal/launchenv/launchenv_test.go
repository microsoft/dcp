/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package launchenv

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Verifies that IsSuppressedVar matches suppressed prefixes regardless of case and keeps other variables.
func TestIsSuppressedVarMatchesPrefixesIgnoringCase(t *testing.T) {
	t.Parallel()

	require.True(t, IsSuppressedVar("DCP_SESSION_FOLDER"))
	require.True(t, IsSuppressedVar("dcp_session_folder"))
	require.True(t, IsSuppressedVar("DEBUG_SESSION"))
	require.True(t, IsSuppressedVar("Debug_Session_Port"))
	require.False(t, IsSuppressedVar("PATH"))
	require.False(t, IsSuppressedVar("MY_DCP_VALUE"))
	require.False(t, IsSuppressedVar(""))
}
