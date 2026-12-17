/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"fmt"
	"net"
	"slices"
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
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/logs"
	"github.com/microsoft/dcp/internal/networking"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that template services survive workload deletion and are reused by replacement instances,
// including pre-existing services with another owner and equivalent defaults, while endpoints remain instance-owned.
func TestV2LogicalServiceTemplateSurvivesWorkloadReplacement(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"process", "container"} {
		for _, source := range []string{"created", "existing"} {
			t.Run(kind+"/"+source, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
				defer cancel()
				namespace := createActiveV2Namespace(t, ctx, "v2-service-reuse-"+kind+"-"+source)
				name := types.NamespacedName{Name: "workload", Namespace: namespace.Name}
				serviceName := types.NamespacedName{Name: "workload-management", Namespace: namespace.Name}
				if source == "existing" {
					controller := true
					service := &apiv2.LogicalService{
						ObjectMeta: metav1.ObjectMeta{Name: serviceName.Name, Namespace: serviceName.Namespace,
							Annotations: map[string]string{"preserve": "existing-service"},
							OwnerReferences: []metav1.OwnerReference{{APIVersion: apiv2.GroupVersion.String(), Kind: "Namespace",
								Name: namespace.Name, UID: namespace.UID, Controller: &controller}},
						},
						Spec: apiv2.LogicalServiceSpec{
							Protocol: commonapi.PortProtocolTCP, Address: "127.0.0.1",
							AddressAllocationMode: apiv2.ServiceAddressAllocationModeLocalhost,
						},
					}
					require.NoError(t, client.Create(ctx, service))
				}
				var serviceUID, parentUID, endpointUID types.UID
				var retainedAddresses []apiv2.ServiceAddress
				var retainedSpec *apiv2.LogicalServiceSpec
				for instance := range 3 {
					binding := apiv2.LogicalServiceBinding{Name: "http", Service: &apiv2.LogicalServiceTemplate{
						Name: "management", LogicalServiceSpec: apiv2.LogicalServiceSpec{Address: "127.0.0.1"},
					}}
					if instance > 0 {
						binding.Service.Protocol = commonapi.PortProtocolTCP
						binding.Service.AddressAllocationMode = apiv2.ServiceAddressAllocationModeLocalhost
					}
					if instance == 2 {
						binding.Service.Port = 65000
					}
					var resource ctrl_client.Object
					if kind == "process" {
						process := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace},
							Spec: apiv2.LogicalProcessSpec{
								Process: &apiv2.LogicalProcessConfig{ExecutablePath: "service-reuse-process"},
								Ports:   []apiv2.LogicalProcessPort{{LogicalServiceBinding: binding, Address: "127.0.0.1", Port: 8080}},
							}}
						require.NoError(t, client.Create(ctx, process))
						resource = waitObjectAssumesState(t, ctx, name, func(current *apiv2.LogicalProcess) (bool, error) {
							if instance == 2 {
								return current.Status.PhysicalProcessRef == "" && len(current.Status.Conditions) > 0 &&
									strings.Contains(current.Status.Conditions[0].Message, "does not match the template"), nil
							}
							return current.Status.Phase == apiv2.LogicalProcessPhaseRunning, nil
						})
					} else {
						container := &apiv2.LogicalContainer{ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace},
							Spec: apiv2.LogicalContainerSpec{
								Container: &apiv2.LogicalContainerConfig{Image: &apiv2.PhysicalContainerImageConfig{Image: "service-reuse-image"}},
								Ports:     []apiv2.LogicalContainerPort{{LogicalServiceBinding: binding, ContainerPort: 8080}},
							}}
						require.NoError(t, client.Create(ctx, container))
						resource = waitObjectAssumesState(t, ctx, name, func(current *apiv2.LogicalContainer) (bool, error) {
							if instance == 2 {
								return current.Status.PhysicalContainerRef == "" && len(current.Status.Conditions) > 0 &&
									strings.Contains(current.Status.Conditions[0].Message, "does not match the template"), nil
							}
							return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
						})
					}
					require.NotEqual(t, parentUID, resource.GetUID())
					parentUID = resource.GetUID()
					if instance < 2 {
						service := waitObjectAssumesState(t, ctx, serviceName, func(current *apiv2.LogicalService) (bool, error) {
							return logicalServiceReady(current), nil
						})
						if instance == 0 {
							serviceUID, retainedAddresses, retainedSpec = service.UID, service.Status.EffectiveAddresses, service.Spec.DeepCopy()
						}
						require.Equal(t, serviceUID, service.UID)
						require.Equal(t, retainedAddresses, service.Status.EffectiveAddresses)
						require.Equal(t, *retainedSpec, service.Spec)
						var endpoints apiv2.ServiceEndpointList
						require.NoError(t, client.List(ctx, &endpoints, ctrl_client.InNamespace(namespace.Name)))
						require.Len(t, endpoints.Items, 1)
						require.True(t, metav1.IsControlledBy(&endpoints.Items[0], resource))
						require.NotEqual(t, endpointUID, endpoints.Items[0].UID)
						endpointUID = endpoints.Items[0].UID
					}
					require.NoError(t, client.Delete(ctx, resource))
					switch current := resource.(type) {
					case *apiv2.LogicalProcess:
						ctrl_testutil.WaitObjectDeleted[apiv2.LogicalProcess](t, ctx, client, current)
					case *apiv2.LogicalContainer:
						ctrl_testutil.WaitObjectDeleted[apiv2.LogicalContainer](t, ctx, client, current)
					}
					service := waitObjectAssumesState(t, ctx, serviceName, func(current *apiv2.LogicalService) (bool, error) {
						return current.Status.Phase == apiv2.LogicalServicePhaseRunning && !logicalServiceReady(current), nil
					})
					require.Equal(t, serviceUID, service.UID)
					require.Equal(t, retainedAddresses, service.Status.EffectiveAddresses)
					require.Equal(t, *retainedSpec, service.Spec)
					if source == "existing" {
						require.Len(t, service.OwnerReferences, 1)
						require.Equal(t, namespace.UID, service.OwnerReferences[0].UID)
						require.Equal(t, "existing-service", service.Annotations["preserve"])
					} else {
						require.Empty(t, service.OwnerReferences)
					}
					var remainingEndpoints apiv2.ServiceEndpointList
					require.NoError(t, client.List(ctx, &remainingEndpoints, ctrl_client.InNamespace(namespace.Name)))
					require.Empty(t, remainingEndpoints.Items)
				}
				require.NoError(t, client.Delete(ctx, namespace))
				ctrl_testutil.WaitObjectDeleted[apiv2.Namespace](t, ctx, client, namespace)
				ctrl_testutil.WaitObjectDeleted[apiv2.LogicalService](t, ctx, client,
					&apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: serviceName.Name, Namespace: serviceName.Namespace}})
			})
		}
	}
}

// Verifies that argument/environment service references gate logical workload startup even
// without declared ports, and that both controllers hash and launch the resolved address/port pair.
func TestV2LogicalValuesWaitForReferencedService(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"process", "container"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			namespace := createActiveV2Namespace(t, ctx, "v2-template-reference-"+kind)
			name := types.NamespacedName{Namespace: namespace.Name, Name: "workload"}
			arguments := []string{`{{portFor "dependency" "IPv4"}}`}
			environment := []commonapi.EnvVar{{Name: "HOST", Value: `{{addressFor "dependency" "IPv4"}}`}}
			if kind == "process" {
				resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace},
					Spec: apiv2.LogicalProcessSpec{Process: &apiv2.LogicalProcessConfig{ExecutablePath: "template-reference-process", Args: arguments, Env: environment}}}
				require.NoError(t, client.Create(ctx, resource))
				waitObjectAssumesState(t, ctx, name, func(current *apiv2.LogicalProcess) (bool, error) {
					return current.Status.Phase == apiv2.LogicalProcessPhasePending && len(current.Status.Conditions) > 0 &&
						current.Status.Conditions[0].Reason == string(apiv2.LogicalProcessReasonStarting) && current.Status.PhysicalProcessRef == "", nil
				})
			} else {
				resource := &apiv2.LogicalContainer{ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace},
					Spec: apiv2.LogicalContainerSpec{Container: &apiv2.LogicalContainerConfig{
						Image: &apiv2.PhysicalContainerImageConfig{Image: "template-reference-image"}, Command: arguments, Env: environment,
					}}}
				require.NoError(t, client.Create(ctx, resource))
				waitObjectAssumesState(t, ctx, name, func(current *apiv2.LogicalContainer) (bool, error) {
					return current.Status.Phase == apiv2.LogicalContainerPhasePending && len(current.Status.Conditions) > 0 &&
						current.Status.Conditions[0].Reason == string(apiv2.LogicalContainerReasonStarting) && current.Status.PhysicalContainerRef == "", nil
				})
			}

			service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "dependency", Namespace: namespace.Name},
				Spec: apiv2.LogicalServiceSpec{
					AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless,
				}}
			require.NoError(t, client.Create(ctx, service))
			endpoint := &apiv2.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "dependency", Namespace: namespace.Name},
				Spec: apiv2.ServiceEndpointSpec{ServiceRef: service.Name,
					Addresses: []apiv2.ServiceAddress{{Address: "127.0.0.1", Port: 5000}, {Address: "[::1]", Port: 5001}}}}
			require.NoError(t, client.Create(ctx, endpoint))
			if kind == "process" {
				running := waitObjectAssumesState(t, ctx, name, func(current *apiv2.LogicalProcess) (bool, error) {
					return current.Status.Phase == apiv2.LogicalProcessPhaseRunning, nil
				})
				physical := &apiv2.PhysicalProcess{}
				require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: name.Namespace, Name: running.Status.PhysicalProcessRef}, physical))
				require.Equal(t, []string{strconv.Itoa(5000)}, physical.Spec.Process.Args)
				require.Equal(t, []commonapi.EnvVar{{Name: "HOST", Value: "127.0.0.1"}}, physical.Spec.Process.Env)
			} else {
				running := waitObjectAssumesState(t, ctx, name, func(current *apiv2.LogicalContainer) (bool, error) {
					return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
				})
				physical := &apiv2.PhysicalContainer{}
				require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: name.Namespace, Name: running.Status.PhysicalContainerRef}, physical))
				require.Equal(t, []string{strconv.Itoa(5000)}, physical.Spec.Container.Command)
				require.Equal(t, []commonapi.EnvVar{{Name: "HOST", Value: "127.0.0.1"}}, physical.Spec.Container.Env)
			}
			require.NoError(t, client.Delete(ctx, namespace))
			ctrl_testutil.WaitObjectDeleted[apiv2.Namespace](t, ctx, client, namespace)
		})
	}
}

// Verifies that explicit family selectors resolve a default process endpoint's localhost address
// to a matching loopback IP while unqualified templates and published service addresses retain localhost.
func TestV2LogicalProcessFamilySelectorsResolveLocalhost(t *testing.T) {
	t.Parallel()
	for _, family := range []string{"IPv4", "IPv6"} {
		t.Run(family, func(t *testing.T) {
			t.Parallel()
			if family == "IPv6" && !networking.IsIPv6("::1") {
				t.Skip("IPv6 is unavailable")
			}
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			namespace := createActiveV2Namespace(t, ctx, "v2-process-localhost-"+strings.ToLower(family))
			producer := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "producer", Namespace: namespace.Name},
				Spec: apiv2.LogicalProcessSpec{
					Process: &apiv2.LogicalProcessConfig{ExecutablePath: namespace.Name + "-producer"},
					Ports: []apiv2.LogicalProcessPort{{Port: 8080, LogicalServiceBinding: apiv2.LogicalServiceBinding{
						Name: "http", Service: &apiv2.LogicalServiceTemplate{Name: "http",
							LogicalServiceSpec: apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}},
					}}},
				}}
			require.NoError(t, client.Create(ctx, producer))
			waitLogicalProcessPhase(t, ctx, producer.NamespacedName(), apiv2.LogicalProcessPhaseRunning)
			serviceName := types.NamespacedName{Name: "producer-http", Namespace: namespace.Name}
			published := waitObjectAssumesState(t, ctx, serviceName, func(current *apiv2.LogicalService) (bool, error) {
				return logicalServiceReady(current), nil
			})
			require.Equal(t, []apiv2.ServiceAddress{{Address: networking.Localhost, Port: 8080}}, published.Status.EffectiveAddresses)
			addressTemplate := fmt.Sprintf(`{{addressFor %q %q}}`, serviceName.Name, family)
			portTemplate := fmt.Sprintf(`{{portFor %q %q}}`, serviceName.Name, family)
			consumer := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "consumer", Namespace: namespace.Name},
				Spec: apiv2.LogicalProcessSpec{Process: &apiv2.LogicalProcessConfig{
					ExecutablePath: namespace.Name + "-consumer",
					Args:           []string{addressTemplate, portTemplate, fmt.Sprintf(`{{addressFor %q}}`, serviceName.Name)},
					Env:            []commonapi.EnvVar{{Name: "HOST", Value: addressTemplate}, {Name: "PORT", Value: portTemplate}},
				}}}
			require.NoError(t, client.Create(ctx, consumer))
			running := waitLogicalProcessPhase(t, ctx, consumer.NamespacedName(), apiv2.LogicalProcessPhaseRunning)
			physical := &apiv2.PhysicalProcess{}
			require.NoError(t, client.Get(ctx, types.NamespacedName{Name: running.Status.PhysicalProcessRef, Namespace: namespace.Name}, physical))
			resolvedAddress := physical.Spec.Process.Args[0]
			require.Equal(t, family == "IPv4", networking.IsIPv4(resolvedAddress))
			require.Equal(t, family == "IPv6", networking.IsIPv6(resolvedAddress))
			ip := net.ParseIP(networking.ToStandaloneAddress(resolvedAddress))
			require.NotNil(t, ip)
			require.True(t, ip.IsLoopback())
			require.Equal(t, networking.IpToString(ip), resolvedAddress)
			require.Equal(t, []string{resolvedAddress, "8080", networking.Localhost}, physical.Spec.Process.Args)
			require.Equal(t, []commonapi.EnvVar{{Name: "HOST", Value: resolvedAddress}, {Name: "PORT", Value: "8080"}}, physical.Spec.Process.Env)
			unchanged := &apiv2.LogicalService{}
			require.NoError(t, client.Get(ctx, serviceName, unchanged))
			require.Equal(t, published.Status.EffectiveAddresses, unchanged.Status.EffectiveAddresses)
			require.NoError(t, client.Delete(ctx, namespace))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
		})
	}
}

// Verifies that logical argument and environment templates with invalid service references fail
// preparation terminally without creating workload physical resources or image dependencies.
func TestV2LogicalValuesRejectInvalidServiceReferences(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"process", "container"} {
		for _, fieldName := range []string{"arguments", "environment"} {
			for _, reference := range []string{"", "INVALID"} {
				t.Run(kind+"/"+fieldName+"/"+reference, func(t *testing.T) {
					t.Parallel()
					ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
					defer cancel()
					referenceName := "empty"
					if reference != "" {
						referenceName = strings.ToLower(reference)
					}
					namespace := createActiveV2Namespace(t, ctx, "v2-invalid-reference-"+kind+"-"+fieldName+"-"+referenceName)
					name := types.NamespacedName{Namespace: namespace.Name, Name: "workload"}
					var arguments []string
					var environment []commonapi.EnvVar
					if fieldName == "arguments" {
						arguments = []string{fmt.Sprintf(`{{portFor %q}}`, reference)}
					} else {
						environment = []commonapi.EnvVar{{Name: "HOST", Value: fmt.Sprintf(`{{addressFor %q}}`, reference)}}
					}
					if kind == "process" {
						resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace},
							Spec: apiv2.LogicalProcessSpec{Process: &apiv2.LogicalProcessConfig{
								ExecutablePath: namespace.Name, Args: arguments, Env: environment,
							}}}
						require.NoError(t, client.Create(ctx, resource))
						failed := waitObjectAssumesState(t, ctx, name, func(current *apiv2.LogicalProcess) (bool, error) {
							return current.Status.Phase == apiv2.LogicalProcessPhaseFailed && len(current.Status.Conditions) > 0 &&
								current.Status.Conditions[0].Reason == string(apiv2.ConditionReason("FailedToStart")), nil
						})
						require.Contains(t, failed.Status.Conditions[0].Message, "invalid service reference")
						require.Empty(t, failed.Status.PhysicalProcessRef)
						require.Empty(t, testProcessExecutor.FindAll([]string{namespace.Name}, "", nil))
					} else {
						resource := &apiv2.LogicalContainer{ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace},
							Spec: apiv2.LogicalContainerSpec{Container: &apiv2.LogicalContainerConfig{
								Image: &apiv2.PhysicalContainerImageConfig{Image: namespace.Name}, Command: arguments, Env: environment,
							}}}
						require.NoError(t, client.Create(ctx, resource))
						failed := waitObjectAssumesState(t, ctx, name, func(current *apiv2.LogicalContainer) (bool, error) {
							return current.Status.Phase == apiv2.LogicalContainerPhaseFailed && len(current.Status.Conditions) > 0 &&
								current.Status.Conditions[0].Reason == string(apiv2.ConditionReason("FailedToStart")), nil
						})
						require.Contains(t, failed.Status.Conditions[0].Message, "invalid service reference")
						require.Empty(t, failed.Status.PhysicalContainerRef)
					}
					var processes apiv2.PhysicalProcessList
					require.NoError(t, client.List(ctx, &processes, ctrl_client.InNamespace(namespace.Name)))
					require.Empty(t, processes.Items)
					var containersList apiv2.PhysicalContainerList
					require.NoError(t, client.List(ctx, &containersList, ctrl_client.InNamespace(namespace.Name)))
					require.Empty(t, containersList.Items)
					var images apiv2.PhysicalContainerImageList
					require.NoError(t, client.List(ctx, &images, ctrl_client.InNamespace(namespace.Name)))
					require.Empty(t, images.Items)
					require.NoError(t, client.Delete(ctx, namespace))
					ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
				})
			}
		}
	}
}

func createTerminatingPreparationService(t *testing.T, ctx context.Context, namespace string) (*apiv2.LogicalService, func()) {
	t.Helper()
	const hold = "tests.dcp.microsoft.com/preparation-hold"
	service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "dependency", Namespace: namespace, Finalizers: []string{hold}},
		Spec: apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}}
	require.NoError(t, client.Create(ctx, service))
	require.NoError(t, client.Delete(ctx, service))
	release := sync.OnceFunc(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), defaultIntegrationTestTimeout)
		defer cleanupCancel()
		require.NoError(t, retryOnConflict(cleanupCtx, service.NamespacedName(), func(updateCtx context.Context, current *apiv2.LogicalService) error {
			current.Finalizers = slices.DeleteFunc(current.Finalizers, func(finalizer string) bool { return finalizer == hold })
			return client.Update(updateCtx, current)
		}))
		ctrl_testutil.WaitObjectDeleted(t, cleanupCtx, client, service)
	})
	t.Cleanup(release)
	return service, release
}

// Verifies that LogicalProcess stops retained identities during nonterminal preparation, while
// invalid templates and terminating dependencies stay failed after observing a later Stop request.
func TestV2LogicalProcessPreparationLifecycle(t *testing.T) {
	t.Parallel()
	for _, fieldName := range []string{"arguments", "environment"} {
		for _, keyKind := range []string{"computed", "explicit"} {
			for _, outcome := range []string{"waiting", "fatal", "terminating", "terminating-port", "mismatch"} {
				if (outcome == "terminating-port" || outcome == "mismatch") && fieldName != "arguments" {
					continue
				}
				t.Run(fieldName+"/"+keyKind+"/"+outcome, func(t *testing.T) {
					t.Parallel()
					ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
					defer cancel()
					namespace := createActiveV2Namespace(t, ctx, "v2-process-template-"+fieldName+"-"+keyKind+"-"+outcome)
					command := namespace.Name + "-" + string(namespace.UID) + "-command"
					spec := apiv2.LogicalProcessSpec{Mode: apiv2.LogicalProcessModePersistent, ProcessName: namespace.Name,
						Process: &apiv2.LogicalProcessConfig{ExecutablePath: command, Args: []string{"original"}}}
					if keyKind == "explicit" {
						spec.LifecycleKey = "retained-key"
					}
					first := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: namespace.Name}, Spec: spec}
					require.NoError(t, client.Create(ctx, first))
					running := waitLogicalProcessPhase(t, ctx, first.NamespacedName(), apiv2.LogicalProcessPhaseRunning)
					pid, pidErr := process.Int64_ToPidT(*running.Status.PID)
					require.NoError(t, pidErr)
					handle := process.NewHandle(pid, running.Status.IdentityTimestamp.Time)
					record, recordErr := testStateStore.GetPersistentProcess(ctx, first.GetLeaseKey())
					require.NoError(t, recordErr)
					t.Cleanup(func() {
						cleanupCtx := context.WithoutCancel(ctx)
						stopErr := testProcessExecutor.StopProcess(cleanupCtx, handle)
						require.True(t, stopErr == nil || process.IsProcessGoneErr(stopErr), "%v", stopErr)
						require.NoError(t, logs.RemoveOutputFiles(cleanupCtx, record.StdOutFile, record.StdErrFile))
						require.NoError(t, testStateStore.DeletePersistentProcess(cleanupCtx, record.ResourceKey))
					})
					require.NoError(t, client.Delete(ctx, first))
					ctrl_testutil.WaitObjectDeleted(t, ctx, client, first)
					require.NoError(t, testProcessExecutor.CheckProcessRunning(handle))
					replacementSpec := spec.DeepCopy()
					if keyKind == "explicit" {
						replacementSpec.LifecycleKey = "different-requested-key"
					}
					value := "{{"
					expectedPhase := apiv2.LogicalProcessPhaseFailed
					expectedReason := apiv2.ConditionReason("FailedToStart")
					var dependency *apiv2.LogicalService
					var releaseDependency func()
					var incompatibleService *apiv2.LogicalService
					if outcome == "waiting" {
						value = `{{portFor "missing"}}`
						expectedPhase = apiv2.LogicalProcessPhasePending
						expectedReason = apiv2.LogicalProcessReasonStarting
					} else if strings.HasPrefix(outcome, "terminating") {
						dependency, releaseDependency = createTerminatingPreparationService(t, ctx, namespace.Name)
						value = `{{portFor "dependency"}}`
						if outcome == "terminating-port" {
							value = "literal"
							expectedReason = apiv2.ConditionReason("FailedToStart")
							replacementSpec.Ports = []apiv2.LogicalProcessPort{{LogicalServiceBinding: apiv2.LogicalServiceBinding{
								Name: "http", ServiceRef: dependency.Name,
							}, Port: 8080}}
						}
					} else if outcome == "mismatch" {
						value, expectedReason = "literal", apiv2.ConditionReason("FailedToStart")
						incompatibleService = &apiv2.LogicalService{
							ObjectMeta: metav1.ObjectMeta{Name: first.Name + "-management", Namespace: namespace.Name},
							Spec:       apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless, Protocol: commonapi.PortProtocolUDP},
						}
						require.NoError(t, client.Create(ctx, incompatibleService))
						replacementSpec.Ports = []apiv2.LogicalProcessPort{{LogicalServiceBinding: apiv2.LogicalServiceBinding{
							Name: "http", Service: &apiv2.LogicalServiceTemplate{Name: "management",
								LogicalServiceSpec: apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}},
						}, Port: 8080}}
					}
					if fieldName == "arguments" {
						replacementSpec.Process.Args = []string{value}
					} else {
						replacementSpec.Process.Env = []commonapi.EnvVar{{Name: "VALUE", Value: value}}
					}
					replacement := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: first.Name, Namespace: namespace.Name}, Spec: *replacementSpec}
					require.NoError(t, client.Create(ctx, replacement))
					prepared := waitObjectAssumesState(t, ctx, replacement.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
						return current.Status.Phase == expectedPhase && len(current.Status.Conditions) > 0 &&
							current.Status.Conditions[0].Reason == string(expectedReason), nil
					})
					require.Empty(t, prepared.Status.PhysicalProcessRef)
					require.Empty(t, prepared.Status.EffectiveArgs)
					require.Empty(t, prepared.Status.EffectiveEnv)
					if dependency != nil {
						require.Contains(t, prepared.Status.Conditions[0].Message, "terminating")
						releaseDependency()
						require.NoError(t, client.Create(ctx, &apiv2.LogicalService{
							ObjectMeta: metav1.ObjectMeta{Name: dependency.Name, Namespace: dependency.Namespace}, Spec: dependency.Spec,
						}))
					}
					require.NoError(t, client.Patch(ctx, replacement,
						ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
					if outcome == "waiting" {
						stopped := waitLogicalProcessPhase(t, ctx, replacement.NamespacedName(), apiv2.LogicalProcessPhaseExited)
						require.Equal(t, replacement.Spec.LifecycleKey, stopped.Status.LifecycleKey)
						require.Equal(t, int64(record.PID), *stopped.Status.PID)
						var physicalResources apiv2.PhysicalProcessList
						require.NoError(t, client.List(ctx, &physicalResources, ctrl_client.InNamespace(namespace.Name)))
						require.Len(t, physicalResources.Items, 1)
						physical := &physicalResources.Items[0]
						require.Equal(t, stopped.Status.PhysicalProcessRef, physical.Name)
						require.True(t, physical.Spec.Stop)
						require.Equal(t, stopped.Status.PID, physical.Spec.PID)
						require.True(t, record.IdentityTime.Equal(physical.Spec.IdentityTimestamp.Time))
						require.Nil(t, physical.Spec.Process)
						require.Equal(t, record.StdOutFile, physical.Spec.StdoutFile)
						require.Equal(t, record.StdErrFile, physical.Spec.StderrFile)
						retainedRecord, retainedErr := testStateStore.GetPersistentProcess(ctx, replacement.GetLeaseKey())
						require.NoError(t, retainedErr)
						expectedRecord := *record
						expectedRecord.UpdatedAt = retainedRecord.UpdatedAt
						require.Equal(t, &expectedRecord, retainedRecord)
						require.True(t, process.IsProcessGoneErr(testProcessExecutor.CheckProcessRunning(handle)))
					} else {
						terminal := waitObjectAssumesState(t, ctx, replacement.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
							condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
							return current.Spec.Stop && condition != nil && condition.ObservedGeneration == current.Generation, nil
						})
						require.Equal(t, apiv2.LogicalProcessPhaseFailed, terminal.Status.Phase)
						requireReadyCondition(t, terminal.Status.Conditions, metav1.ConditionFalse, expectedReason)
						require.Empty(t, terminal.Status.PhysicalProcessRef)
						var physicalResources apiv2.PhysicalProcessList
						require.NoError(t, client.List(ctx, &physicalResources, ctrl_client.InNamespace(namespace.Name)))
						require.Empty(t, physicalResources.Items)
						require.NoError(t, testProcessExecutor.CheckProcessRunning(handle))
					}
					require.Len(t, testProcessExecutor.FindAll([]string{command}, "", nil), 1)
					if incompatibleService != nil {
						unchanged := &apiv2.LogicalService{}
						require.NoError(t, client.Get(ctx, incompatibleService.NamespacedName(), unchanged))
						require.Equal(t, incompatibleService.Spec, unchanged.Spec)
						require.Empty(t, unchanged.OwnerReferences)
					}
					require.NoError(t, client.Delete(ctx, namespace))
					ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
				})
			}
		}
	}
}

// Verifies that LogicalContainer stops a retained runtime during nonterminal preparation, while
// invalid templates and terminating dependencies stay failed after observing a later Stop request.
func TestV2LogicalContainerPreparationLifecycle(t *testing.T) {
	t.Parallel()
	for _, fieldName := range []string{"arguments", "environment"} {
		for _, keyKind := range []string{"computed", "explicit"} {
			for _, outcome := range []string{"waiting", "fatal", "terminating", "terminating-port", "mismatch"} {
				if (outcome == "terminating-port" || outcome == "mismatch") && fieldName != "arguments" {
					continue
				}
				t.Run(fieldName+"/"+keyKind+"/"+outcome, func(t *testing.T) {
					t.Parallel()
					ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
					defer cancel()
					namespace := createActiveV2Namespace(t, ctx, "v2-container-template-"+fieldName+"-"+keyKind+"-"+outcome)
					runtimeName := namespace.Name + "-" + string(namespace.UID) + "-runtime"
					spec := apiv2.LogicalContainerSpec{Mode: apiv2.LogicalContainerModePersistent, ContainerName: runtimeName,
						Container: &apiv2.LogicalContainerConfig{
							Image: &apiv2.PhysicalContainerImageConfig{Image: namespace.Name}, Command: []string{"original"},
						}}
					if keyKind == "explicit" {
						spec.LifecycleKey = "retained-key"
					}
					first := &apiv2.LogicalContainer{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: namespace.Name}, Spec: spec}
					require.NoError(t, client.Create(ctx, first))
					running := waitObjectAssumesState(t, ctx, first.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
						return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
					})
					removeRuntimeContainerOnCleanup(t, running.Status.ContainerID)
					require.NoError(t, client.Delete(ctx, first))
					ctrl_testutil.WaitObjectDeleted(t, ctx, client, first)
					retained, inspectErr := containerOrchestrator.InspectContainers(ctx, containers.InspectContainersOptions{Containers: []string{running.Status.ContainerID}})
					require.NoError(t, inspectErr)
					require.Len(t, retained, 1)
					require.Equal(t, containers.ContainerStatusRunning, retained[0].Status)
					replacementSpec := spec.DeepCopy()
					if keyKind == "explicit" {
						replacementSpec.LifecycleKey = "different-requested-key"
					}
					value := "{{"
					expectedPhase := apiv2.LogicalContainerPhaseFailed
					expectedReason := apiv2.ConditionReason("FailedToStart")
					var dependency *apiv2.LogicalService
					var releaseDependency func()
					var incompatibleService *apiv2.LogicalService
					if outcome == "waiting" {
						value = `{{portFor "missing"}}`
						expectedPhase = apiv2.LogicalContainerPhasePending
						expectedReason = apiv2.LogicalContainerReasonStarting
					} else if strings.HasPrefix(outcome, "terminating") {
						dependency, releaseDependency = createTerminatingPreparationService(t, ctx, namespace.Name)
						value = `{{portFor "dependency"}}`
						if outcome == "terminating-port" {
							value = "literal"
							expectedReason = apiv2.ConditionReason("FailedToStart")
							replacementSpec.Ports = []apiv2.LogicalContainerPort{{LogicalServiceBinding: apiv2.LogicalServiceBinding{
								Name: "http", ServiceRef: dependency.Name,
							}, ContainerPort: 8080}}
						}
					} else if outcome == "mismatch" {
						value, expectedReason = "literal", apiv2.ConditionReason("FailedToStart")
						incompatibleService = &apiv2.LogicalService{
							ObjectMeta: metav1.ObjectMeta{Name: first.Name + "-management", Namespace: namespace.Name},
							Spec:       apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless, Protocol: commonapi.PortProtocolUDP},
						}
						require.NoError(t, client.Create(ctx, incompatibleService))
						replacementSpec.Ports = []apiv2.LogicalContainerPort{{LogicalServiceBinding: apiv2.LogicalServiceBinding{
							Name: "http", Service: &apiv2.LogicalServiceTemplate{Name: "management",
								LogicalServiceSpec: apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}},
						}, ContainerPort: 8080}}
					}
					if fieldName == "arguments" {
						replacementSpec.Container.Command = []string{value}
					} else {
						replacementSpec.Container.Env = []commonapi.EnvVar{{Name: "VALUE", Value: value}}
					}
					replacement := &apiv2.LogicalContainer{ObjectMeta: metav1.ObjectMeta{Name: first.Name, Namespace: namespace.Name}, Spec: *replacementSpec}
					require.NoError(t, client.Create(ctx, replacement))
					prepared := waitObjectAssumesState(t, ctx, replacement.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
						return current.Status.Phase == expectedPhase && len(current.Status.Conditions) > 0 &&
							current.Status.Conditions[0].Reason == string(expectedReason), nil
					})
					require.Empty(t, prepared.Status.PhysicalContainerRef)
					if dependency != nil {
						require.Contains(t, prepared.Status.Conditions[0].Message, "terminating")
						releaseDependency()
						require.NoError(t, client.Create(ctx, &apiv2.LogicalService{
							ObjectMeta: metav1.ObjectMeta{Name: dependency.Name, Namespace: dependency.Namespace}, Spec: dependency.Spec,
						}))
					}
					require.NoError(t, client.Patch(ctx, replacement,
						ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
					expectedRuntimeState := containers.ContainerStatusRunning
					if outcome == "waiting" {
						stopped := waitObjectAssumesState(t, ctx, replacement.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
							return current.Status.Phase == apiv2.LogicalContainerPhaseExited, nil
						})
						require.Equal(t, running.Status.ContainerID, stopped.Status.ContainerID)
						require.Equal(t, replacement.Spec.LifecycleKey, stopped.Status.LifecycleKey)
						expectedRuntimeState = containers.ContainerStatusExited
					} else {
						terminal := waitObjectAssumesState(t, ctx, replacement.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
							condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
							return current.Spec.Stop && condition != nil && condition.ObservedGeneration == current.Generation, nil
						})
						require.Equal(t, apiv2.LogicalContainerPhaseFailed, terminal.Status.Phase)
						requireReadyCondition(t, terminal.Status.Conditions, metav1.ConditionFalse, expectedReason)
						require.Empty(t, terminal.Status.PhysicalContainerRef)
						var physicalResources apiv2.PhysicalContainerList
						require.NoError(t, client.List(ctx, &physicalResources, ctrl_client.InNamespace(namespace.Name)))
						require.Empty(t, physicalResources.Items)
						var images apiv2.PhysicalContainerImageList
						require.NoError(t, client.List(ctx, &images, ctrl_client.InNamespace(namespace.Name)))
						require.Empty(t, images.Items)
					}
					require.Equal(t, 1, containerOrchestrator.CreateContainerCallCount(runtimeName))
					require.Zero(t, containerOrchestrator.RemoveContainerCallCount(runtimeName))
					observed, observeErr := containerOrchestrator.InspectContainers(ctx, containers.InspectContainersOptions{Containers: []string{running.Status.ContainerID}})
					require.NoError(t, observeErr)
					require.Len(t, observed, 1)
					require.Equal(t, expectedRuntimeState, observed[0].Status)
					if incompatibleService != nil {
						unchanged := &apiv2.LogicalService{}
						require.NoError(t, client.Get(ctx, incompatibleService.NamespacedName(), unchanged))
						require.Equal(t, incompatibleService.Spec, unchanged.Spec)
						require.Empty(t, unchanged.OwnerReferences)
					}
					require.NoError(t, client.Delete(ctx, namespace))
					ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
				})
			}
		}
	}
}
