/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	internal_testutil "github.com/microsoft/dcp/internal/testutil"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that ProjectContainer keeps an Unknown PhysicalContainer observation in Pending/Preparing before the container
// was prepared, reports Unknown or Pending observations after the container started as LookupFailed, and reports a later
// runtime container loss as PreparationFailed or Missing accordingly.
func TestV2ProjectContainerContextLossReasons(t *testing.T) {
	t.Parallel()
	// The runtime reports a status the PhysicalContainer controller does not recognize, which it reports as Unknown.
	const unrecognizedStatus containers.ContainerStatus = "unrecognized"
	for _, scenario := range []string{"preparing", "prepared", "unknown"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			t.Cleanup(cancel)
			namespace := createV2ExecNamespace(t, ctx, client, "v2-project-context-loss-"+scenario)
			imageName := namespace.Name + "-image"
			releasePull := containerOrchestrator.BlockPullImage(imageName)
			t.Cleanup(releasePull)
			resource := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
				Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Container: apiv2.ProjectContainerTemplate{
					LogicalContainerConfig: apiv2.LogicalContainerConfig{Image: &apiv2.PhysicalContainerImageConfig{Image: imageName}},
				}, DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}}
			require.NoError(t, client.Create(ctx, resource))
			expectedReason := apiv2.ProjectReasonMissing
			var observed *apiv2.ProjectContainer
			if scenario == "preparing" {
				expectedReason = apiv2.ProjectReasonPreparationFailed
				// The held image pull ensures the container is created only after its initial status is arranged.
				containerOrchestrator.SetNextCreatedContainerStatus("project-"+string(resource.UID), unrecognizedStatus)
				releasePull()
				observed = waitObjectAssumesStateEx(t, ctx, client, resource.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
					return current.Status.ContainerID != "" && len(current.Status.Conditions) != 0 &&
						strings.Contains(current.Status.Conditions[0].Message, string(apiv2.PhysicalContainerReasonRuntimeContainerStatusUnknown)), nil
				})
				require.Equal(t, apiv2.ProjectPhasePending, observed.Status.Phase)
				requireReadyCondition(t, observed.Status.Conditions, metav1.ConditionFalse, apiv2.ProjectReasonPreparing)
			} else {
				releasePull()
				// A started container makes later Pending observations a regression rather than a container awaiting its first session.
				observed = startProjectContainerAdapter(t, ctx, client, containerOrchestrator, waitProjectPhase(t, ctx, client, resource, apiv2.ProjectPhaseReady))
				if scenario == "unknown" {
					require.NoError(t, containerOrchestrator.SimulateContainerStatus(ctx, observed.Status.ContainerID, unrecognizedStatus))
					unknown := waitObjectAssumesStateEx(t, ctx, client, resource.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
						return current.Status.Phase == apiv2.ProjectPhaseUnknown && len(current.Status.Conditions) != 0 &&
							strings.Contains(current.Status.Conditions[0].Message, string(apiv2.PhysicalContainerReasonRuntimeContainerStatusUnknown)), nil
					})
					requireReadyCondition(t, unknown.Status.Conditions, metav1.ConditionFalse, apiv2.ProjectReasonLookupFailed)
					require.NoError(t, containerOrchestrator.SimulateContainerStatus(ctx, observed.Status.ContainerID, containers.ContainerStatusRemoving))
					pending := waitObjectAssumesStateEx(t, ctx, client, resource.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
						return current.Status.Phase == apiv2.ProjectPhaseUnknown && len(current.Status.Conditions) != 0 &&
							strings.Contains(current.Status.Conditions[0].Message, string(apiv2.PhysicalContainerReasonRuntimeContainerRemoving)), nil
					})
					requireReadyCondition(t, pending.Status.Conditions, metav1.ConditionFalse, apiv2.ProjectReasonLookupFailed)
				}
			}
			removeProjectRuntimeContainer(t, ctx, containerOrchestrator, observed.Status.ContainerID)
			failed := waitProjectPhase(t, ctx, client, resource, apiv2.ProjectPhaseFailed)
			requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, expectedReason)
			require.Contains(t, failed.Status.Conditions[0].Message, "PhysicalContainer reports")
			require.NoError(t, client.Delete(ctx, resource))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, resource)
		})
	}
}

func waitProjectPhysicalDeleted(t *testing.T, ctx context.Context, apiClient ctrl_client.Client, physicalResource ctrl_client.Object) {
	t.Helper()
	switch physical := physicalResource.(type) {
	case *apiv2.PhysicalProcess:
		ctrl_testutil.WaitObjectDeleted(t, ctx, apiClient, physical)
	case *apiv2.PhysicalContainer:
		ctrl_testutil.WaitObjectDeleted(t, ctx, apiClient, physical)
	case *apiv2.PhysicalContainerImage:
		ctrl_testutil.WaitObjectDeleted(t, ctx, apiClient, physical)
	default:
		t.Fatalf("unsupported Project physical resource %T", physicalResource)
	}
}

// Verifies that ProjectContainer evaluates a later network failure despite an earlier missing reference,
// and delegates readiness after a logical network publishes its physical resource reference.
func TestV2ProjectContainerChecksAllNetworkReferences(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"failed", "published"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			t.Cleanup(cancel)
			// The logical network controller is excluded so the test can publish logical network status itself.
			server, _, startupErr := StartTestEnvironment(t, ctx, projectTestControllers, t.Name(), t.TempDir())
			require.NoError(t, startupErr)
			namespace := createV2ExecNamespace(t, ctx, server.Client, "v2-project-network-scan-"+scenario)
			later := &apiv2.LogicalContainerNetwork{ObjectMeta: metav1.ObjectMeta{Name: "later", Namespace: namespace.Name},
				Spec: apiv2.LogicalContainerNetworkSpec{Network: &apiv2.LogicalContainerNetworkConfig{}}}
			require.NoError(t, server.Client.Create(ctx, later))
			later.Status.Phase = apiv2.LogicalContainerNetworkPhaseFailed
			later.Status.Conditions = []metav1.Condition{{Type: string(apiv2.ConditionReady), Status: metav1.ConditionFalse,
				ObservedGeneration: later.Generation, LastTransitionTime: metav1.Now(), Reason: "NetworkDenied", Message: "later failed"}}
			networks := []apiv2.LogicalContainerNetworkConnectionConfig{{NetworkRef: "missing"}, {NetworkRef: later.Name}}
			if scenario == "published" {
				later.Status.Phase = apiv2.LogicalContainerNetworkPhasePending
				later.Status.PhysicalNetworkRef = "published-physical"
				later.Status.Conditions = nil
				networks = networks[1:]
			}
			require.NoError(t, server.Client.Status().Update(ctx, later))
			resource := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
				Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Container: apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{ImageRef: "external-image", Networks: networks}}, DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}}
			require.NoError(t, server.Client.Create(ctx, resource))
			switch scenario {
			case "failed":
				failed := waitProjectPhase(t, ctx, server.Client, resource, apiv2.ProjectPhaseFailed)
				requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, apiv2.ProjectReasonPreparationFailed)
				require.Contains(t, failed.Status.Conditions[0].Message, "later failed")
			case "published":
				pending := waitObjectAssumesStateEx(t, ctx, server.Client, resource.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
					return current.Status.PhysicalContainerRef != "", nil
				})
				physical := &apiv2.PhysicalContainer{}
				require.NoError(t, server.Client.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: pending.Status.PhysicalContainerRef}, physical))
				require.Equal(t, "published-physical", physical.Spec.Container.Networks[0].NetworkRef)
			}
			require.NoError(t, server.Client.Delete(ctx, resource))
			ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, resource)
		})
	}
}

// Verifies that a later stop request does not replace a direct Project's terminal failure diagnosis, caused by an
// application launch failure or a removed runtime container, while deletion still cleans up the owned execution.
func TestV2ProjectDirectFailureRemainsTerminalAfterStop(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	namespace := createV2ExecNamespace(t, ctx, client, "v2-project-direct-failed-stop")
	command := namespace.Name + "-command"
	testProcessExecutor.InstallAutoExecution(internal_testutil.AutoExecution{
		Condition: internal_testutil.ProcessSearchCriteria{Command: []string{command}},
		StartupError: func(*internal_testutil.ProcessExecution) error {
			return fmt.Errorf("simulated launch failure for %s", command)
		},
	})
	t.Cleanup(func() { testProcessExecutor.RemoveAutoExecution(internal_testutil.ProcessSearchCriteria{Command: []string{command}}) })
	processProject := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "process", Namespace: namespace.Name},
		Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir(), LaunchMode: apiv2.ProjectLaunchModeDirect},
			Process: apiv2.ProjectProcessTemplate{LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: command}}, DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}
	containerProject := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir(), LaunchMode: apiv2.ProjectLaunchModeDirect},
			Container: apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{
				Image: &apiv2.PhysicalContainerImageConfig{Image: namespace.Name + "-image"}, Entrypoint: "application",
			}}, DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}}
	require.NoError(t, client.Create(ctx, processProject))
	require.NoError(t, client.Create(ctx, containerProject))
	containerRunning := waitProjectPhase(t, ctx, client, containerProject, apiv2.ProjectPhaseActive)
	removeProjectRuntimeContainer(t, ctx, containerOrchestrator, containerRunning.Status.ContainerID)
	processFailed := waitProjectPhase(t, ctx, client, processProject, apiv2.ProjectPhaseFailed)
	containerFailed := waitProjectPhase(t, ctx, client, containerProject, apiv2.ProjectPhaseFailed)
	requireReadyCondition(t, processFailed.Status.Conditions, metav1.ConditionFalse, apiv2.ProjectReasonPreparationFailed)
	requireReadyCondition(t, containerFailed.Status.Conditions, metav1.ConditionFalse, apiv2.ProjectReasonMissing)
	require.NoError(t, client.Patch(ctx, processProject, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	require.NoError(t, client.Patch(ctx, containerProject, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	// The Ready condition observes the stopped generation once the Project has reconciled the stop request.
	stoppedProcess := waitObjectAssumesStateEx(t, ctx, client, processProject.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
		return len(current.Status.Conditions) != 0 && current.Status.Conditions[0].ObservedGeneration == current.Generation, nil
	})
	stoppedContainer := waitObjectAssumesStateEx(t, ctx, client, containerProject.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
		return len(current.Status.Conditions) != 0 && current.Status.Conditions[0].ObservedGeneration == current.Generation, nil
	})
	require.Equal(t, apiv2.ProjectPhaseFailed, stoppedProcess.Status.Phase)
	require.Equal(t, processFailed.Status.Conditions[0].Reason, stoppedProcess.Status.Conditions[0].Reason)
	require.Equal(t, processFailed.Status.Conditions[0].Message, stoppedProcess.Status.Conditions[0].Message)
	require.Equal(t, apiv2.ProjectPhaseFailed, stoppedContainer.Status.Phase)
	require.Equal(t, containerFailed.Status.Conditions[0].Reason, stoppedContainer.Status.Conditions[0].Reason)
	require.Equal(t, containerFailed.Status.Conditions[0].Message, stoppedContainer.Status.Conditions[0].Message)
	physicalContainer := &apiv2.PhysicalContainer{ObjectMeta: metav1.ObjectMeta{Name: containerRunning.Status.PhysicalContainerRef, Namespace: namespace.Name}}
	require.NoError(t, client.Delete(ctx, processProject))
	require.NoError(t, client.Delete(ctx, containerProject))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, processProject)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, containerProject)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, physicalContainer)
}
