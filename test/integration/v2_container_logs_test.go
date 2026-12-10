/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv1 "github.com/microsoft/dcp/api/v1"
	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/controllers"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/dcpclient"
	"github.com/microsoft/dcp/internal/statestore"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/testutil"
)

func openV2ContainerLog[T commonapi.ObjectStruct, PT commonapi.PObjectStruct[T]](
	ctx context.Context, obj PT, opts apiv2.ResourceLogOptions) (io.ReadCloser, error) {
	gvr := obj.GetGroupVersionResource()
	return restClient.Get().
		AbsPath("/apis", gvr.Group, gvr.Version, "namespaces", obj.GetObjectMeta().Namespace, gvr.Resource, obj.GetObjectMeta().Name, apiv2.LogSubresourceName).
		SpecificallyVersionedParams(&opts, runtime.NewParameterCodec(dcpclient.NewScheme()), apiv2.GroupVersion).
		Stream(ctx)
}

func readV2ContainerLog[T commonapi.ObjectStruct, PT commonapi.PObjectStruct[T]](
	ctx context.Context, obj PT, opts apiv2.ResourceLogOptions) (string, error) {
	stream, streamErr := openV2ContainerLog(ctx, obj, opts)
	if streamErr != nil {
		return "", streamErr
	}
	contents, readErr := io.ReadAll(stream)
	closeErr := stream.Close()
	if readErr != nil {
		return "", readErr
	}
	return string(contents), closeErr
}

type unavailableContainerInspectionOrchestrator struct {
	containers.ContainerOrchestrator
	unavailable   atomic.Bool
	failedCount   atomic.Int32
	failedSignal  chan struct{}
	recovered     atomic.Int32
	recoverSignal chan struct{}
}

func (orchestrator *unavailableContainerInspectionOrchestrator) InspectContainers(
	ctx context.Context, options containers.InspectContainersOptions,
) ([]containers.InspectedContainer, error) {
	if orchestrator.unavailable.Load() {
		orchestrator.failedCount.Add(1)
		select {
		case orchestrator.failedSignal <- struct{}{}:
		default:
		}
		return nil, errors.New("transient container inspection failure")
	}
	inspected, inspectErr := orchestrator.ContainerOrchestrator.InspectContainers(ctx, options)
	if inspectErr == nil && orchestrator.failedCount.Load() > 0 {
		orchestrator.recovered.Add(1)
		select {
		case orchestrator.recoverSignal <- struct{}{}:
		default:
		}
	}
	return inspected, inspectErr
}

// Verifies that a transient runtime inspection failure keeps PhysicalContainer and LogicalContainer Running with
// the same incomplete log source, and the same stdout follower receives output during and after the failure.
func TestV2LogicalContainerLogFollowerSurvivesInspectionFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	var decorated *unavailableContainerInspectionOrchestrator
	server, _, startErr := StartTestEnvironmentWithOptions(t, ctx,
		LogicalContainerController|PhysicalContainerController, t.Name(), t.TempDir(),
		TestEnvironmentOptions{DecorateContainerOrchestrator: func(original containers.ContainerOrchestrator, _ *statestore.Store) containers.ContainerOrchestrator {
			decorated = &unavailableContainerInspectionOrchestrator{
				ContainerOrchestrator: original,
				failedSignal:          make(chan struct{}, 1),
				recoverSignal:         make(chan struct{}, 1),
			}
			return decorated
		}})
	require.NoError(t, startErr)
	defer decorated.unavailable.Store(false)
	orchestrator := decorated.ContainerOrchestrator.(*ctrl_testutil.TestContainerOrchestrator)
	runtimeID, runErr := orchestrator.RunContainer(ctx, containers.RunContainerOptions{
		CreateContainerOptions: containers.CreateContainerOptions{Name: "inspection-log-runtime", Image: "existing-image"},
	})
	require.NoError(t, runErr)
	namespace := createV2ExecNamespace(t, ctx, server.Client, "v2-inspection-log-follow")
	logical := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerSpec{Mode: apiv2.LogicalContainerModeExisting,
			ContainerName: "inspection-log-runtime"},
	}
	require.NoError(t, server.Client.Create(ctx, logical))
	running := waitObjectAssumesStateEx(t, ctx, server.Client, logical.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
	})
	require.NoError(t, orchestrator.SimulateContainerLogging(runtimeID, apiv1.LogStreamSourceStdout, []byte("history\n")))
	gvr := logical.GetGroupVersionResource()
	follower, followErr := server.RestClient.Get().
		AbsPath("/apis", gvr.Group, gvr.Version, "namespaces", namespace.Name, gvr.Resource, logical.Name, apiv2.LogSubresourceName).
		SpecificallyVersionedParams(&apiv2.ResourceLogOptions{Follow: true},
			runtime.NewParameterCodec(dcpclient.NewScheme()), apiv2.GroupVersion).Stream(ctx)
	require.NoError(t, followErr)
	defer func() { require.NoError(t, follower.Close()) }()
	history := make([]byte, len("history\n"))
	_, historyErr := io.ReadFull(follower, history)
	require.NoError(t, historyErr)
	require.Equal(t, "history\n", string(history))
	physical := &apiv2.PhysicalContainer{ObjectMeta: metav1.ObjectMeta{
		Name: running.Status.PhysicalContainerRef, Namespace: namespace.Name,
	}}
	decorated.unavailable.Store(true)
	require.NoError(t, server.Client.Patch(ctx, physical, ctrl_client.RawPatch(types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"inspect":"unavailable"}}}`))))
	// Waiting for a second failed inspection proves the single-flight reconciler finished processing the first failure.
	for decorated.failedCount.Load() < 2 {
		select {
		case <-decorated.failedSignal:
		case <-ctx.Done():
			require.FailNow(t, "timed out waiting for failed container inspection reconciliation to complete")
		}
	}
	require.NoError(t, server.Client.Get(ctx, physical.NamespacedName(), physical))
	require.Equal(t, apiv2.PhysicalContainerPhaseRunning, physical.Status.Phase)
	require.False(t, physical.GetLogSource().Complete)
	unavailable := &apiv2.LogicalContainer{}
	require.NoError(t, server.Client.Get(ctx, logical.NamespacedName(), unavailable))
	require.Equal(t, apiv2.LogicalContainerPhaseRunning, unavailable.Status.Phase)
	require.Equal(t, physical.GetLogSource(), unavailable.Status.RuntimeLogs)
	require.NoError(t, orchestrator.SimulateContainerLogging(runtimeID, apiv1.LogStreamSourceStdout, []byte("while-unavailable\n")))
	continued := make([]byte, len("while-unavailable\n"))
	_, continuedErr := io.ReadFull(follower, continued)
	require.NoError(t, continuedErr)
	require.Equal(t, "while-unavailable\n", string(continued))
	decorated.unavailable.Store(false)
	require.NoError(t, server.Client.Patch(ctx, physical, ctrl_client.RawPatch(types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"inspect":"recovered"}}}`))))
	for decorated.recovered.Load() < 1 {
		select {
		case <-decorated.recoverSignal:
		case <-ctx.Done():
			require.FailNow(t, "timed out waiting for container inspection recovery")
		}
	}
	targetRecovered := decorated.recovered.Load() + 1
	require.NoError(t, server.Client.Patch(ctx, physical, ctrl_client.RawPatch(types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"inspect":"recovered-confirmed"}}}`))))
	for decorated.recovered.Load() < targetRecovered {
		select {
		case <-decorated.recoverSignal:
		case <-ctx.Done():
			require.FailNow(t, "timed out waiting for recovered container inspection reconciliation to complete")
		}
	}
	recovered := waitObjectAssumesStateEx(t, ctx, server.Client, logical.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
	})
	require.Equal(t, runtimeID, recovered.Status.ContainerID)
	require.Equal(t, running.Status.RuntimeLogs, recovered.Status.RuntimeLogs)
	require.NoError(t, orchestrator.SimulateContainerLogging(runtimeID, apiv1.LogStreamSourceStdout, []byte("after-recovery\n")))
	recoveredOutput := make([]byte, len("after-recovery\n"))
	_, recoveredErr := io.ReadFull(follower, recoveredOutput)
	require.NoError(t, recoveredErr)
	require.Equal(t, "after-recovery\n", string(recoveredOutput))
	require.NoError(t, server.Client.Delete(ctx, logical))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, logical)
	remaining, readErr := io.ReadAll(follower)
	require.NoError(t, readErr)
	require.Empty(t, remaining)
}

// Verifies that namespaced logical and physical log endpoints expose identical stdout and stderr,
// share physical capture identity, and reject invalid sources before streaming.
func TestV2ContainerLogEndpointsShareRuntimeOutput(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-container-log-output")
	container := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerSpec{Container: &apiv2.LogicalContainerConfig{
			Image: &apiv2.PhysicalContainerImageConfig{Image: namespace.Name + "-image"},
		}},
	}
	require.NoError(t, client.Create(ctx, container))
	running := waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
	})
	physical := &apiv2.PhysicalContainer{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: running.Status.PhysicalContainerRef}, physical))
	require.Equal(t, physical.UID, running.Status.RuntimeLogs.UID)
	require.NoError(t, containerOrchestrator.SimulateContainerLogging(running.Status.ContainerID, apiv1.LogStreamSourceStdout, []byte("stdout-one\nstdout-two\n")))
	require.NoError(t, containerOrchestrator.SimulateContainerLogging(running.Status.ContainerID, apiv1.LogStreamSourceStderr, []byte("stderr-one\n")))
	logicalOut, logicalOutErr := readV2ContainerLog(ctx, container, apiv2.ResourceLogOptions{Source: "stdout"})
	require.NoError(t, logicalOutErr)
	physicalOut, physicalOutErr := readV2ContainerLog(ctx, physical, apiv2.ResourceLogOptions{Source: "stdout"})
	require.NoError(t, physicalOutErr)
	require.Equal(t, "stdout-one\nstdout-two\n", logicalOut)
	require.Equal(t, logicalOut, physicalOut)
	logicalErrOutput, logicalErr := readV2ContainerLog(ctx, container, apiv2.ResourceLogOptions{Source: "stderr"})
	require.NoError(t, logicalErr)
	physicalErrOutput, physicalErr := readV2ContainerLog(ctx, physical, apiv2.ResourceLogOptions{Source: "stderr"})
	require.NoError(t, physicalErr)
	require.Equal(t, "stderr-one\n", logicalErrOutput)
	require.Equal(t, logicalErrOutput, physicalErrOutput)
	tail := int64(1)
	tailOutput, tailErr := readV2ContainerLog(ctx, container, apiv2.ResourceLogOptions{Tail: &tail, LineNumbers: true})
	require.NoError(t, tailErr)
	require.Contains(t, tailOutput, "stdout-two")
	require.NotContains(t, tailOutput, "stdout-one")
	startupStream, startupErr := openV2ContainerLog(ctx, container, apiv2.ResourceLogOptions{Source: "invalid-source"})
	if startupStream != nil {
		require.NoError(t, startupStream.Close())
	}
	require.True(t, apierrors.IsBadRequest(startupErr), "%v", startupErr)
}

// Verifies that owned image pull output follows before container readiness, completes after acquisition,
// and is identical through image and logical-container log endpoints.
func TestV2ContainerStartupLogsExposeOwnedImagePull(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-image-startup-pull")
	source := namespace.Name + "-source"
	releasePull := containerOrchestrator.BlockPullImage(source)
	defer releasePull()
	container := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerSpec{Container: &apiv2.LogicalContainerConfig{
			Image: &apiv2.PhysicalContainerImageConfig{Image: source},
		}},
	}
	require.NoError(t, client.Create(ctx, container))
	waitPullImageCallCount(t, ctx, source, 1)
	pending := waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.StartupLogs != nil, nil
	})
	require.Equal(t, apiv2.LogicalContainerPhasePending, pending.Status.Phase)
	follow, followErr := openV2ContainerLog(ctx, container, apiv2.ResourceLogOptions{Source: "startup_stdout", Follow: true})
	require.NoError(t, followErr)
	defer func() { require.NoError(t, follow.Close()) }()
	expected := "Pulling image " + source + "\n"
	firstLine := make([]byte, len(expected))
	_, firstErr := io.ReadFull(follow, firstLine)
	require.NoError(t, firstErr)
	require.Equal(t, expected, string(firstLine))
	releasePull()
	remaining, remainingErr := io.ReadAll(follow)
	require.NoError(t, remainingErr)
	require.Empty(t, remaining)
	running := waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseRunning && current.Status.StartupLogs.Complete, nil
	})
	image := &apiv2.PhysicalContainerImage{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: running.Status.StartupLogs.Name}, image))
	imageOut, imageOutErr := readV2ContainerLog(ctx, image, apiv2.ResourceLogOptions{})
	require.NoError(t, imageOutErr)
	require.Equal(t, expected, imageOut)
	logicalOut, logicalOutErr := readV2ContainerLog(ctx, container, apiv2.ResourceLogOptions{Source: "startup_stdout"})
	require.NoError(t, logicalOutErr)
	require.Equal(t, imageOut, logicalOut)
	logicalErrOut, logicalErr := readV2ContainerLog(ctx, container, apiv2.ResourceLogOptions{Source: "startup_stderr"})
	require.NoError(t, logicalErr)
	require.Equal(t, "Resolving image manifest\n", logicalErrOut)
}

// Verifies that failed logical preparation continues projecting owned image logs through
// acquisition success or failure, so later followers receive EOF without restarting container startup.
func TestV2ContainerStartupLogsCompleteAfterPreparationFailure(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name               string
		networkFailedFirst bool
		pullFails          bool
	}{
		{name: "network-already-failed", networkFailedFirst: true},
		{name: "pull-completes-after-failure"},
		{name: "network-already-failed-pull-fails", networkFailedFirst: true, pullFails: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			namespace := createActiveV2Namespace(t, ctx, "v2-preparation-logs-"+testCase.name)
			runtimeNetworkName := namespace.Name + "-network"
			_, createErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: runtimeNetworkName})
			require.NoError(t, createErr)
			removeRuntimeNetworkOnCleanup(t, runtimeNetworkName)
			releaseNetwork := containerOrchestrator.BlockCreateNetwork(runtimeNetworkName)
			defer releaseNetwork()
			network := &apiv2.LogicalContainerNetwork{
				ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: namespace.Name},
				Spec: apiv2.LogicalContainerNetworkSpec{
					NetworkName: runtimeNetworkName, Network: &apiv2.LogicalContainerNetworkConfig{},
				},
			}
			require.NoError(t, client.Create(ctx, network))
			waitingNetwork := &apiv2.LogicalContainerNetwork{
				ObjectMeta: metav1.ObjectMeta{Name: "waiting", Namespace: namespace.Name},
				Spec: apiv2.LogicalContainerNetworkSpec{
					Mode: apiv2.LogicalContainerNetworkModeExisting, NetworkName: namespace.Name + "-absent",
				},
			}
			require.NoError(t, client.Create(ctx, waitingNetwork))
			if testCase.networkFailedFirst {
				releaseNetwork()
				waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
					return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseFailed, nil
				})
			}
			source := namespace.Name + "-image"
			releasePull := containerOrchestrator.BlockPullImage(source)
			defer releasePull()
			if testCase.pullFails {
				containerOrchestrator.FailNextPullImage(source, errors.New("image acquisition failed after logical preparation"))
			}
			noRetries := int32(0)
			logical := &apiv2.LogicalContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
				Spec: apiv2.LogicalContainerSpec{
					Mode: apiv2.LogicalContainerModePersistent, ContainerName: namespace.Name + "-container",
					Container: &apiv2.LogicalContainerConfig{
						Image: &apiv2.PhysicalContainerImageConfig{Image: source, PullRetryLimit: &noRetries},
						Networks: []apiv2.LogicalContainerNetworkConnectionConfig{
							{NetworkRef: waitingNetwork.Name}, {NetworkRef: network.Name},
						},
					},
				},
			}
			require.NoError(t, client.Create(ctx, logical))
			if !testCase.networkFailedFirst {
				waitObjectAssumesState(t, ctx, logical.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
					return current.Status.StartupLogs != nil && current.Status.StartupLogs.Available && !current.Status.StartupLogs.Complete, nil
				})
				releaseNetwork()
			}
			failed := waitObjectAssumesState(t, ctx, logical.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
				return current.Status.Phase == apiv2.LogicalContainerPhaseFailed, nil
			})
			requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerReasonFailedToStart)
			require.Empty(t, failed.Status.PhysicalContainerRef)
			waitPullImageCallCount(t, ctx, source, 1)
			draining := waitObjectAssumesState(t, ctx, logical.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
				return current.Status.StartupLogs != nil && current.Status.StartupLogs.Available &&
					(!testCase.pullFails || current.Status.StartupLogs.Complete), nil
			})
			require.Equal(t, apiv2.LogicalContainerPhaseFailed, draining.Status.Phase)
			if !testCase.pullFails {
				require.False(t, draining.Status.StartupLogs.Complete)
			}
			pulling := &apiv2.PhysicalContainerImage{}
			require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: draining.Status.StartupLogs.Name}, pulling))
			require.Equal(t, pulling.GetLogSource(), draining.Status.StartupLogs)
			require.ErrorIs(t, testStateStore.VerifyResourceLeaseHeld(ctx, logical, testResourceLeaseOwner), statestore.ErrResourceLeaseNotHeld)
			releasePull()
			image := waitObjectAssumesState(t, ctx,
				types.NamespacedName{Namespace: namespace.Name, Name: "logical-" + string(logical.UID)},
				func(current *apiv2.PhysicalContainerImage) (bool, error) {
					phase := apiv2.PhysicalContainerImagePhaseReady
					if testCase.pullFails {
						phase = apiv2.PhysicalContainerImagePhaseFailed
					}
					return current.Status.Phase == phase && current.Status.LogsComplete, nil
				})
			for _, stream := range []struct{ logicalSource, imageSource string }{
				{"startup_stdout", "stdout"}, {"startup_stderr", "stderr"},
			} {
				expected, imageLogErr := readV2ContainerLog(ctx, image, apiv2.ResourceLogOptions{Source: stream.imageSource})
				require.NoError(t, imageLogErr)
				actual, startupLogErr := readV2ContainerLog(ctx, logical, apiv2.ResourceLogOptions{Source: stream.logicalSource, Follow: true})
				require.NoError(t, startupLogErr)
				require.Equal(t, expected, actual)
			}
			require.NoError(t, client.Get(ctx, logical.NamespacedName(), failed))
			require.Equal(t, apiv2.LogicalContainerPhaseFailed, failed.Status.Phase)
			requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerReasonFailedToStart)
			require.Equal(t, image.GetLogSource(), failed.Status.StartupLogs)
			require.Zero(t, containerOrchestrator.CreateContainerCallCount(logical.Spec.ContainerName))
			require.NoError(t, client.Delete(ctx, logical))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, logical)
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, image)
		})
	}
}

// Verifies that owned physical image failures reach both image and logical system endpoints,
// while image pull output remains readable after the logical container fails before runtime creation.
func TestV2ImageSystemLogsFollowLogicalOwnership(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-image-system-owner")
	source := namespace.Name + "-source"
	containerOrchestrator.FailNextPullImage(source, errors.New("owned-image-system-log-test"))
	noRetries := int32(0)
	container := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerSpec{Container: &apiv2.LogicalContainerConfig{
			Image: &apiv2.PhysicalContainerImageConfig{Image: source, PullRetryLimit: &noRetries},
		}},
	}
	require.NoError(t, client.Create(ctx, container))
	failed := waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseFailed && current.Status.StartupLogs != nil, nil
	})
	require.Empty(t, failed.Status.ContainerID)
	image := &apiv2.PhysicalContainerImage{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: failed.Status.StartupLogs.Name}, image))
	imageSystem, imageSystemErr := readV2ContainerLog(ctx, image, apiv2.ResourceLogOptions{Source: "system"})
	require.NoError(t, imageSystemErr)
	logicalSystem, logicalSystemErr := readV2ContainerLog(ctx, container, apiv2.ResourceLogOptions{Source: "system"})
	require.NoError(t, logicalSystemErr)
	require.Contains(t, imageSystem, "owned-image-system-log-test")
	require.Contains(t, logicalSystem, "owned-image-system-log-test")
	require.Contains(t, logicalSystem, "PhysicalContainerImageReconciler")
	startup, startupErr := readV2ContainerLog(ctx, container, apiv2.ResourceLogOptions{Source: "startup_stdout", Follow: true})
	require.NoError(t, startupErr)
	require.Equal(t, "Pulling image "+source+"\n", startup)
}

// Verifies that containers referencing an independently created image expose neither its build
// output as logical startup logs nor its system diagnostics, while the image retains its own output.
func TestV2ContainerStartupLogsExcludeReferencedImageBuild(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-image-startup-build")
	image := &apiv2.PhysicalContainerImage{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-image", Namespace: namespace.Name},
		Spec: apiv2.PhysicalContainerImageSpec{Image: &apiv2.PhysicalContainerImageConfig{
			Image: namespace.Name + "-output",
			Build: &apiv2.ContainerBuildContext{Context: t.TempDir(), Digest: "build-v1"},
		}},
	}
	require.NoError(t, client.Create(ctx, image))
	waitPhysicalContainerImagePhase(t, ctx, image.NamespacedName(), apiv2.PhysicalContainerImagePhaseReady)
	first := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: namespace.Name},
		Spec:       apiv2.LogicalContainerSpec{Container: &apiv2.LogicalContainerConfig{ImageRef: image.Name}},
	}
	second := first.DeepCopy()
	second.Name = "second"
	require.NoError(t, client.Create(ctx, first))
	require.NoError(t, client.Create(ctx, second))
	imageOut, imageErr := readV2ContainerLog(ctx, image, apiv2.ResourceLogOptions{})
	require.NoError(t, imageErr)
	require.Equal(t, "Building image\n", imageOut)
	firstOut, firstErr := readV2ContainerLog(ctx, first, apiv2.ResourceLogOptions{Source: "startup_stdout"})
	require.NoError(t, firstErr)
	secondOut, secondErr := readV2ContainerLog(ctx, second, apiv2.ResourceLogOptions{Source: "startup_stdout"})
	require.NoError(t, secondErr)
	require.Empty(t, firstOut)
	require.Empty(t, secondOut)
	buildErrOut, buildErr := readV2ContainerLog(ctx, first, apiv2.ResourceLogOptions{Source: "startup_stderr"})
	require.NoError(t, buildErr)
	require.Empty(t, buildErrOut)
	for _, container := range []*apiv2.LogicalContainer{first, second} {
		running := waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
			return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
		})
		require.Nil(t, running.Status.StartupLogs)
	}
	firstSystem, firstSystemErr := readV2ContainerLog(ctx, first, apiv2.ResourceLogOptions{Source: "system"})
	require.NoError(t, firstSystemErr)
	require.NotContains(t, firstSystem, "Building PhysicalContainerImage")
}

// Verifies that an existing container remains Running with an active logical-only follower after
// physical resource deletion is requested, and logical deletion releases the physical resource and finishes the follower.
func TestV2LogicalContainerLogFollowerKeepsPhysicalUntilLogicalDeletion(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	server, _, startErr := StartTestEnvironment(t, ctx,
		NamespaceController|LogicalContainerController|PhysicalContainerController,
		t.Name(), t.TempDir())
	require.NoError(t, startErr)
	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "logical-only-log-follow"}}
	require.NoError(t, server.Client.Create(ctx, namespace))
	waitObjectAssumesStateEx(t, ctx, server.Client, namespace.NamespacedName(), func(current *apiv2.Namespace) (bool, error) {
		return current.Status.Phase == apiv2.NamespacePhaseActive, nil
	})
	orchestrator := server.ContainerOrchestrator.(*ctrl_testutil.TestContainerOrchestrator)
	runtimeID, runErr := orchestrator.RunContainer(ctx, containers.RunContainerOptions{
		CreateContainerOptions: containers.CreateContainerOptions{Name: "logical-only-runtime", Image: "existing-image"},
	})
	require.NoError(t, runErr)
	container := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec:       apiv2.LogicalContainerSpec{Mode: apiv2.LogicalContainerModeExisting, ContainerName: "logical-only-runtime"},
	}
	require.NoError(t, server.Client.Create(ctx, container))
	running := waitObjectAssumesStateEx(t, ctx, server.Client, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
	})
	require.NoError(t, orchestrator.SimulateContainerLogging(runtimeID, apiv1.LogStreamSourceStdout, []byte("history\n")))
	// EOF is the behavior under test; bound a regression independently of environment shutdown.
	streamCtx, cancelStream := context.WithTimeout(ctx, 15*time.Second)
	defer cancelStream()
	gvr := container.GetGroupVersionResource()
	follower, followErr := server.RestClient.Get().
		AbsPath("/apis", gvr.Group, gvr.Version, "namespaces", namespace.Name, gvr.Resource, container.Name, apiv2.LogSubresourceName).
		SpecificallyVersionedParams(&apiv2.ResourceLogOptions{Follow: true},
			runtime.NewParameterCodec(dcpclient.NewScheme()), apiv2.GroupVersion).Stream(streamCtx)
	require.NoError(t, followErr)
	defer func() { require.NoError(t, follower.Close()) }()
	history := make([]byte, len("history\n"))
	_, historyErr := io.ReadFull(follower, history)
	require.NoError(t, historyErr)
	require.Equal(t, "history\n", string(history))
	physical := &apiv2.PhysicalContainer{}
	require.NoError(t, server.Client.Get(ctx, types.NamespacedName{
		Namespace: namespace.Name, Name: running.Status.PhysicalContainerRef,
	}, physical))
	require.NoError(t, server.Client.Delete(ctx, physical))
	physical = waitObjectAssumesStateEx(t, ctx, server.Client, physical.NamespacedName(), func(current *apiv2.PhysicalContainer) (bool, error) {
		return !slices.Contains(current.Finalizers, apiv2.GroupName+"/physicalcontainer-reconciler"), nil
	})
	require.Contains(t, physical.Finalizers, controllers.LogicalPhysicalHoldFinalizer)
	observed := &apiv2.LogicalContainer{}
	require.NoError(t, server.Client.Get(ctx, container.NamespacedName(), observed))
	require.Equal(t, apiv2.LogicalContainerPhaseRunning, observed.Status.Phase)
	requireReadyCondition(t, observed.Status.Conditions, metav1.ConditionTrue, apiv2.LogicalContainerReasonRunning)
	require.Equal(t, running.Status.RuntimeLogs, observed.Status.RuntimeLogs)
	require.NoError(t, orchestrator.SimulateContainerLogging(runtimeID, apiv1.LogStreamSourceStdout, []byte("held\n")))
	held := make([]byte, len("held\n"))
	_, heldErr := io.ReadFull(follower, held)
	require.NoError(t, heldErr)
	require.Equal(t, "held\n", string(held))
	require.NoError(t, server.Client.Delete(ctx, container))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, physical)
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, container)
	remaining, readErr := io.ReadAll(follower)
	require.NoError(t, readErr)
	require.Empty(t, remaining)
}

// Verifies that physical and logical stdout followers finish after confirmed runtime removal,
// even when their API resources remain present.
func TestV2ContainerLogFollowersEndWhenRuntimeIsRemoved(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-runtime-log-removal")
	runtimeName := namespace.Name + "-runtime"
	runtimeID := runExistingTestContainer(t, ctx, runtimeName, "log-runtime-removal-image")
	container := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec:       apiv2.LogicalContainerSpec{Mode: apiv2.LogicalContainerModeExisting, ContainerName: runtimeName},
	}
	require.NoError(t, client.Create(ctx, container))
	running := waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
	})
	physical := &apiv2.PhysicalContainer{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: running.Status.PhysicalContainerRef}, physical))
	require.NoError(t, containerOrchestrator.SimulateContainerLogging(runtimeID, apiv1.LogStreamSourceStdout, []byte("history\n")))
	logicalFollow, logicalErr := openV2ContainerLog(ctx, container, apiv2.ResourceLogOptions{Follow: true})
	require.NoError(t, logicalErr)
	defer func() { require.NoError(t, logicalFollow.Close()) }()
	physicalFollow, physicalErr := openV2ContainerLog(ctx, physical, apiv2.ResourceLogOptions{Follow: true})
	require.NoError(t, physicalErr)
	defer func() { require.NoError(t, physicalFollow.Close()) }()
	for _, follower := range []io.ReadCloser{logicalFollow, physicalFollow} {
		history := make([]byte, len("history\n"))
		_, historyErr := io.ReadFull(follower, history)
		require.NoError(t, historyErr)
		require.Equal(t, "history\n", string(history))
	}
	_, removeErr := containerOrchestrator.RemoveContainers(ctx, containers.RemoveContainersOptions{
		Containers: []string{runtimeID}, Force: true,
	})
	require.NoError(t, removeErr)
	missing := waitPhysicalContainerPhase(t, ctx, physical.NamespacedName(), apiv2.PhysicalContainerPhaseFailed)
	requireReadyCondition(t, missing.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerReasonRuntimeContainerMissing)
	require.True(t, missing.GetLogSource().Complete)
	waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.RuntimeLogs != nil && current.Status.RuntimeLogs.Complete, nil
	})
	for _, follower := range []io.ReadCloser{logicalFollow, physicalFollow} {
		remaining, readErr := io.ReadAll(follower)
		require.NoError(t, readErr)
		require.Empty(t, remaining)
	}
	require.NoError(t, client.Get(ctx, physical.NamespacedName(), physical))
	require.NoError(t, client.Get(ctx, container.NamespacedName(), container))
}

// Verifies that closing a logical stdout consumer preserves the physical consumer,
// while deleting their API resources ends following even when the runtime container is retained.
func TestV2ContainerLogFollowersHaveIndependentLifetimes(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-container-log-follow")
	runtimeName := namespace.Name + "-runtime"
	runtimeID := runExistingTestContainer(t, ctx, runtimeName, "log-follow-image")
	container := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec:       apiv2.LogicalContainerSpec{Mode: apiv2.LogicalContainerModeExisting, ContainerName: runtimeName},
	}
	require.NoError(t, client.Create(ctx, container))
	running := waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
	})
	physical := &apiv2.PhysicalContainer{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: running.Status.PhysicalContainerRef}, physical))
	noStartup, noStartupErr := readV2ContainerLog(ctx, container, apiv2.ResourceLogOptions{Source: "startup_stdout", Follow: true})
	require.NoError(t, noStartupErr)
	require.Empty(t, noStartup)
	require.NoError(t, containerOrchestrator.SimulateContainerLogging(runtimeID, apiv1.LogStreamSourceStdout, []byte("history\n")))
	logicalFollow, logicalFollowErr := openV2ContainerLog(ctx, container, apiv2.ResourceLogOptions{Follow: true})
	require.NoError(t, logicalFollowErr)
	defer func() { require.NoError(t, logicalFollow.Close()) }()
	physicalFollow, physicalFollowErr := openV2ContainerLog(ctx, physical, apiv2.ResourceLogOptions{Follow: true})
	require.NoError(t, physicalFollowErr)
	defer func() { require.NoError(t, physicalFollow.Close()) }()
	history := make([]byte, len("history\n"))
	_, logicalHistoryErr := io.ReadFull(logicalFollow, history)
	require.NoError(t, logicalHistoryErr)
	require.Equal(t, "history\n", string(history))
	_, physicalHistoryErr := io.ReadFull(physicalFollow, history)
	require.NoError(t, physicalHistoryErr)
	require.Equal(t, "history\n", string(history))
	require.NoError(t, logicalFollow.Close())
	require.NoError(t, containerOrchestrator.SimulateContainerLogging(running.Status.ContainerID, apiv1.LogStreamSourceStdout, []byte("still-following\n")))
	nextLine := make([]byte, len("still-following\n"))
	_, nextLineErr := io.ReadFull(physicalFollow, nextLine)
	require.NoError(t, nextLineErr)
	require.Equal(t, "still-following\n", string(nextLine))
	require.NoError(t, client.Delete(ctx, container))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, container)
	remaining, remainingErr := io.ReadAll(physicalFollow)
	require.NoError(t, remainingErr)
	require.Empty(t, remaining)
	retained, inspectErr := containerOrchestrator.InspectContainers(ctx, containers.InspectContainersOptions{Containers: []string{runtimeID}})
	require.NoError(t, inspectErr)
	require.Len(t, retained, 1)
	require.Equal(t, containers.ContainerStatusRunning, retained[0].Status)
}
