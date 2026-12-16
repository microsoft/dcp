/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that ProjectContainer prepares and publishes its image capture before waiting for networks,
// but does not publish an inline image reference while its namespace prevents creation.
func TestV2ProjectContainerPreparesImageBeforeNetworks(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	resource := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "v2-project-image-before-network"},
		Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Container: apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{Image: &apiv2.PhysicalContainerImageConfig{Image: "v2-project-image-before-network-image"},
			Networks: []apiv2.LogicalContainerNetworkConnectionConfig{{NetworkRef: "missing-network"}}},
		}, DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}}
	require.NoError(t, client.Create(ctx, resource))
	pending := waitProjectPhase(t, ctx, client, resource, apiv2.ProjectPhasePending)
	require.Empty(t, pending.Status.ImageRef)
	require.Nil(t, pending.Status.StartupLogs)
	createActiveV2Namespace(t, ctx, resource.Namespace)
	image := waitPhysicalContainerImagePhase(t, ctx, types.NamespacedName{
		Namespace: resource.Namespace, Name: "project-" + string(resource.UID),
	}, apiv2.PhysicalContainerImagePhaseReady)
	prepared := waitObjectAssumesState(t, ctx, resource.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return ready != nil && ready.Reason == string(apiv2.ProjectReasonPreparing) &&
			current.Status.StartupLogs != nil && current.Status.StartupLogs.Complete, nil
	})
	require.Equal(t, image.Name, prepared.Status.ImageRef)
	require.Equal(t, image.GetLogSource(), prepared.Status.StartupLogs)
	require.Empty(t, prepared.Status.PhysicalContainerRef)
	require.Equal(t, 1, containerOrchestrator.PullImageCallCount(resource.Spec.Container.Image.Image))
	require.Zero(t, containerOrchestrator.CreateContainerCallCount(image.Name))
	require.NoError(t, client.Delete(ctx, resource))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, resource)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, image)
}

// Verifies that stopping ProjectContainer before preparation publishes no unrealized inline image reference
// and never acquires the image.
func TestV2ProjectContainerStopBeforePreparationSkipsImage(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-project-stop-image-unprepared")
	source := namespace.Name + "-image"
	releasePull := sync.OnceFunc(containerOrchestrator.BlockPullImage(source))
	t.Cleanup(releasePull)
	resource := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
		Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir(), Stop: true}, Container: apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{Image: &apiv2.PhysicalContainerImageConfig{Image: source},
			Networks: []apiv2.LogicalContainerNetworkConnectionConfig{{NetworkRef: "missing-network"}}},
		}, DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}}
	require.NoError(t, client.Create(ctx, resource))
	stopped := waitProjectPhase(t, ctx, client, resource, apiv2.ProjectPhaseStopped)
	require.Empty(t, stopped.Status.PhysicalContainerRef)
	require.Empty(t, stopped.Status.ImageRef)
	require.Nil(t, stopped.Status.StartupLogs)
	require.Zero(t, containerOrchestrator.PullImageCallCount(source))
}

// Verifies that stopping ProjectContainer after image preparation still observes image capture completion
// without launching execution.
func TestV2ProjectContainerStopAfterImagePreparationCompletesStartupLogs(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-project-stop-image-prepared")
	source := namespace.Name + "-image"
	releasePull := sync.OnceFunc(containerOrchestrator.BlockPullImage(source))
	t.Cleanup(releasePull)
	resource := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
		Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Container: apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{Image: &apiv2.PhysicalContainerImageConfig{Image: source},
			Networks: []apiv2.LogicalContainerNetworkConnectionConfig{{NetworkRef: "missing-network"}}},
		}, DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}}
	require.NoError(t, client.Create(ctx, resource))
	waitObjectAssumesState(t, ctx, resource.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
		return current.Status.StartupLogs != nil && current.Status.StartupLogs.Available && !current.Status.StartupLogs.Complete, nil
	})
	require.NoError(t, client.Patch(ctx, resource, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	stopped := waitProjectPhase(t, ctx, client, resource, apiv2.ProjectPhaseStopped)
	require.Empty(t, stopped.Status.PhysicalContainerRef)
	require.NotEmpty(t, stopped.Status.ImageRef)
	releasePull()
	waitObjectAssumesState(t, ctx, resource.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
		return current.Status.Phase == apiv2.ProjectPhaseStopped && current.Status.StartupLogs != nil && current.Status.StartupLogs.Complete, nil
	})
}

// Verifies that each Project kind rejects terminating service dependencies during port or template preparation
// without creating a physical resource, and preserves that terminal failure after the dependency is replaced and Stop is requested.
func TestV2ProjectTerminalServicePreparation(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"port", "template"} {
		for _, kind := range []struct {
			name string
			run  func(t *testing.T)
		}{
			{projectProcessKind.name, func(t *testing.T) { runProjectTerminalServicePreparation(t, projectProcessKind, source) }},
			{projectContainerKind.name, func(t *testing.T) { runProjectTerminalServicePreparation(t, projectContainerKind, source) }},
		} {
			t.Run(kind.name+"/"+source, func(t *testing.T) {
				t.Parallel()
				kind.run(t)
			})
		}
	}
}

func runProjectTerminalServicePreparation[T commonapi.ObjectStruct, PT projectObjectPointer[T]](t *testing.T, kind projectKind[T, PT], source string) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-project-terminal-service-"+kind.name+"-"+source)
	service, releaseService := createTerminatingPreparationService(t, ctx, namespace.Name)
	arguments := []string{`{{portFor "dependency"}}`}
	if source == "port" {
		arguments = []string{"literal"}
	}
	resource := kind.newResource("project", namespace.Name, t.TempDir(), arguments, nil)
	if source == "port" {
		kind.setPorts(resource, &apiv2.LogicalServiceBinding{Name: "application", ServiceRef: service.Name})
	}
	require.NoError(t, client.Create(ctx, resource))
	failed := PT(waitProjectPhase(t, ctx, client, resource, apiv2.ProjectPhaseFailed))
	requireReadyCondition(t, failed.GetProjectStatus().Conditions, metav1.ConditionFalse, apiv2.ProjectReasonPreparationFailed)
	kind.requireNoPhysical(t, ctx, namespace.Name)
	releaseService()
	replacement := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: service.Name, Namespace: namespace.Name}, Spec: service.Spec}
	require.NoError(t, client.Create(ctx, replacement))
	require.NotEqual(t, service.UID, replacement.UID)
	require.NoError(t, client.Patch(ctx, resource, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	require.NoError(t, retryOnConflict(ctx, resource.NamespacedName(), func(updateCtx context.Context, current PT) error {
		status := current.GetProjectStatus()
		status.Phase, status.Conditions = apiv2.ProjectPhaseUnknown, nil
		return client.Status().Update(updateCtx, current)
	}))
	terminal := PT(waitProjectPhase(t, ctx, client, resource, apiv2.ProjectPhaseFailed))
	requireReadyCondition(t, terminal.GetProjectStatus().Conditions, metav1.ConditionFalse, apiv2.ProjectReasonPreparationFailed)
	require.Equal(t, failed.GetProjectStatus().Conditions[0].Message, terminal.GetProjectStatus().Conditions[0].Message)
	kind.requireNoPhysical(t, ctx, namespace.Name)
	require.NoError(t, client.Delete(ctx, namespace))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
}

// Verifies that container TCP adapter ports are declared before creation, publish their runtime-assigned loopback
// binding through ProjectContainer once the adapter container starts, and are rejected on TCP application-port conflicts.
func TestV2ProjectContainerAdapterTCPPreparation(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"default", "shared-default", "zero", "explicit", "tcp-conflict", "udp-coexist"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			t.Cleanup(cancel)
			namespace := createV2ExecNamespace(t, ctx, client, "project-tcp-port-"+scenario)
			mode := apiv2.DebugAdapterModeTCPConnect
			if scenario == "shared-default" {
				mode = apiv2.DebugAdapterModeTCPConnectShared
			}
			project := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
				Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Container: apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{
					Image: &apiv2.PhysicalContainerImageConfig{Image: namespace.Name + "-image"},
				}},
					DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter", "--port={{port}}"},
						Mode: mode}},
				}}
			expectedPort := int32(4711)
			if scenario == "zero" {
				project.Spec.DebugAdapter.TCP = &apiv2.DebugAdapterTCPConfig{}
			} else if scenario == "explicit" {
				expectedPort = 5678
				project.Spec.DebugAdapter.TCP = &apiv2.DebugAdapterTCPConfig{Port: expectedPort}
			}
			if scenario == "tcp-conflict" || scenario == "udp-coexist" {
				protocol := commonapi.PortProtocolTCP
				if scenario == "udp-coexist" {
					protocol = commonapi.PortProtocolUDP
				}
				project.Spec.Container.Ports = []apiv2.LogicalContainerPort{{ContainerPort: expectedPort,
					LogicalServiceBinding: apiv2.LogicalServiceBinding{Name: "application", Service: &apiv2.LogicalServiceTemplate{
						Name: "application", LogicalServiceSpec: apiv2.LogicalServiceSpec{Protocol: protocol},
					}}}}
			}
			require.NoError(t, client.Create(ctx, project))
			if scenario == "tcp-conflict" {
				failed := waitProjectPhase(t, ctx, client, project, apiv2.ProjectPhaseFailed)
				requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, apiv2.ProjectReasonPreparationFailed)
				require.Contains(t, failed.Status.Conditions[0].Message, "adapter port conflicts")
				require.Empty(t, failed.Status.PhysicalContainerRef)
			} else {
				prepared := waitProjectPhase(t, ctx, client, project, apiv2.ProjectPhaseReady)
				require.Equal(t, expectedPort, prepared.Status.DebugAdapterPort)
				// Runtimes assign host bindings at start, which the first debug session performs.
				startProjectContainerAdapter(t, ctx, client, containerOrchestrator, prepared)
				prepared = waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
					return current.Status.DebugAdapterAddress != "", nil
				})
				host, port, addressErr := net.SplitHostPort(prepared.Status.DebugAdapterAddress)
				require.NoError(t, addressErr)
				require.Equal(t, "127.0.0.1", host)
				hostPort, portErr := strconv.Atoi(port)
				require.NoError(t, portErr)
				require.Positive(t, hostPort)
				physical := &apiv2.PhysicalContainer{}
				require.NoError(t, client.Get(ctx, types.NamespacedName{Name: prepared.Status.PhysicalContainerRef, Namespace: namespace.Name}, physical))
				listener := physical.Spec.Container.Ports[len(physical.Spec.Container.Ports)-1]
				require.Equal(t, expectedPort, listener.ContainerPort)
				require.Zero(t, listener.HostPort)
				require.Equal(t, "127.0.0.1", listener.HostIP)
				require.Equal(t, commonapi.PortProtocolTCP, listener.Protocol)
				require.Nil(t, prepared.Status.Debug, "container preparation must not launch an adapter")
			}
			require.NoError(t, client.Delete(ctx, project))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, project)
		})
	}
}

func serviceProjectProcess(name, namespace, root string, arguments []string, environment []commonapi.EnvVar) *apiv2.ProjectProcess {
	resource := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: root}, DebugAdapter: &apiv2.DebugAdapterConfig{Directory: root, Args: []string{"adapter"}}}}
	binding := apiv2.LogicalServiceBinding{Name: "http", Service: &apiv2.LogicalServiceTemplate{
		Name: "management", LogicalServiceSpec: apiv2.LogicalServiceSpec{Address: "127.0.0.1", Protocol: commonapi.PortProtocolUDP},
	}}

	resource.Spec.Process = apiv2.ProjectProcessTemplate{
		LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: namespace + "-command", Args: arguments, Env: environment,
			AmbientEnvironment: apiv2.AmbientEnvironment{Behavior: apiv2.EnvironmentBehaviorDoNotInherit}},
		Ports: []apiv2.LogicalProcessPort{{LogicalServiceBinding: binding, Address: "127.0.0.1"}},
	}

	return resource
}

func serviceProjectContainer(name, namespace, root string, arguments []string, environment []commonapi.EnvVar) *apiv2.ProjectContainer {
	resource := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: root}, DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: root, Args: []string{"adapter"}}}}}
	binding := apiv2.LogicalServiceBinding{Name: "http", Service: &apiv2.LogicalServiceTemplate{
		Name: "management", LogicalServiceSpec: apiv2.LogicalServiceSpec{Address: "127.0.0.1", Protocol: commonapi.PortProtocolUDP},
	}}

	resource.Spec.Container = apiv2.ProjectContainerTemplate{
		LogicalContainerConfig: apiv2.LogicalContainerConfig{
			Image: &apiv2.PhysicalContainerImageConfig{Image: namespace + "-image"}, Command: arguments, Env: environment,
		},
		Ports: []apiv2.LogicalContainerPort{{LogicalServiceBinding: binding, ContainerPort: 8080, Address: "127.0.0.1"}},
	}

	return resource
}

// Verifies that each Project kind prepares service-backed inputs without registering an application endpoint,
// preserves the declared values and keeps independently named services across replacement.
func TestV2ProjectServicePortsAndEvaluatedValues(t *testing.T) {
	t.Parallel()
	for _, kind := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{projectProcessKind.name, func(t *testing.T) {
			runProjectServicePortsAndEvaluatedValues(t, projectProcessKind,
				func(t *testing.T, ctx context.Context, prepared *apiv2.ProjectProcess, arguments []string, environment, _ []commonapi.EnvVar) {
					projectProcessKind.requireNoPhysical(t, ctx, prepared.Namespace)
					require.Equal(t, arguments, prepared.Spec.Process.Args)
					require.Equal(t, environment, prepared.Spec.Process.Env)
				})
		}},
		{projectContainerKind.name, func(t *testing.T) {
			runProjectServicePortsAndEvaluatedValues(t, projectContainerKind,
				func(t *testing.T, ctx context.Context, prepared *apiv2.ProjectContainer, arguments []string, environment, expectedEnv []commonapi.EnvVar) {
					physical := &apiv2.PhysicalContainer{}
					require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: prepared.Namespace, Name: prepared.Status.PhysicalContainerRef}, physical))
					require.Equal(t, "adapter", physical.Spec.Container.Entrypoint)
					require.Empty(t, physical.Spec.Container.Command)
					require.Equal(t, expectedEnv, physical.Spec.Container.Env)
					require.Equal(t, int32(8080), physical.Spec.Container.Ports[0].ContainerPort)
					require.Equal(t, commonapi.PortProtocolUDP, physical.Spec.Container.Ports[0].Protocol)
					require.Equal(t, arguments, prepared.Spec.Container.Command)
					require.Equal(t, environment, prepared.Spec.Container.Env)
				})
		}},
	} {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			kind.run(t)
		})
	}
}

func runProjectServicePortsAndEvaluatedValues[T commonapi.ObjectStruct, PT projectObjectPointer[T]](
	t *testing.T, kind projectKind[T, PT],
	verifyPrepared func(t *testing.T, ctx context.Context, prepared PT, arguments []string, environment, expectedEnv []commonapi.EnvVar),
) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	namespace := createV2ExecNamespace(t, ctx, client, "v2-project-services-"+kind.name)
	arguments := []string{`--listen={{addressForServing "http"}}:{{portForServing "http"}}`,
		`--consumer={{addressFor "project-management"}}:{{portFor "project-management"}}`}
	environment := []commonapi.EnvVar{
		{Name: "VALUE", Value: "{{"}, {Name: "VALUE", Value: `{{portForServing "http"}}`},
		{Name: "FRONT", Value: `{{addressFor "project-management"}}:{{portFor "project-management"}}`},
	}
	resource := kind.newServiceResource("project", namespace.Name, t.TempDir(), arguments, environment)
	require.NoError(t, client.Create(ctx, resource))
	running := PT(waitProjectPhase(t, ctx, client, resource, apiv2.ProjectPhaseReady))
	status := running.GetProjectStatus()
	require.Len(t, status.Ports, 1)
	port := status.Ports[0]
	require.Positive(t, port.Port)
	require.Equal(t, "project-management", port.ServiceRef)
	service := waitObjectAssumesStateEx(t, ctx, client, types.NamespacedName{Namespace: namespace.Name, Name: port.ServiceRef},
		func(current *apiv2.LogicalService) (bool, error) {
			return len(current.Status.EffectiveAddresses) != 0, nil
		})
	require.Empty(t, service.OwnerReferences)
	front := service.Status.EffectiveAddresses[0]
	expectedArgs := []string{fmt.Sprintf("--listen=127.0.0.1:%d", port.Port), fmt.Sprintf("--consumer=%s:%d", front.Address, front.Port)}
	expectedEnv := []commonapi.EnvVar{{Name: "VALUE", Value: fmt.Sprint(port.Port)}, {Name: "FRONT", Value: fmt.Sprintf("%s:%d", front.Address, front.Port)}}
	require.Equal(t, expectedArgs, status.EffectiveArgs)
	require.ElementsMatch(t, expectedEnv, status.EffectiveEnv)
	var endpoints apiv2.ServiceEndpointList
	require.NoError(t, client.List(ctx, &endpoints, ctrl_client.InNamespace(namespace.Name)))
	require.Empty(t, endpoints.Items)
	verifyPrepared(t, ctx, running, arguments, environment, expectedEnv)

	require.NoError(t, client.Patch(ctx, resource, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	waitProjectPhase(t, ctx, client, resource, apiv2.ProjectPhaseStopped)
	require.NoError(t, client.Delete(ctx, resource))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, resource)
	retained := &apiv2.LogicalService{}
	require.NoError(t, client.Get(ctx, service.NamespacedName(), retained))
	require.Equal(t, service.UID, retained.UID)
	replacement := kind.newServiceResource("project", namespace.Name, t.TempDir(), arguments, environment)
	require.NoError(t, client.Create(ctx, replacement))
	replacementRunning := PT(waitProjectPhase(t, ctx, client, replacement, apiv2.ProjectPhaseReady))
	require.NotEqual(t, resource.GetUID(), replacement.GetUID())
	require.Equal(t, service.Name, replacementRunning.GetProjectStatus().Ports[0].ServiceRef)
	require.NoError(t, client.Get(ctx, service.NamespacedName(), retained))
	require.Equal(t, service.UID, retained.UID)
	require.NoError(t, client.Delete(ctx, replacement))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, replacement)
}

// Verifies that, for each Project kind, a missing service template dependency retries without creating a physical
// resource, malformed templates remain terminal after Stop, and deletion can clean either preparation outcome.
func TestV2ProjectTemplatePreparationFailures(t *testing.T) {
	t.Parallel()
	for _, malformed := range []bool{false, true} {
		for _, kind := range []struct {
			name string
			run  func(t *testing.T)
		}{
			{projectProcessKind.name, func(t *testing.T) { runProjectTemplatePreparationFailures(t, projectProcessKind, malformed) }},
			{projectContainerKind.name, func(t *testing.T) { runProjectTemplatePreparationFailures(t, projectContainerKind, malformed) }},
		} {
			t.Run(fmt.Sprintf("%s/malformed=%t", kind.name, malformed), func(t *testing.T) {
				t.Parallel()
				kind.run(t)
			})
		}
	}
}

func runProjectTemplatePreparationFailures[T commonapi.ObjectStruct, PT projectObjectPointer[T]](t *testing.T, kind projectKind[T, PT], malformed bool) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	namespace := createV2ExecNamespace(t, ctx, client, fmt.Sprintf("v2-project-template-%s-%t", kind.name, malformed))
	arguments := []string{`{{portFor "absent"}}`}
	if malformed {
		arguments = []string{"{{"}
	}
	resource := kind.newServiceResource("project", namespace.Name, t.TempDir(), arguments, nil)
	kind.setPorts(resource, nil)
	require.NoError(t, client.Create(ctx, resource))
	expected := apiv2.ProjectPhasePending
	expectedReason := apiv2.ProjectReasonPreparing
	if malformed {
		expected = apiv2.ProjectPhaseFailed
		expectedReason = apiv2.ProjectReasonPreparationFailed
	}
	waitObjectAssumesStateEx[T, PT](t, ctx, client, resource.NamespacedName(), func(current *T) (bool, error) {
		status := PT(current).GetProjectStatus()
		return status.Phase == expected && len(status.Conditions) != 0 &&
			status.Conditions[0].Reason == string(expectedReason) &&
			status.Conditions[0].Message != "", nil
	})
	kind.requireNoPhysical(t, ctx, namespace.Name)
	if malformed {
		require.NoError(t, client.Patch(ctx, resource, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
		waitObjectAssumesStateEx[T, PT](t, ctx, client, resource.NamespacedName(), func(current *T) (bool, error) {
			project := PT(current)
			status := project.GetProjectStatus()
			return status.Phase == apiv2.ProjectPhaseFailed && project.GetProjectSpec().Stop &&
				status.Conditions[0].ObservedGeneration == project.GetGeneration(), nil
		})
		kind.requireNoPhysical(t, ctx, namespace.Name)
	} else {
		service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "absent", Namespace: namespace.Name},
			Spec: apiv2.LogicalServiceSpec{Address: "127.0.0.1"}}
		require.NoError(t, client.Create(ctx, service))
		waitProjectPhase(t, ctx, client, resource, apiv2.ProjectPhaseReady)
	}
	require.NoError(t, client.Delete(ctx, resource))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, resource)
}

// Verifies that ProjectContainer installs adapter files at the default or overridden destination before readiness,
// applies declared execute bits, ownership and umask, reports missing sources/files as preparation failures, and does not launch an adapter.
func TestV2ProjectContainerAdapterDirectoryPreparation(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"default", "custom", "missing", "executable", "missing-executable"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			t.Cleanup(cancel)
			namespace := createV2ExecNamespace(t, ctx, client, "v2-project-adapter-directory-"+scenario)
			source := t.TempDir()
			require.NoError(t, usvc_io.WriteFile(filepath.Join(source, "dependency.dll"), []byte("dependency"), 0644))
			require.NoError(t, usvc_io.WriteFile(filepath.Join(source, "adapter"), []byte("binary"), 0644))
			project := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
				Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Container: apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{
					Image: &apiv2.PhysicalContainerImageConfig{Image: namespace.Name + "-image"},
				}},
					DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: source, Args: []string{"{{adapterDirectory}}/adapter"}}},
				}}
			destination := apiv2.DefaultContainerDebugAdapterDirectory
			if scenario == "custom" {
				destination = "/custom/adapter"
				project.Spec.DebugAdapter.ContainerDirectory = destination
			} else if scenario == "missing" {
				project.Spec.DebugAdapter.Directory = filepath.Join(source, "missing")
			} else if scenario == "executable" {
				project.Spec.DebugAdapter.ExecutableFiles = []string{"adapter"}
				project.Spec.DebugAdapter.DefaultOwner, project.Spec.DebugAdapter.DefaultGroup = 1000, 1001
				umask := fs.FileMode(027)
				project.Spec.DebugAdapter.Umask = &umask
			} else if scenario == "missing-executable" {
				project.Spec.DebugAdapter.ExecutableFiles = []string{"missing"}
			}
			require.NoError(t, client.Create(ctx, project))
			expectedPhase := apiv2.ProjectPhaseReady
			if scenario == "missing" || scenario == "missing-executable" {
				expectedPhase = apiv2.ProjectPhaseFailed
			}
			observed := waitProjectPhase(t, ctx, client, project, expectedPhase)
			require.Nil(t, observed.Status.Debug)
			if scenario == "missing" || scenario == "missing-executable" {
				requireReadyCondition(t, observed.Status.Conditions, metav1.ConditionFalse, apiv2.ProjectReasonPreparationFailed)
				if scenario == "missing" {
					require.Contains(t, observed.Status.Conditions[0].Message, "directory source")
				} else {
					require.Contains(t, observed.Status.Conditions[0].Message, "executable file")
				}
			} else {
				physical := &apiv2.PhysicalContainer{}
				require.NoError(t, client.Get(ctx, ctrl_client.ObjectKey{Namespace: project.Namespace, Name: observed.Status.PhysicalContainerRef}, physical))
				require.Empty(t, physical.Spec.Container.CreateFiles)
				require.Len(t, physical.Spec.Container.CopyFiles, 1)
				require.Equal(t, source, physical.Spec.Container.CopyFiles[0].Directory)
				require.Equal(t, destination, physical.Spec.Container.CopyFiles[0].Destination)
				require.Equal(t, project.Spec.DebugAdapter.ExecutableFiles, physical.Spec.Container.CopyFiles[0].ExecutableFiles)
				require.Equal(t, project.Spec.DebugAdapter.DefaultOwner, physical.Spec.Container.CopyFiles[0].DefaultOwner)
				require.Equal(t, project.Spec.DebugAdapter.DefaultGroup, physical.Spec.Container.CopyFiles[0].DefaultGroup)
				require.Equal(t, project.Spec.DebugAdapter.Umask, physical.Spec.Container.CopyFiles[0].Umask)
				require.Empty(t, physical.Spec.Container.CopyFiles[0].Source)
				require.DirExists(t, source)

				copied, copiedErr := containerOrchestrator.GetCreatedFiles(observed.Status.ContainerID)
				require.NoError(t, copiedErr)
				require.Len(t, copied, 1)
				reader := tar.NewReader(bytes.NewReader(copied[0].Tar.Bytes()))
				found := false
				foundExecutable := false
				for {
					header, nextErr := reader.Next()
					if nextErr == io.EOF {
						break
					}
					require.NoError(t, nextErr)
					if header.Name == strings.TrimPrefix(destination, "/")+"/adapter" && scenario == "executable" {
						// The declared umask 027 removes write for the group and all access for other users.
						require.EqualValues(t, 0750, header.Mode&0777)
						require.Equal(t, 1000, header.Uid)
						require.Equal(t, 1001, header.Gid)
						foundExecutable = true
					}
					if header.Name == strings.TrimPrefix(destination, "/")+"/dependency.dll" {
						payload, readErr := io.ReadAll(reader)
						require.NoError(t, readErr)
						require.Equal(t, "dependency", string(payload))
						found = true
					}
				}
				require.True(t, found)
				if scenario == "executable" {
					require.True(t, foundExecutable)
				}
			}
			require.NoError(t, client.Delete(ctx, project))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, project)
		})
	}
}
