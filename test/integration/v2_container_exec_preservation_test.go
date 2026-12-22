/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apiv1 "github.com/microsoft/dcp/api/v1"
	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/controllers"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that LogicalContainerExec and PhysicalContainerExec preserve running and completed
// captures after resource deletion and queued cleanup. Runs serially because the switch is process-wide.
func TestV2ContainerExecCapturesHonorPreservation(t *testing.T) {
	t.Setenv(usvc_io.DCP_PRESERVE_EXECUTABLE_LOGS, "1")
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	target := createV2ExecTarget(t, ctx, client, "v2-exec-preserved-capture")
	var paths []string
	t.Cleanup(func() {
		for _, path := range paths {
			removeErr := os.Remove(path)
			require.True(t, removeErr == nil || errors.Is(removeErr, os.ErrNotExist), "%v", removeErr)
		}
	})
	for _, logical := range []bool{false, true} {
		for _, completed := range []bool{false, true} {
			name := "physical"
			if logical {
				name = "logical"
			}
			name += "-running"
			if completed {
				name += "-completed"
			}
			t.Run(name, func(t *testing.T) {
				physical := &apiv2.PhysicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: target.Namespace},
					Spec: apiv2.PhysicalContainerExecSpec{ContainerRef: target.Status.PhysicalContainerRef,
						Execution: apiv2.ContainerExecConfig{Command: target.Namespace + "-" + name}}}
				var owner *apiv2.LogicalContainerExec
				if logical {
					owner = &apiv2.LogicalContainerExec{ObjectMeta: physical.ObjectMeta,
						Spec: apiv2.LogicalContainerExecSpec{ContainerRef: target.Name, Execution: physical.Spec.Execution}}
					require.NoError(t, client.Create(ctx, owner))
					runningLogical := waitObjectAssumesState(t, ctx, owner.NamespacedName(), func(current *apiv2.LogicalContainerExec) (bool, error) {
						return current.Status.Phase == apiv2.LogicalContainerExecPhaseRunning, nil
					})
					require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: target.Namespace, Name: runningLogical.Status.PhysicalExecRef}, physical))
				} else {
					require.NoError(t, client.Create(ctx, physical))
				}
				runningPhysical := waitObjectAssumesState(t, ctx, physical.NamespacedName(), func(current *apiv2.PhysicalContainerExec) (bool, error) {
					return current.Status.Phase == apiv2.ContainerExecPhaseRunning, nil
				})
				paths = append(paths, runningPhysical.Status.StdoutFile, runningPhysical.Status.StderrFile)
				for _, source := range []apiv1.LogStreamSource{apiv1.LogStreamSourceStdout, apiv1.LogStreamSourceStderr} {
					require.NoError(t, containerOrchestrator.SimulateContainerExecCommandLogging(target.Status.ContainerID, physical.Spec.Execution.Command, source, []byte("preserved exec output\n")))
				}
				if completed {
					require.NoError(t, containerOrchestrator.SimulateContainerExecExit(ctx, target.Status.ContainerID, physical.Spec.Execution.Command, 23))
					waitObjectAssumesState(t, ctx, physical.NamespacedName(), func(current *apiv2.PhysicalContainerExec) (bool, error) {
						return current.Status.Phase == apiv2.ContainerExecPhaseExited && current.Status.LogsComplete, nil
					})
				}
				if owner != nil {
					require.NoError(t, client.Delete(ctx, owner))
					ctrl_testutil.WaitObjectDeleted(t, ctx, client, owner)
				} else {
					require.NoError(t, client.Delete(ctx, physical))
				}
				ctrl_testutil.WaitObjectDeleted(t, ctx, client, physical)
			})
		}
	}
	started := make(chan struct{}, controllers.MaxConcurrentReconciles)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	for range controllers.MaxConcurrentReconciles {
		require.NoError(t, testOutputCleanupQueue.Enqueue(func(cleanupCtx context.Context) {
			started <- struct{}{}
			select {
			case <-release:
			case <-cleanupCtx.Done():
			}
		}))
	}
	for range controllers.MaxConcurrentReconciles {
		select {
		case _, ok := <-started:
			require.True(t, ok, "output cleanup barrier closed unexpectedly")
		case <-ctx.Done():
			t.Fatal("output cleanup did not reach the drain barrier")
		}
	}
	for _, path := range paths {
		output, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		require.Contains(t, string(output), "preserved exec output\n")
	}
}
