/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/testutil/containertest"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that PhysicalContainerNetwork stops tracking a container that outlives its deleted
// PhysicalContainer without disconnecting it, for both retained and referenced runtime containers.
func TestV2PhysicalContainerNetworkControllerKeepsOutlivingContainerConnected(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name       string
		referenced bool
	}{
		{name: "retained"},
		{name: "referenced", referenced: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			namespace := createActiveV2Namespace(t, ctx, containertest.UniqueName(t, "v2-pcn-outlive-"+testCase.name))
			network := createReadyRetainedV2Network(t, ctx, namespace.Name)

			container := &apiv2.PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
			}
			if testCase.referenced {
				container.Spec.ContainerID = runExistingTestContainer(t, ctx, namespace.Name+"-runtime", "existing-image")
			} else {
				image := createReadyV2PhysicalContainerImage(t, ctx, namespace.Name, "image", namespace.Name+"-image")
				container.Spec.Container = &apiv2.PhysicalContainerConfig{
					ImageRef: image.Name, ContainerName: namespace.Name + "-runtime", RetainRuntimeContainer: true,
					Networks: []apiv2.ContainerNetworkConnectionConfig{{NetworkRef: network.Name, Aliases: []string{"db"}}},
				}
			}
			require.NoError(t, client.Create(ctx, container))
			containerID := waitPhysicalContainerPhase(t, ctx, container.NamespacedName(), apiv2.PhysicalContainerPhaseRunning).Status.ContainerID
			removeRuntimeContainerOnCleanup(t, containerID)
			if testCase.referenced {
				createV2NetworkConnection(t, ctx, namespace.Name, "connection", container.Name, network.Name, "db")
			}
			waitRuntimeContainerNetworkAliases(t, ctx, containerID, network.Status.NetworkID, "db")
			waitPhysicalContainerNetworkMembershipStatus(t, ctx, network.NamespacedName(), containerID, true)

			require.NoError(t, client.Delete(ctx, container))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, container)

			// Connecting another container shows that the network reconciled its membership after the deletion.
			probe := &apiv2.PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: namespace.Name},
				Spec: apiv2.PhysicalContainerSpec{
					ContainerID: runExistingTestContainer(t, ctx, namespace.Name+"-probe", "probe-image"),
				},
			}
			require.NoError(t, client.Create(ctx, probe))
			waitPhysicalContainerPhase(t, ctx, probe.NamespacedName(), apiv2.PhysicalContainerPhaseRunning)
			createV2NetworkConnection(t, ctx, namespace.Name, "probe", probe.Name, network.Name, "probe")
			waitRuntimeContainerNetworkAliases(t, ctx, probe.Spec.ContainerID, network.Status.NetworkID, "probe")
			waitPhysicalContainerNetworkMembershipStatus(t, ctx, network.NamespacedName(), probe.Spec.ContainerID, true)

			waitRuntimeContainerNetworkAliases(t, ctx, containerID, network.Status.NetworkID, "db")
		})
	}
}

// Verifies that a persistent LogicalContainer stays connected to its persistent networks when its namespace is deleted,
// and that a later LogicalContainer in persistent or existing mode uses the same connected container.
func TestV2PersistentContainerKeepsNetworksAfterNamespaceDeletion(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name string
		mode apiv2.LogicalContainerMode
	}{
		{name: "persistent", mode: apiv2.LogicalContainerModePersistent},
		{name: "existing", mode: apiv2.LogicalContainerModeExisting},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			runtimeName := containertest.UniqueName(t, "v2-persistent-net-"+testCase.name)

			first := createV2PersistentContainerWithNetwork(t, ctx, runtimeName+"-first", runtimeName, "db")
			containerID, networkID := first.container.Status.ContainerID, first.network.Status.NetworkID
			waitRuntimeContainerNetworkAliases(t, ctx, containerID, networkID, "db")
			require.NoError(t, client.Delete(ctx, first.namespace))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, first.namespace)
			waitRuntimeContainerNetworkAliases(t, ctx, containerID, networkID, "db")

			if testCase.mode == apiv2.LogicalContainerModePersistent {
				second := createV2PersistentContainerWithNetwork(t, ctx, runtimeName+"-second", runtimeName, "db")
				require.Equal(t, containerID, second.container.Status.ContainerID)
				require.Equal(t, networkID, second.network.Status.NetworkID)
			} else {
				namespace := createActiveV2Namespace(t, ctx, runtimeName+"-second")
				existing := &apiv2.LogicalContainer{
					ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
					Spec:       apiv2.LogicalContainerSpec{Mode: apiv2.LogicalContainerModeExisting, ContainerName: runtimeName},
				}
				require.NoError(t, client.Create(ctx, existing))
				running := waitV2LogicalContainerRunning(t, ctx, existing)
				require.Equal(t, containerID, running.Status.ContainerID)
			}
			waitRuntimeContainerNetworkAliases(t, ctx, containerID, networkID, "db")
			require.Equal(t, 1, containerOrchestrator.CreateNetworkCallCount(runtimeName+"-network"))
		})
	}
}

// Verifies that a LogicalContainer reusing a persistent runtime container runs before its recreated network exists,
// connects to that network with the declared aliases, stays connected after deletion, and disconnects on stop.
func TestV2LogicalContainerControllerReconnectsReusedPersistentContainer(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	runtimeName := containertest.UniqueName(t, "v2-persistent-net-recreated")

	first := createV2PersistentContainerWithNetwork(t, ctx, runtimeName+"-first", runtimeName, "db")
	containerID := first.container.Status.ContainerID
	require.NoError(t, client.Delete(ctx, first.namespace))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, first.namespace)
	require.NoError(t, containerOrchestrator.DisconnectNetwork(ctx, containers.DisconnectNetworkOptions{
		Network: first.network.Status.NetworkID, Container: containerID,
	}))
	_, removeErr := containerOrchestrator.RemoveNetworks(ctx, containers.RemoveNetworksOptions{
		Networks: []string{first.network.Status.NetworkID},
	})
	require.NoError(t, removeErr)

	secondNamespace := createActiveV2Namespace(t, ctx, runtimeName+"-second")
	reused := newV2PersistentContainer(secondNamespace.Name, runtimeName, "db", "database")
	require.NoError(t, client.Create(ctx, reused))
	require.Equal(t, containerID, waitV2LogicalContainerRunning(t, ctx, reused).Status.ContainerID)
	recreated := newV2PersistentNetwork(secondNamespace.Name, runtimeName)
	require.NoError(t, client.Create(ctx, recreated))
	networkID := waitV2LogicalNetworkReady(t, ctx, recreated).Status.NetworkID
	require.NotEqual(t, first.network.Status.NetworkID, networkID)
	waitRuntimeContainerNetworkAliases(t, ctx, containerID, networkID, "db", "database")
	require.NoError(t, client.Delete(ctx, secondNamespace))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, secondNamespace)
	waitRuntimeContainerNetworkAliases(t, ctx, containerID, networkID, "db", "database")

	third := createV2PersistentContainerWithNetwork(t, ctx, runtimeName+"-third", runtimeName, "db", "database")
	require.Equal(t, containerID, third.container.Status.ContainerID)
	require.NoError(t, retryOnConflict(ctx, third.container.NamespacedName(), func(updateCtx context.Context, current *apiv2.LogicalContainer) error {
		current.Spec.Stop = true
		return client.Update(updateCtx, current)
	}))
	waitRuntimeContainerNetworkMembership(t, ctx, networkID, containerID, false)
}

// Verifies that a persistent LogicalContainer reusing a running container that DCP did not create connects it
// to the declared networks with their aliases and keeps the attachments it already had.
func TestV2LogicalContainerControllerConnectsReusedUnmanagedContainer(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	runtimeName := containertest.UniqueName(t, "v2-persistent-net-unmanaged")
	containerID := runExistingTestContainer(t, ctx, runtimeName, "existing-image")
	undeclaredNetworkName := runtimeName + "-undeclared"
	removeRuntimeNetworkOnCleanup(t, undeclaredNetworkName)
	undeclaredNetworkID, createErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: undeclaredNetworkName})
	require.NoError(t, createErr)
	require.NoError(t, containerOrchestrator.ConnectNetwork(ctx, containers.ConnectNetworkOptions{
		Network: undeclaredNetworkID, Container: containerID, Aliases: []string{"original"},
	}))

	reused := createV2PersistentContainerWithNetwork(t, ctx, runtimeName, runtimeName, "db")
	require.Equal(t, containerID, reused.container.Status.ContainerID)
	waitRuntimeContainerNetworkAliases(t, ctx, containerID, reused.network.Status.NetworkID, "db")
	waitRuntimeContainerNetworkAliases(t, ctx, containerID, undeclaredNetworkID, "original")
}

type v2PersistentContainerWithNetwork struct {
	namespace *apiv2.Namespace
	network   *apiv2.LogicalContainerNetwork
	container *apiv2.LogicalContainer
}

// createV2PersistentContainerWithNetwork declares a persistent container attached to a persistent network in a new
// namespace and waits for both to become ready. Runtime names derive from runtimeName so later namespaces reuse them.
func createV2PersistentContainerWithNetwork(
	t *testing.T, ctx context.Context, namespaceName string, runtimeName string, aliases ...string,
) v2PersistentContainerWithNetwork {
	t.Helper()

	namespace := createActiveV2Namespace(t, ctx, namespaceName)
	network := newV2PersistentNetwork(namespace.Name, runtimeName)
	container := newV2PersistentContainer(namespace.Name, runtimeName, aliases...)
	removeRuntimeNetworkOnCleanup(t, network.Spec.NetworkName)
	require.NoError(t, client.Create(ctx, container))
	require.NoError(t, client.Create(ctx, network))
	running := waitV2LogicalContainerRunning(t, ctx, container)
	removeRuntimeContainerOnCleanup(t, running.Status.ContainerID)
	return v2PersistentContainerWithNetwork{
		namespace: namespace, network: waitV2LogicalNetworkReady(t, ctx, network), container: running,
	}
}

func newV2PersistentNetwork(namespaceName string, runtimeName string) *apiv2.LogicalContainerNetwork {
	return &apiv2.LogicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: namespaceName},
		Spec: apiv2.LogicalContainerNetworkSpec{
			Mode: apiv2.LogicalContainerNetworkModePersistent, NetworkName: runtimeName + "-network",
			Network: &apiv2.LogicalContainerNetworkConfig{},
		},
	}
}

func newV2PersistentContainer(namespaceName string, runtimeName string, aliases ...string) *apiv2.LogicalContainer {
	return &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespaceName},
		Spec: apiv2.LogicalContainerSpec{
			Mode: apiv2.LogicalContainerModePersistent, ContainerName: runtimeName,
			Container: &apiv2.LogicalContainerConfig{
				Image:    &apiv2.PhysicalContainerImageConfig{Image: runtimeName + "-image"},
				Networks: []apiv2.LogicalContainerNetworkConnectionConfig{{NetworkRef: "network", Aliases: aliases}},
			},
		},
	}
}

func waitV2LogicalNetworkReady(t *testing.T, ctx context.Context, network *apiv2.LogicalContainerNetwork) *apiv2.LogicalContainerNetwork {
	t.Helper()

	return waitObjectAssumesState(t, ctx, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseReady, nil
	})
}

func waitV2LogicalContainerRunning(t *testing.T, ctx context.Context, container *apiv2.LogicalContainer) *apiv2.LogicalContainer {
	t.Helper()

	return waitObjectAssumesState(t, ctx, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
	})
}

func createReadyRetainedV2Network(t *testing.T, ctx context.Context, namespaceName string) *apiv2.PhysicalContainerNetwork {
	t.Helper()

	networkName := namespaceName + "-network"
	removeRuntimeNetworkOnCleanup(t, networkName)
	network := &apiv2.PhysicalContainerNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: namespaceName},
		Spec: apiv2.PhysicalContainerNetworkSpec{
			Network: &apiv2.PhysicalContainerNetworkConfig{NetworkName: networkName, RetainRuntimeNetwork: true},
		},
	}
	require.NoError(t, client.Create(ctx, network))
	return waitPhysicalContainerNetworkPhase(t, ctx, network.NamespacedName(), apiv2.PhysicalContainerNetworkPhaseReady)
}

func createV2NetworkConnection(
	t *testing.T, ctx context.Context, namespaceName string, name string, containerRef string, networkRef string, aliases ...string,
) {
	t.Helper()

	require.NoError(t, client.Create(ctx, &apiv2.PhysicalContainerNetworkConnection{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespaceName},
		Spec: apiv2.PhysicalContainerNetworkConnectionSpec{
			ContainerRef: containerRef, NetworkRef: networkRef, Aliases: aliases,
		},
	}))
}

// waitRuntimeContainerNetworkAliases waits until the runtime container is attached to the network with exactly the given aliases.
func waitRuntimeContainerNetworkAliases(t *testing.T, ctx context.Context, containerID string, networkID string, aliases ...string) {
	t.Helper()

	var observed []containers.InspectedContainerNetwork
	waitErr := wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(pollCtx context.Context) (bool, error) {
		inspected, inspectErr := containerOrchestrator.InspectContainers(pollCtx, containers.InspectContainersOptions{
			Containers: []string{containerID},
		})
		if inspectErr != nil {
			return false, inspectErr
		}
		observed = inspected[0].Networks
		for _, network := range observed {
			if network.Id == networkID {
				return slices.Equal(network.Aliases, aliases), nil
			}
		}
		return false, nil
	})
	require.NoError(t, waitErr, "container %s networks: %+v", containerID, observed)
}
