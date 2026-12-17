/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that confirmed runtime container loss fails both container layers and new executions,
// without launching commands or recreating the missing container.
func TestV2ContainerExecRejectsConfirmedMissingRuntime(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	target := createV2ExecTarget(t, ctx, client, "v2-exec-missing-runtime")
	_, removeErr := containerOrchestrator.RemoveContainers(ctx, containers.RemoveContainersOptions{
		Containers: []string{target.Status.ContainerID}, Force: true,
	})
	require.NoError(t, removeErr)
	physicalTarget := types.NamespacedName{Namespace: target.Namespace, Name: target.Status.PhysicalContainerRef}
	missing := waitPhysicalContainerPhase(t, ctx, physicalTarget, apiv2.PhysicalContainerPhaseFailed)
	requireReadyCondition(t, missing.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerReasonRuntimeContainerMissing)
	waitObjectAssumesState(t, ctx, target.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseFailed, nil
	})
	logical := &apiv2.LogicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "logical", Namespace: target.Namespace},
		Spec: apiv2.LogicalContainerExecSpec{ContainerRef: target.Name,
			Execution: apiv2.ContainerExecConfig{Command: "missing-runtime-logical"}}}
	physical := &apiv2.PhysicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "physical", Namespace: target.Namespace},
		Spec: apiv2.PhysicalContainerExecSpec{ContainerRef: physicalTarget.Name,
			Execution: apiv2.ContainerExecConfig{Command: "missing-runtime-physical"}}}
	require.NoError(t, client.Create(ctx, logical))
	require.NoError(t, client.Create(ctx, physical))
	failedLogical := waitV2LogicalExecPhase(t, ctx, logical, apiv2.LogicalContainerExecPhaseFailed)
	failedPhysical := waitObjectAssumesState(t, ctx, physical.NamespacedName(), func(current *apiv2.PhysicalContainerExec) (bool, error) {
		return current.Status.Phase == apiv2.ContainerExecPhaseFailed, nil
	})
	requireReadyCondition(t, failedLogical.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerExecReasonFailedToStart)
	requireReadyCondition(t, failedPhysical.Status.Conditions, metav1.ConditionFalse, apiv2.ContainerExecReasonContainerUnavailable)
	require.Zero(t, containerOrchestrator.ExecContainerCallCount(logical.Spec.Execution.Command))
	require.Zero(t, containerOrchestrator.ExecContainerCallCount(physical.Spec.Execution.Command))
	_, inspectErr := containerOrchestrator.InspectContainers(ctx, containers.InspectContainersOptions{Containers: []string{target.Status.ContainerID}})
	require.ErrorIs(t, inspectErr, containers.ErrNotFound)
}

// Verifies that unrecognized runtime observations remain retryable Unknown container states,
// leaving executions pending until the same container becomes running again.
func TestV2ContainerExecWaitsForTransientUnknownTarget(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	target := createV2ExecTarget(t, ctx, client, "v2-exec-unknown-target")
	require.NoError(t, containerOrchestrator.SimulateContainerStatus(ctx, target.Status.ContainerID, containers.ContainerStatus("unrecognized")))
	waitPhysicalContainerPhase(t, ctx, types.NamespacedName{Namespace: target.Namespace, Name: target.Status.PhysicalContainerRef},
		apiv2.PhysicalContainerPhaseUnknown)
	waitObjectAssumesState(t, ctx, target.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseUnknown, nil
	})
	logical := &apiv2.LogicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "logical", Namespace: target.Namespace},
		Spec: apiv2.LogicalContainerExecSpec{ContainerRef: target.Name, Execution: apiv2.ContainerExecConfig{Command: "unknown-target-logical"}}}
	physical := &apiv2.PhysicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "physical", Namespace: target.Namespace},
		Spec: apiv2.PhysicalContainerExecSpec{ContainerRef: target.Status.PhysicalContainerRef,
			Execution: apiv2.ContainerExecConfig{Command: "unknown-target-physical"}}}
	require.NoError(t, client.Create(ctx, logical))
	require.NoError(t, client.Create(ctx, physical))
	waitObjectAssumesState(t, ctx, logical.NamespacedName(), func(current *apiv2.LogicalContainerExec) (bool, error) {
		return len(current.Status.Conditions) != 0 && current.Status.Conditions[0].Reason == string(apiv2.LogicalContainerExecReasonStarting), nil
	})
	waitObjectAssumesState(t, ctx, physical.NamespacedName(), func(current *apiv2.PhysicalContainerExec) (bool, error) {
		return len(current.Status.Conditions) != 0 && current.Status.Conditions[0].Reason == string(apiv2.ContainerExecReasonContainerNotReady), nil
	})
	require.Zero(t, containerOrchestrator.ExecContainerCallCount(logical.Spec.Execution.Command))
	require.Zero(t, containerOrchestrator.ExecContainerCallCount(physical.Spec.Execution.Command))
	require.NoError(t, containerOrchestrator.SimulateContainerStatus(ctx, target.Status.ContainerID, containers.ContainerStatusRunning))
	waitV2LogicalExecPhase(t, ctx, logical, apiv2.LogicalContainerExecPhaseRunning)
	waitObjectAssumesState(t, ctx, physical.NamespacedName(), func(current *apiv2.PhysicalContainerExec) (bool, error) {
		return current.Status.Phase == apiv2.ContainerExecPhaseRunning, nil
	})
}
