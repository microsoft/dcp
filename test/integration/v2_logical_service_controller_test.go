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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/controllers"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/internal/proxy"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/testutil"
)

type recordedServiceProxy struct {
	proxy.Proxy
	effectivePort int32
}

func (recorded *recordedServiceProxy) EffectivePort() int32 {
	return recorded.effectivePort
}

type serviceProxyRecorder struct {
	lock           sync.Mutex
	proxies        []*recordedServiceProxy
	effectivePorts []int32
}

func (recorder *serviceProxyRecorder) create(
	protocol commonapi.PortProtocol, address string, port int32, ctx context.Context, log logr.Logger,
) proxy.Proxy {
	recorder.lock.Lock()
	defer recorder.lock.Unlock()
	recorded := &recordedServiceProxy{
		Proxy:         ctrl_testutil.NewTestProxy(protocol, address, port, ctx, log),
		effectivePort: recorder.effectivePorts[len(recorder.proxies)],
	}
	recorder.proxies = append(recorder.proxies, recorded)
	return recorded
}

func (recorder *serviceProxyRecorder) snapshot() []*recordedServiceProxy {
	recorder.lock.Lock()
	defer recorder.lock.Unlock()
	return slices.Clone(recorder.proxies)
}

// waitControllerIdle waits until the observation stamp (from monotonicNow) is older than two scheduling and
// debounce cycles of testReconciliationTiming, which the observed controllers must use.
func waitControllerIdle(t *testing.T, ctx context.Context, lastRead *atomic.Int64) {
	t.Helper()
	require.NotZero(t, lastRead.Load())
	quietPeriod := 2 * (max(testReconciliationTiming.StandardDelay, testReconciliationTiming.RetryDelay,
		testReconciliationTiming.MonitoringDelay) + testReconciliationTiming.MaxDebounceDelay)
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, false, func(context.Context) (bool, error) {
		return time.Duration(monotonicNow()-lastRead.Load()) >= quietPeriod, nil
	}))
}

// Verifies that LogicalService becomes ready with endpoints, preserves its published address as
// endpoints change, and completes explicit service deletion and namespace deletion.
func TestV2LogicalServiceReadinessAndStableAddress(t *testing.T) {
	t.Parallel()
	for _, protocol := range []commonapi.PortProtocol{commonapi.PortProtocolTCP, commonapi.PortProtocolUDP} {
		for _, cleanup := range []string{"service", "namespace"} {
			t.Run(fmt.Sprintf("%s/%s", protocol, cleanup), func(t *testing.T) {
				t.Parallel()
				ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
				defer cancel()
				namespace := createActiveV2Namespace(t, ctx, "service-address-"+strings.ToLower(string(protocol))+"-"+cleanup)
				service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "service", Namespace: namespace.Name},
					Spec: apiv2.LogicalServiceSpec{Protocol: protocol, Address: "127.0.0.1"}}
				require.NoError(t, client.Create(ctx, service))
				pending := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
					return current.Status.Phase == apiv2.LogicalServicePhaseRunning && !logicalServiceReady(current) &&
						len(current.Status.EffectiveAddresses) == 1, nil
				})
				requireReadyCondition(t, pending.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalServiceReasonAllocated)
				addresses := slices.Clone(pending.Status.EffectiveAddresses)
				require.Equal(t, "127.0.0.1", addresses[0].Address)
				require.Positive(t, addresses[0].Port)

				endpoint := &apiv2.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: namespace.Name},
					Spec: apiv2.ServiceEndpointSpec{ServiceRef: namespace.Name + "/" + service.Name,
						Addresses: []apiv2.ServiceAddress{{Address: "127.0.0.1", Port: 61000}, {Address: "[::1]", Port: 61001}}}}
				require.NoError(t, client.Create(ctx, endpoint))
				ready := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
					return logicalServiceReady(current), nil
				})
				requireReadyCondition(t, ready.Status.Conditions, metav1.ConditionTrue, apiv2.LogicalServiceReasonReady)
				require.Equal(t, addresses, ready.Status.EffectiveAddresses)

				require.NoError(t, client.Delete(ctx, endpoint))
				ctrl_testutil.WaitObjectDeleted(t, ctx, client, endpoint)
				withoutEndpoints := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
					return current.Status.Phase == apiv2.LogicalServicePhaseRunning && !logicalServiceReady(current), nil
				})
				requireReadyCondition(t, withoutEndpoints.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalServiceReasonAllocated)
				require.Equal(t, addresses, withoutEndpoints.Status.EffectiveAddresses)
				replacement := &apiv2.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: endpoint.Name, Namespace: namespace.Name},
					Spec: apiv2.ServiceEndpointSpec{ServiceRef: service.Name,
						Addresses: []apiv2.ServiceAddress{{Address: "127.0.0.1", Port: 62000}}}}
				require.NoError(t, client.Create(ctx, replacement))
				require.NotEqual(t, endpoint.UID, replacement.UID)
				updated := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
					return logicalServiceReady(current), nil
				})
				require.Equal(t, addresses, updated.Status.EffectiveAddresses)
				storedEndpoint := &apiv2.ServiceEndpoint{}
				require.NoError(t, client.Get(ctx, replacement.NamespacedName(), storedEndpoint))
				require.Equal(t, replacement.Spec, storedEndpoint.Spec)

				if cleanup == "service" {
					require.NoError(t, client.Delete(ctx, service))
					ctrl_testutil.WaitObjectDeleted(t, ctx, client, service)
				}
				require.NoError(t, client.Delete(ctx, namespace))
				ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
				ctrl_testutil.WaitObjectDeleted(t, ctx, client, service)
				ctrl_testutil.WaitObjectDeleted(t, ctx, client, replacement)
			})
		}
	}
}

// Verifies that LogicalService preserves an established UDP forwarding stream across metadata
// reconciliations and forwards traffic to a replacement endpoint without changing its published address.
func TestV2LogicalServicePreservesUDPStreamAcrossReconciliation(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	// A real UDP proxy is needed to carry traffic; the shared TestProxy opens no sockets.
	server, _, startupErr := StartTestEnvironmentWithOptions(t, ctx, LogicalServiceController, fmt.Sprintf("%s-%d", t.Name(), monotonicNow()), t.TempDir(),
		TestEnvironmentOptions{CreateLogicalServiceProxy: proxy.NewRuntimeProxy})
	require.NoError(t, startupErr)
	apiClient := server.Client
	backend, backendErr := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, backendErr)
	defer func() { require.NoError(t, backend.Close()) }()
	deadline, hasDeadline := ctx.Deadline()
	require.True(t, hasDeadline)
	require.NoError(t, backend.SetDeadline(deadline))
	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "unchanged-udp-routes"}}
	require.NoError(t, apiClient.Create(ctx, namespace))
	service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "service", Namespace: namespace.Name},
		Spec: apiv2.LogicalServiceSpec{Protocol: commonapi.PortProtocolUDP, Address: "127.0.0.1"}}
	require.NoError(t, apiClient.Create(ctx, service))
	endpoint := &apiv2.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: namespace.Name},
		Spec: apiv2.ServiceEndpointSpec{ServiceRef: service.Name, Addresses: []apiv2.ServiceAddress{{
			Address: "127.0.0.1", Port: int32(backend.LocalAddr().(*net.UDPAddr).Port),
		}}}}
	require.NoError(t, apiClient.Create(ctx, endpoint))
	ready := waitObjectAssumesStateEx(t, ctx, apiClient, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return logicalServiceReady(current), nil
	})
	front := ready.Status.EffectiveAddresses[0]
	connection, connectionErr := net.Dial("udp", networking.AddressAndPort(front.Address, front.Port))
	require.NoError(t, connectionErr)
	defer func() { require.NoError(t, connection.Close()) }()
	require.NoError(t, connection.SetDeadline(deadline))
	_, requestErr := connection.Write([]byte("request"))
	require.NoError(t, requestErr)
	buffer := make([]byte, 32)
	received, backendClient, receiveErr := backend.ReadFrom(buffer)
	require.NoError(t, receiveErr)
	require.Equal(t, "request", string(buffer[:received]))
	for reconciliation := range 3 {
		require.NoError(t, apiClient.Patch(ctx, service, ctrl_client.RawPatch(types.MergePatchType,
			fmt.Appendf(nil, `{"metadata":{"annotations":{"test":"metadata-%d"}}}`, reconciliation))))
		endpoint.Annotations = map[string]string{"test": fmt.Sprintf("metadata-%d", reconciliation)}
		require.NoError(t, apiClient.Update(ctx, endpoint))
		waitObjectAssumesStateEx(t, ctx, apiClient, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
			condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
			return logicalServiceReady(current) && condition != nil && condition.ObservedGeneration == current.Generation &&
				current.Annotations["test"] == service.Annotations["test"], nil
		})
		_, replyErr := backend.WriteTo([]byte("reply"), backendClient)
		require.NoError(t, replyErr)
		responseSize, responseErr := connection.Read(buffer)
		require.NoError(t, responseErr)
		require.Equal(t, "reply", string(buffer[:responseSize]))
	}

	nextBackend, nextBackendErr := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, nextBackendErr)
	defer func() { require.NoError(t, nextBackend.Close()) }()
	require.NoError(t, nextBackend.SetDeadline(deadline))
	require.NoError(t, apiClient.Delete(ctx, endpoint))
	ctrl_testutil.WaitObjectDeleted(t, ctx, apiClient, endpoint)
	waitObjectAssumesStateEx(t, ctx, apiClient, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return current.Status.Phase == apiv2.LogicalServicePhaseRunning && !logicalServiceReady(current), nil
	})
	replacement := &apiv2.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: endpoint.Name, Namespace: namespace.Name},
		Spec: apiv2.ServiceEndpointSpec{ServiceRef: service.Name, Addresses: []apiv2.ServiceAddress{{
			Address: "127.0.0.1", Port: int32(nextBackend.LocalAddr().(*net.UDPAddr).Port),
		}}}}
	require.NoError(t, apiClient.Create(ctx, replacement))
	updated := waitObjectAssumesStateEx(t, ctx, apiClient, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return logicalServiceReady(current), nil
	})
	require.Equal(t, ready.Status.EffectiveAddresses, updated.Status.EffectiveAddresses)
	_, nextRequestErr := connection.Write([]byte("next request"))
	require.NoError(t, nextRequestErr)
	nextReceived, nextClient, nextReceiveErr := nextBackend.ReadFrom(buffer)
	require.NoError(t, nextReceiveErr)
	require.Equal(t, "next request", string(buffer[:nextReceived]))
	_, nextReplyErr := nextBackend.WriteTo([]byte("next reply"), nextClient)
	require.NoError(t, nextReplyErr)
	nextResponseSize, nextResponseErr := connection.Read(buffer)
	require.NoError(t, nextResponseErr)
	require.Equal(t, "next reply", string(buffer[:nextResponseSize]))
	require.NoError(t, apiClient.Delete(ctx, namespace))
	ctrl_testutil.WaitObjectDeleted(t, ctx, apiClient, namespace)
}

// Verifies that LogicalService retries a transient listener bind failure and publishes a ready
// service with its requested address and port once an endpoint is available.
func TestV2LogicalServiceRetriesInitialListenerStartup(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	const port int32 = 43171
	ctrl_testutil.InjectProxyStartFailures(port, 1)
	namespace := createActiveV2Namespace(t, ctx, "retry-listener-startup")
	service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "service", Namespace: namespace.Name},
		Spec: apiv2.LogicalServiceSpec{Address: "127.0.0.1", Port: port}}
	endpoint := &apiv2.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: namespace.Name},
		Spec: apiv2.ServiceEndpointSpec{ServiceRef: service.Name, Addresses: []apiv2.ServiceAddress{{Address: "127.0.0.1", Port: 61000}}}}
	require.NoError(t, client.Create(ctx, endpoint))
	require.NoError(t, client.Create(ctx, service))
	ready := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return logicalServiceReady(current), nil
	})
	requireReadyCondition(t, ready.Status.Conditions, metav1.ConditionTrue, apiv2.LogicalServiceReasonReady)
	require.Equal(t, []apiv2.ServiceAddress{{Address: "127.0.0.1", Port: port}}, ready.Status.EffectiveAddresses)
	require.NoError(t, client.Delete(ctx, namespace))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
}

// Verifies that LogicalService reports a terminal startup failure after persistent listener bind
// failures and preserves that failure after a metadata update has been observed.
func TestV2LogicalServicePreservesExhaustedListenerStartupFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	const port int32 = 43172
	ctrl_testutil.InjectProxyStartFailures(port, controllers.MaxServiceStartAttempts)
	namespace := createActiveV2Namespace(t, ctx, "exhausted-listener-startup")
	service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "service", Namespace: namespace.Name},
		Spec: apiv2.LogicalServiceSpec{Address: "127.0.0.1", Port: port}}
	require.NoError(t, client.Create(ctx, service))
	failed := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return current.Status.Phase == apiv2.LogicalServicePhaseFailed, nil
	})
	requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalServiceReasonFailedToStart)
	failureCondition := apimeta.FindStatusCondition(failed.Status.Conditions, string(apiv2.ConditionReady))
	require.Contains(t, failureCondition.Message, "start service listener")
	require.Empty(t, failed.Status.EffectiveAddresses)
	require.NoError(t, client.Patch(ctx, service, ctrl_client.RawPatch(types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"test":"metadata-only"}}}`))))
	observed := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Annotations["test"] == "metadata-only" && condition != nil &&
			condition.ObservedGeneration == current.Generation, nil
	})
	require.Equal(t, apiv2.LogicalServicePhaseFailed, observed.Status.Phase)
	requireReadyCondition(t, observed.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalServiceReasonFailedToStart)
	require.Equal(t, failureCondition.Message, apimeta.FindStatusCondition(observed.Status.Conditions, string(apiv2.ConditionReady)).Message)
	require.Empty(t, observed.Status.EffectiveAddresses)
	require.NoError(t, client.Delete(ctx, namespace))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
}

// Verifies that LogicalService publishes every available IPv4/IPv6 listener with its own
// reported effective port, rather than collapsing addresses or assuming a common port.
func TestV2LogicalServicePublishesAllListenerAddresses(t *testing.T) {
	t.Parallel()
	ips, lookupErr := networking.GetPreferredHostIps(networking.Localhost)
	require.NoError(t, lookupErr)
	ipv4, ipv6 := false, false
	for _, ip := range ips {
		ipv4 = ipv4 || networking.IsValidIPv4(ip)
		ipv6 = ipv6 || networking.IsValidIPv6(ip)
	}
	if !ipv4 || !ipv6 {
		t.Skip("preferred localhost addresses do not include both IPv4 and IPv6")
	}
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	recorder := &serviceProxyRecorder{}
	for addressIndex := range ips {
		recorder.effectivePorts = append(recorder.effectivePorts, int32(41000+addressIndex))
	}
	// A custom proxy factory is needed to report distinct effective ports per listener address.
	serverInfo, _, startupErr := StartTestEnvironmentWithOptions(t, ctx, LogicalServiceController, fmt.Sprintf("%s-%d", t.Name(), monotonicNow()), t.TempDir(),
		TestEnvironmentOptions{CreateLogicalServiceProxy: recorder.create})
	require.NoError(t, startupErr)
	apiClient := serverInfo.Client
	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "multi-address-service"}}
	require.NoError(t, apiClient.Create(ctx, namespace))
	service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "service", Namespace: namespace.Name}}
	require.NoError(t, apiClient.Create(ctx, service))
	pending := waitObjectAssumesStateEx(t, ctx, apiClient, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return current.Status.Phase == apiv2.LogicalServicePhaseRunning && !logicalServiceReady(current) &&
			len(current.Status.EffectiveAddresses) == len(ips), nil
	})
	listeners := recorder.snapshot()
	var expected []apiv2.ServiceAddress
	for _, listener := range listeners {
		expected = append(expected, apiv2.ServiceAddress{
			Address: listener.EffectiveAddress(), Port: listener.EffectivePort(),
		})
	}
	require.ElementsMatch(t, expected, pending.Status.EffectiveAddresses)
	require.NotEqual(t, expected[0].Port, expected[1].Port)
	endpoint := &apiv2.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: namespace.Name},
		Spec: apiv2.ServiceEndpointSpec{ServiceRef: service.Name, Addresses: []apiv2.ServiceAddress{{Address: "127.0.0.1", Port: 62000}}}}
	require.NoError(t, apiClient.Create(ctx, endpoint))
	ready := waitObjectAssumesStateEx(t, ctx, apiClient, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return logicalServiceReady(current), nil
	})
	require.ElementsMatch(t, expected, ready.Status.EffectiveAddresses)
	require.NoError(t, apiClient.Delete(ctx, namespace))
	ctrl_testutil.WaitObjectDeleted(t, ctx, apiClient, namespace)
}

// Verifies that proxyless LogicalService retains its producer until deletion, publishes the
// failover producer's addresses, and reallocates when endpoints become available again.
func TestV2LogicalServiceProxylessKeepsSelectedProducer(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "proxyless-service")
	service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "service", Namespace: namespace.Name},
		Spec: apiv2.LogicalServiceSpec{
			Address: "not-bound.invalid", Port: 12345, AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless,
		}}
	require.NoError(t, client.Create(ctx, service))
	pending := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return current.Status.Phase == apiv2.LogicalServicePhasePending, nil
	})
	require.Empty(t, pending.Status.EffectiveAddresses)
	require.Empty(t, pending.Status.ProxylessEndpointRef)
	selected := &apiv2.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "middle", Namespace: namespace.Name},
		Spec: apiv2.ServiceEndpointSpec{ServiceRef: service.Name,
			Addresses: []apiv2.ServiceAddress{{Address: "127.0.0.1", Port: 64000}, {Address: "[::1]", Port: 64001}}}}
	require.NoError(t, client.Create(ctx, selected))
	first := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return current.Status.ProxylessEndpointRef == selected.Name && logicalServiceReady(current), nil
	})
	require.Equal(t, selected.Spec.Addresses, first.Status.EffectiveAddresses)
	earlier := &apiv2.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "aaa", Namespace: namespace.Name},
		Spec: apiv2.ServiceEndpointSpec{ServiceRef: service.Name,
			Addresses: []apiv2.ServiceAddress{{Address: "127.0.0.1", Port: 65000}, {Address: "[::1]", Port: 65001}}}}
	require.NoError(t, client.Create(ctx, earlier))
	selected.Finalizers = []string{"tests.dcp.microsoft.com/hold"}
	t.Cleanup(func() {
		cleanupCtx := context.WithoutCancel(ctx)
		currentEndpoint := &apiv2.ServiceEndpoint{}
		if getErr := client.Get(cleanupCtx, selected.NamespacedName(), currentEndpoint); getErr != nil {
			require.NoError(t, ctrl_client.IgnoreNotFound(getErr))
			return
		}
		currentEndpoint.Finalizers = slices.DeleteFunc(currentEndpoint.Finalizers, func(finalizer string) bool {
			return finalizer == "tests.dcp.microsoft.com/hold"
		})
		require.NoError(t, client.Update(cleanupCtx, currentEndpoint))
	})
	require.NoError(t, client.Update(ctx, selected))
	updated := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return current.Status.ProxylessEndpointRef == selected.Name && slices.Equal(current.Status.EffectiveAddresses, selected.Spec.Addresses), nil
	})
	requireReadyCondition(t, updated.Status.Conditions, metav1.ConditionTrue, apiv2.LogicalServiceReasonReady)
	require.NoError(t, client.Delete(ctx, selected))
	failover := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return current.Status.ProxylessEndpointRef == earlier.Name && logicalServiceReady(current), nil
	})
	require.Equal(t, earlier.Spec.Addresses, failover.Status.EffectiveAddresses)
	require.NoError(t, client.Get(ctx, selected.NamespacedName(), selected))
	require.False(t, selected.DeletionTimestamp.IsZero())
	selected.Finalizers = nil
	require.NoError(t, client.Update(ctx, selected))
	require.NoError(t, client.Delete(ctx, earlier))
	empty := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return current.Status.Phase == apiv2.LogicalServicePhasePending && !logicalServiceReady(current) &&
			current.Status.ProxylessEndpointRef == "", nil
	})
	require.Empty(t, empty.Status.EffectiveAddresses)
	requireReadyCondition(t, empty.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalServiceReasonStarting)
	require.NoError(t, client.Create(ctx, &apiv2.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "replacement", Namespace: namespace.Name},
		Spec: apiv2.ServiceEndpointSpec{ServiceRef: service.Name, Addresses: []apiv2.ServiceAddress{{Address: "127.0.0.1", Port: 63000}}}}))
	reallocated := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return current.Status.ProxylessEndpointRef == "replacement" && logicalServiceReady(current), nil
	})
	require.Equal(t, []apiv2.ServiceAddress{{Address: "127.0.0.1", Port: 63000}}, reallocated.Status.EffectiveAddresses)
	requireReadyCondition(t, reallocated.Status.Conditions, metav1.ConditionTrue, apiv2.LogicalServiceReasonReady)
	require.NoError(t, client.Delete(ctx, namespace))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
}
