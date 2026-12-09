/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/testutil/containertest"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that PhysicalContainerImage recovers from a transient source inspection failure and pulls the image only once.
func TestV2ImageInspectionRecoversBeforeAcquisition(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, containertest.UniqueName(t, "v2-inspect-before-transient"))
	source := namespace.Name + "-image"
	require.NoError(t, containerOrchestrator.BuildImage(ctx, containers.BuildImageOptions{
		ContainerBuildContext: &containers.ContainerBuildContext{Context: t.TempDir(), Tags: []string{source}},
	}))
	restoreInspection := containerOrchestrator.FailInspectImage(source, errors.New("source inspection temporarily unavailable"))
	defer restoreInspection()
	releasePull := containerOrchestrator.BlockPullImage(source)
	defer releasePull()
	image := &apiv2.PhysicalContainerImage{
		ObjectMeta: metav1.ObjectMeta{Name: "image", Namespace: namespace.Name},
		Spec: apiv2.PhysicalContainerImageSpec{Image: &apiv2.PhysicalContainerImageConfig{
			Image: source, PullPolicy: apiv2.PullPolicyMissing,
		}},
	}
	require.NoError(t, client.Create(ctx, image))
	waitObjectAssumesState(t, ctx, image.NamespacedName(), func(current *apiv2.PhysicalContainerImage) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Status.Phase == apiv2.PhysicalContainerImagePhasePending && ready != nil &&
			ready.Reason == string(apiv2.PhysicalContainerImageReasonPulling), nil
	})
	require.Zero(t, containerOrchestrator.PullImageCallCount(source))

	// The source disappears during the inspection outage, so recovery must acquire it rather than reuse it.
	_, removeErr := containerOrchestrator.RemoveImages(ctx, containers.RemoveImagesOptions{Images: []string{source}})
	require.NoError(t, removeErr)
	restoreInspection()
	waitPullImageCallCount(t, ctx, source, 1)
	releasePull()
	readyImage := waitPhysicalContainerImagePhase(t, ctx, image.NamespacedName(), apiv2.PhysicalContainerImagePhaseReady)
	require.NotEmpty(t, readyImage.Status.ImageID)
	require.Equal(t, 1, containerOrchestrator.PullImageCallCount(source))
}

// Verifies that PhysicalContainerImage reports persistent source inspection failure without pulling an image.
func TestV2ImageInspectionFailsBeforeAcquisition(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, containertest.UniqueName(t, "v2-inspect-before-persistent"))
	source := namespace.Name + "-image"
	require.NoError(t, containerOrchestrator.BuildImage(ctx, containers.BuildImageOptions{
		ContainerBuildContext: &containers.ContainerBuildContext{Context: t.TempDir(), Tags: []string{source}},
	}))
	restoreInspection := containerOrchestrator.FailInspectImage(source, errors.New("source inspection unavailable"))
	defer restoreInspection()
	image := &apiv2.PhysicalContainerImage{
		ObjectMeta: metav1.ObjectMeta{Name: "image", Namespace: namespace.Name},
		Spec: apiv2.PhysicalContainerImageSpec{Image: &apiv2.PhysicalContainerImageConfig{
			Image: source, PullPolicy: apiv2.PullPolicyMissing,
		}},
	}
	require.NoError(t, client.Create(ctx, image))
	failed := waitPhysicalContainerImagePhase(t, ctx, image.NamespacedName(), apiv2.PhysicalContainerImagePhaseFailed)
	requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse,
		apiv2.PhysicalContainerImageReasonRuntimeImageInspectFailed)
	require.Empty(t, failed.Status.ImageID)
	require.Zero(t, containerOrchestrator.PullImageCallCount(source))
}

// Verifies that PhysicalContainerImage preserves completed acquisition across transient identity inspection failures,
// reports persistent failures, and never repeats a completed pull or build.
func TestV2ImageInspectionPreservesAcquiredIdentity(t *testing.T) {
	t.Parallel()
	for _, acquisition := range []string{"pull", "build", "existing"} {
		for _, failure := range []string{"transient", "persistent"} {
			t.Run(acquisition+"/"+failure, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
				defer cancel()

				namespace := createActiveV2Namespace(t, ctx, containertest.UniqueName(t, "v2-inspect-acquired-"+acquisition+"-"+failure))
				source := namespace.Name + "-image"
				config := &apiv2.PhysicalContainerImageConfig{Image: source, PullPolicy: apiv2.PullPolicyAlways}
				image := &apiv2.PhysicalContainerImage{
					ObjectMeta: metav1.ObjectMeta{Name: "image", Namespace: namespace.Name},
					Spec:       apiv2.PhysicalContainerImageSpec{Image: config},
				}
				expectedID := ""
				releaseAcquisition := func() {}
				switch acquisition {
				case "pull":
					releaseAcquisition = containerOrchestrator.BlockPullImage(source)
				case "build":
					config.Build = &apiv2.ContainerBuildContext{Context: t.TempDir()}
					config.BuildPolicy = apiv2.BuildPolicyAlways
					releaseAcquisition = containerOrchestrator.BlockBuildImage(source)
				case "existing":
					expectedID = pullTestImageID(t, ctx, containerOrchestrator, source)
					image.Spec = apiv2.PhysicalContainerImageSpec{ImageID: expectedID}
				}
				defer releaseAcquisition()
				if acquisition != "existing" {
					require.NoError(t, client.Create(ctx, image))
					if acquisition == "pull" {
						waitPullImageCallCount(t, ctx, source, 1)
					} else {
						waitBuildImageCallCount(t, ctx, source, 1)
					}
				}

				inspectionFailure := errors.New("acquired identity inspection unavailable")
				if failure == "transient" {
					inspectionFailure = containers.ErrRuntimeNotHealthy
				}
				restoreInspection := containerOrchestrator.FailInspectImage(source, inspectionFailure)
				defer restoreInspection()
				if acquisition == "existing" {
					require.NoError(t, client.Create(ctx, image))
				}
				releaseAcquisition()

				if failure == "transient" {
					waitObjectAssumesState(t, ctx, image.NamespacedName(), func(current *apiv2.PhysicalContainerImage) (bool, error) {
						ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
						return current.Status.Phase == apiv2.PhysicalContainerImagePhasePending && ready != nil &&
							ready.Reason == string(apiv2.PhysicalResourceReasonContainerRuntimeUnhealthy), nil
					})
					restoreInspection()
					if expectedID == "" {
						inspected, inspectErr := containerOrchestrator.InspectImages(ctx, containers.InspectImagesOptions{Images: []string{source}})
						require.NoError(t, inspectErr)
						require.Len(t, inspected, 1)
						expectedID = inspected[0].Id
					}
					readyImage := waitPhysicalContainerImagePhase(t, ctx, image.NamespacedName(), apiv2.PhysicalContainerImagePhaseReady)
					require.Equal(t, expectedID, readyImage.Status.ImageID)
				} else {
					failed := waitPhysicalContainerImagePhase(t, ctx, image.NamespacedName(), apiv2.PhysicalContainerImagePhaseFailed)
					requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse,
						apiv2.PhysicalContainerImageReasonRuntimeImageInspectFailed)
				}
				if acquisition == "build" {
					require.Zero(t, containerOrchestrator.PullImageCallCount(source))
					require.Equal(t, 1, containerOrchestrator.BuildImageCallCount(source))
				} else {
					require.Equal(t, 1, containerOrchestrator.PullImageCallCount(source))
					require.Zero(t, containerOrchestrator.BuildImageCallCount(source))
				}
			})
		}
	}
}

// Verifies that PhysicalContainerImage remains usable during ordinary inspection failures,
// preserves its verified identity during runtime-unhealthy observation, and recovers without reacquisition.
func TestV2ImageInspectionPreservesVerifiedIdentity(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, containertest.UniqueName(t, "v2-inspect-verified"))
	source := namespace.Name + "-image"
	initial := createReadyV2PhysicalContainerImage(t, ctx, namespace.Name, "image", source)
	restoreInspection := containerOrchestrator.FailInspectImage(source, errors.New("verified image inspection unavailable"))
	defer restoreInspection()
	require.NoError(t, retryOnConflictEx(ctx, client, initial.NamespacedName(), func(updateCtx context.Context, current *apiv2.PhysicalContainerImage) error {
		current.Annotations = map[string]string{imageReconcileAnnotation: "inspection-failure"}
		return client.Update(updateCtx, current)
	}))
	container := &apiv2.PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "consumer", Namespace: namespace.Name},
		Spec: apiv2.PhysicalContainerSpec{Container: &apiv2.PhysicalContainerConfig{
			ImageRef: initial.Name, ContainerName: namespace.Name + "-consumer",
		}},
	}
	require.NoError(t, client.Create(ctx, container))
	running := waitPhysicalContainerPhase(t, ctx, container.NamespacedName(), apiv2.PhysicalContainerPhaseRunning)
	removeRuntimeContainerOnCleanup(t, running.Status.ContainerID)
	stillReady := waitPhysicalContainerImagePhase(t, ctx, initial.NamespacedName(), apiv2.PhysicalContainerImagePhaseReady)
	require.Equal(t, initial.Status.ImageID, stillReady.Status.ImageID)
	require.Equal(t, initial.Status.Digest, stillReady.Status.Digest)
	require.Equal(t, initial.Status.Tags, stillReady.Status.Tags)
	restoreInspection()

	restoreRuntimeInspection := containerOrchestrator.FailInspectImage(source, containers.ErrRuntimeNotHealthy)
	defer restoreRuntimeInspection()
	require.NoError(t, retryOnConflictEx(ctx, client, initial.NamespacedName(), func(updateCtx context.Context, current *apiv2.PhysicalContainerImage) error {
		current.Annotations = map[string]string{imageReconcileAnnotation: "runtime-inspection-failure"}
		return client.Update(updateCtx, current)
	}))
	unavailable := waitObjectAssumesState(t, ctx, initial.NamespacedName(), func(current *apiv2.PhysicalContainerImage) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Status.Phase == apiv2.PhysicalContainerImagePhasePending && ready != nil &&
			ready.Reason == string(apiv2.PhysicalResourceReasonContainerRuntimeUnhealthy), nil
	})
	require.Equal(t, initial.Status.ImageID, unavailable.Status.ImageID)
	require.Equal(t, initial.Status.Digest, unavailable.Status.Digest)
	require.Equal(t, initial.Status.Tags, unavailable.Status.Tags)
	restoreRuntimeInspection()
	recovered := waitPhysicalContainerImagePhase(t, ctx, initial.NamespacedName(), apiv2.PhysicalContainerImagePhaseReady)
	require.Equal(t, initial.Status.ImageID, recovered.Status.ImageID)
	require.Equal(t, 1, containerOrchestrator.PullImageCallCount(source))
	require.Zero(t, containerOrchestrator.BuildImageCallCount(source))
}
