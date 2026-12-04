/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/controllers"
	"github.com/microsoft/dcp/internal/containers"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/slices"
	"github.com/microsoft/dcp/pkg/testutil"
)

func TestV2PhysicalContainerNetworkControllerCreatesNetwork(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-create")
	networkName := "v2-pcn-created-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "created-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{
				NetworkName: networkName,
				IPv6:        true,
				Labels: []commonapi.Label{
					{Key: "test-label", Value: "test-value"},
					{Key: "com.microsoft.developer.usvc-dev.uid", Value: "caller-value"},
					{Key: controllers.PersistentLabel, Value: "caller-value"},
					{Key: controllers.CreatorProcessIdLabel, Value: "caller-value"},
					{Key: controllers.CreatorProcessStartTimeLabel, Value: "caller-value"},
				},
			},
		},
	}
	require.NoError(t, client.Create(ctx, network))

	updatedNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	require.Contains(t, updatedNetwork.Finalizers, apiv2.GroupName+"/physicalcontainernetwork-reconciler")
	require.NotEmpty(t, updatedNetwork.Status.NetworkID)
	require.Equal(t, networkName, updatedNetwork.Status.NetworkName)
	require.Equal(t, "bridge", updatedNetwork.Status.Driver)
	require.True(t, updatedNetwork.Status.IPv6)
	require.False(t, updatedNetwork.Status.CreatedAt.IsZero())
	requireReadyCondition(t, updatedNetwork.Status.Conditions, metav1.ConditionTrue, apiv2.PhysicalContainerNetworkReasonNetworkAvailable)

	inspectedNetworks, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{
		Networks: []string{updatedNetwork.Status.NetworkID},
	})
	require.NoError(t, inspectErr)
	require.Len(t, inspectedNetworks, 1)
	require.Equal(t, networkName, inspectedNetworks[0].Name)

	labels := containerNetworkLabels(t, ctx, networkName)
	require.Equal(t, "test-value", labels["test-label"])
	require.Equal(t, string(updatedNetwork.UID), labels["com.microsoft.developer.usvc-dev.uid"])
	require.Equal(t, "false", labels[controllers.PersistentLabel])
	require.NotEmpty(t, labels[controllers.CreatorProcessIdLabel])
	require.NotEqual(t, "caller-value", labels[controllers.CreatorProcessIdLabel])
	require.NotEmpty(t, labels[controllers.CreatorProcessStartTimeLabel])
	require.NotEqual(t, "caller-value", labels[controllers.CreatorProcessStartTimeLabel])
}

func TestV2PhysicalContainerNetworkControllerTracksExistingNetwork(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-track")
	networkName := "v2-pcn-tracked-runtime"
	networkID, createErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: networkName})
	require.NoError(t, createErr)
	removeRuntimeNetworkOnCleanup(t, networkName)

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tracked-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			NetworkID: networkID,
		},
	}
	require.NoError(t, client.Create(ctx, network))

	updatedNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	require.Equal(t, networkID, updatedNetwork.Status.NetworkID)
	require.Equal(t, networkName, updatedNetwork.Status.NetworkName)

	// Tracking must not create anything: the only create is the one this test performed.
	require.Equal(t, 1, containerOrchestrator.CreateNetworkCallCount(networkName))
}

// Verifies that PhysicalContainerNetwork removes its container network and publishes the final
// disposition while a logical hold retains the API object.
func TestV2PhysicalContainerNetworkControllerRemovesCreatedNetworkOnDeletion(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-delete")
	networkName := "v2-pcn-deleted-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "deleted-network",
			Namespace:  namespace.Name,
			Finalizers: []string{controllers.LogicalPhysicalHoldFinalizer},
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{NetworkName: networkName},
		},
	}
	require.NoError(t, client.Create(ctx, network))
	removeDependencyHoldOnCleanup(t, ctx, network, controllers.LogicalPhysicalHoldFinalizer)

	updatedNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	networkID := updatedNetwork.Status.NetworkID

	require.NoError(t, client.Delete(ctx, network))
	cleaned := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.PhysicalContainerNetwork) (bool, error) {
		return len(current.Finalizers) == 1 && current.Finalizers[0] == controllers.LogicalPhysicalHoldFinalizer, nil
	})
	requireReadyCondition(t, cleaned.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerNetworkReasonRuntimeNetworkRemoved)
	waitRuntimeNetworkMissing(t, ctx, networkID)
	require.NoError(t, controllers.ReleaseLogicalPhysicalHoldFinalizer(ctx, client, cleaned))
	ctrl_testutil.WaitObjectDeleted[apiv2.PhysicalContainerNetwork](t, ctx, client, network)
}

func TestV2PhysicalContainerNetworkControllerReportsDeletionFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	serverInfo, _, startupErr := StartTestEnvironment(t, ctx, NamespaceController|PhysicalContainerNetworkController, t.Name(), NoSeparateWorkingDir)
	require.NoError(t, startupErr, "Failed to start the API server")

	tco, isTCO := serverInfo.ContainerOrchestrator.(*ctrl_testutil.TestContainerOrchestrator)
	require.True(t, isTCO, "Container orchestrator should be a TestContainerOrchestrator")

	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "v2-pcn-delete-failure"}}
	require.NoError(t, serverInfo.Client.Create(ctx, namespace))
	waitObjectAssumesStateEx(t, ctx, serverInfo.Client, types.NamespacedName{Name: namespace.Name}, func(updated *apiv2.Namespace) (bool, error) {
		return updated.Status.Phase == apiv2.NamespacePhaseActive, nil
	})

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "delete-failure-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{NetworkName: "v2-pcn-delete-failure-runtime"},
		},
	}
	require.NoError(t, serverInfo.Client.Create(ctx, network))
	readyNetwork := waitPhysicalContainerNetworkPhaseEx(t, ctx, serverInfo.Client, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)

	tco.SetRuntimeHealth(false)
	require.NoError(t, serverInfo.Client.Delete(ctx, readyNetwork))

	failedNetwork := waitObjectAssumesStateEx(t, ctx, serverInfo.Client, network.NamespacedName(), func(updated *apiv2.PhysicalContainerNetwork) (bool, error) {
		readyCondition := apimeta.FindStatusCondition(updated.Status.Conditions, string(apiv2.ConditionReady))
		return readyCondition != nil &&
			readyCondition.Reason == string(apiv2.PhysicalContainerNetworkReasonRuntimeNetworkRemoveFailed), nil
	})
	requireReadyCondition(t, failedNetwork.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerNetworkReasonRuntimeNetworkRemoveFailed)
	require.NotEmpty(t, failedNetwork.Finalizers)

	tco.SetRuntimeHealth(true)
	ctrl_testutil.WaitObjectDeleted[apiv2.PhysicalContainerNetwork](t, ctx, serverInfo.Client, network)
}

func TestV2PhysicalContainerNetworkControllerDisconnectsContainersBeforeDeletion(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-disconnect")
	networkName := "v2-pcn-disconnect-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)
	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "disconnect-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{NetworkName: networkName},
		},
	}
	require.NoError(t, client.Create(ctx, network))
	readyNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)

	runningContainerID, runErr := containerOrchestrator.RunContainer(ctx, containers.RunContainerOptions{
		CreateContainerOptions: containers.CreateContainerOptions{
			Name:     "v2-pcn-disconnect-running",
			Image:    "v2-pcn-disconnect-image",
			Networks: []containers.CreateContainerNetworkOptions{{Name: networkName}},
		},
	})
	require.NoError(t, runErr)
	removeRuntimeContainerOnCleanup(t, runningContainerID)

	stoppedContainerID, stoppedRunErr := containerOrchestrator.RunContainer(ctx, containers.RunContainerOptions{
		CreateContainerOptions: containers.CreateContainerOptions{
			Name:     "v2-pcn-disconnect-stopped",
			Image:    "v2-pcn-disconnect-image",
			Networks: []containers.CreateContainerNetworkOptions{{Name: networkName}},
		},
	})
	require.NoError(t, stoppedRunErr)
	removeRuntimeContainerOnCleanup(t, stoppedContainerID)
	_, stopErr := containerOrchestrator.StopContainers(ctx, containers.StopContainersOptions{
		Containers: []string{stoppedContainerID},
	})
	require.NoError(t, stopErr)

	require.NoError(t, client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted[apiv2.PhysicalContainerNetwork](t, ctx, client, network)
	waitRuntimeNetworkMissing(t, ctx, readyNetwork.Status.NetworkID)
	requireRuntimeContainersDisconnected(t, ctx, readyNetwork.Status.NetworkID, runningContainerID, stoppedContainerID)
}

func TestV2PhysicalContainerNetworkControllerPreservesCreatedNetworkOnDeletion(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-retain")
	networkName := "v2-pcn-retained-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "retained-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{
				NetworkName:          networkName,
				RetainRuntimeNetwork: true,
			},
		},
	}
	require.NoError(t, client.Create(ctx, network))

	updatedNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	networkID := updatedNetwork.Status.NetworkID
	require.Equal(t, "true", containerNetworkLabels(t, ctx, networkName)[controllers.PersistentLabel])

	require.NoError(t, client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted[apiv2.PhysicalContainerNetwork](t, ctx, client, network)

	inspectedNetworks, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{
		Networks: []string{networkID},
	})
	require.NoError(t, inspectErr)
	require.Len(t, inspectedNetworks, 1)
}

func TestV2PhysicalContainerNetworkControllerRetainsTrackedNetworkOnDeletion(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-track-delete")
	networkName := "v2-pcn-tracked-deleted-runtime"
	networkID, createErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: networkName})
	require.NoError(t, createErr)
	removeRuntimeNetworkOnCleanup(t, networkName)
	containerID, runErr := containerOrchestrator.RunContainer(ctx, containers.RunContainerOptions{
		CreateContainerOptions: containers.CreateContainerOptions{
			Name:     "v2-pcn-tracked-delete-container",
			Image:    "v2-pcn-tracked-delete-image",
			Networks: []containers.CreateContainerNetworkOptions{{Name: networkName}},
		},
	})
	require.NoError(t, runErr)
	removeRuntimeContainerOnCleanup(t, containerID)
	requireRuntimeContainersConnected(t, ctx, networkID, containerID)

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tracked-deleted-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			NetworkID: networkID,
		},
	}
	require.NoError(t, client.Create(ctx, network))
	waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)

	require.NoError(t, client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted[apiv2.PhysicalContainerNetwork](t, ctx, client, network)

	inspectedNetworks, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{
		Networks: []string{networkID},
	})
	require.NoError(t, inspectErr)
	require.Len(t, inspectedNetworks, 1)
	requireRuntimeContainersConnected(t, ctx, networkID, containerID)
}

func TestV2PhysicalContainerNetworkControllerRetainsReferencedBuiltInNetwork(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-built-in")
	builtInNetworks, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{
		Networks: []string{"bridge"},
	})
	require.NoError(t, inspectErr)
	require.Len(t, builtInNetworks, 1)
	builtInNetwork := builtInNetworks[0]

	containerID, runErr := containerOrchestrator.RunContainer(ctx, containers.RunContainerOptions{
		CreateContainerOptions: containers.CreateContainerOptions{
			Name:     "v2-pcn-built-in-container",
			Image:    "v2-pcn-built-in-image",
			Networks: []containers.CreateContainerNetworkOptions{{Name: builtInNetwork.Name}},
		},
	})
	require.NoError(t, runErr)
	removeRuntimeContainerOnCleanup(t, containerID)
	requireRuntimeContainersConnected(t, ctx, builtInNetwork.Id, containerID)

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "built-in-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			NetworkID: builtInNetwork.Id,
		},
	}
	require.NoError(t, client.Create(ctx, network))
	readyNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	require.Equal(t, builtInNetwork.Id, readyNetwork.Status.NetworkID)
	require.Equal(t, builtInNetwork.Name, readyNetwork.Status.NetworkName)

	require.NoError(t, client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted[apiv2.PhysicalContainerNetwork](t, ctx, client, network)

	inspectedNetworks, inspectAfterDeleteErr := containerOrchestrator.InspectNetworks(
		ctx,
		containers.InspectNetworksOptions{Networks: []string{builtInNetwork.Id}},
	)
	require.NoError(t, inspectAfterDeleteErr)
	require.Len(t, inspectedNetworks, 1)
	requireRuntimeContainersConnected(t, ctx, builtInNetwork.Id, containerID)
}

func TestV2PhysicalContainerNetworkControllerReplacesExistingNetwork(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-replace")
	networkName := "v2-pcn-replace-runtime"
	existingNetworkID, createErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{
		Name: networkName,
	})
	require.NoError(t, createErr)
	removeRuntimeNetworkOnCleanup(t, networkName)

	containerID, runErr := containerOrchestrator.RunContainer(ctx, containers.RunContainerOptions{
		CreateContainerOptions: containers.CreateContainerOptions{
			Name:     "v2-pcn-replace-container",
			Image:    "v2-pcn-replace-image",
			Networks: []containers.CreateContainerNetworkOptions{{Name: networkName}},
		},
	})
	require.NoError(t, runErr)
	removeRuntimeContainerOnCleanup(t, containerID)
	requireRuntimeContainersConnected(t, ctx, existingNetworkID, containerID)

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "replacement-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{
				NetworkName:     networkName,
				ReplaceExisting: true,
			},
		},
	}
	require.NoError(t, client.Create(ctx, network))
	readyNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	require.NotEqual(t, existingNetworkID, readyNetwork.Status.NetworkID)
	require.Equal(t, networkName, readyNetwork.Status.NetworkName)
	waitRuntimeNetworkMissing(t, ctx, existingNetworkID)
	requireRuntimeContainersDisconnected(t, ctx, existingNetworkID, containerID)
}

func TestV2PhysicalContainerNetworkControllerRejectsBuiltInNetworkCreateByName(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-built-in-name")
	builtInNetworks, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{
		Networks: []string{"bridge"},
	})
	require.NoError(t, inspectErr)
	require.Len(t, builtInNetworks, 1)
	builtInNetwork := builtInNetworks[0]
	initialCreateCount := containerOrchestrator.CreateNetworkCallCount(builtInNetwork.Name)
	containerID, runErr := containerOrchestrator.RunContainer(ctx, containers.RunContainerOptions{
		CreateContainerOptions: containers.CreateContainerOptions{
			Name:     "v2-pcn-built-in-replace-container",
			Image:    "v2-pcn-built-in-replace-image",
			Networks: []containers.CreateContainerNetworkOptions{{Name: builtInNetwork.Name}},
		},
	})
	require.NoError(t, runErr)
	removeRuntimeContainerOnCleanup(t, containerID)
	requireRuntimeContainersConnected(t, ctx, builtInNetwork.Id, containerID)

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "built-in-network-name",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{
				NetworkName:     builtInNetwork.Name,
				ReplaceExisting: true,
			},
		},
	}
	require.NoError(t, client.Create(ctx, network))
	failedNetwork := waitObjectAssumesState(
		t,
		ctx,
		network.NamespacedName(),
		func(currentNetwork *apiv2.PhysicalContainerNetwork) (bool, error) {
			readyCondition := apimeta.FindStatusCondition(currentNetwork.Status.Conditions, string(apiv2.ConditionReady))
			return currentNetwork.Status.Phase == apiv2.PhysicalContainerNetworkPhaseFailed &&
				readyCondition != nil &&
				readyCondition.Reason == string(apiv2.PhysicalContainerNetworkReasonBuiltInNetworkNotRemovable), nil
		},
	)

	require.Equal(t, builtInNetwork.Id, failedNetwork.Status.NetworkID)
	require.Equal(t, builtInNetwork.Name, failedNetwork.Status.NetworkName)
	require.Equal(t, builtInNetwork.Driver, failedNetwork.Status.Driver)
	require.Equal(t, initialCreateCount, containerOrchestrator.CreateNetworkCallCount(builtInNetwork.Name))
	requireRuntimeContainersConnected(t, ctx, builtInNetwork.Id, containerID)
	require.Never(t, func() bool {
		return containerOrchestrator.CreateNetworkCallCount(builtInNetwork.Name) > initialCreateCount
	}, 3*time.Second, 250*time.Millisecond)

	require.NoError(t, client.Delete(ctx, failedNetwork))
	ctrl_testutil.WaitObjectDeleted[apiv2.PhysicalContainerNetwork](t, ctx, client, network)
	requireRuntimeContainersConnected(t, ctx, builtInNetwork.Id, containerID)
}

func TestV2PhysicalContainerNetworkControllerDisconnectsPreservedContainerDuringNamespaceDeletion(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-ns-preserved-container")
	image := createReadyV2PhysicalContainerImage(t, ctx, namespace.Name, "v2-pcn-ns-image", "v2-pcn-ns-source-image")

	networkName := "v2-pcn-ns-preserved-container-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)
	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "namespace-preserved-container-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{NetworkName: networkName},
		},
	}
	require.NoError(t, client.Create(ctx, network))
	readyNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)

	container := &apiv2.PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "namespace-preserved-container",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerSpec{
			Container: &apiv2.PhysicalContainerConfig{
				ImageRef:               image.Name,
				ContainerName:          "v2-pcn-ns-preserved-container",
				RetainRuntimeContainer: true,
				Networks: []apiv2.ContainerNetworkConnectionConfig{
					{NetworkRef: network.Name},
				},
			},
		},
	}
	require.NoError(t, client.Create(ctx, container))
	readyContainer := waitPhysicalContainerPhase(t, ctx, container.NamespacedName(), apiv2.PhysicalContainerPhaseRunning)
	removeRuntimeContainerOnCleanup(t, readyContainer.Status.ContainerID)

	require.NoError(t, client.Delete(ctx, namespace))
	ctrl_testutil.WaitObjectDeleted[apiv2.PhysicalContainer](t, ctx, client, container)
	ctrl_testutil.WaitObjectDeleted[apiv2.PhysicalContainerNetwork](t, ctx, client, network)
	ctrl_testutil.WaitObjectDeleted[apiv2.Namespace](t, ctx, client, namespace)

	waitRuntimeNetworkMissing(t, ctx, readyNetwork.Status.NetworkID)
	requireRuntimeContainersDisconnected(t, ctx, readyNetwork.Status.NetworkID, readyContainer.Status.ContainerID)
}

func TestV2PhysicalContainerNetworkControllerCleansUpOnNamespaceDeletion(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := &apiv2.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "v2-pcn-ns-cleanup",
		},
	}
	require.NoError(t, client.Create(ctx, namespace))
	waitV2NamespaceActive(t, ctx, namespace.Name)

	networkName := "v2-pcn-ns-cleanup-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)
	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "namespace-cleanup-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{NetworkName: networkName},
		},
	}
	require.NoError(t, client.Create(ctx, network))
	readyNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	networkID := readyNetwork.Status.NetworkID

	require.NoError(t, client.Delete(ctx, namespace))

	ctrl_testutil.WaitObjectDeleted[apiv2.PhysicalContainerNetwork](t, ctx, client, network)
	ctrl_testutil.WaitObjectDeleted[apiv2.Namespace](t, ctx, client, namespace)
	waitRuntimeNetworkMissing(t, ctx, networkID)
}

func TestV2PhysicalContainerNetworkControllerDoesNotDuplicateCreate(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-single-create")
	networkName := "v2-pcn-single-create-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)
	releaseCreate := containerOrchestrator.BlockCreateNetwork(networkName)
	defer releaseCreate()

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "single-create-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{NetworkName: networkName},
		},
	}
	require.NoError(t, client.Create(ctx, network))

	waitCreateNetworkCallCount(t, ctx, networkName, 1)
	pendingNetwork := waitObjectAssumesState(t, ctx, network.NamespacedName(), func(currentNetwork *apiv2.PhysicalContainerNetwork) (bool, error) {
		return currentNetwork.Status.Phase == apiv2.PhysicalContainerNetworkPhasePending, nil
	})
	requireReadyCondition(t, pendingNetwork.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerNetworkReasonCreating)

	// Reconciliations while the create is in flight must not start a second one.
	require.Never(t, func() bool {
		return containerOrchestrator.CreateNetworkCallCount(networkName) > 1
	}, 3*time.Second, 250*time.Millisecond)

	releaseCreate()
	waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	require.Equal(t, 1, containerOrchestrator.CreateNetworkCallCount(networkName))
}

func TestV2PhysicalContainerNetworkControllerReportsTerminalCreateFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-create-fail")
	networkName := "v2-pcn-conflicting-runtime"
	existingNetworkID, createErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: networkName})
	require.NoError(t, createErr)
	removeRuntimeNetworkOnCleanup(t, networkName)

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "conflicting-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{
				NetworkName:          networkName,
				RetainRuntimeNetwork: true,
			},
		},
	}
	require.NoError(t, client.Create(ctx, network))

	failedNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseFailed)
	requireReadyCondition(t, failedNetwork.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerNetworkReasonCreateFailed)

	// The spec is immutable, so a create failure is terminal and must not be retried.
	require.Never(t, func() bool {
		return containerOrchestrator.CreateNetworkCallCount(networkName) > 2
	}, 3*time.Second, 250*time.Millisecond)
	inspectedNetworks, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{
		Networks: []string{existingNetworkID},
	})
	require.NoError(t, inspectErr)
	require.Len(t, inspectedNetworks, 1)
}

// Verifies that an ambiguous network create error is reported as a recoverable creation failure without inspecting
// the network while the outcome verification is not yet due, and that deletion removes the network the attempt created.
func TestV2PhysicalContainerNetworkControllerReportsUncertainCreateFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)

	// Outcome verification is due only after the retry delay; deferring it past the test deadline keeps the reported
	// failure observable.
	timing := testReconciliationTimingDeferringRetries(t, ctx)
	server, _, startErr := StartTestEnvironmentWithOptions(t, ctx, PhysicalContainerNetworkController, t.Name(), t.TempDir(),
		TestEnvironmentOptions{ReconciliationTiming: &timing})
	require.NoError(t, startErr)
	orchestrator, isTestOrchestrator := server.ContainerOrchestrator.(*ctrl_testutil.TestContainerOrchestrator)
	require.True(t, isTestOrchestrator)
	namespace := createV2ExecNamespace(t, ctx, server.Client, "v2-pcn-create-uncertain-report")
	networkName := "v2-pcn-create-uncertain-report-runtime"
	orchestrator.FailNextCreateNetworkAfterCreation(networkName, errors.New("simulated lost create response"))

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "uncertain-create-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{NetworkName: networkName},
		},
	}
	require.NoError(t, server.Client.Create(ctx, network))

	failedAttempt := waitObjectAssumesStateEx(t, ctx, server.Client, network.NamespacedName(), func(current *apiv2.PhysicalContainerNetwork) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Status.Phase == apiv2.PhysicalContainerNetworkPhasePending &&
			ready != nil && ready.Reason == string(apiv2.PhysicalContainerNetworkReasonCreateFailed), nil
	})
	requireReadyCondition(t, failedAttempt.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerNetworkReasonCreateFailed)
	require.Contains(t, apimeta.FindStatusCondition(failedAttempt.Status.Conditions, string(apiv2.ConditionReady)).Message,
		"simulated lost create response")
	require.Empty(t, failedAttempt.Status.NetworkID)
	require.Zero(t, orchestrator.InspectNetworkCallCount(networkName))
	require.Equal(t, 1, orchestrator.CreateNetworkCallCount(networkName))

	require.NoError(t, server.Client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, network)
	_, inspectErr := orchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{Networks: []string{networkName}})
	require.ErrorIs(t, inspectErr, containers.ErrNotFound)
	require.Equal(t, 1, orchestrator.CreateNetworkCallCount(networkName))
}

// Verifies that after an ambiguous network create error, reconciliation verifies and adopts the network
// created by that attempt without issuing another create.
func TestV2PhysicalContainerNetworkControllerAdoptsNetworkAfterUncertainCreateFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-create-uncertain")
	networkName := "v2-pcn-create-uncertain-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)
	containerOrchestrator.FailNextCreateNetworkAfterCreation(networkName, errors.New("simulated lost create response"))

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "uncertain-create-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{NetworkName: networkName},
		},
	}
	require.NoError(t, client.Create(ctx, network))

	// The failure is reported only until its verification is due, so its report is verified by
	// TestV2PhysicalContainerNetworkControllerReportsUncertainCreateFailure, where verification never becomes due.
	readyNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	runtimeNetworks, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{Networks: []string{networkName}})
	require.NoError(t, inspectErr)
	require.Len(t, runtimeNetworks, 1)
	require.Equal(t, runtimeNetworks[0].Id, readyNetwork.Status.NetworkID)
	require.Equal(t, networkName, readyNetwork.Status.NetworkName)
	require.Equal(t, 1, containerOrchestrator.CreateNetworkCallCount(networkName))
}

// Verifies that PhysicalContainerNetwork preserves a missing runtime's identity and details,
// never adopts its same-name replacement, and leaves that replacement intact on deletion.
func TestV2PhysicalContainerNetworkControllerReportsMissingRuntimeNetwork(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	namespace := createActiveV2Namespace(t, ctx, "v2-pcn-missing")
	networkName := "v2-pcn-missing-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "missing-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{NetworkName: networkName},
		},
	}
	require.NoError(t, client.Create(ctx, network))

	readyNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	_, removeErr := containerOrchestrator.RemoveNetworks(ctx, containers.RemoveNetworksOptions{
		Networks: []string{readyNetwork.Status.NetworkID},
		Force:    true,
	})
	require.NoError(t, removeErr)

	// Force a prompt inspection rather than waiting for the steady-state monitoring delay.
	readyNetwork.Annotations = map[string]string{"test-probe": "missing"}
	require.NoError(t, client.Update(ctx, readyNetwork))

	missingNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseUnknown)
	requireReadyCondition(t, missingNetwork.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerNetworkReasonRuntimeNetworkMissing)
	require.Equal(t, readyNetwork.Status.NetworkID, missingNetwork.Status.NetworkID)
	require.Equal(t, readyNetwork.Status.NetworkName, missingNetwork.Status.NetworkName)
	require.Equal(t, readyNetwork.Status.Driver, missingNetwork.Status.Driver)
	require.Equal(t, readyNetwork.Status.CreatedAt, missingNetwork.Status.CreatedAt)
	require.Equal(t, 1, containerOrchestrator.CreateNetworkCallCount(networkName))

	replacementID, createErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: networkName})
	require.NoError(t, createErr)
	require.NotEqual(t, readyNetwork.Status.NetworkID, replacementID)
	inspectCount := containerOrchestrator.InspectNetworkCallCount(readyNetwork.Status.NetworkID)
	missingNetwork.Annotations["test-probe"] = "replacement"
	require.NoError(t, client.Update(ctx, missingNetwork))
	waitInspectNetworkCallCount(t, ctx, containerOrchestrator, readyNetwork.Status.NetworkID, inspectCount+1)
	currentNetwork := &apiv2.PhysicalContainerNetwork{}
	require.NoError(t, client.Get(ctx, network.NamespacedName(), currentNetwork))
	requireReadyCondition(t, currentNetwork.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerNetworkReasonRuntimeNetworkMissing)
	require.Equal(t, readyNetwork.Status.NetworkID, currentNetwork.Status.NetworkID)

	require.NoError(t, client.Delete(ctx, network))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, network)
	retained, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{Networks: []string{replacementID}})
	require.NoError(t, inspectErr)
	require.Len(t, retained, 1)
	require.Equal(t, replacementID, retained[0].Id)
}

func TestV2PhysicalContainerNetworkControllerRecoversFromRuntimeFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	// We are going to use a separate instance of the API server because we need to simulate the
	// container runtime being unhealthy, and that would interfere with other tests if we used the
	// shared container orchestrator.
	serverInfo, _, startupErr := StartTestEnvironment(t, ctx, NamespaceController|PhysicalContainerNetworkController, t.Name(), NoSeparateWorkingDir)
	require.NoError(t, startupErr, "Failed to start the API server")

	tco, isTCO := serverInfo.ContainerOrchestrator.(*ctrl_testutil.TestContainerOrchestrator)
	require.True(t, isTCO, "Container orchestrator should be a TestContainerOrchestrator")

	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "v2-pcn-recovery"}}
	require.NoError(t, serverInfo.Client.Create(ctx, namespace))
	waitObjectAssumesStateEx(t, ctx, serverInfo.Client, types.NamespacedName{Name: namespace.Name}, func(updated *apiv2.Namespace) (bool, error) {
		return updated.Status.Phase == apiv2.NamespacePhaseActive, nil
	})

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "recovering-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{NetworkName: "v2-pcn-recovery-runtime"},
		},
	}
	require.NoError(t, serverInfo.Client.Create(ctx, network))

	waitPhysicalContainerNetworkPhaseEx(t, ctx, serverInfo.Client, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)

	t.Logf("Setting container runtime to unhealthy...")
	tco.SetRuntimeHealth(false)

	// Annotating the network forces a prompt re-inspection instead of waiting out the monitoring
	// delay. Only the spec is immutable, so annotating an existing network is allowed.
	failedNetwork := &apiv2.PhysicalContainerNetwork{}
	require.NoError(t, serverInfo.Client.Get(ctx, network.NamespacedName(), failedNetwork))
	failedNetwork.Annotations = map[string]string{"test-probe": "1"}
	require.NoError(t, serverInfo.Client.Update(ctx, failedNetwork))

	t.Logf("Ensure that the PhysicalContainerNetwork reports the runtime failure...")
	failedNetwork = waitPhysicalContainerNetworkPhaseEx(t, ctx, serverInfo.Client, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseUnknown)
	requireReadyCondition(t, failedNetwork.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerNetworkReasonRuntimeNetworkInspectFailed)

	// Repeating an identical failure produces no status change, so nothing but a self-scheduled
	// retry can wake the network. Waiting for further inspections proves the retry loop is alive;
	// restoring the runtime before this point would let an already in-flight reconciliation
	// recover the network whether or not the controller retries on its own.
	t.Logf("Ensure that the PhysicalContainerNetwork keeps retrying while the runtime is unhealthy...")
	networkID := failedNetwork.Status.NetworkID
	waitInspectNetworkCallCount(t, ctx, tco, networkID, tco.InspectNetworkCallCount(networkID)+2)

	t.Logf("Setting container runtime to healthy...")
	tco.SetRuntimeHealth(true)

	// Recovery must happen on its own. Nothing touches the network from here on, so the only way
	// back to Ready is the controller retrying the inspection it previously failed.
	t.Logf("Ensure that the PhysicalContainerNetwork recovers without further changes...")
	recoveredNetwork := waitPhysicalContainerNetworkPhaseEx(t, ctx, serverInfo.Client, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	requireReadyCondition(t, recoveredNetwork.Status.Conditions, metav1.ConditionTrue, apiv2.PhysicalContainerNetworkReasonNetworkAvailable)
}

func TestV2PhysicalContainerNetworkControllerRecoversFromCreateFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	serverInfo, _, startupErr := StartTestEnvironment(t, ctx, NamespaceController|PhysicalContainerNetworkController, t.Name(), NoSeparateWorkingDir)
	require.NoError(t, startupErr, "Failed to start the API server")

	tco, isTCO := serverInfo.ContainerOrchestrator.(*ctrl_testutil.TestContainerOrchestrator)
	require.True(t, isTCO, "Container orchestrator should be a TestContainerOrchestrator")

	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "v2-pcn-create-recovery"}}
	require.NoError(t, serverInfo.Client.Create(ctx, namespace))
	waitObjectAssumesStateEx(t, ctx, serverInfo.Client, types.NamespacedName{Name: namespace.Name}, func(updated *apiv2.Namespace) (bool, error) {
		return updated.Status.Phase == apiv2.NamespacePhaseActive, nil
	})

	tco.SetRuntimeHealth(false)
	networkName := "v2-pcn-create-recovery-runtime"
	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "create-recovery-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{NetworkName: networkName},
		},
	}
	require.NoError(t, serverInfo.Client.Create(ctx, network))

	failedNetwork := waitObjectAssumesStateEx(t, ctx, serverInfo.Client, network.NamespacedName(), func(updated *apiv2.PhysicalContainerNetwork) (bool, error) {
		readyCondition := apimeta.FindStatusCondition(updated.Status.Conditions, string(apiv2.ConditionReady))
		return readyCondition != nil &&
			readyCondition.Reason == string(apiv2.PhysicalContainerNetworkReasonCreateFailed), nil
	})
	requireReadyCondition(t, failedNetwork.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerNetworkReasonCreateFailed)

	// A status update wakes the controller immediately. Waiting for repeated verification proves
	// the jittered retry remains active after that watch event has been consumed.
	waitInspectNetworkCallCount(t, ctx, tco, networkName, tco.InspectNetworkCallCount(networkName)+2)

	tco.SetRuntimeHealth(true)
	recoveredNetwork := waitPhysicalContainerNetworkPhaseEx(t, ctx, serverInfo.Client, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	requireReadyCondition(t, recoveredNetwork.Status.Conditions, metav1.ConditionTrue, apiv2.PhysicalContainerNetworkReasonNetworkAvailable)
}

func TestV2PhysicalContainerNetworkControllerRecoversFromReplacementFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	serverInfo, _, startupErr := StartTestEnvironment(t, ctx, NamespaceController|PhysicalContainerNetworkController, t.Name(), NoSeparateWorkingDir)
	require.NoError(t, startupErr, "Failed to start the API server")

	tco, isTCO := serverInfo.ContainerOrchestrator.(*ctrl_testutil.TestContainerOrchestrator)
	require.True(t, isTCO, "Container orchestrator should be a TestContainerOrchestrator")

	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "v2-pcn-replacement-recovery"}}
	require.NoError(t, serverInfo.Client.Create(ctx, namespace))
	waitObjectAssumesStateEx(t, ctx, serverInfo.Client, types.NamespacedName{Name: namespace.Name}, func(updated *apiv2.Namespace) (bool, error) {
		return updated.Status.Phase == apiv2.NamespacePhaseActive, nil
	})

	networkName := "v2-pcn-replacement-recovery-runtime"
	existingNetworkID, createErr := tco.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: networkName})
	require.NoError(t, createErr)
	tco.SetRuntimeHealth(false)

	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "replacement-recovery-network",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{
				NetworkName:     networkName,
				ReplaceExisting: true,
			},
		},
	}
	require.NoError(t, serverInfo.Client.Create(ctx, network))

	pendingNetwork := waitObjectAssumesStateEx(t, ctx, serverInfo.Client, network.NamespacedName(), func(updated *apiv2.PhysicalContainerNetwork) (bool, error) {
		readyCondition := apimeta.FindStatusCondition(updated.Status.Conditions, string(apiv2.ConditionReady))
		return readyCondition != nil &&
			readyCondition.Reason == string(apiv2.PhysicalContainerNetworkReasonExistingNetworkReplacementFailed), nil
	})
	require.Equal(t, apiv2.PhysicalContainerNetworkPhasePending, pendingNetwork.Status.Phase)
	requireReadyCondition(t, pendingNetwork.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerNetworkReasonExistingNetworkReplacementFailed)

	tco.SetRuntimeHealth(true)
	recoveredNetwork := waitPhysicalContainerNetworkPhaseEx(t, ctx, serverInfo.Client, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	requireReadyCondition(t, recoveredNetwork.Status.Conditions, metav1.ConditionTrue, apiv2.PhysicalContainerNetworkReasonNetworkAvailable)
	require.NotEqual(t, existingNetworkID, recoveredNetwork.Status.NetworkID)

	require.NoError(t, serverInfo.Client.Delete(ctx, recoveredNetwork))
	ctrl_testutil.WaitObjectDeleted[apiv2.PhysicalContainerNetwork](t, ctx, serverInfo.Client, network)
}

func TestV2PhysicalContainerNetworkControllerWaitsForNamespace(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	networkName := "v2-pcn-wait-namespace-runtime"
	removeRuntimeNetworkOnCleanup(t, networkName)
	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "wait-namespace-network",
			Namespace: "v2-pcn-wait-namespace",
		},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{NetworkName: networkName},
		},
	}
	require.NoError(t, client.Create(ctx, network))

	pendingNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhasePending)
	requireReadyCondition(t, pendingNetwork.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalResourceReasonNamespaceNotFound)
	require.Equal(t, 0, containerOrchestrator.CreateNetworkCallCount(networkName))

	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: network.Namespace}}
	require.NoError(t, client.Create(ctx, namespace))
	waitV2NamespaceActive(t, ctx, namespace.Name)

	readyNetwork := waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
	require.NotEmpty(t, readyNetwork.Status.NetworkID)
	require.Equal(t, 1, containerOrchestrator.CreateNetworkCallCount(networkName))
}

func waitPhysicalContainerNetworkPhase(
	t *testing.T,
	ctx context.Context,
	name types.NamespacedName,
	phase apiv2.PhysicalContainerNetworkPhase,
) *apiv2.PhysicalContainerNetwork {
	t.Helper()

	return waitObjectAssumesState(t, ctx, name, func(network *apiv2.PhysicalContainerNetwork) (bool, error) {
		return network.Status.Phase == phase, nil
	})
}

func waitPhysicalContainerNetworkPhaseEx(
	t *testing.T,
	ctx context.Context,
	apiClient ctrl_client.Client,
	name types.NamespacedName,
	phase apiv2.PhysicalContainerNetworkPhase,
) *apiv2.PhysicalContainerNetwork {
	t.Helper()

	return waitObjectAssumesStateEx(t, ctx, apiClient, name, func(network *apiv2.PhysicalContainerNetwork) (bool, error) {
		return network.Status.Phase == phase, nil
	})
}

func waitCreateNetworkCallCount(t *testing.T, ctx context.Context, networkName string, expected int) {
	t.Helper()

	waitErr := wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(ctx context.Context) (bool, error) {
		return containerOrchestrator.CreateNetworkCallCount(networkName) >= expected, nil
	})
	require.NoError(t, waitErr)
}

func waitInspectNetworkCallCount(
	t *testing.T,
	ctx context.Context,
	orchestrator *ctrl_testutil.TestContainerOrchestrator,
	networkID string,
	expected int,
) {
	t.Helper()

	waitErr := wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(ctx context.Context) (bool, error) {
		return orchestrator.InspectNetworkCallCount(networkID) >= expected, nil
	})
	require.NoError(t, waitErr)
}

func waitRuntimeNetworkMissing(t *testing.T, ctx context.Context, networkID string) {
	t.Helper()

	waitErr := wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(ctx context.Context) (bool, error) {
		inspectedNetworks, inspectErr := containerOrchestrator.InspectNetworks(ctx, containers.InspectNetworksOptions{
			Networks: []string{networkID},
		})
		if len(inspectedNetworks) > 0 {
			return false, nil
		}
		if errors.Is(inspectErr, containers.ErrNotFound) {
			return true, nil
		}
		return false, inspectErr
	})
	require.NoError(t, waitErr)
}

func containerNetworkLabels(t *testing.T, ctx context.Context, networkName string) map[string]string {
	t.Helper()

	listedNetworks, listErr := containerOrchestrator.ListNetworks(ctx, containers.ListNetworksOptions{})
	require.NoError(t, listErr)

	networkIndex := slices.IndexFunc(listedNetworks, func(network containers.ListedNetwork) bool {
		return network.Name == networkName
	})
	require.GreaterOrEqual(t, networkIndex, 0)

	return listedNetworks[networkIndex].Labels
}

func requireRuntimeContainersDisconnected(t *testing.T, ctx context.Context, networkID string, containerIDs ...string) {
	t.Helper()

	inspectedContainers, inspectErr := containerOrchestrator.InspectContainers(ctx, containers.InspectContainersOptions{
		Containers: containerIDs,
	})
	require.NoError(t, inspectErr)
	require.Len(t, inspectedContainers, len(containerIDs))
	for _, inspectedContainer := range inspectedContainers {
		require.NotContains(t, slices.Map[string](inspectedContainer.Networks, func(network containers.InspectedContainerNetwork) string {
			return network.Id
		}), networkID)
	}
}

func requireRuntimeContainersConnected(t *testing.T, ctx context.Context, networkID string, containerIDs ...string) {
	t.Helper()

	inspectedContainers, inspectErr := containerOrchestrator.InspectContainers(ctx, containers.InspectContainersOptions{
		Containers: containerIDs,
	})
	require.NoError(t, inspectErr)
	require.Len(t, inspectedContainers, len(containerIDs))
	for _, inspectedContainer := range inspectedContainers {
		require.Contains(t, slices.Map[string](inspectedContainer.Networks, func(network containers.InspectedContainerNetwork) string {
			return network.Id
		}), networkID)
	}
}
