/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv1 "github.com/microsoft/dcp/api/v1"
	apiv2 "github.com/microsoft/dcp/api/v2"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/testutil"
)

const containerExecTestControllers = LogicalContainerController | PhysicalContainerController |
	PhysicalContainerImageController | PhysicalContainerExecController | LogicalContainerExecController

// Verifies that LogicalContainerExec delegates literal inputs, shares physical capture,
// records nonzero completion, and leaves the target container running.
func TestV2ContainerExecRunsWithSharedOutput(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	target := createV2ExecTarget(t, ctx, client, "v2-exec-output")
	resource := &apiv2.LogicalContainerExec{
		ObjectMeta: metav1.ObjectMeta{Name: "execution", Namespace: target.Namespace},
		Spec: apiv2.LogicalContainerExecSpec{ContainerRef: target.Namespace + "/" + target.Name,
			Execution: apiv2.ContainerExecConfig{
				Command: "v2-exec-output-command", Args: []string{"{{literal-argument}}"},
				WorkingDirectory: "/work", Env: []commonapi.EnvVar{{Name: "VALUE", Value: "{{literal-env}}"}},
				EnvFiles: []string{"/host/env-file"},
			}},
	}
	require.NoError(t, client.Create(ctx, resource))
	running := waitV2LogicalExecPhase(t, ctx, resource, apiv2.LogicalContainerExecPhaseRunning)
	var physical apiv2.PhysicalContainerExec
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: target.Namespace, Name: running.Status.PhysicalExecRef}, &physical))
	require.Equal(t, resource.Spec.Execution, physical.Spec.Execution)
	require.Equal(t, target.Status.PhysicalContainerRef, physical.Spec.ContainerRef)
	require.Equal(t, physical.GetLogSource(), running.Status.RuntimeLogs)
	require.Equal(t, target.Status.ContainerID, running.Status.ContainerID)
	invocation, invocationErr := containerOrchestrator.GetContainerExecOptions(target.Status.ContainerID, resource.Spec.Execution.Command)
	require.NoError(t, invocationErr)
	require.Equal(t, resource.Spec.Execution.Command, invocation.Command)
	require.Equal(t, resource.Spec.Execution.Args, invocation.Args)
	require.Equal(t, resource.Spec.Execution.Env, invocation.Env)
	require.Equal(t, resource.Spec.Execution.EnvFiles, invocation.EnvFiles)
	require.Equal(t, resource.Spec.Execution.WorkingDirectory, invocation.WorkingDirectory)
	require.NoError(t, containerOrchestrator.SimulateContainerExecCommandLogging(target.Status.ContainerID, resource.Spec.Execution.Command, apiv1.LogStreamSourceStdout, []byte("first\nsecond\n")))
	require.NoError(t, containerOrchestrator.SimulateContainerExecCommandLogging(target.Status.ContainerID, resource.Spec.Execution.Command, apiv1.LogStreamSourceStderr, []byte("error-output\n")))
	for _, source := range []string{"stdout", "stderr"} {
		logicalOutput, logicalErr := readV2ContainerLog(ctx, resource, apiv2.ResourceLogOptions{Source: source})
		require.NoError(t, logicalErr)
		physicalOutput, physicalErr := readV2ContainerLog(ctx, &physical, apiv2.ResourceLogOptions{Source: source})
		require.NoError(t, physicalErr)
		require.Equal(t, logicalOutput, physicalOutput)
		if source == "stdout" {
			require.Equal(t, "first\nsecond\n", logicalOutput)
		} else {
			require.Equal(t, "error-output\n", logicalOutput)
		}
	}
	follow, followErr := openV2ContainerLog(ctx, resource, apiv2.ResourceLogOptions{Follow: true})
	require.NoError(t, followErr)
	defer func() { require.NoError(t, follow.Close()) }()
	initial := make([]byte, len("first\nsecond\n"))
	_, readErr := io.ReadFull(follow, initial)
	require.NoError(t, readErr)
	require.NoError(t, containerOrchestrator.SimulateContainerExecExit(ctx, target.Status.ContainerID, resource.Spec.Execution.Command, 23))
	remaining, remainingErr := io.ReadAll(follow)
	require.NoError(t, remainingErr)
	require.Empty(t, remaining)
	exited := waitV2LogicalExecPhase(t, ctx, resource, apiv2.LogicalContainerExecPhaseExited)
	require.Equal(t, int32(23), *exited.Status.ExitCode)
	require.False(t, exited.Status.StartedAt.IsZero())
	require.False(t, exited.Status.FinishedAt.IsZero())
	require.True(t, exited.Status.RuntimeLogs.Complete)
	requireReadyCondition(t, exited.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerExecReasonCompleted)
	require.Contains(t, apimeta.FindStatusCondition(exited.Status.Conditions, string(apiv2.ConditionReady)).Message, "23")
	require.Equal(t, 1, containerOrchestrator.ExecContainerCallCount(resource.Spec.Execution.Command))
	waitPhysicalContainerPhase(t, ctx, types.NamespacedName{Namespace: target.Namespace, Name: target.Status.PhysicalContainerRef}, apiv2.PhysicalContainerPhaseRunning)
}

// Verifies that PhysicalContainerExec preserves completion reported before launch returns
// without launching a second command or manufacturing a running observation.
func TestV2PhysicalContainerExecImmediateCompletion(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	target := createV2ExecTarget(t, ctx, client, "v2-exec-immediate")
	const command = "v2-exec-immediate-command"
	containerOrchestrator.CompleteNextExecContainer(command, 0)
	resource := &apiv2.PhysicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "execution", Namespace: target.Namespace},
		Spec: apiv2.PhysicalContainerExecSpec{ContainerRef: target.Status.PhysicalContainerRef, Execution: apiv2.ContainerExecConfig{Command: command}}}
	require.NoError(t, client.Create(ctx, resource))
	exited := waitObjectAssumesState(t, ctx, resource.NamespacedName(), func(current *apiv2.PhysicalContainerExec) (bool, error) {
		return current.Status.Phase == apiv2.ContainerExecPhaseExited, nil
	})
	require.NotNil(t, exited.Status.ExitCode)
	require.Zero(t, *exited.Status.ExitCode)
	require.True(t, exited.Status.LogsComplete)
	require.False(t, exited.Status.StartedAt.IsZero())
	require.False(t, exited.Status.FinishedAt.IsZero())
	require.Equal(t, 1, containerOrchestrator.ExecContainerCallCount(command))
}

// Verifies that LogicalContainerExec does not execute while its prerequisites are unready
// and eventually starts once its namespace, target, and image are ready.
func TestV2LogicalContainerExecWaitsForPrerequisites(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	const namespace = "v2-exec-prerequisites"
	resource := &apiv2.LogicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "execution", Namespace: namespace},
		Spec: apiv2.LogicalContainerExecSpec{ContainerRef: "target", Execution: apiv2.ContainerExecConfig{Command: "v2-exec-prerequisites-command"}}}
	require.NoError(t, client.Create(ctx, resource))
	createActiveV2Namespace(t, ctx, namespace)
	target := &apiv2.LogicalContainer{ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: namespace},
		Spec: apiv2.LogicalContainerSpec{Container: &apiv2.LogicalContainerConfig{ImageRef: "pending-image"}}}
	require.NoError(t, client.Create(ctx, target))
	pending := waitObjectAssumesState(t, ctx, resource.NamespacedName(), func(current *apiv2.LogicalContainerExec) (bool, error) {
		condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Status.Phase == apiv2.LogicalContainerExecPhasePending &&
			condition != nil && condition.Reason == string(apiv2.LogicalContainerExecReasonStarting), nil
	})
	require.Empty(t, pending.Status.PhysicalExecRef)
	require.Zero(t, containerOrchestrator.ExecContainerCallCount(resource.Spec.Execution.Command))
	var executions apiv2.PhysicalContainerExecList
	require.NoError(t, client.List(ctx, &executions, ctrl_client.InNamespace(namespace)))
	require.Empty(t, executions.Items)
	createReadyV2PhysicalContainerImage(t, ctx, namespace, "pending-image", namespace+"-image")
	waitV2LogicalExecPhase(t, ctx, resource, apiv2.LogicalContainerExecPhaseRunning)
}

// Verifies that LogicalContainerExec completes output and forwards its launch-failure diagnostic,
// remains terminal after a metadata update without relaunching, and deletes normally.
func TestV2ContainerExecLaunchFailureIsTerminal(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	target := createV2ExecTarget(t, ctx, client, "v2-exec-failure")
	command := "v2-exec-failure-" + string(target.UID)
	containerOrchestrator.FailNextExecContainer(command, errors.New("execution launch denied"))
	resource := &apiv2.LogicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "execution", Namespace: target.Namespace},
		Spec: apiv2.LogicalContainerExecSpec{ContainerRef: target.Name, Execution: apiv2.ContainerExecConfig{Command: command}}}
	require.NoError(t, client.Create(ctx, resource))
	failed := waitObjectAssumesState(t, ctx, resource.NamespacedName(), func(current *apiv2.LogicalContainerExec) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerExecPhaseFailed &&
			current.Status.RuntimeLogs != nil && current.Status.RuntimeLogs.Complete, nil
	})
	requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerExecReasonFailedToStart)
	require.True(t, failed.Status.RuntimeLogs.Complete)
	require.Nil(t, failed.Status.ExitCode)
	for _, source := range []string{"system", "stdout"} {
		options := apiv2.ResourceLogOptions{Source: source, Follow: source == "stdout"}
		output, outputErr := readV2ContainerLog(ctx, resource, options)
		require.NoError(t, outputErr)
		if source == "system" {
			require.Contains(t, output, "execution launch denied")
		} else {
			require.Empty(t, output)
		}
	}
	physicalName := types.NamespacedName{Namespace: resource.Namespace, Name: failed.Status.PhysicalExecRef}
	physical := waitObjectAssumesState(t, ctx, physicalName, func(current *apiv2.PhysicalContainerExec) (bool, error) {
		return current.Status.Phase == apiv2.ContainerExecPhaseFailed && current.Status.LogsComplete, nil
	})
	expectedPhysicalStatus := physical.DeepCopy().Status
	expectedLogicalStatus := failed.DeepCopy().Status
	require.NoError(t, client.Patch(ctx, physical,
		ctrl_client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"exec-test":"terminal-update"}}}`))))
	require.NoError(t, client.Get(ctx, physicalName, physical))
	require.Equal(t, expectedPhysicalStatus, physical.Status)
	require.NoError(t, client.Get(ctx, failed.NamespacedName(), failed))
	require.Equal(t, expectedLogicalStatus, failed.Status)
	require.NoError(t, client.Delete(ctx, failed))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, failed)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, physical)
	require.Equal(t, 1, containerOrchestrator.ExecContainerCallCount(command))
}

// Verifies that deleting a running or in-flight LogicalContainerExec cancels its attached
// execution and removes the child before completing deletion, without stopping the container.
func TestV2ContainerExecDeletionSettlesAttachedExecution(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		name := "v2-exec-delete-running"
		if blocked {
			name = "v2-exec-delete-launch"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			target := createV2ExecTarget(t, ctx, client, name)
			command := name + "-command"
			if blocked {
				release := containerOrchestrator.BlockExecContainer(command)
				defer release()
			}
			resource := &apiv2.LogicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "execution", Namespace: target.Namespace},
				Spec: apiv2.LogicalContainerExecSpec{ContainerRef: target.Name, Execution: apiv2.ContainerExecConfig{Command: command}}}
			require.NoError(t, client.Create(ctx, resource))
			if blocked {
				waitErr := wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(context.Context) (bool, error) {
					return containerOrchestrator.ExecContainerCallCount(command) == 1, nil
				})
				require.NoError(t, waitErr)
			} else {
				waitV2LogicalExecPhase(t, ctx, resource, apiv2.LogicalContainerExecPhaseRunning)
			}
			require.NoError(t, client.Delete(ctx, resource))
			ctrl_testutil.WaitObjectDeleted[apiv2.LogicalContainerExec](t, ctx, client, resource)
			var executions apiv2.PhysicalContainerExecList
			require.NoError(t, client.List(ctx, &executions, ctrl_client.InNamespace(target.Namespace)))
			require.Empty(t, executions.Items)
			waitPhysicalContainerPhase(t, ctx, types.NamespacedName{Namespace: target.Namespace, Name: target.Status.PhysicalContainerRef}, apiv2.PhysicalContainerPhaseRunning)
			require.Equal(t, 1, containerOrchestrator.ExecContainerCallCount(command))
		})
	}
}

// Verifies that namespace cleanup settles active logical and directly created physical
// executions before their container dependencies disappear.
func TestV2ContainerExecNamespaceCleanup(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	target := createV2ExecTarget(t, ctx, client, "v2-exec-namespace")
	logical := &apiv2.LogicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "logical", Namespace: target.Namespace},
		Spec: apiv2.LogicalContainerExecSpec{ContainerRef: target.Name, Execution: apiv2.ContainerExecConfig{Command: "v2-exec-namespace-logical"}}}
	physical := &apiv2.PhysicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "physical", Namespace: target.Namespace},
		Spec: apiv2.PhysicalContainerExecSpec{ContainerRef: target.Status.PhysicalContainerRef, Execution: apiv2.ContainerExecConfig{Command: "v2-exec-namespace-physical"}}}
	require.NoError(t, client.Create(ctx, logical))
	require.NoError(t, client.Create(ctx, physical))
	waitV2LogicalExecPhase(t, ctx, logical, apiv2.LogicalContainerExecPhaseRunning)
	waitObjectAssumesState(t, ctx, physical.NamespacedName(), func(current *apiv2.PhysicalContainerExec) (bool, error) {
		return current.Status.Phase == apiv2.ContainerExecPhaseRunning, nil
	})
	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: target.Namespace}}
	require.NoError(t, client.Delete(ctx, namespace))
	ctrl_testutil.WaitObjectDeleted[apiv2.Namespace](t, ctx, client, namespace)
	ctrl_testutil.WaitObjectDeleted[apiv2.LogicalContainerExec](t, ctx, client, logical)
	ctrl_testutil.WaitObjectDeleted[apiv2.PhysicalContainerExec](t, ctx, client, physical)
}

// Verifies that logical and physical executions reject an exited target without launch.
func TestV2ContainerExecRejectsExitedTargets(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	apiClient := client
	target := createV2ExecTarget(t, ctx, apiClient, "v2-exec-unavailable-exited")
	require.NoError(t, retryOnConflictEx(ctx, apiClient, target.NamespacedName(), func(updateCtx context.Context, current *apiv2.LogicalContainer) error {
		current.Spec.Stop = true
		return apiClient.Update(updateCtx, current)
	}))
	waitObjectAssumesStateEx(t, ctx, apiClient, target.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseExited, nil
	})
	logical := &apiv2.LogicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "logical", Namespace: target.Namespace},
		Spec: apiv2.LogicalContainerExecSpec{ContainerRef: target.Name, Execution: apiv2.ContainerExecConfig{Command: "v2-exec-unavailable-logical"}}}
	physical := &apiv2.PhysicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "physical", Namespace: target.Namespace},
		Spec: apiv2.PhysicalContainerExecSpec{ContainerRef: target.Status.PhysicalContainerRef, Execution: apiv2.ContainerExecConfig{Command: "v2-exec-unavailable-physical"}}}
	require.NoError(t, apiClient.Create(ctx, logical))
	require.NoError(t, apiClient.Create(ctx, physical))
	failed := waitObjectAssumesStateEx(t, ctx, apiClient, logical.NamespacedName(), func(current *apiv2.LogicalContainerExec) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerExecPhaseFailed, nil
	})
	requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerExecReasonFailedToStart)
	require.False(t, failed.Status.FinishedAt.IsZero())
	failedPhysical := waitObjectAssumesStateEx(t, ctx, apiClient, physical.NamespacedName(), func(current *apiv2.PhysicalContainerExec) (bool, error) {
		return current.Status.Phase == apiv2.ContainerExecPhaseFailed, nil
	})
	requireReadyCondition(t, failedPhysical.Status.Conditions, metav1.ConditionFalse, apiv2.ContainerExecReasonContainerUnavailable)
	require.Zero(t, containerOrchestrator.ExecContainerCallCount(logical.Spec.Execution.Command))
	require.Zero(t, containerOrchestrator.ExecContainerCallCount(physical.Spec.Execution.Command))
	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: target.Namespace}}
	require.NoError(t, apiClient.Delete(ctx, namespace))
	ctrl_testutil.WaitObjectDeleted(t, ctx, apiClient, namespace)
}

// Verifies that container exit completes an active attached execution and closes its output
// without attempting to restart either the execution or its container.
func TestV2ContainerExecCompletesWhenContainerExits(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	target := createV2ExecTarget(t, ctx, client, "v2-exec-container-exit")
	resource := &apiv2.LogicalContainerExec{ObjectMeta: metav1.ObjectMeta{Name: "execution", Namespace: target.Namespace},
		Spec: apiv2.LogicalContainerExecSpec{ContainerRef: target.Name, Execution: apiv2.ContainerExecConfig{Command: "v2-exec-container-exit-command"}}}
	require.NoError(t, client.Create(ctx, resource))
	waitV2LogicalExecPhase(t, ctx, resource, apiv2.LogicalContainerExecPhaseRunning)
	require.NoError(t, retryOnConflict(ctx, target.NamespacedName(), func(updateCtx context.Context, current *apiv2.LogicalContainer) error {
		current.Spec.Stop = true
		return client.Update(updateCtx, current)
	}))
	exited := waitV2LogicalExecPhase(t, ctx, resource, apiv2.LogicalContainerExecPhaseExited)
	require.True(t, exited.Status.RuntimeLogs.Complete)
	require.Equal(t, 1, containerOrchestrator.ExecContainerCallCount(resource.Spec.Execution.Command))
}

func createV2ExecNamespace(t *testing.T, ctx context.Context, apiClient ctrl_client.Client, namespace string) *apiv2.Namespace {
	t.Helper()
	namespaceResource := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	require.NoError(t, apiClient.Create(ctx, namespaceResource))
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
		defer cleanupCancel()
		require.NoError(t, ctrl_client.IgnoreNotFound(apiClient.Delete(cleanupCtx, namespaceResource)))
		ctrl_testutil.WaitObjectDeleted[apiv2.Namespace](t, cleanupCtx, apiClient, namespaceResource)
	})
	return waitObjectAssumesStateEx(t, ctx, apiClient, namespaceResource.NamespacedName(), func(current *apiv2.Namespace) (bool, error) {
		return current.Status.Phase == apiv2.NamespacePhaseActive, nil
	})
}

func createV2ExecTarget(t *testing.T, ctx context.Context, apiClient ctrl_client.Client, namespace string) *apiv2.LogicalContainer {
	t.Helper()
	createV2ExecNamespace(t, ctx, apiClient, namespace)
	target := &apiv2.LogicalContainer{ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: namespace},
		Spec: apiv2.LogicalContainerSpec{Container: &apiv2.LogicalContainerConfig{
			Image: &apiv2.PhysicalContainerImageConfig{Image: namespace + "-image"},
		}}}
	require.NoError(t, apiClient.Create(ctx, target))
	return waitObjectAssumesStateEx(t, ctx, apiClient, target.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
	})
}

func waitV2LogicalExecPhase(t *testing.T, ctx context.Context, resource *apiv2.LogicalContainerExec, phase apiv2.LogicalContainerExecPhase) *apiv2.LogicalContainerExec {
	t.Helper()
	return waitObjectAssumesState(t, ctx, resource.NamespacedName(), func(current *apiv2.LogicalContainerExec) (bool, error) {
		return current.Status.Phase == phase, nil
	})
}
