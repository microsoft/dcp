/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv2 "github.com/microsoft/dcp/api/v2"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that PhysicalContainerExec completes deletion with an obstructed capture path,
// rather than allowing best-effort file removal to retain the completed execution resource.
func TestV2ContainerExecDisposalFailureDoesNotBlockDeletion(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	target := createV2ExecTarget(t, ctx, client, "v2-exec-capture-disposal")
	physical := &apiv2.PhysicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "execution", Namespace: target.Namespace},
		Spec: apiv2.PhysicalContainerExecSpec{ContainerRef: target.Status.PhysicalContainerRef,
			Execution: apiv2.ContainerExecConfig{Command: "exec-capture-disposal"}}}
	require.NoError(t, client.Create(ctx, physical))
	waitObjectAssumesState(t, ctx, physical.NamespacedName(), func(current *apiv2.PhysicalContainerExec) (bool, error) {
		return current.Status.Phase == apiv2.ContainerExecPhaseRunning, nil
	})
	require.NoError(t, containerOrchestrator.SimulateContainerExecExit(ctx, target.Status.ContainerID, physical.Spec.Execution.Command, 0))
	completed := waitObjectAssumesState(t, ctx, physical.NamespacedName(), func(current *apiv2.PhysicalContainerExec) (bool, error) {
		return current.Status.Phase == apiv2.ContainerExecPhaseExited && current.Status.LogsComplete, nil
	})
	path := completed.Status.StdoutFile
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0700))
	obstruction := filepath.Join(path, "obstruction")
	t.Cleanup(func() {
		for _, directory := range []string{obstruction, path} {
			removeErr := os.Remove(directory)
			require.True(t, removeErr == nil || errors.Is(removeErr, os.ErrNotExist), "%v", removeErr)
		}
	})
	require.NoError(t, os.Mkdir(obstruction, 0700))
	require.NoError(t, client.Delete(ctx, physical))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, physical)
	_, captureErr := os.Stat(obstruction)
	require.NoError(t, captureErr, "failed output deletion must not block resource finalization")
}
