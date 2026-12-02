/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/controllers"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/statestore"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/testutil"
)

// deletionObservationGate controls when controllers observe the deletion or replacement of one object.
// While armed, it holds controller reads of the object; a released read completes only once it no longer
// returns the object instance being deleted.
type deletionObservationGate struct {
	key         types.NamespacedName
	objectType  reflect.Type
	held        chan struct{}
	release     chan struct{}
	holdOnce    sync.Once
	releaseOnce sync.Once
	mutex       sync.Mutex
	armed       bool
	// Identifies the object instance whose deletion held reads wait to observe.
	deletedUID types.UID
	// Makes held reads wait for a replacement instance instead of the object's absence.
	awaitReplacement bool
	// Resource versions returned by reads that were not held.
	servedVersions map[string]bool
}

func newDeletionObservationGate(prototype ctrl_client.Object, key types.NamespacedName) *deletionObservationGate {
	return &deletionObservationGate{
		key:            key,
		objectType:     reflect.TypeOf(prototype),
		held:           make(chan struct{}),
		release:        make(chan struct{}),
		servedVersions: map[string]bool{},
	}
}

// environmentOptions routes reads by the given controller, including its uncached reads, through the gate.
func (gate *deletionObservationGate) environmentOptions(controller IncludedController) TestEnvironmentOptions {
	return TestEnvironmentOptions{
		DecorateAPIClient: func(apiClient ctrl_client.Client) ctrl_client.Client {
			return &deletionObservationClient{Client: apiClient, gate: gate}
		},
		DecorateAPIReader: func(included IncludedController, apiReader ctrl_client.Reader) ctrl_client.Reader {
			if included != controller {
				return apiReader
			}
			return &deletionObservationReader{Reader: apiReader, gate: gate}
		},
	}
}

// arm holds subsequent reads of the object until the gate is released. Released reads then wait until they no longer
// return the instance with the given UID: for a replacement instance if awaitReplacement is set, otherwise for absence.
func (gate *deletionObservationGate) arm(deletedUID types.UID, awaitReplacement bool) {
	gate.mutex.Lock()
	defer gate.mutex.Unlock()
	gate.armed, gate.deletedUID, gate.awaitReplacement = true, deletedUID, awaitReplacement
}

// releaseReads lets held reads complete and stops holding new reads.
func (gate *deletionObservationGate) releaseReads() {
	gate.mutex.Lock()
	gate.armed = false
	gate.mutex.Unlock()
	gate.releaseOnce.Do(func() { close(gate.release) })
}

// waitHeld waits until the gate holds a read of the object.
func (gate *deletionObservationGate) waitHeld(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-gate.held:
	case <-ctx.Done():
		t.Fatalf("no controller read %s while the gate was armed: %v", gate.key, ctx.Err())
	}
}

// waitServed waits until a read that was not held has returned the given resource version of the object.
// The read is recorded before the reconciliation that made it applies queued operation results, so a served read
// does not establish that this reconciliation has finished.
func (gate *deletionObservationGate) waitServed(t *testing.T, ctx context.Context, resourceVersion string) {
	t.Helper()
	require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(context.Context) (bool, error) {
		gate.mutex.Lock()
		defer gate.mutex.Unlock()
		return gate.servedVersions[resourceVersion], nil
	}), "no controller read resource version %s of %s", resourceVersion, gate.key)
}

func (gate *deletionObservationGate) get(
	ctx context.Context, reader ctrl_client.Reader, key ctrl_client.ObjectKey, obj ctrl_client.Object, options ...ctrl_client.GetOption,
) error {
	if key != gate.key || reflect.TypeOf(obj) != gate.objectType {
		return reader.Get(ctx, key, obj, options...)
	}

	gate.mutex.Lock()
	armed, deletedUID, awaitReplacement := gate.armed, gate.deletedUID, gate.awaitReplacement
	gate.mutex.Unlock()
	if !armed {
		getErr := reader.Get(ctx, key, obj, options...)
		if getErr == nil {
			gate.mutex.Lock()
			gate.servedVersions[obj.GetResourceVersion()] = true
			gate.mutex.Unlock()
		}
		return getErr
	}

	gate.holdOnce.Do(func() { close(gate.held) })
	select {
	case <-gate.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	var getErr error
	pollErr := wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(pollCtx context.Context) (bool, error) {
		getErr = reader.Get(pollCtx, key, obj, options...)
		switch {
		case apierrors.IsNotFound(getErr):
			return !awaitReplacement, nil
		case getErr != nil:
			return true, nil
		default:
			return obj.GetUID() != deletedUID, nil
		}
	})
	if pollErr != nil {
		return pollErr
	}
	return getErr
}

type deletionObservationClient struct {
	ctrl_client.Client
	gate *deletionObservationGate
}

func (apiClient *deletionObservationClient) Get(
	ctx context.Context, key ctrl_client.ObjectKey, obj ctrl_client.Object, options ...ctrl_client.GetOption,
) error {
	return apiClient.gate.get(ctx, apiClient.Client, key, obj, options...)
}

type deletionObservationReader struct {
	ctrl_client.Reader
	gate *deletionObservationGate
}

func (apiReader *deletionObservationReader) Get(
	ctx context.Context, key ctrl_client.ObjectKey, obj ctrl_client.Object, options ...ctrl_client.GetOption,
) error {
	return apiReader.gate.get(ctx, apiReader.Reader, key, obj, options...)
}

// forceDeleteObject removes all finalizers of the object and deletes it, so the object disappears without
// its controllers processing the deletion.
func forceDeleteObject[T commonapi.ObjectStruct, PT commonapi.PObjectStruct[T]](
	t *testing.T, ctx context.Context, apiClient ctrl_client.Client, obj PT,
) {
	t.Helper()
	require.NoError(t, apiClient.Patch(ctx, obj, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))))
	require.NoError(t, apiClient.Delete(ctx, obj))
	ctrl_testutil.WaitObjectDeleted[T, PT](t, ctx, apiClient, obj)
}

// Verifies that PhysicalContainerImageReconciler removes the startup output captures of an image deleted without
// deletion processing, both while its pull is running and after the pull result is queued but not yet applied.
func TestV2PhysicalContainerImageReleasesCapturesAfterForcedDeletion(t *testing.T) {
	t.Parallel()
	for _, pullCompleted := range []bool{false, true} {
		name := "pull-running"
		if pullCompleted {
			name = "pull-result-queued"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			t.Cleanup(cancel)
			namespaceName := "v2-pci-forced-deletion-" + name
			image := &apiv2.PhysicalContainerImage{
				ObjectMeta: metav1.ObjectMeta{Name: "image", Namespace: namespaceName},
				Spec: apiv2.PhysicalContainerImageSpec{Image: &apiv2.PhysicalContainerImageConfig{
					Image: namespaceName + "-source", PullPolicy: apiv2.PullPolicyAlways,
				}},
			}
			gate := newDeletionObservationGate(image, image.NamespacedName())
			t.Cleanup(gate.releaseReads)
			server, _, startErr := StartTestEnvironmentWithOptions(t, ctx, PhysicalContainerImageController, t.Name(), t.TempDir(),
				gate.environmentOptions(PhysicalContainerImageController))
			require.NoError(t, startErr)
			orchestrator, isTestOrchestrator := server.ContainerOrchestrator.(*ctrl_testutil.TestContainerOrchestrator)
			require.True(t, isTestOrchestrator)
			createActiveV2NamespaceEx(t, ctx, server.Client, namespaceName)
			releasePull := orchestrator.BlockPullImage(image.Spec.Image.Image)
			t.Cleanup(releasePull)

			require.NoError(t, server.Client.Create(ctx, image))
			pulling := waitObjectAssumesStateEx(t, ctx, server.Client, image.NamespacedName(), func(current *apiv2.PhysicalContainerImage) (bool, error) {
				ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
				return ready != nil && ready.Reason == string(apiv2.PhysicalContainerImageReasonPulling) &&
					current.Status.StdoutFile != "" && current.Status.StderrFile != "", nil
			})
			require.FileExists(t, pulling.Status.StdoutFile)
			require.FileExists(t, pulling.Status.StderrFile)

			if pullCompleted {
				// A running pull is not reconciled again on its own, so after the controller has read the Pulling
				// status, the next held read comes from the reconciliation scheduled by the queued pull result.
				// This relies on the result being queued after the reconciliation that read the Pulling status has
				// applied queued results. In the rare opposite order, that reconciliation applies the result itself,
				// and this case exercises deletion of an image whose pull has settled instead of failing.
				gate.waitServed(t, ctx, pulling.ResourceVersion)
				gate.arm(pulling.UID, false)
				releasePull()
				gate.waitHeld(t, ctx)
			} else {
				gate.arm(pulling.UID, false)
			}
			forceDeleteObject(t, ctx, server.Client, pulling)
			gate.waitHeld(t, ctx)
			gate.releaseReads()

			waitOutputFilesRemoved(t, ctx, pulling.Status.StdoutFile, pulling.Status.StderrFile)
			require.Equal(t, pullCompleted, orchestrator.HasImage(image.Spec.Image.Image))
		})
	}
}

// Verifies that PhysicalContainerImageReconciler abandons a pull still waiting for a free operation worker when its
// image is deleted without deletion processing or replaced by a same-name image: the startup output captures are
// removed and the replacement becomes ready while all workers stay busy, and the abandoned image is never pulled.
func TestV2PhysicalContainerImageAbandonsQueuedPullAfterForcedDeletion(t *testing.T) {
	t.Parallel()
	for _, replaced := range []bool{false, true} {
		name := "deleted"
		if replaced {
			name = "replaced"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			t.Cleanup(cancel)
			namespaceName := "v2-pci-queued-forced-deletion-" + name
			newImage := func(imageName string, source string) *apiv2.PhysicalContainerImage {
				return &apiv2.PhysicalContainerImage{
					ObjectMeta: metav1.ObjectMeta{Name: imageName, Namespace: namespaceName},
					Spec: apiv2.PhysicalContainerImageSpec{Image: &apiv2.PhysicalContainerImageConfig{
						Image: source, PullPolicy: apiv2.PullPolicyAlways,
					}},
				}
			}
			image := newImage("image", namespaceName+"-source")
			gate := newDeletionObservationGate(image, image.NamespacedName())
			t.Cleanup(gate.releaseReads)
			server, _, startErr := StartTestEnvironmentWithOptions(t, ctx, PhysicalContainerImageController, t.Name(), t.TempDir(),
				gate.environmentOptions(PhysicalContainerImageController))
			require.NoError(t, startErr)
			orchestrator, isTestOrchestrator := server.ContainerOrchestrator.(*ctrl_testutil.TestContainerOrchestrator)
			require.True(t, isTestOrchestrator)
			createActiveV2NamespaceEx(t, ctx, server.Client, namespaceName)

			releaseBlockedPulls := make([]func(), 0, controllers.MaxConcurrentReconciles)
			blockedSources := make([]string, 0, controllers.MaxConcurrentReconciles)
			for index := range controllers.MaxConcurrentReconciles {
				blocker := newImage(fmt.Sprintf("blocker-%d", index), fmt.Sprintf("%s-blocker-%d", namespaceName, index))
				releasePull := orchestrator.BlockPullImage(blocker.Spec.Image.Image)
				t.Cleanup(releasePull)
				releaseBlockedPulls = append(releaseBlockedPulls, releasePull)
				blockedSources = append(blockedSources, blocker.Spec.Image.Image)
				require.NoError(t, server.Client.Create(ctx, blocker))
			}
			for _, source := range blockedSources {
				require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(context.Context) (bool, error) {
					return orchestrator.PullImageCallCount(source) == 1, nil
				}), "pull of %s did not start", source)
			}

			// Every operation worker is held by a blocked pull, so the pull of the image stays queued.
			require.NoError(t, server.Client.Create(ctx, image))
			queued := waitObjectAssumesStateEx(t, ctx, server.Client, image.NamespacedName(), func(current *apiv2.PhysicalContainerImage) (bool, error) {
				ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
				return ready != nil && ready.Reason == string(apiv2.PhysicalContainerImageReasonPulling) &&
					current.Status.StdoutFile != "" && current.Status.StderrFile != "", nil
			})
			require.FileExists(t, queued.Status.StdoutFile)
			require.FileExists(t, queued.Status.StderrFile)
			require.Zero(t, orchestrator.PullImageCallCount(image.Spec.Image.Image))

			var replacement *apiv2.PhysicalContainerImage
			if replaced {
				replacement = newImage(image.Name, namespaceName+"-local-source")
				replacement.Spec.Image.PullPolicy = apiv2.PullPolicyNever
				_, pullErr := orchestrator.PullImage(ctx, containers.PullImageOptions{Image: replacement.Spec.Image.Image})
				require.NoError(t, pullErr)
			}
			gate.arm(queued.UID, replaced)
			forceDeleteObject(t, ctx, server.Client, queued)
			if replaced {
				require.NoError(t, server.Client.Create(ctx, replacement))
			}
			gate.waitHeld(t, ctx)
			gate.releaseReads()

			waitOutputFilesRemoved(t, ctx, queued.Status.StdoutFile, queued.Status.StderrFile)
			if replaced {
				waitObjectAssumesStateEx(t, ctx, server.Client, replacement.NamespacedName(), func(current *apiv2.PhysicalContainerImage) (bool, error) {
					return current.UID == replacement.UID && current.Status.Phase == apiv2.PhysicalContainerImagePhaseReady, nil
				})
			}

			// The worker freed by one blocked pull takes the abandoned pull before the fence pull queued after it.
			fence := newImage("fence", namespaceName+"-fence-source")
			require.NoError(t, server.Client.Create(ctx, fence))
			waitObjectAssumesStateEx(t, ctx, server.Client, fence.NamespacedName(), func(current *apiv2.PhysicalContainerImage) (bool, error) {
				ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
				return ready != nil && ready.Reason == string(apiv2.PhysicalContainerImageReasonPulling), nil
			})
			releaseBlockedPulls[0]()
			waitObjectAssumesStateEx(t, ctx, server.Client, fence.NamespacedName(), func(current *apiv2.PhysicalContainerImage) (bool, error) {
				return current.Status.Phase == apiv2.PhysicalContainerImagePhaseReady, nil
			})
			require.Zero(t, orchestrator.PullImageCallCount(image.Spec.Image.Image))
		})
	}
}

// execCompletionHandoffOrchestrator signals when a controller has received the completion of one command's execution.
type execCompletionHandoffOrchestrator struct {
	containers.ContainerOrchestrator
	command      string
	received     chan struct{}
	receivedOnce sync.Once
}

func (orchestrator *execCompletionHandoffOrchestrator) ExecContainer(
	ctx context.Context, options containers.ExecContainerOptions,
) (<-chan int32, error) {
	exitCodes, execErr := orchestrator.ContainerOrchestrator.ExecContainer(ctx, options)
	if execErr != nil || exitCodes == nil || options.Command != orchestrator.command {
		return exitCodes, execErr
	}

	handoff := make(chan int32)
	go func() {
		defer close(handoff)
		exitCode, valid := <-exitCodes
		if !valid {
			return
		}
		handoff <- exitCode
		orchestrator.receivedOnce.Do(func() { close(orchestrator.received) })
	}()
	return handoff, nil
}

// gatedExecution is a running PhysicalContainerExec whose reads by controllers pass through a deletion observation gate.
type gatedExecution struct {
	apiClient    ctrl_client.Client
	orchestrator *ctrl_testutil.TestContainerOrchestrator
	gate         *deletionObservationGate
	completion   *execCompletionHandoffOrchestrator
	containerID  string
	running      *apiv2.PhysicalContainerExec
}

func startGatedExecution(t *testing.T, ctx context.Context, namespace string) *gatedExecution {
	t.Helper()
	key := types.NamespacedName{Namespace: namespace, Name: "execution"}
	execution := &gatedExecution{
		gate:       newDeletionObservationGate(&apiv2.PhysicalContainerExec{}, key),
		completion: &execCompletionHandoffOrchestrator{command: namespace + "-command", received: make(chan struct{})},
	}
	t.Cleanup(execution.gate.releaseReads)
	options := execution.gate.environmentOptions(PhysicalContainerExecController)
	options.DecorateContainerOrchestrator = func(original containers.ContainerOrchestrator, _ *statestore.Store) containers.ContainerOrchestrator {
		execution.orchestrator, _ = original.(*ctrl_testutil.TestContainerOrchestrator)
		execution.completion.ContainerOrchestrator = original
		return execution.completion
	}
	server, _, startErr := StartTestEnvironmentWithOptions(t, ctx, containerExecTestControllers, t.Name(), t.TempDir(), options)
	require.NoError(t, startErr)
	require.NotNil(t, execution.orchestrator)
	execution.apiClient = server.Client

	target := createV2ExecTarget(t, ctx, server.Client, namespace)
	execution.containerID = target.Status.ContainerID
	resource := &apiv2.PhysicalContainerExec{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Spec: apiv2.PhysicalContainerExecSpec{ContainerRef: target.Status.PhysicalContainerRef,
			Execution: apiv2.ContainerExecConfig{Command: execution.completion.command}},
	}
	require.NoError(t, server.Client.Create(ctx, resource))
	execution.running = waitObjectAssumesStateEx(t, ctx, server.Client, key, func(current *apiv2.PhysicalContainerExec) (bool, error) {
		return current.Status.Phase == apiv2.ContainerExecPhaseRunning &&
			current.Status.StdoutFile != "" && current.Status.StderrFile != "", nil
	})
	require.FileExists(t, execution.running.Status.StdoutFile)
	require.FileExists(t, execution.running.Status.StderrFile)
	return execution
}

// completeWithReadsHeld completes the execution while controller reads of it are held, returning once the read of
// the reconciliation scheduled by the queued final result is held.
func (execution *gatedExecution) completeWithReadsHeld(t *testing.T, ctx context.Context, awaitReplacement bool) {
	t.Helper()
	// With the execution and its target unchanged, a running execution is not reconciled again until its final
	// result is queued, so after the controller has read the Running status, the next held read follows that result.
	// This relies on the result being queued after the reconciliation that read the Running status has applied queued
	// results. In the rare opposite order, that reconciliation applies the result itself, and the caller exercises
	// deletion of a completed execution whose result was already applied instead of failing.
	execution.gate.waitServed(t, ctx, execution.running.ResourceVersion)
	execution.gate.arm(execution.running.UID, awaitReplacement)
	require.NoError(t, execution.orchestrator.SimulateContainerExecExit(ctx, execution.containerID, execution.completion.command, 0))
	select {
	case <-execution.completion.received:
	case <-ctx.Done():
		t.Fatalf("controller did not receive the execution completion: %v", ctx.Err())
	}
	execution.gate.waitHeld(t, ctx)
}

// Verifies that PhysicalContainerExecReconciler removes the output captures of an execution deleted without
// deletion processing, both while the execution runs and after its final result is queued but not yet applied.
func TestV2PhysicalContainerExecReleasesCapturesAfterForcedDeletion(t *testing.T) {
	t.Parallel()
	for _, completed := range []bool{false, true} {
		name := "running"
		if completed {
			name = "result-queued"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			t.Cleanup(cancel)
			execution := startGatedExecution(t, ctx, "v2-exec-forced-deletion-"+name)
			if completed {
				execution.completeWithReadsHeld(t, ctx, false)
			} else {
				execution.gate.arm(execution.running.UID, false)
			}
			forceDeleteObject(t, ctx, execution.apiClient, execution.running)
			execution.gate.waitHeld(t, ctx)
			execution.gate.releaseReads()

			waitOutputFilesRemoved(t, ctx, execution.running.Status.StdoutFile, execution.running.Status.StderrFile)
		})
	}
}

// Verifies that PhysicalContainerExecReconciler removes the output captures of a completed execution whose
// same-name replacement is observed before the completion is applied, then runs the replacement execution.
func TestV2PhysicalContainerExecReleasesCapturesOfReplacedExecution(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	execution := startGatedExecution(t, ctx, "v2-exec-replaced-execution")
	execution.completeWithReadsHeld(t, ctx, true)
	forceDeleteObject(t, ctx, execution.apiClient, execution.running)
	replacement := &apiv2.PhysicalContainerExec{
		ObjectMeta: metav1.ObjectMeta{Name: execution.running.Name, Namespace: execution.running.Namespace},
		Spec: apiv2.PhysicalContainerExecSpec{ContainerRef: execution.running.Spec.ContainerRef,
			Execution: apiv2.ContainerExecConfig{Command: execution.completion.command + "-replacement"}},
	}
	require.NoError(t, execution.apiClient.Create(ctx, replacement))
	execution.gate.releaseReads()

	waitOutputFilesRemoved(t, ctx, execution.running.Status.StdoutFile, execution.running.Status.StderrFile)
	replacementRunning := waitObjectAssumesStateEx(t, ctx, execution.apiClient, replacement.NamespacedName(), func(current *apiv2.PhysicalContainerExec) (bool, error) {
		return current.UID == replacement.UID && current.Status.Phase == apiv2.ContainerExecPhaseRunning, nil
	})
	require.FileExists(t, replacementRunning.Status.StdoutFile)
	require.NotEqual(t, execution.running.Status.StdoutFile, replacementRunning.Status.StdoutFile)
}
