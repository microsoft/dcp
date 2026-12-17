/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package commands

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	cmds "github.com/microsoft/dcp/internal/commands"
	"github.com/microsoft/dcp/pkg/commonapi"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/osutil"
)

// Verifies that start-apiserver rejects a too-long workload ID from DCP_WORKLOAD_ID before it forks a detached process.
func TestStartApiServerRejectsTooLongEnvironmentWorkloadIDBeforeDetach(t *testing.T) {
	resetStartApiServerGlobals(t)
	// The command runs in the test process, so its session cleanup would remove the session folder of the test process,
	// which other tests may use too.
	t.Setenv(usvc_io.DCP_PRESERVE_EXECUTABLE_LOGS, "true")
	cmd, cmdErr := NewStartApiSrvCommand(logr.Discard())
	require.NoError(t, cmdErr)
	cmd.SetContext(context.Background())
	require.NoError(t, cmd.Flags().Set("detach", "true"))
	t.Setenv(cmds.DCPWorkloadIDEnvVar, strings.Repeat("a", commonapi.MaxWorkloadIDLength+1))

	startErr := cmd.RunE(cmd, nil)

	require.ErrorContains(t, startErr, "invalid DCP_WORKLOAD_ID")
	require.ErrorContains(t, startErr, "workload ID cannot be longer than")
}

// Verifies that start-apiserver removes its session folder when it cannot start the detached process.
func TestStartApiServerCleansUpSessionWhenDetachFails(t *testing.T) {
	resetStartApiServerGlobals(t)
	sessionDir := filepath.Join(t.TempDir(), "session")
	require.NoError(t, os.Mkdir(sessionDir, osutil.PermissionOnlyOwnerReadWriteTraverse))
	originalSessionDir := usvc_io.DcpSessionDir
	usvc_io.DcpSessionDir = func() string { return sessionDir }
	t.Cleanup(func() { usvc_io.DcpSessionDir = originalSessionDir })
	t.Setenv(usvc_io.DCP_PRESERVE_EXECUTABLE_LOGS, "")
	t.Setenv(cmds.DCPWorkloadIDEnvVar, "")
	originalArgs := os.Args
	os.Args = []string{filepath.Join(t.TempDir(), "missing-dcp"), "start-apiserver", "--detach"}
	t.Cleanup(func() { os.Args = originalArgs })
	cmd, cmdErr := NewStartApiSrvCommand(logr.Discard())
	require.NoError(t, cmdErr)
	cmd.SetContext(context.Background())
	require.NoError(t, cmd.Flags().Set("detach", "true"))

	startErr := cmd.RunE(cmd, nil)

	require.Error(t, startErr)
	require.NoDirExists(t, sessionDir)
}

func resetStartApiServerGlobals(t *testing.T) {
	t.Helper()

	originalRootDir := rootDir
	originalDetach := detach
	originalServerOnly := serverOnly
	rootDir = ""
	detach = false
	serverOnly = false
	t.Cleanup(func() {
		rootDir = originalRootDir
		detach = originalDetach
		serverOnly = originalServerOnly
	})
}
