/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	clientretry "k8s.io/client-go/util/retry"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

type endpointDeletionFailureClient struct {
	ctrl_client.Client
	fail     atomic.Bool
	attempts atomic.Int32
}

type endpointStopFailureClient struct {
	*endpointDeletionFailureClient
	failStop        atomic.Bool
	failLookup      atomic.Bool
	failImageLookup atomic.Bool
	lookupAttempts  atomic.Int32
	// lastObservation holds the monotonicNow stamp of the latest physical resource lookup.
	lastObservation atomic.Int64
}

func (apiClient *endpointStopFailureClient) List(ctx context.Context, list ctrl_client.ObjectList, options ...ctrl_client.ListOption) error {
	fail := false
	switch list.(type) {
	case *apiv2.PhysicalProcessList, *apiv2.PhysicalContainerList, *apiv2.PhysicalContainerNetworkList, *apiv2.PhysicalContainerExecList:
		apiClient.lastObservation.Store(monotonicNow())
		fail = apiClient.failLookup.Load()
	case *apiv2.PhysicalContainerImageList:
		apiClient.lastObservation.Store(monotonicNow())
		fail = apiClient.failImageLookup.Load()
	}
	if fail {
		apiClient.lookupAttempts.Add(1)
		return errors.New("physical resource lookup unavailable")
	}
	return apiClient.Client.List(ctx, list, options...)
}

func (apiClient *endpointStopFailureClient) Patch(
	ctx context.Context, object ctrl_client.Object, patch ctrl_client.Patch, options ...ctrl_client.PatchOption,
) error {
	stopping := false
	switch physical := object.(type) {
	case *apiv2.PhysicalProcess:
		stopping = physical.Spec.Stop
	case *apiv2.PhysicalContainer:
		stopping = physical.Spec.Stop
	}
	if stopping && apiClient.failStop.Load() {
		return errors.New("physical stop request unavailable")
	}
	return apiClient.Client.Patch(ctx, object, patch, options...)
}

func (client *endpointDeletionFailureClient) Delete(
	ctx context.Context, object ctrl_client.Object, options ...ctrl_client.DeleteOption,
) error {
	if _, endpoint := object.(*apiv2.ServiceEndpoint); endpoint && client.fail.Load() {
		client.attempts.Add(1)
		return errors.New("endpoint deletion unavailable")
	}
	return client.Client.Delete(ctx, object, options...)
}

func reconcileTerminalObservationAndWaitForIdle(
	t *testing.T, ctx context.Context, apiClient ctrl_client.Client, decorated *endpointStopFailureClient, logical ctrl_client.Object,
) {
	t.Helper()
	previousRead, previousAttempts := decorated.lastObservation.Load(), decorated.lookupAttempts.Load()
	require.NoError(t, apiClient.Patch(ctx, logical, ctrl_client.RawPatch(types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"terminal-check":"true"}}}`))))
	require.NoError(t, wait.PollUntilContextCancel(ctx, time.Millisecond, false, func(context.Context) (bool, error) {
		failureObserved := !decorated.failLookup.Load() && !decorated.failImageLookup.Load() ||
			decorated.lookupAttempts.Load() > previousAttempts
		return decorated.lastObservation.Load() > previousRead && failureObserved, nil
	}))
	waitControllerIdle(t, ctx, &decorated.lastObservation)
	require.NoError(t, apiClient.Get(ctx, ctrl_client.ObjectKeyFromObject(logical), logical))
}

type endpointCleanupWorkload struct {
	logical          ctrl_client.Object
	physicalResource ctrl_client.Object
	service          *apiv2.LogicalService
}

// Verifies that LogicalProcess withdraws endpoints on exit, forwards a later Stop request to its
// physical process, and preserves its terminal PID and exit code after observing that request.
func TestV2LogicalProcessTerminalHandlerIgnoresLaterStop(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "terminal-process-handler")
	workload := createEndpointCleanupWorkload(t, ctx, client, namespace.Name, "process")
	logical := workload.logical.(*apiv2.LogicalProcess)
	pid, pidErr := process.Int64_ToPidT(*logical.Status.PID)
	require.NoError(t, pidErr)
	testProcessExecutor.SimulateProcessExit(t, pid, 17)
	exited := waitLogicalProcessPhase(t, ctx, logical.NamespacedName(), apiv2.LogicalProcessPhaseExited)
	requireReadyCondition(t, exited.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalProcessReasonCompleted)
	require.Contains(t, apimeta.FindStatusCondition(exited.Status.Conditions, string(apiv2.ConditionReady)).Message, "17")
	waitObjectAssumesState(t, ctx, workload.service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return current.Status.Phase == apiv2.LogicalServicePhaseRunning && !logicalServiceReady(current), nil
	})
	require.NoError(t, client.Patch(ctx, logical, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	observed := waitObjectAssumesState(t, ctx, logical.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
		condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Spec.Stop && condition != nil && condition.ObservedGeneration == current.Generation, nil
	})
	require.Equal(t, apiv2.LogicalProcessPhaseExited, observed.Status.Phase)
	requireReadyCondition(t, observed.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalProcessReasonCompleted)
	require.Equal(t, exited.Status.PID, observed.Status.PID)
	require.Equal(t, exited.Status.ExitCode, observed.Status.ExitCode)
	waitObjectAssumesState(t, ctx, ctrl_client.ObjectKeyFromObject(workload.physicalResource), func(current *apiv2.PhysicalProcess) (bool, error) {
		return current.Spec.Stop, nil
	})
	require.NoError(t, client.Delete(ctx, observed))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, observed)
	require.NoError(t, client.Delete(ctx, namespace))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
}

// Verifies that LogicalContainer preserves terminal exit, runtime failure, and preparation failure
// after observing a later Stop request, and forwards Stop to any physical container.
func TestV2LogicalContainerTerminalHandlerIgnoresLaterStop(t *testing.T) {
	t.Parallel()
	for _, terminal := range []string{"exit", "failed", "preparation"} {
		t.Run(terminal, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			namespace := createActiveV2Namespace(t, ctx, "terminal-container-handler-"+terminal)
			var workload endpointCleanupWorkload
			var logical *apiv2.LogicalContainer
			expectedPhase := apiv2.LogicalContainerPhaseExited
			if terminal == "preparation" {
				expectedPhase = apiv2.LogicalContainerPhaseFailed
				logical = &apiv2.LogicalContainer{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: namespace.Name},
					Spec: apiv2.LogicalContainerSpec{Container: &apiv2.LogicalContainerConfig{
						Image: &apiv2.PhysicalContainerImageConfig{Image: namespace.Name}, Command: []string{"{{"},
					}}}
				require.NoError(t, client.Create(ctx, logical))
			} else {
				workload = createEndpointCleanupWorkload(t, ctx, client, namespace.Name, "container")
				logical = workload.logical.(*apiv2.LogicalContainer)
				if terminal == "failed" {
					expectedPhase = apiv2.LogicalContainerPhaseFailed
					_, removeErr := containerOrchestrator.RemoveContainers(ctx, containers.RemoveContainersOptions{
						Containers: []string{logical.Status.ContainerID}, Force: true,
					})
					require.NoError(t, removeErr)
				} else {
					require.NoError(t, containerOrchestrator.SimulateContainerExit(ctx, logical.Status.ContainerID, 17))
				}
			}
			terminalContainer := waitObjectAssumesState(t, ctx, logical.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
				return current.Status.Phase == expectedPhase, nil
			})
			if expectedPhase == apiv2.LogicalContainerPhaseExited {
				requireReadyCondition(t, terminalContainer.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerReasonCompleted)
				require.Contains(t, apimeta.FindStatusCondition(terminalContainer.Status.Conditions, string(apiv2.ConditionReady)).Message, "17")
			}
			if workload.service != nil {
				waitObjectAssumesState(t, ctx, workload.service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
					return current.Status.Phase == apiv2.LogicalServicePhaseRunning && !logicalServiceReady(current), nil
				})
			}
			require.NoError(t, client.Patch(ctx, logical, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
			observed := waitObjectAssumesState(t, ctx, logical.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
				condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
				return current.Spec.Stop && condition != nil && condition.ObservedGeneration == current.Generation, nil
			})
			require.Equal(t, terminalContainer.Status.Phase, observed.Status.Phase)
			require.Equal(t, terminalContainer.Status.ContainerID, observed.Status.ContainerID)
			require.Equal(t, terminalContainer.Status.ExitCode, observed.Status.ExitCode)
			require.Equal(t, terminalContainer.Status.Conditions[0].Reason, observed.Status.Conditions[0].Reason)
			require.NotEqual(t, string(apiv2.LogicalContainerReasonStopped), observed.Status.Conditions[0].Reason)
			if workload.physicalResource != nil {
				waitObjectAssumesState(t, ctx, ctrl_client.ObjectKeyFromObject(workload.physicalResource), func(current *apiv2.PhysicalContainer) (bool, error) {
					return current.Spec.Stop, nil
				})
			}
			require.NoError(t, client.Delete(ctx, namespace))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
		})
	}
}

func createEndpointCleanupWorkload(
	t *testing.T, ctx context.Context, apiClient ctrl_client.Client, namespace string, kind string,
) endpointCleanupWorkload {
	t.Helper()
	name := types.NamespacedName{Name: "workload", Namespace: namespace}
	binding := apiv2.LogicalServiceBinding{Name: "http", Service: &apiv2.LogicalServiceTemplate{
		Name: "http", LogicalServiceSpec: apiv2.LogicalServiceSpec{Address: "127.0.0.1"},
	}}
	var workload endpointCleanupWorkload
	if kind == "process" {
		logical := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace},
			Spec: apiv2.LogicalProcessSpec{
				Process: &apiv2.LogicalProcessConfig{ExecutablePath: namespace + "-process"},
				Ports:   []apiv2.LogicalProcessPort{{LogicalServiceBinding: binding, Port: 8080}},
			}}
		require.NoError(t, apiClient.Create(ctx, logical))
		running := waitObjectAssumesStateEx(t, ctx, apiClient, name, func(current *apiv2.LogicalProcess) (bool, error) {
			return current.Status.Phase == apiv2.LogicalProcessPhaseRunning, nil
		})
		workload.logical = running
		workload.physicalResource = &apiv2.PhysicalProcess{ObjectMeta: metav1.ObjectMeta{Name: running.Status.PhysicalProcessRef, Namespace: namespace}}
	} else {
		logical := &apiv2.LogicalContainer{ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace},
			Spec: apiv2.LogicalContainerSpec{
				Container: &apiv2.LogicalContainerConfig{Image: &apiv2.PhysicalContainerImageConfig{Image: namespace + "-image"}},
				Ports:     []apiv2.LogicalContainerPort{{LogicalServiceBinding: binding, ContainerPort: 8080}},
			}}
		require.NoError(t, apiClient.Create(ctx, logical))
		running := waitObjectAssumesStateEx(t, ctx, apiClient, name, func(current *apiv2.LogicalContainer) (bool, error) {
			return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
		})
		workload.logical = running
		workload.physicalResource = &apiv2.PhysicalContainer{ObjectMeta: metav1.ObjectMeta{Name: running.Status.PhysicalContainerRef, Namespace: namespace}}
	}
	require.NoError(t, apiClient.Get(ctx, ctrl_client.ObjectKeyFromObject(workload.physicalResource), workload.physicalResource))
	workload.service = waitObjectAssumesStateEx(t, ctx, apiClient, types.NamespacedName{Name: "workload-http", Namespace: namespace},
		func(current *apiv2.LogicalService) (bool, error) {
			return logicalServiceReady(current), nil
		})
	return workload
}

// Verifies that logical endpoint deletion withdraws readiness before physical cleanup completes,
// preserves unrelated endpoints, and allows deletion to finish when a test-owned hold is released.
func TestV2LogicalEndpointDeletionDoesNotWaitForPhysicalCleanup(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"process", "container"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			namespace := createActiveV2Namespace(t, ctx, "endpoint-deletion-"+kind)
			workload := createEndpointCleanupWorkload(t, ctx, client, namespace.Name, kind)
			var initialEndpoints apiv2.ServiceEndpointList
			require.NoError(t, client.List(ctx, &initialEndpoints, ctrl_client.InNamespace(namespace.Name)))
			require.Len(t, initialEndpoints.Items, 1)
			unrelated := &apiv2.ServiceEndpoint{
				ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: namespace.Name},
				Spec: apiv2.ServiceEndpointSpec{ServiceRef: "other-service",
					Addresses: []apiv2.ServiceAddress{{Address: "127.0.0.1", Port: 9000}}},
			}
			require.NoError(t, client.Create(ctx, unrelated))
			const physicalResourceHold = "tests.dcp.microsoft.com/endpoint-cleanup-hold"
			releaseHold := func() {
				cleanupCtx := context.WithoutCancel(ctx)
				require.NoError(t, clientretry.RetryOnConflict(clientretry.DefaultRetry, func() error {
					if getErr := client.Get(cleanupCtx, ctrl_client.ObjectKeyFromObject(workload.physicalResource), workload.physicalResource); getErr != nil {
						return ctrl_client.IgnoreNotFound(getErr)
					}
					workload.physicalResource.SetFinalizers(slices.DeleteFunc(workload.physicalResource.GetFinalizers(), func(finalizer string) bool {
						return finalizer == physicalResourceHold
					}))
					return client.Update(cleanupCtx, workload.physicalResource)
				}))
			}
			t.Cleanup(releaseHold)
			require.NoError(t, clientretry.RetryOnConflict(clientretry.DefaultRetry, func() error {
				if getErr := client.Get(ctx, ctrl_client.ObjectKeyFromObject(workload.physicalResource), workload.physicalResource); getErr != nil {
					return getErr
				}
				workload.physicalResource.SetFinalizers(append(workload.physicalResource.GetFinalizers(), physicalResourceHold))
				return client.Update(ctx, workload.physicalResource)
			}))
			require.NoError(t, client.Delete(ctx, workload.logical))
			require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(pollCtx context.Context) (bool, error) {
				getErr := client.Get(pollCtx, ctrl_client.ObjectKeyFromObject(workload.physicalResource), workload.physicalResource)
				return getErr == nil && !workload.physicalResource.GetDeletionTimestamp().IsZero() &&
					!slices.Contains(workload.physicalResource.GetFinalizers(), apiv2.GroupName+"/physical"+kind+"-reconciler"), getErr
			}))
			waitObjectAssumesState(t, ctx, workload.service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
				return current.Status.Phase == apiv2.LogicalServicePhaseRunning && !logicalServiceReady(current), nil
			})
			var endpoints apiv2.ServiceEndpointList
			require.NoError(t, client.List(ctx, &endpoints, ctrl_client.InNamespace(namespace.Name)))
			require.Len(t, endpoints.Items, 1)
			require.Equal(t, unrelated.UID, endpoints.Items[0].UID)
			require.NoError(t, client.Get(ctx, ctrl_client.ObjectKeyFromObject(workload.logical), workload.logical))
			require.False(t, workload.logical.GetDeletionTimestamp().IsZero())
			releaseHold()
			require.NoError(t, client.Delete(ctx, namespace))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
		})
	}
}

// Verifies that logical workloads withdraw endpoints on normal runtime exit without deleting
// their service or changing its allocated address.
func TestV2LogicalEndpointsWithdrawOnTerminalState(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"process", "container"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			namespace := createActiveV2Namespace(t, ctx, "terminal-endpoints-"+kind)
			workload := createEndpointCleanupWorkload(t, ctx, client, namespace.Name, kind)
			if logical, isProcess := workload.logical.(*apiv2.LogicalProcess); isProcess {
				pid, pidErr := process.Int64_ToPidT(*logical.Status.PID)
				require.NoError(t, pidErr)
				testProcessExecutor.SimulateProcessExit(t, pid, 17)
				waitLogicalProcessPhase(t, ctx, logical.NamespacedName(), apiv2.LogicalProcessPhaseExited)
			} else {
				containerLogical := workload.logical.(*apiv2.LogicalContainer)
				require.NoError(t, containerOrchestrator.SimulateContainerExit(ctx, containerLogical.Status.ContainerID, 17))
				waitObjectAssumesState(t, ctx, containerLogical.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
					return current.Status.Phase == apiv2.LogicalContainerPhaseExited, nil
				})
			}
			service := waitObjectAssumesState(t, ctx, workload.service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
				return current.Status.Phase == apiv2.LogicalServicePhaseRunning && !logicalServiceReady(current), nil
			})
			require.Equal(t, workload.service.UID, service.UID)
			require.Equal(t, workload.service.Status.EffectiveAddresses, service.Status.EffectiveAddresses)
			var endpoints apiv2.ServiceEndpointList
			require.NoError(t, client.List(ctx, &endpoints, ctrl_client.InNamespace(namespace.Name)))
			require.Empty(t, endpoints.Items)
			require.NoError(t, client.Get(ctx, ctrl_client.ObjectKeyFromObject(workload.logical), workload.logical))
			require.True(t, workload.logical.GetDeletionTimestamp().IsZero())
			require.NoError(t, client.Delete(ctx, namespace))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
		})
	}
}
