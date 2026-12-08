/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/testutil/containertest"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that PhysicalContainer treats runtime disappearance after observing Stop as successful
// completion for running, restarting, unknown, and removing containers, allowing LogicalContainer to finish stopping.
func TestV2ContainerStopCompletesWhenRuntimeDisappears(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name      string
		status    containers.ContainerStatus
		phase     apiv2.PhysicalContainerPhase
		reason    apiv2.ConditionReason
		blockStop bool
	}{
		{"running", containers.ContainerStatusRunning, apiv2.PhysicalContainerPhaseRunning, apiv2.PhysicalContainerReasonRuntimeContainerRunning, true},
		{"starting", containers.ContainerStatusRestarting, apiv2.PhysicalContainerPhasePending, apiv2.PhysicalContainerReasonRuntimeContainerRestarting, true},
		{"unknown", containers.ContainerStatus("unrecognized"), apiv2.PhysicalContainerPhaseUnknown, apiv2.PhysicalContainerReasonRuntimeContainerStatusUnknown, false},
		{"removing", containers.ContainerStatusRemoving, apiv2.PhysicalContainerPhasePending, apiv2.PhysicalContainerReasonRuntimeContainerRemoving, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			t.Cleanup(cancel)
			target := createV2ExecTarget(t, ctx, client, containertest.UniqueName(t, "v2-stop-missing-"+testCase.name))
			physicalName := types.NamespacedName{Name: target.Status.PhysicalContainerRef, Namespace: target.Namespace}
			require.NoError(t, containerOrchestrator.SimulateContainerStatus(ctx, target.Status.ContainerID, testCase.status))
			waitObjectAssumesState(t, ctx, physicalName, func(current *apiv2.PhysicalContainer) (bool, error) {
				ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
				return current.Status.Phase == testCase.phase && ready != nil && ready.Reason == string(testCase.reason), nil
			})
			var releaseStop func()
			if testCase.blockStop {
				releaseStop = containerOrchestrator.BlockStopContainers(target.Status.ContainerID)
				t.Cleanup(releaseStop)
			}
			require.NoError(t, client.Patch(ctx, target, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
			if testCase.blockStop {
				require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(context.Context) (bool, error) {
					return containerOrchestrator.StopContainerCallCount(target.Status.ContainerID) > 0, nil
				}))
			} else {
				waitObjectAssumesState(t, ctx, physicalName, func(current *apiv2.PhysicalContainer) (bool, error) {
					ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
					return current.Spec.Stop && ready != nil && ready.ObservedGeneration == current.Generation, nil
				})
				waitObjectAssumesState(t, ctx, target.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
					ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
					return current.Spec.Stop && ready != nil && ready.ObservedGeneration == current.Generation, nil
				})
			}
			_, removeErr := containerOrchestrator.RemoveContainers(ctx, containers.RemoveContainersOptions{
				Containers: []string{target.Status.ContainerID}, Force: true,
			})
			require.NoError(t, removeErr)
			if releaseStop != nil {
				releaseStop()
			}
			stopped := waitObjectAssumesState(t, ctx, physicalName, func(current *apiv2.PhysicalContainer) (bool, error) {
				return current.Status.Phase == apiv2.PhysicalContainerPhaseExited, nil
			})
			require.True(t, stopped.Spec.Stop)
			requireReadyCondition(t, stopped.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerReasonStopRequested)
			logical := waitObjectAssumesState(t, ctx, target.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
				return current.Status.Phase == apiv2.LogicalContainerPhaseExited, nil
			})
			requireReadyCondition(t, logical.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerReasonStopped)
		})
	}
}

// Verifies that PhysicalContainer and LogicalContainer preserve runtime absence observed before Stop
// as a terminal failure after later stop requests, without rewriting the missing-runtime diagnostic.
func TestV2ContainerStopPreservesEstablishedMissingFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	target := createV2ExecTarget(t, ctx, client, containertest.UniqueName(t, "v2-stop-after-missing"))
	physicalName := types.NamespacedName{Name: target.Status.PhysicalContainerRef, Namespace: target.Namespace}
	_, removeErr := containerOrchestrator.RemoveContainers(ctx, containers.RemoveContainersOptions{
		Containers: []string{target.Status.ContainerID}, Force: true,
	})
	require.NoError(t, removeErr)
	physical := waitObjectAssumesState(t, ctx, physicalName, func(current *apiv2.PhysicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.PhysicalContainerPhaseFailed, nil
	})
	requireReadyCondition(t, physical.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerReasonRuntimeContainerMissing)
	waitObjectAssumesState(t, ctx, target.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseFailed, nil
	})
	require.NoError(t, client.Patch(ctx, physical, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	unchanged := waitObjectAssumesState(t, ctx, physicalName, func(current *apiv2.PhysicalContainer) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Spec.Stop && ready != nil && ready.ObservedGeneration == current.Generation, nil
	})
	require.Equal(t, apiv2.PhysicalContainerPhaseFailed, unchanged.Status.Phase)
	requireReadyCondition(t, unchanged.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerReasonRuntimeContainerMissing)
	require.NoError(t, client.Patch(ctx, target, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	logical := waitObjectAssumesState(t, ctx, target.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Spec.Stop && ready != nil && ready.ObservedGeneration == current.Generation, nil
	})
	require.Equal(t, apiv2.LogicalContainerPhaseFailed, logical.Status.Phase)
	requireReadyCondition(t, logical.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerReasonMissing)
}
