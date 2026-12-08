/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv1 "github.com/microsoft/dcp/api/v1"
	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/controllers"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/statestore"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that LogicalContainerNetwork waits for an active namespace, delegates session
// creation to an owned PhysicalContainerNetwork, and deletes both the API object and container network.
func TestV2LogicalContainerNetworkControllerDelegatesSessionLifecycle(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	network := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: "v2-logical-network-session"},
		Spec: apiv2.LogicalContainerNetworkSpec{Network: &apiv2.LogicalContainerNetworkConfig{
			IPv6: true, Labels: []commonapi.Label{{Key: "app", Value: "session"}},
		}},
	}
	require.NoError(t, client.Create(ctx, network))
	pending := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return ready != nil && ready.Reason == string(apiv2.LogicalContainerNetworkReasonStarting), nil
	})
	require.Empty(t, pending.Status.PhysicalNetworkRef)
	createActiveV2Namespace(t, ctx, network.Namespace)
	ready := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
	requireReadyCondition(t, ready.Status.Conditions, metav1.ConditionTrue, apiv2.LogicalContainerNetworkReasonReady)
	require.NotEmpty(t, ready.Status.LifecycleKey)
	require.NotEmpty(t, ready.Status.NetworkID)
	require.True(t, ready.Status.IPv6)
	require.False(t, ready.Status.CreatedAt.IsZero())
	physical := &apiv2.PhysicalContainerNetwork{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: network.Namespace, Name: ready.Status.PhysicalNetworkRef}, physical))
	require.True(t, metav1.IsControlledBy(physical, network))
	require.NotNil(t, physical.Spec.Network)
	require.False(t, physical.Spec.Network.RetainRuntimeNetwork)
	require.Equal(t, physical.Status.NetworkID, ready.Status.NetworkID)
	labels := containerNetworkLabels(t, ctx, ready.Status.NetworkName)
	require.Equal(t, "session", labels["app"])
	require.Equal(t, ready.Status.LifecycleKey, labels["com.microsoft.developer.usvc-dev.lifecycle-key"])
	require.NoError(t, client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, network)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, physical)
	waitRuntimeNetworkMissing(t, ctx, ready.Status.NetworkID)
}

// Verifies that LogicalContainerNetwork overrides duplicate lifecycle labels, retains and reuses
// an equivalent persistent network, and delegates replacement when its configuration changes.
func TestV2LogicalContainerNetworkControllerReusesAndReplacesPersistentNetwork(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-network-persistent")
	networkName := namespace.Name + "-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)
	spec := apiv2.LogicalContainerNetworkSpec{
		Mode: apiv2.LogicalContainerNetworkModePersistent, NetworkName: networkName,
		Network: &apiv2.LogicalContainerNetworkConfig{Labels: []commonapi.Label{
			{Key: "b", Value: "2"}, {Key: "a", Value: "1"},
			{Key: "com.microsoft.developer.usvc-dev.lifecycle-key", Value: "caller-first"},
			{Key: "com.microsoft.developer.usvc-dev.lifecycle-key", Value: "caller-last"},
		}},
	}
	first := &apiv2.LogicalContainerNetwork{ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: namespace.Name}, Spec: *spec.DeepCopy()}
	require.NoError(t, client.Create(ctx, first))
	created := waitObjectAssumesState(t, ctx, first.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
	waitResourceLeaseReleased(t, ctx, first)
	labels := containerNetworkLabels(t, ctx, networkName)
	require.Equal(t, created.Status.LifecycleKey, labels["com.microsoft.developer.usvc-dev.lifecycle-key"])
	require.NoError(t, client.Delete(ctx, first))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, first)
	retained, retainedErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{Networks: []string{created.Status.NetworkID}})
	require.NoError(t, retainedErr)
	require.Len(t, retained, 1)
	spec.Network.Labels[0], spec.Network.Labels[1] = spec.Network.Labels[1], spec.Network.Labels[0]
	second := &apiv2.LogicalContainerNetwork{ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: namespace.Name}, Spec: *spec.DeepCopy()}
	require.NoError(t, client.Create(ctx, second))
	reused := waitObjectAssumesState(t, ctx, second.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
	require.Equal(t, created.Status.NetworkID, reused.Status.NetworkID)
	require.Equal(t, created.Status.LifecycleKey, reused.Status.LifecycleKey)
	physical := &apiv2.PhysicalContainerNetwork{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: reused.Status.PhysicalNetworkRef}, physical))
	require.Equal(t, reused.Status.NetworkID, physical.Spec.NetworkID)
	require.Nil(t, physical.Spec.Network)
	require.Equal(t, 1, containerOrchestrator.CreateNetworkCallCount(networkName))
	require.NoError(t, client.Delete(ctx, second))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, second)
	spec.Network.IPv6 = true
	third := &apiv2.LogicalContainerNetwork{ObjectMeta: metav1.ObjectMeta{Name: "third", Namespace: namespace.Name}, Spec: *spec.DeepCopy()}
	require.NoError(t, client.Create(ctx, third))
	replaced := waitObjectAssumesState(t, ctx, third.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
	require.NotEqual(t, created.Status.NetworkID, replaced.Status.NetworkID)
	require.NotEqual(t, created.Status.LifecycleKey, replaced.Status.LifecycleKey)
	require.True(t, replaced.Status.IPv6)
	require.Equal(t, 2, containerOrchestrator.CreateNetworkCallCount(networkName))
	waitRuntimeNetworkMissing(t, ctx, created.Status.NetworkID)
}

// Verifies that LogicalContainerNetwork records namespace workload ownership and releases
// its startup lease before reporting readiness, even without a global workload ID.
func TestV2LogicalContainerNetworkControllerRecordsNamespaceWorkload(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-network-ownership")
	require.NoError(t, retryOnConflict(ctx, namespace.NamespacedName(), func(updateCtx context.Context, current *apiv2.Namespace) error {
		current.Annotations = map[string]string{apiv2.NamespaceWorkloadIDAnnotation: " namespace-network-workload "}
		return client.Update(updateCtx, current)
	}))
	networkName := namespace.Name + "-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)
	network := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerNetworkSpec{
			Mode: apiv2.LogicalContainerNetworkModePersistent, NetworkName: networkName,
			Network: &apiv2.LogicalContainerNetworkConfig{},
		},
	}
	require.NoError(t, client.Create(ctx, network))
	ready := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
	record, recordErr := testStateStore.GetPersistentNetwork(ctx, network.GetLeaseKey())
	require.NoError(t, recordErr)
	require.Equal(t, commonapi.WorkloadID("namespace-network-workload"), record.WorkloadID)
	require.Equal(t, ready.Status.NetworkID, record.NetworkID)
	require.ErrorIs(t, testStateStore.VerifyResourceLeaseHeld(ctx, network, testResourceLeaseOwner), statestore.ErrResourceLeaseNotHeld)
}

type networkHarvestRemovalGate struct {
	containers.ContainerOrchestrator
	networkID string
	entered   chan<- struct{}
	resume    <-chan struct{}
}

func (gate *networkHarvestRemovalGate) RemoveNetworks(
	ctx context.Context, options containers.RemoveNetworksOptions,
) ([]string, error) {
	if slices.Contains(options.Networks, gate.networkID) {
		select {
		case gate.entered <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		select {
		case _, open := <-gate.resume:
			if open {
				return nil, errors.New("unexpected value on network harvest gate")
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return gate.ContainerOrchestrator.RemoveNetworks(ctx, options)
}

// Verifies that LogicalContainerNetwork creates a missing container network during harvest contention,
// defers reuse of an existing container network, and becomes ready after harvest completes.
func TestV2LogicalContainerNetworkControllerMatchesV1HarvestProtection(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	orchestrator, orchestratorErr := ctrl_testutil.NewTestContainerOrchestrator(ctx,
		testutil.NewLogForTesting(t.Name()), ctrl_testutil.TcoOptionNone)
	require.NoError(t, orchestratorErr)
	defer func() { require.NoError(t, orchestrator.Close()) }()
	const namespaceName = "v2-logical-network-harvest"
	const existingNetworkName = namespaceName + "-existing"
	missingProcess := nonExistentProcess(t)
	oldNetworkID, createErr := orchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{
		Name: existingNetworkName,
		Labels: map[string]string{
			controllers.PersistentLabel:              "true",
			controllers.CreatorProcessIdLabel:        fmt.Sprintf("%d", missingProcess.Pid),
			controllers.CreatorProcessStartTimeLabel: missingProcess.IdentityTime.Format(osutil.RFC3339MiliTimestampFormat),
		},
	})
	require.NoError(t, createErr)
	harvestEntered := make(chan struct{}, 1)
	resumeHarvest := make(chan struct{})
	releaseHarvest := sync.OnceFunc(func() { close(resumeHarvest) })
	defer releaseHarvest()
	gate := &networkHarvestRemovalGate{
		ContainerOrchestrator: orchestrator, networkID: oldNetworkID,
		entered: harvestEntered, resume: resumeHarvest,
	}
	// A real startup harvester must encounter a preseeded abandoned network; the shared environment uses a mock harvester.
	serverInfo, _, startupErr := StartAdvancedTestEnvironmentWithOptions(ctx,
		LogicalContainerNetworkController|PhysicalContainerNetworkController,
		t.Name(), t.TempDir(), AdvancedTestEnvironmentOptions{
			ApiServerFlags: ctrl_testutil.ApiServerFlagsNone, ContainerOrchestrator: gate,
		})
	require.NoError(t, startupErr)
	defer func() {
		releaseHarvest()
		shutdownTestEnvironment(t, serverInfo, cancel)
	}()
	select {
	case _, open := <-harvestEntered:
		require.True(t, open)
	case <-ctx.Done():
		require.FailNow(t, "network harvesting did not reach container network removal")
	}
	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespaceName}}
	require.NoError(t, serverInfo.Client.Create(ctx, namespace))
	waitObjectAssumesStateEx(t, ctx, serverInfo.Client, namespace.NamespacedName(), func(current *apiv2.Namespace) (bool, error) {
		return current.Status.Phase == apiv2.NamespacePhaseActive, nil
	})
	existing := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerNetworkSpec{
			Mode: apiv2.LogicalContainerNetworkModePersistent, NetworkName: existingNetworkName,
			Network: &apiv2.LogicalContainerNetworkConfig{},
		},
	}
	require.NoError(t, serverInfo.Client.Create(ctx, existing))
	waiting := waitObjectAssumesStateEx(t, ctx, serverInfo.Client, existing.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return ready != nil && ready.Reason == string(apiv2.LogicalContainerNetworkReasonStarting), nil
	})
	require.Empty(t, waiting.Status.PhysicalNetworkRef)
	missing := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerNetworkSpec{
			Mode: apiv2.LogicalContainerNetworkModePersistent, NetworkName: namespaceName + "-missing",
			Network: &apiv2.LogicalContainerNetworkConfig{},
		},
	}
	require.NoError(t, serverInfo.Client.Create(ctx, missing))
	created := waitObjectAssumesStateEx(t, ctx, serverInfo.Client, missing.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
	require.NotEmpty(t, created.Status.NetworkID)
	require.NoError(t, serverInfo.Client.Get(ctx, existing.NamespacedName(), waiting))
	require.Empty(t, waiting.Status.PhysicalNetworkRef)
	releaseHarvest()
	recovered := waitObjectAssumesStateEx(t, ctx, serverInfo.Client, existing.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
	require.NotEqual(t, oldNetworkID, recovered.Status.NetworkID)
}

type namespaceWorkloadFailureReader struct {
	ctrl_client.Reader
	namespaceName string
	fail          atomic.Bool
	failures      atomic.Uint32
}

func (reader *namespaceWorkloadFailureReader) Get(
	ctx context.Context, key ctrl_client.ObjectKey, obj ctrl_client.Object, opts ...ctrl_client.GetOption,
) error {
	if _, isNamespace := obj.(*apiv2.Namespace); isNamespace && key.Name == reader.namespaceName && reader.fail.Load() {
		reader.failures.Add(1)
		return errors.New("namespace workload lookup unavailable")
	}
	return reader.Reader.Get(ctx, key, obj, opts...)
}

// Verifies that LogicalContainerNetwork adopts an unmanaged persistent container network without
// replacing it or applying desired labels and IPv6 configuration.
func TestV2LogicalContainerNetworkControllerAdoptsUnmanagedNetwork(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-network-unmanaged")
	networkName := namespace.Name + "-runtime"
	networkID, createErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: networkName})
	require.NoError(t, createErr)
	removeRuntimeNetworkOnCleanup(t, networkName)
	network := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerNetworkSpec{
			Mode: apiv2.LogicalContainerNetworkModePersistent, NetworkName: networkName, LifecycleKey: "desired",
			Network: &apiv2.LogicalContainerNetworkConfig{IPv6: true, Labels: []commonapi.Label{{Key: "app", Value: "desired"}}},
		},
	}
	require.NoError(t, client.Create(ctx, network))
	adopted := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
	require.Equal(t, networkID, adopted.Status.NetworkID)
	require.Empty(t, adopted.Status.LifecycleKey)
	require.False(t, adopted.Status.IPv6)
	require.NotContains(t, containerNetworkLabels(t, ctx, networkName), "app")
	require.Equal(t, 1, containerOrchestrator.CreateNetworkCallCount(networkName))
	require.NoError(t, client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, network)
	retained, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{Networks: []string{networkID}})
	require.NoError(t, inspectErr)
	require.Len(t, retained, 1)
}

// Verifies that LogicalContainerNetwork existing mode retries a missing container network, tracks it
// when it appears, and never creates or removes the referenced container network.
func TestV2LogicalContainerNetworkControllerObservesExistingNetwork(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-network-existing")
	networkName := namespace.Name + "-runtime"
	network := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: namespace.Name},
		Spec:       apiv2.LogicalContainerNetworkSpec{Mode: apiv2.LogicalContainerNetworkModeExisting, NetworkName: networkName},
	}
	require.NoError(t, client.Create(ctx, network))
	waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return ready != nil && ready.Reason == string(apiv2.LogicalContainerNetworkReasonStarting), nil
	})
	require.Zero(t, containerOrchestrator.CreateNetworkCallCount(networkName))
	networkID, createErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: networkName})
	require.NoError(t, createErr)
	removeRuntimeNetworkOnCleanup(t, networkName)
	ready := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
	require.Equal(t, networkID, ready.Status.NetworkID)
	require.NoError(t, client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, network)
	retained, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{Networks: []string{networkID}})
	require.NoError(t, inspectErr)
	require.Len(t, retained, 1)
	require.Equal(t, 1, containerOrchestrator.CreateNetworkCallCount(networkName))
}

// Verifies that LogicalContainer declares its physical resource from a pending network's published reference,
// while PhysicalContainerReconciler waits for the container network to be ready and owns attachment requests.
func TestV2LogicalContainerControllerRealizesNetworkAttachments(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-network-attachments")
	networkName := namespace.Name + "-runtime"
	unblockCreate := containerOrchestrator.BlockCreateNetwork(networkName)
	defer unblockCreate()
	network := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: namespace.Name},
		Spec:       apiv2.LogicalContainerNetworkSpec{NetworkName: networkName, Network: &apiv2.LogicalContainerNetworkConfig{}},
	}
	require.NoError(t, client.Create(ctx, network))
	container := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerSpec{
			ContainerName: namespace.Name + "-container",
			Container: &apiv2.LogicalContainerConfig{
				Image:    &apiv2.PhysicalContainerImageConfig{Image: "logical-network-attachments-image"},
				Networks: []apiv2.LogicalContainerNetworkConnectionConfig{{NetworkRef: namespace.Name + "/" + network.Name, Aliases: []string{"app"}}},
			},
		},
	}
	require.NoError(t, client.Create(ctx, container))
	pendingNetwork := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.PhysicalNetworkRef != "", nil
	})
	require.Equal(t, apiv2.LogicalContainerNetworkPhasePending, pendingNetwork.Status.Phase)
	requireReadyCondition(t, pendingNetwork.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerNetworkReasonStarting)
	pending := waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.PhysicalContainerRef != "", nil
	})
	require.Equal(t, apiv2.LogicalContainerPhasePending, pending.Status.Phase)
	require.Zero(t, containerOrchestrator.CreateContainerCallCount(container.Spec.ContainerName))
	image := waitPhysicalContainerImagePhase(t, ctx,
		types.NamespacedName{Namespace: namespace.Name, Name: "logical-" + string(container.UID)},
		apiv2.PhysicalContainerImagePhaseReady)
	require.True(t, metav1.IsControlledBy(image, container))
	require.NotEmpty(t, image.Status.ImageID)
	require.Equal(t, 1, containerOrchestrator.PullImageCallCount(container.Spec.Container.Image.Image))
	physicalName := types.NamespacedName{Namespace: namespace.Name, Name: pending.Status.PhysicalContainerRef}
	waiting := waitObjectAssumesState(t, ctx, physicalName, func(current *apiv2.PhysicalContainer) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return ready != nil && ready.Reason == string(apiv2.PhysicalContainerReasonDependenciesNotReady), nil
	})
	require.Equal(t, []apiv2.ContainerNetworkConnectionConfig{{NetworkRef: pendingNetwork.Status.PhysicalNetworkRef, Aliases: []string{"app"}}}, waiting.Spec.Container.Networks)
	require.Zero(t, containerOrchestrator.CreateContainerCallCount(container.Spec.ContainerName))
	unblockCreate()
	running := waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
	})
	readyNetwork := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return slices.Contains(current.Status.ContainerIDs, running.Status.ContainerID), nil
	})
	require.Equal(t, pendingNetwork.Status.PhysicalNetworkRef, readyNetwork.Status.PhysicalNetworkRef)
	physical := &apiv2.PhysicalContainer{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: running.Status.PhysicalContainerRef}, physical))
	require.Equal(t, image.Name, physical.Spec.Container.ImageRef)
	require.Equal(t, []apiv2.ContainerNetworkConnectionConfig{{NetworkRef: readyNetwork.Status.PhysicalNetworkRef, Aliases: []string{"app"}}}, physical.Spec.Container.Networks)
	connections := &apiv2.PhysicalContainerNetworkConnectionList{}
	// Running is projected before a later physical reconciliation creates the connection requests.
	connectionsErr := wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(pollCtx context.Context) (bool, error) {
		if listErr := client.List(pollCtx, connections, ctrl_client.InNamespace(namespace.Name)); listErr != nil {
			return false, listErr
		}
		return len(connections.Items) == 1, nil
	})
	require.NoError(t, connectionsErr)
	require.Len(t, connections.Items, 1)
	require.True(t, metav1.IsControlledBy(&connections.Items[0], physical))
	require.Equal(t, readyNetwork.Status.PhysicalNetworkRef, connections.Items[0].Spec.NetworkRef)
	inspected, inspectErr := containerOrchestrator.InspectContainers(ctx, containers.InspectContainersOptions{Containers: []string{running.Status.ContainerID}})
	require.NoError(t, inspectErr)
	require.Len(t, inspected, 1)
	require.Len(t, inspected[0].Networks, 1)
	require.Equal(t, readyNetwork.Status.NetworkID, inspected[0].Networks[0].Id)
	require.Equal(t, []string{"app"}, inspected[0].Networks[0].Aliases)
	waitRuntimeContainerNetworkMembership(t, ctx, readyNetwork.Status.NetworkID, running.Status.ContainerID, true)
	require.NoError(t, client.Delete(ctx, container))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, container)
	_, removedErr := containerOrchestrator.InspectContainers(ctx, containers.InspectContainersOptions{Containers: []string{running.Status.ContainerID}})
	require.ErrorIs(t, removedErr, containers.ErrNotFound)
	waitRuntimeContainerNetworkMembership(t, ctx, readyNetwork.Status.NetworkID, running.Status.ContainerID, false)
	require.NoError(t, client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, network)
	waitRuntimeNetworkMissing(t, ctx, readyNetwork.Status.NetworkID)
}

// Verifies that LogicalContainer checks every logical network before waiting for a physical resource
// reference, rejects a later failed network, and releases its creation lease without physical creation.
func TestV2LogicalContainerControllerRejectsFailedNetwork(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-container-failed-network")
	networkName := namespace.Name + "-network"
	_, createErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: networkName})
	require.NoError(t, createErr)
	removeRuntimeNetworkOnCleanup(t, networkName)
	network := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerNetworkSpec{NetworkName: networkName,
			Network: &apiv2.LogicalContainerNetworkConfig{}},
	}
	require.NoError(t, client.Create(ctx, network))
	failedNetwork := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseFailed, nil
	})
	require.NotEmpty(t, failedNetwork.Status.PhysicalNetworkRef)
	waitingNetwork := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "waiting-network", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerNetworkSpec{
			Mode: apiv2.LogicalContainerNetworkModeExisting, NetworkName: namespace.Name + "-absent",
		},
	}
	require.NoError(t, client.Create(ctx, waitingNetwork))
	container := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerSpec{
			Mode: apiv2.LogicalContainerModePersistent, ContainerName: namespace.Name + "-container",
			Container: &apiv2.LogicalContainerConfig{
				Image: &apiv2.PhysicalContainerImageConfig{Image: "failed-network-container-image"},
				Networks: []apiv2.LogicalContainerNetworkConnectionConfig{
					{NetworkRef: waitingNetwork.Name}, {NetworkRef: network.Name},
				},
			},
		},
	}
	require.NoError(t, client.Create(ctx, container))
	failed := waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseFailed, nil
	})
	requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerReasonFailedToStart)
	require.Contains(t, apimeta.FindStatusCondition(failed.Status.Conditions, string(apiv2.ConditionReady)).Message, network.Name)
	require.Empty(t, failed.Status.PhysicalContainerRef)
	var physicals apiv2.PhysicalContainerList
	require.NoError(t, client.List(ctx, &physicals, ctrl_client.InNamespace(namespace.Name)))
	require.Empty(t, physicals.Items)
	require.Zero(t, containerOrchestrator.CreateContainerCallCount(container.Spec.ContainerName))
	require.ErrorIs(t, testStateStore.VerifyResourceLeaseHeld(ctx, container, testResourceLeaseOwner), statestore.ErrResourceLeaseNotHeld)
	require.NoError(t, client.Delete(ctx, container))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, container)
	require.NoError(t, client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, network)
}

// Verifies that LogicalContainer observes a terminal network failure while its image
// is pending, releases its startup lease, and does not resume when the reference is replaced.
func TestV2LogicalContainerControllerFailsStartupWhenReferencedResourceFails(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-failed-reference-network")
	dependencyName := namespace.Name + "-dependency"
	imageName := namespace.Name + "-image"
	releaseImage := containerOrchestrator.BlockPullImage(imageName)
	defer releaseImage()
	networkID, createErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: dependencyName})
	require.NoError(t, createErr)
	removeRuntimeNetworkOnCleanup(t, dependencyName)
	releaseCreation := containerOrchestrator.BlockCreateNetwork(dependencyName)
	defer releaseCreation()
	network := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerNetworkSpec{NetworkName: dependencyName,
			Network: &apiv2.LogicalContainerNetworkConfig{}},
	}
	require.NoError(t, client.Create(ctx, network))
	pendingNetwork := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.PhysicalNetworkRef != "", nil
	})
	replacement := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: pendingNetwork.Status.PhysicalNetworkRef, Namespace: namespace.Name},
		Spec:       apiv2.PhysicalContainerNetworkSpec{NetworkID: networkID},
	}
	container := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerSpec{
			Mode: apiv2.LogicalContainerModePersistent, ContainerName: namespace.Name + "-container",
			Container: &apiv2.LogicalContainerConfig{
				Image:    &apiv2.PhysicalContainerImageConfig{Image: imageName},
				Networks: []apiv2.LogicalContainerNetworkConnectionConfig{{NetworkRef: network.Name}},
			},
		},
	}
	require.NoError(t, client.Create(ctx, container))
	pending := waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.PhysicalContainerRef != "", nil
	})
	physicalName := types.NamespacedName{Namespace: namespace.Name, Name: pending.Status.PhysicalContainerRef}
	waitObjectAssumesState(t, ctx, physicalName, func(current *apiv2.PhysicalContainer) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return ready != nil && ready.Reason == string(apiv2.PhysicalContainerReasonDependenciesNotReady) &&
			strings.Contains(ready.Message, "PhysicalContainerImage"), nil
	})
	require.NoError(t, testStateStore.VerifyResourceLeaseHeld(ctx, container, testResourceLeaseOwner))
	releaseCreation()
	failed := waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseFailed, nil
	})
	requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerReasonFailedToStart)
	failure := apimeta.FindStatusCondition(failed.Status.Conditions, string(apiv2.ConditionReady))
	require.Contains(t, failure.Message, string(apiv2.PhysicalContainerReasonDependencyFailed))
	require.Contains(t, failure.Message, "PhysicalContainerNetwork")
	require.Contains(t, failure.Message, "CreateFailed")
	require.Empty(t, failed.Status.ContainerID)
	require.Zero(t, containerOrchestrator.CreateContainerCallCount(container.Spec.ContainerName))
	require.ErrorIs(t, testStateStore.VerifyResourceLeaseHeld(ctx, container, testResourceLeaseOwner), statestore.ErrResourceLeaseNotHeld)
	_, recordErr := testStateStore.GetPersistentContainer(ctx, container.GetLeaseKey())
	require.ErrorIs(t, recordErr, statestore.ErrPersistentContainerNotFound)
	releaseImage()
	waitObjectAssumesState(t, ctx, types.NamespacedName{Namespace: namespace.Name, Name: failed.Status.ImageRef},
		func(current *apiv2.PhysicalContainerImage) (bool, error) {
			return current.Status.Phase == apiv2.PhysicalContainerImagePhaseReady, nil
		})
	require.NoError(t, client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, network)
	require.NoError(t, client.Create(ctx, replacement))
	waitPhysicalContainerNetworkPhase(t, ctx, replacement.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	require.NoError(t, retryOnConflict(ctx, container.NamespacedName(), func(updateCtx context.Context, current *apiv2.LogicalContainer) error {
		current.Spec.Stop = true
		return client.Update(updateCtx, current)
	}))
	waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Spec.Stop && current.Status.Phase == apiv2.LogicalContainerPhaseFailed &&
			ready != nil && ready.ObservedGeneration == current.Generation, nil
	})
	stillFailed := &apiv2.PhysicalContainer{}
	require.NoError(t, client.Get(ctx, physicalName, stillFailed))
	require.False(t, stillFailed.Spec.Stop)
	require.Equal(t, apiv2.PhysicalContainerPhaseFailed, stillFailed.Status.Phase)
	requireReadyCondition(t, stillFailed.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerReasonDependencyFailed)
	require.Empty(t, stillFailed.Status.ContainerID)
	require.Zero(t, containerOrchestrator.CreateContainerCallCount(container.Spec.ContainerName))
	require.NoError(t, client.Delete(ctx, container))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, container)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, stillFailed)
}

// Verifies that LogicalContainer preserves adopted persistent container attachments even when
// its creation configuration references a logical network that has not been realized.
func TestV2LogicalContainerControllerPreservesAdoptedNetworkAttachments(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-network-adoption")
	containerName := namespace.Name + "-container"
	containerID := runExistingTestContainer(t, ctx, containerName, "logical-network-adopted-image")
	container := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerSpec{
			Mode: apiv2.LogicalContainerModePersistent, ContainerName: containerName,
			Container: &apiv2.LogicalContainerConfig{ImageRef: "unused-image",
				Networks: []apiv2.LogicalContainerNetworkConnectionConfig{{NetworkRef: "unrealized-network"}}},
		},
	}
	require.NoError(t, client.Create(ctx, container))
	running := waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
	})
	require.Equal(t, containerID, running.Status.ContainerID)
	physical := &apiv2.PhysicalContainer{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: running.Status.PhysicalContainerRef}, physical))
	require.Equal(t, containerID, physical.Spec.ContainerID)
	require.Nil(t, physical.Spec.Container)
	var connections apiv2.PhysicalContainerNetworkConnectionList
	require.NoError(t, client.List(ctx, &connections, ctrl_client.InNamespace(namespace.Name)))
	require.Empty(t, connections.Items)
}

// Verifies that LogicalContainerNetwork processes deletion after an in-flight bounded lookup,
// releasing its creation lease without registering a pre-existing container network before handoff.
func TestV2LogicalContainerNetworkControllerDeletesAfterBoundedLookup(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-network-lookup")
	require.NoError(t, retryOnConflict(ctx, namespace.NamespacedName(), func(updateCtx context.Context, current *apiv2.Namespace) error {
		current.Annotations = map[string]string{apiv2.NamespaceWorkloadIDAnnotation: "canceled-network-workload"}
		return client.Update(updateCtx, current)
	}))
	networkName := namespace.Name + "-runtime"
	existingID, createErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: networkName})
	require.NoError(t, createErr)
	removeRuntimeNetworkOnCleanup(t, networkName)
	releaseInspect := containerOrchestrator.BlockInspectNetwork(networkName)
	defer releaseInspect()
	blocked := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "blocked", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerNetworkSpec{
			Mode: apiv2.LogicalContainerNetworkModePersistent, NetworkName: networkName,
			Network: &apiv2.LogicalContainerNetworkConfig{},
		},
	}
	require.NoError(t, client.Create(ctx, blocked))
	waitInspectNetworkCallCount(t, ctx, containerOrchestrator, networkName, 1)
	var physicals apiv2.PhysicalContainerNetworkList
	require.NoError(t, client.List(ctx, &physicals, ctrl_client.InNamespace(namespace.Name)))
	require.Empty(t, physicals.Items)
	require.NoError(t, client.Delete(ctx, blocked))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, blocked)
	require.NoError(t, client.List(ctx, &physicals, ctrl_client.InNamespace(namespace.Name)))
	require.Empty(t, physicals.Items)
	require.ErrorIs(t, testStateStore.VerifyResourceLeaseHeld(ctx, blocked, testResourceLeaseOwner), statestore.ErrResourceLeaseNotHeld)
	_, recordErr := testStateStore.GetPersistentNetwork(ctx, blocked.GetLeaseKey())
	require.ErrorIs(t, recordErr, statestore.ErrPersistentNetworkNotFound)
	releaseInspect()
	remaining, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{Networks: []string{existingID}})
	require.NoError(t, inspectErr)
	require.Len(t, remaining, 1)
	require.Equal(t, existingID, remaining[0].Id)
}

// Verifies that LogicalContainerNetwork retains its physical resource API object while physical deletion
// settles in-flight creation, then records retained ownership before releasing its hold and lease.
func TestV2LogicalContainerNetworkControllerSettlesPersistenceDuringDeletion(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-network-delete-settle")
	require.NoError(t, retryOnConflict(ctx, namespace.NamespacedName(), func(updateCtx context.Context, current *apiv2.Namespace) error {
		current.Annotations = map[string]string{apiv2.NamespaceWorkloadIDAnnotation: "logical-network-workload"}
		return client.Update(updateCtx, current)
	}))
	networkName := namespace.Name + "-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)
	unblockCreate := containerOrchestrator.BlockCreateNetwork(networkName)
	defer unblockCreate()
	network := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "persistent", Namespace: namespace.Name},
		Spec:       apiv2.LogicalContainerNetworkSpec{Mode: apiv2.LogicalContainerNetworkModePersistent, NetworkName: networkName, Network: &apiv2.LogicalContainerNetworkConfig{}},
	}
	require.NoError(t, client.Create(ctx, network))
	require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(context.Context) (bool, error) {
		return containerOrchestrator.CreateNetworkCallCount(networkName) == 1, nil
	}))
	require.NoError(t, testStateStore.VerifyResourceLeaseHeld(ctx, network, testResourceLeaseOwner))
	require.NoError(t, client.Delete(ctx, network))
	physicalName := types.NamespacedName{Namespace: namespace.Name, Name: "logical-" + string(network.UID)}
	physical := waitObjectAssumesState(t, ctx, physicalName, func(current *apiv2.PhysicalContainerNetwork) (bool, error) {
		return !current.DeletionTimestamp.IsZero(), nil
	})
	require.Contains(t, physical.Finalizers, controllers.LogicalPhysicalHoldFinalizer)
	require.NotEmpty(t, physical.Finalizers)
	deleting := &apiv2.LogicalContainerNetwork{}
	require.NoError(t, client.Get(ctx, network.NamespacedName(), deleting))
	require.Contains(t, deleting.Finalizers, apiv2.GroupName+"/logicalcontainernetwork-reconciler")
	require.NoError(t, testStateStore.VerifyResourceLeaseHeld(ctx, network, testResourceLeaseOwner))
	_, missingRecordErr := testStateStore.GetPersistentNetwork(ctx, network.GetLeaseKey())
	require.ErrorIs(t, missingRecordErr, statestore.ErrPersistentNetworkNotFound)
	unblockCreate()
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, network)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, physical)
	record, recordErr := testStateStore.GetPersistentNetwork(ctx, network.GetLeaseKey())
	require.NoError(t, recordErr)
	require.Equal(t, commonapi.WorkloadID("logical-network-workload"), record.WorkloadID)
	require.Equal(t, networkName, record.NetworkName)
	require.ErrorIs(t, testStateStore.VerifyResourceLeaseHeld(ctx, network, testResourceLeaseOwner), statestore.ErrResourceLeaseNotHeld)
	retained, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{Networks: []string{record.NetworkID}})
	require.NoError(t, inspectErr)
	require.Len(t, retained, 1)
	require.Equal(t, 1, containerOrchestrator.CreateNetworkCallCount(networkName))
}

// Verifies that LogicalContainerNetwork observes creation completed after physical resource deletion is requested
// and records retained workload ownership before releasing its creation lease.
func TestV2LogicalContainerNetworkControllerRecordsCreationAfterPhysicalDeletionRequest(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-network-physical-delete-create")
	require.NoError(t, retryOnConflict(ctx, namespace.NamespacedName(), func(updateCtx context.Context, current *apiv2.Namespace) error {
		current.Annotations = map[string]string{apiv2.NamespaceWorkloadIDAnnotation: "physical-delete-network-workload"}
		return client.Update(updateCtx, current)
	}))
	networkName := namespace.Name + "-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)
	unblockCreate := containerOrchestrator.BlockCreateNetwork(networkName)
	defer unblockCreate()
	network := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "persistent", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerNetworkSpec{
			Mode: apiv2.LogicalContainerNetworkModePersistent, NetworkName: networkName,
			Network: &apiv2.LogicalContainerNetworkConfig{},
		},
	}
	require.NoError(t, client.Create(ctx, network))
	require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(context.Context) (bool, error) {
		return containerOrchestrator.CreateNetworkCallCount(networkName) == 1, nil
	}))
	physicalName := types.NamespacedName{Namespace: namespace.Name, Name: "logical-" + string(network.UID)}
	physical := &apiv2.PhysicalContainerNetwork{}
	require.NoError(t, client.Get(ctx, physicalName, physical))
	require.NoError(t, client.Delete(ctx, physical))
	unblockCreate()
	waitResourceLeaseReleased(t, ctx, network)
	record, recordErr := testStateStore.GetPersistentNetwork(ctx, network.GetLeaseKey())
	require.NoError(t, recordErr)
	require.Equal(t, commonapi.WorkloadID("physical-delete-network-workload"), record.WorkloadID)
	require.Equal(t, networkName, record.NetworkName)
	require.NotEmpty(t, record.NetworkID)
	observed := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.NetworkID == record.NetworkID, nil
	})
	require.Equal(t, apiv2.LogicalContainerNetworkPhasePending, observed.Status.Phase)
	requireReadyCondition(t, observed.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerNetworkReasonStarting)
	require.NoError(t, client.Get(ctx, physicalName, physical))
	require.Equal(t, record.NetworkID, physical.Status.NetworkID)
	require.Equal(t, apiv2.PhysicalContainerNetworkPhasePending, physical.Status.Phase)
	require.Contains(t, physical.Finalizers, controllers.LogicalPhysicalHoldFinalizer)
	require.Equal(t, 1, containerOrchestrator.CreateNetworkCallCount(networkName))
	require.NoError(t, client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, network)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, physical)
	retained, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{Networks: []string{record.NetworkID}})
	require.NoError(t, inspectErr)
	require.Len(t, retained, 1)
}

// Verifies that LogicalContainerNetwork serializes same-process startups sharing a container network
// name, retains the first startup's lease, and reuses its network after ownership settlement.
func TestV2LogicalContainerNetworkControllerSerializesSameProcessStartups(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-network-lease")
	require.NoError(t, retryOnConflict(ctx, namespace.NamespacedName(), func(updateCtx context.Context, current *apiv2.Namespace) error {
		current.Annotations = map[string]string{apiv2.NamespaceWorkloadIDAnnotation: "shared-network-workload"}
		return client.Update(updateCtx, current)
	}))
	networkName := namespace.Name + "-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)
	releaseCreate := containerOrchestrator.BlockCreateNetwork(networkName)
	defer releaseCreate()
	v1Network := &apiv1.ContainerNetwork{Spec: apiv1.ContainerNetworkSpec{NetworkName: networkName}}
	first := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: namespace.Name},
		Spec:       apiv2.LogicalContainerNetworkSpec{Mode: apiv2.LogicalContainerNetworkModePersistent, NetworkName: networkName, Network: &apiv2.LogicalContainerNetworkConfig{}},
	}
	require.NoError(t, client.Create(ctx, first))
	waitCreateNetworkCallCount(t, ctx, networkName, 1)
	require.NoError(t, testStateStore.VerifyResourceLeaseHeld(ctx, v1Network, testResourceLeaseOwner))
	second := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: namespace.Name},
		Spec:       *first.Spec.DeepCopy(),
	}
	require.NoError(t, client.Create(ctx, second))
	pending := waitObjectAssumesState(t, ctx, second.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return ready != nil && (ready.Reason == string(apiv2.LogicalContainerNetworkReasonStarting) || current.Status.PhysicalNetworkRef != ""), nil
	})
	requireReadyCondition(t, pending.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerNetworkReasonStarting)
	require.Empty(t, pending.Status.PhysicalNetworkRef)
	require.Equal(t, 1, containerOrchestrator.CreateNetworkCallCount(networkName))
	require.NoError(t, testStateStore.VerifyResourceLeaseHeld(ctx, first, testResourceLeaseOwner))
	releaseCreate()
	firstReady := waitObjectAssumesState(t, ctx, first.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
	secondReady := waitObjectAssumesState(t, ctx, second.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
	require.NotEmpty(t, firstReady.Status.NetworkID)
	require.Equal(t, firstReady.Status.NetworkID, secondReady.Status.NetworkID)
	require.NotEqual(t, firstReady.Status.PhysicalNetworkRef, secondReady.Status.PhysicalNetworkRef)
	require.Equal(t, 1, containerOrchestrator.CreateNetworkCallCount(networkName))
	record, recordErr := testStateStore.GetPersistentNetwork(ctx, v1Network.GetLeaseKey())
	require.NoError(t, recordErr)
	require.Equal(t, firstReady.Status.NetworkID, record.NetworkID)
	require.Equal(t, commonapi.WorkloadID("shared-network-workload"), record.WorkloadID)
	require.ErrorIs(t, testStateStore.VerifyResourceLeaseHeld(ctx, second, testResourceLeaseOwner), statestore.ErrResourceLeaseNotHeld)
}

type observedV1NetworkClient struct {
	ctrl_client.Client
	networkName string
	reads       atomic.Uint32
}

func (observer *observedV1NetworkClient) Get(
	ctx context.Context, key ctrl_client.ObjectKey, object ctrl_client.Object, options ...ctrl_client.GetOption,
) error {
	getErr := observer.Client.Get(ctx, key, object, options...)
	if _, isNetwork := object.(*apiv1.ContainerNetwork); isNetwork && key.Name == observer.networkName && getErr == nil {
		observer.reads.Add(1)
	}
	return getErr
}

// Verifies that a V1 persistent network waits for a same-process V2 creation lease, then shares
// the created container network without releasing the pending startup's lease or workload record.
func TestV2LogicalContainerNetworkControllerSerializesV1Startup(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	const networkName = "v2-logical-network-v1-lease-runtime"
	var observer *observedV1NetworkClient
	// A nonempty global workload ID makes both V1 and V2 exercise persistent-network ownership.
	serverInfo, environmentInfo, startupErr := StartTestEnvironmentWithOptions(t, ctx,
		NetworkController|LogicalContainerNetworkController|PhysicalContainerNetworkController, t.Name(), t.TempDir(),
		TestEnvironmentOptions{
			WorkloadID: "mixed-network-workload",
			DecorateAPIClient: func(apiClient ctrl_client.Client) ctrl_client.Client {
				observer = &observedV1NetworkClient{Client: apiClient, networkName: "v1-network"}
				return observer
			},
		})
	require.NoError(t, startupErr)
	orchestrator, isTestOrchestrator := serverInfo.ContainerOrchestrator.(*ctrl_testutil.TestContainerOrchestrator)
	require.True(t, isTestOrchestrator)
	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "v2-logical-network-v1-lease"}}
	require.NoError(t, serverInfo.Client.Create(ctx, namespace))
	waitObjectAssumesStateEx(t, ctx, serverInfo.Client, namespace.NamespacedName(), func(current *apiv2.Namespace) (bool, error) {
		return current.Status.Phase == apiv2.NamespacePhaseActive, nil
	})
	releaseCreate := orchestrator.BlockCreateNetwork(networkName)
	defer releaseCreate()
	logical := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerNetworkSpec{
			Mode: apiv2.LogicalContainerNetworkModePersistent, NetworkName: networkName,
			Network: &apiv2.LogicalContainerNetworkConfig{},
		},
	}
	require.NoError(t, serverInfo.Client.Create(ctx, logical))
	require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(context.Context) (bool, error) {
		return orchestrator.CreateNetworkCallCount(networkName) == 1, nil
	}))
	v1Network := &apiv1.ContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: observer.networkName},
		Spec:       apiv1.ContainerNetworkSpec{Mode: apiv1.ContainerNetworkModePersistent, NetworkName: networkName},
	}
	require.NoError(t, serverInfo.Client.Create(ctx, v1Network))
	require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(context.Context) (bool, error) {
		// V1 publishes no status while waiting for a lease, so observe a read after its initial reconciliations.
		return observer.reads.Load() >= 3 || orchestrator.CreateNetworkCallCount(networkName) > 1, nil
	}))
	require.Equal(t, 1, orchestrator.CreateNetworkCallCount(networkName))
	require.NoError(t, environmentInfo.StateStore.VerifyResourceLeaseHeld(ctx, logical, environmentInfo.ResourceLeaseOwner))
	releaseCreate()
	ready := waitObjectAssumesStateEx(t, ctx, serverInfo.Client, logical.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
	running := ensureNetworkCreatedEx(t, ctx, serverInfo.Client, serverInfo.ContainerOrchestrator, v1Network)
	require.Equal(t, ready.Status.NetworkID, running.Status.ID)
	require.Equal(t, 1, orchestrator.CreateNetworkCallCount(networkName))
	record, recordErr := environmentInfo.StateStore.GetPersistentNetwork(ctx, logical.GetLeaseKey())
	require.NoError(t, recordErr)
	require.Equal(t, ready.Status.NetworkID, record.NetworkID)
	require.Equal(t, commonapi.WorkloadID("mixed-network-workload"), record.WorkloadID)
	require.ErrorIs(t, environmentInfo.StateStore.VerifyResourceLeaseHeld(ctx, logical, environmentInfo.ResourceLeaseOwner), statestore.ErrResourceLeaseNotHeld)
	require.NoError(t, serverInfo.Client.Delete(ctx, v1Network))
	ctrl_testutil.WaitObjectDeleted(t, ctx, serverInfo.Client, v1Network)
	retainedRecord, retainedErr := environmentInfo.StateStore.GetPersistentNetwork(ctx, logical.GetLeaseKey())
	require.NoError(t, retainedErr)
	require.Equal(t, record, retainedRecord)
}

// Verifies that LogicalContainerNetwork reports physical creation failure and preserves
// the unrelated runtime network causing it through logical deletion.
func TestV2LogicalContainerNetworkControllerReportsPhysicalCreationFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-network-failure")
	networkName := namespace.Name + "-runtime"
	network := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: namespace.Name},
		Spec:       apiv2.LogicalContainerNetworkSpec{NetworkName: networkName, Network: &apiv2.LogicalContainerNetworkConfig{}},
	}
	existingID, collisionErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: networkName})
	require.NoError(t, collisionErr)
	removeRuntimeNetworkOnCleanup(t, networkName)
	require.NoError(t, client.Create(ctx, network))
	failed := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseFailed, nil
	})
	requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerNetworkReasonFailedToStart)
	require.Contains(t, apimeta.FindStatusCondition(failed.Status.Conditions, string(apiv2.ConditionReady)).Message, "CreateFailed")
	require.NoError(t, client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, network)
	foreign, foreignErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{Networks: []string{networkName}})
	require.NoError(t, foreignErr)
	require.Len(t, foreign, 1)
	require.Equal(t, existingID, foreign[0].Id)
}

// Verifies that namespace cleanup waits for the logical and physical network finalizers
// and removes a session container network without relying on namespace readiness during deletion.
func TestV2LogicalContainerNetworkControllerCleansUpNamespace(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-network-namespace-cleanup")
	network := &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: namespace.Name},
		Spec:       apiv2.LogicalContainerNetworkSpec{Network: &apiv2.LogicalContainerNetworkConfig{}},
	}
	require.NoError(t, client.Create(ctx, network))
	ready := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
	require.NoError(t, client.Delete(ctx, namespace))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, network)
	waitRuntimeNetworkMissing(t, ctx, ready.Status.NetworkID)
}
