/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/controllers"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/testutil/containertest"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that logical deletion completes from dependency and ownership-conflict waits, and from creation or
// replacement attempts that fail after deletion is requested, without new runtime work, partially created
// containers, or a retained startup lease.
func TestV2LogicalContainerDeletesWhileWaitingForDependenciesOrRetries(t *testing.T) {
	t.Parallel()
	for _, dependency := range []string{"image", "volume", "create", "partial-create", "replacement", "tracked"} {
		t.Run(dependency, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			namespace := createActiveV2Namespace(t, ctx, containertest.UniqueName(t, "v2-logical-delete-missing-"+dependency))
			config := &apiv2.LogicalContainerConfig{ImageRef: "missing"}
			reason := apiv2.PhysicalContainerReasonDependenciesNotReady
			runtimeName := namespace.Name + "-runtime"
			existingID := ""
			var releaseFailingAttempt func()
			if dependency != "image" {
				image := createReadyV2PhysicalContainerImage(t, ctx, namespace.Name, "ready-image", namespace.Name+"-image")
				config.ImageRef = image.Name
			}
			switch dependency {
			case "volume":
				config.VolumeMounts = []apiv2.VolumeMount{{Type: apiv2.NamedVolumeMount, VolumeRef: "missing", Target: "/data"}}
			case "create":
				releaseFailingAttempt = containerOrchestrator.BlockAndFailNextCreateContainer(runtimeName, containers.ErrRuntimeNotHealthy)
			case "partial-create":
				releaseFailingAttempt = containerOrchestrator.BlockCreateContainer(runtimeName)
				containerOrchestrator.ScheduleContainerCreationWithPostCreateFailure(runtimeName, containers.ErrRuntimeNotHealthy)
			case "replacement", "tracked":
				key := "previous"
				if dependency == "tracked" {
					key = "desired"
				}
				var runErr error
				existingID, runErr = containerOrchestrator.RunContainer(ctx, containers.RunContainerOptions{
					CreateContainerOptions: containers.CreateContainerOptions{
						Name: runtimeName, Image: namespace.Name + "-image",
						Labels: map[string]string{
							"com.microsoft.developer.usvc-dev.lifecycle-key": key,
							"com.microsoft.developer.usvc-dev.build":         "test",
						},
					},
				})
				require.NoError(t, runErr)
				removeRuntimeContainerOnCleanup(t, existingID)
				if dependency == "replacement" {
					releaseFailingAttempt = containerOrchestrator.BlockAndFailNextRemoveContainer(runtimeName, containers.ErrRuntimeNotHealthy)
				} else {
					owner := &apiv2.PhysicalContainer{
						ObjectMeta: metav1.ObjectMeta{Name: "runtime-owner", Namespace: namespace.Name},
						Spec:       apiv2.PhysicalContainerSpec{ContainerID: existingID},
					}
					require.NoError(t, client.Create(ctx, owner))
					waitPhysicalContainerPhase(t, ctx, owner.NamespacedName(), apiv2.PhysicalContainerPhaseRunning)
					reason = apiv2.PhysicalContainerReasonRuntimeContainerAlreadyTracked
				}
			}
			if releaseFailingAttempt != nil {
				t.Cleanup(releaseFailingAttempt)
			}
			logical := &apiv2.LogicalContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "logical", Namespace: namespace.Name},
				Spec: apiv2.LogicalContainerSpec{
					Mode: apiv2.LogicalContainerModePersistent, ContainerName: runtimeName,
					LifecycleKey: "desired", Container: config,
				},
			}
			require.NoError(t, client.Create(ctx, logical))
			name := types.NamespacedName{Namespace: namespace.Name, Name: "logical-" + string(logical.UID)}
			var physical *apiv2.PhysicalContainer
			switch dependency {
			case "create", "partial-create":
				waitCreateContainerCallCount(t, ctx, runtimeName, 1)
			case "replacement":
				waitRemoveContainerCallCount(t, ctx, runtimeName, 1)
			default:
				physical = waitObjectAssumesState(t, ctx, name, func(current *apiv2.PhysicalContainer) (bool, error) {
					ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
					return ready != nil && ready.Reason == string(reason), nil
				})
			}
			createCount := containerOrchestrator.CreateContainerCallCount(runtimeName)
			require.NoError(t, client.Delete(ctx, logical))
			if releaseFailingAttempt != nil {
				// Fail the held attempt only after deletion is requested, so the retry it schedules is never due first.
				physical = waitObjectAssumesState(t, ctx, name, func(current *apiv2.PhysicalContainer) (bool, error) {
					return !current.DeletionTimestamp.IsZero(), nil
				})
				releaseFailingAttempt()
			}
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, logical)
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, physical)
			require.Equal(t, createCount, containerOrchestrator.CreateContainerCallCount(runtimeName))
			if existingID != "" {
				_, inspectErr := containerOrchestrator.InspectContainers(ctx, containers.InspectContainersOptions{Containers: []string{existingID}})
				require.NoError(t, inspectErr)
			}
			if dependency == "partial-create" {
				waitContainerMissing(t, ctx, runtimeName)
			}
			waitResourceLeaseReleased(t, ctx, logical)
		})
	}
}

// Verifies that deleting an unstarted container cancels its owned image acquisition
// instead of waiting for the pull to complete or creating a runtime container.
func TestV2LogicalContainerDeletionCancelsPendingOwnedImage(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, containertest.UniqueName(t, "v2-logical-delete-pulling"))
	source := namespace.Name + "-image"
	releasePull := containerOrchestrator.BlockPullImage(source)
	defer releasePull()
	logical := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "logical", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerSpec{
			ContainerName: namespace.Name + "-runtime",
			Container:     &apiv2.LogicalContainerConfig{Image: &apiv2.PhysicalContainerImageConfig{Image: source}},
		},
	}
	require.NoError(t, client.Create(ctx, logical))
	waitPullImageCallCount(t, ctx, source, 1)
	name := types.NamespacedName{Namespace: namespace.Name, Name: "logical-" + string(logical.UID)}
	physical := waitObjectAssumesState(t, ctx, name, func(current *apiv2.PhysicalContainer) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return ready != nil && ready.Reason == string(apiv2.PhysicalContainerReasonDependenciesNotReady), nil
	})
	require.NoError(t, client.Delete(ctx, logical))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, logical)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, physical)
	image := &apiv2.PhysicalContainerImage{ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace}}
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, image)
	require.Zero(t, containerOrchestrator.CreateContainerCallCount(logical.Spec.ContainerName))
}

// Verifies that logical deletion immediately marks an in-flight physical resource for deletion,
// then removes the confirmed runtime container without continuing startup.
func TestV2LogicalContainerDeletionWaitsForInFlightCreation(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, containertest.UniqueName(t, "v2-logical-delete-creating"))
	runtimeName := namespace.Name + "-runtime"
	releaseCreate := containerOrchestrator.BlockCreateContainer(runtimeName)
	defer releaseCreate()
	logical := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "logical", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerSpec{
			ContainerName: runtimeName,
			Container:     &apiv2.LogicalContainerConfig{Image: &apiv2.PhysicalContainerImageConfig{Image: namespace.Name + "-image"}},
		},
	}
	require.NoError(t, client.Create(ctx, logical))
	waitCreateContainerCallCount(t, ctx, runtimeName, 1)
	require.NoError(t, client.Delete(ctx, logical))
	waitObjectAssumesState(t, ctx, logical.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return !current.DeletionTimestamp.IsZero(), nil
	})
	name := types.NamespacedName{Namespace: namespace.Name, Name: "logical-" + string(logical.UID)}
	physical := waitObjectAssumesState(t, ctx, name, func(current *apiv2.PhysicalContainer) (bool, error) {
		return !current.DeletionTimestamp.IsZero(), nil
	})
	require.Contains(t, physical.Finalizers, controllers.LogicalPhysicalHoldFinalizer)
	require.False(t, physical.Spec.Stop)
	releaseCreate()
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, logical)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, physical)
	_, inspectErr := containerOrchestrator.InspectContainers(ctx, containers.InspectContainersOptions{Containers: []string{runtimeName}})
	require.ErrorIs(t, inspectErr, containers.ErrNotFound)
	require.Equal(t, 1, containerOrchestrator.CreateContainerCallCount(runtimeName))
}
