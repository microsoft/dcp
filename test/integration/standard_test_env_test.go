/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"io/fs"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/statestore"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/testutil"
)

type decoratedContainerOrchestrator struct {
	containers.ContainerOrchestrator
}

// Verifies that StartTestEnvironmentWithOptions shutdown closes the test container orchestrator created for
// the API server even when DecorateContainerOrchestrator replaces it with a decorator.
func TestTestEnvironmentClosesDecoratedTestContainerOrchestrator(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	var socketPath string
	serverInfo, _, startupErr := StartTestEnvironmentWithOptions(t, ctx, NoControllers, t.Name(), t.TempDir(),
		TestEnvironmentOptions{DecorateContainerOrchestrator: func(
			original containers.ContainerOrchestrator, _ *statestore.Store,
		) containers.ContainerOrchestrator {
			orchestrator, isTestOrchestrator := original.(*ctrl_testutil.TestContainerOrchestrator)
			if !isTestOrchestrator {
				return nil
			}
			socketPath = orchestrator.GetSocketFilePath()
			return &decoratedContainerOrchestrator{ContainerOrchestrator: original}
		}})
	require.NoError(t, startupErr)
	require.NotEmpty(t, socketPath)
	_, statErr := os.Lstat(socketPath)
	require.NoError(t, statErr)

	shutdownTestEnvironment(t, serverInfo, cancel)

	_, statErr = os.Lstat(socketPath)
	require.ErrorIs(t, statErr, fs.ErrNotExist)
}
