/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package controllers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap/zapcore"
	"golang.org/x/net/nettest"
	apimachinery_errors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"
	controller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	apiv1 "github.com/microsoft/dcp/api/v1"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/internal/proxy"
	"github.com/microsoft/dcp/internal/statestore"
	"github.com/microsoft/dcp/internal/telemetry"
	"github.com/microsoft/dcp/pkg/commonapi"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/logger"
	"github.com/microsoft/dcp/pkg/pointers"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/slices"
	"github.com/microsoft/dcp/pkg/syncmap"
)

type proxyInstanceData struct {
	proxy        proxy.Proxy
	stopProxy    context.CancelFunc
	reservations *networking.PortReservationSet
}

type serviceData struct {
	proxies       []proxyInstanceData
	startAttempts uint32
	warnedUser    bool
}

// Stores ServiceReconciler dependencies and configuration that often varies
// between normal execution and testing.
type ServiceReconcilerConfig struct {
	ProcessExecutor               process.Executor
	CreateProxy                   proxy.ProxyFactory
	AdditionalReconciliationDelay AdditionalReconciliationDelay
}

type ServiceReconciler struct {
	*ReconcilerBase[apiv1.Service, *apiv1.Service]
	ProxyConfigDir string
	serviceInfo    *syncmap.Map[types.NamespacedName, *serviceData]
	tracer         trace.Tracer
	config         ServiceReconcilerConfig
}

const (
	// With the default additional reconciliation delay of 2 seconds, this results in approximately 60 seconds
	// of the ServiceReconciler attempting to start the service (proxies) before giving up.
	// A typical failure is associated with port conflict, which may be transient.
	MaxServiceStartAttempts = 30

	serviceNamespaceKey = ".metadata.serviceNamespace"
	serviceNameKey      = ".metadata.serviceName"
)

var (
	serviceFinalizer string = fmt.Sprintf("%s/service-reconciler", apiv1.GroupVersion.Group)
)

func NewServiceReconciler(
	lifetimeCtx context.Context,
	client ctrl_client.Client,
	noCacheClient ctrl_client.Reader,
	log logr.Logger,
	config ServiceReconcilerConfig,
) *ServiceReconciler {
	if config.ProcessExecutor == nil {
		panic("ProcessExecutor is required")
	}

	base := NewReconcilerBase[apiv1.Service](client, noCacheClient, log, lifetimeCtx)

	r := ServiceReconciler{
		ReconcilerBase: base,
		config:         config, // Makes a copy
		ProxyConfigDir: filepath.Join(usvc_io.DcpTempDir(), "usvc-servicecontroller-serviceconfig"),
		serviceInfo:    &syncmap.Map[types.NamespacedName, *serviceData]{},
		tracer:         telemetry.GetTelemetrySystem().TracerProvider.Tracer("service-controller"),
	}

	if config.CreateProxy == nil {
		r.config.CreateProxy = proxy.NewRuntimeProxy
	}

	return &r
}

func (r *ServiceReconciler) SetupWithManager(mgr ctrl.Manager, name string) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &apiv1.Endpoint{}, serviceNamespaceKey, func(rawObj ctrl_client.Object) []string {
		endpoint := rawObj.(*apiv1.Endpoint)
		return []string{endpoint.Spec.ServiceNamespace}
	}); err != nil {
		r.Log.Error(err, "Failed to create serviceNamespace index for Endpoint")
		return err
	}

	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &apiv1.Endpoint{}, serviceNameKey, func(rawObj ctrl_client.Object) []string {
		endpoint := rawObj.(*apiv1.Endpoint)
		return []string{endpoint.Spec.ServiceName}
	}); err != nil {
		r.Log.Error(err, "Failed to create serviceName index for Endpoint")
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: MaxConcurrentReconciles}).
		For(&apiv1.Service{}).
		Watches(&apiv1.Endpoint{}, handler.EnqueueRequestsFromMapFunc(r.requestReconcileForEndpoint), builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		WatchesRawSource(r.GetReconciliationEventSource()).
		Named(name).
		Complete(r)
}

func (r *ServiceReconciler) requestReconcileForEndpoint(ctx context.Context, obj ctrl_client.Object) []reconcile.Request {
	endpoint := obj.(*apiv1.Endpoint)
	serviceNamespaceName := types.NamespacedName{
		Namespace: endpoint.Spec.ServiceNamespace,
		Name:      endpoint.Spec.ServiceName,
	}

	r.Log.V(1).Info("Endpoint updated, requesting service reconciliation", "Endpoint", endpoint, "ServiceName", serviceNamespaceName)
	return []reconcile.Request{
		{
			NamespacedName: serviceNamespaceName,
		},
	}
}

func (r *ServiceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithValues(
		"Service", req.NamespacedName.String(),
		"Reconciliation", atomic.AddUint32(&r.reconciliationSeqNo, 1),
	)

	if ctx.Err() != nil {
		log.V(1).Info("Request context expired, nothing to do...")
		return ctrl.Result{}, nil
	}

	svc := apiv1.Service{}
	if err := r.Get(ctx, req.NamespacedName, &svc); err != nil {
		if apimachinery_errors.IsNotFound(err) {
			log.V(1).Info("The Service object does not exist yet or was deleted")
			r.stopService(ctx, req.NamespacedName, nil, log)
			getNotFoundCounter.Add(ctx, 1)
			return ctrl.Result{}, nil
		} else {
			log.Error(err, "Failed to Get() the Service object")
			getFailedCounter.Add(ctx, 1)
			return ctrl.Result{}, err
		}
	} else {
		getSucceededCounter.Add(ctx, 1)
	}

	log = log.WithValues(logger.RESOURCE_LOG_STREAM_ID, svc.GetResourceId())

	var change objectChange
	patch := ctrl_client.MergeFromWithOptions(svc.DeepCopy(), ctrl_client.MergeFromWithOptimisticLock{})

	if svc.DeletionTimestamp != nil && !svc.DeletionTimestamp.IsZero() {
		log.V(1).Info("Service object is being deleted")
		r.stopService(ctx, svc.NamespacedName(), &svc, log)
		change = deleteFinalizer(&svc, serviceFinalizer, log)
		serviceCounters(ctx, &svc, -1) // Service is being deleted
	} else {
		change = ensureFinalizer(&svc, serviceFinalizer, log)
		// If we added a finalizer, we'll do the additional reconciliation next call
		if change == noChange {
			change |= r.ensureServiceEffectiveAddressAndPort(ctx, &svc, log)
		} else {
			serviceCounters(ctx, &svc, 1) // Service was just created
		}
	}

	result, err := r.SaveChangesWithDelay(ctx, &svc, patch, change, r.config.AdditionalReconciliationDelay, nil, log)
	return result, err
}

func (r *ServiceReconciler) stopService(ctx context.Context, svcName types.NamespacedName, svc *apiv1.Service, log logr.Logger) {
	serviceData, found := r.serviceInfo.LoadAndDelete(svcName)
	if !found || len(serviceData.proxies) == 0 {
		return
	}
	stopProxies(ctx, serviceData.proxies, log)
	if svc != nil {
		logger.ReleaseResourceLog(svc.GetResourceId())
	}
}

func (r *ServiceReconciler) ensureServiceEffectiveAddressAndPort(ctx context.Context, svc *apiv1.Service, log logr.Logger) objectChange {
	oldState := svc.Status.State
	oldEffectiveAddress := svc.Status.EffectiveAddress
	oldEffectivePort := svc.Status.EffectivePort
	oldEndpointNamespacedName := types.NamespacedName{
		Namespace: svc.Status.ProxylessEndpointNamespace,
		Name:      svc.Status.ProxylessEndpointName,
	}

	change := noChange

	serviceEndpoints, serviceEndpointsErr := r.getServiceEndpoints(ctx, svc, log)
	if serviceEndpointsErr != nil {
		// Service endpoint retrieval is just a read from K8s API server, if it fails, we will retry indefinitely,
		// it does not count as a service (proxy) startup attempt.
		return additionalReconciliationNeeded
	}

	if svc.Spec.AddressAllocationMode == apiv1.AddressAllocationModeProxyless {
		// Using Proxyless allocation mode
		if len(serviceEndpoints.Items) == 0 {
			// No Endpoints are available. Empty out the proxyless Endpoint namespace and name, and effective address and port.
			svc.Status.State = apiv1.ServiceStateNotReady
			svc.Status.ProxylessEndpointNamespace = ""
			svc.Status.ProxylessEndpointName = ""
			svc.Status.EffectiveAddress = ""
			svc.Status.EffectivePort = 0
		} else {
			// At least one Endpoint exists.
			svc.Status.State = apiv1.ServiceStateReady

			// If an Endpoint was previously chosen, we need to ensure it is still valid, and if not choose another.
			if svc.Status.ProxylessEndpointName != "" {
				// Ensure the previously chosen Endpoint still exists
				endpointStillExists := slices.Any(serviceEndpoints.Items, func(endpoint apiv1.Endpoint) bool {
					return endpoint.ObjectMeta.Namespace == svc.Status.ProxylessEndpointNamespace && endpoint.ObjectMeta.Name == svc.Status.ProxylessEndpointName
				})

				if !endpointStillExists {
					svc.Status.ProxylessEndpointNamespace = ""
					svc.Status.ProxylessEndpointName = ""
					svc.Status.EffectiveAddress = ""
					svc.Status.EffectivePort = 0
				}
			}

			if svc.Status.ProxylessEndpointNamespace == "" && svc.Status.ProxylessEndpointName == "" {
				// No proxyless Endpoint has been chosen yet (or the chosen one no longer exists), so we need to choose one
				svc.Status.ProxylessEndpointNamespace = serviceEndpoints.Items[0].ObjectMeta.Namespace
				svc.Status.ProxylessEndpointName = serviceEndpoints.Items[0].ObjectMeta.Name
				svc.Status.EffectiveAddress = serviceEndpoints.Items[0].Spec.Address
				svc.Status.EffectivePort = serviceEndpoints.Items[0].Spec.Port
			}
		}
	} else {
		// Using regular allocation mode with proxies

		svc.Status.State = apiv1.ServiceStateNotReady

		psd, proxyStartErr := r.startProxyIfNeeded(ctx, svc, log)
		if proxyStartErr != nil {
			if psd.startAttempts >= MaxServiceStartAttempts {
				proxyStartErr = serviceStartFailureCause(proxyStartErr)
				if networking.IsEphemeralPort(svc.Spec.Port) {
					start, end, _ := networking.GetEphemeralPortRange()
					log.Error(
						proxyStartErr,
						fmt.Sprintf("Service %s proxy failed to start; the service is configured to use a port in the ephemeral range on your machine; ports in the ephemeral range are used by the system for dynamic allocation and outgoing connections.", svc.NamespacedName().Name),
						"Port", svc.Spec.Port,
						"Ephemeral Range", fmt.Sprintf("%d-%d", start, end))
				} else {
					log.Error(proxyStartErr, "Could not start the proxy")
				}
				if oldState != apiv1.ServiceStateNotReady {
					return statusChanged
				} else {
					return noChange
				}
			} else {
				if psd.startAttempts > 2 && !psd.warnedUser && networking.IsEphemeralPort(svc.Spec.Port) {
					psd.warnedUser = true
					start, end, _ := networking.GetEphemeralPortRange()
					log.Error(
						proxyStartErr,
						fmt.Sprintf("Service %s is configured to use a port in the ephemeral range on your machine, which may cause conflicts; ports in the ephemeral range are used by the system for dynamic allocation and outgoing connections.", svc.NamespacedName().Name),
						"Port", svc.Spec.Port,
						"Ephemeral Range", fmt.Sprintf("%d-%d", start, end),
					)
				}

				log.V(1).Info("Could not start the proxy, will retry", "Attempt", psd.startAttempts, "Error", proxyStartErr.Error())
				return additionalReconciliationNeeded
			}
		}

		if len(serviceEndpoints.Items) > 0 {
			myPid := int64(os.Getpid())
			pointers.SetValue(&svc.Status.ProxyProcessPid, myPid)
			svc.Status.State = apiv1.ServiceStateReady
		}

		config := proxy.ProxyConfig{
			Endpoints: []proxy.Endpoint{},
		}

		for _, endpoint := range serviceEndpoints.Items {
			config.Endpoints = append(config.Endpoints, proxy.Endpoint{
				Address: endpoint.Spec.Address,
				Port:    endpoint.Spec.Port,
			})
		}

		for _, proxyInstanceData := range psd.proxies {
			configErr := proxyInstanceData.proxy.Configure(config)
			if configErr != nil {
				log.Error(configErr, "Could not configure the proxy")
			}
		}
	}

	if svc.Status.State != oldState {
		// If the log level is info, we'll only log when the service becomes ready
		logLevel, loggerErr := logger.GetDiagnosticsLogLevel()
		if loggerErr == nil && logLevel == zapcore.DebugLevel {
			log.V(1).Info(fmt.Sprintf("Service %s is now in state %s", svc.NamespacedName().Name, svc.Status.State))
		} else if svc.Status.State == apiv1.ServiceStateReady {
			log.Info(fmt.Sprintf("Service %s is now in state %s", svc.NamespacedName().Name, svc.Status.State))
		}

		change |= statusChanged
	}

	if svc.Spec.AddressAllocationMode != apiv1.AddressAllocationModeProxyless && (svc.Status.EffectiveAddress != oldEffectiveAddress || svc.Status.EffectivePort != oldEffectivePort) {
		log.V(1).Info(fmt.Sprintf("Service %s is now running on %s",
			svc.NamespacedName().Name,
			networking.AddressAndPort(svc.Status.EffectiveAddress, svc.Status.EffectivePort),
		))
		change |= statusChanged
	}

	if svc.Spec.AddressAllocationMode == apiv1.AddressAllocationModeProxyless && (svc.Status.ProxylessEndpointNamespace != oldEndpointNamespacedName.Namespace || svc.Status.ProxylessEndpointName != oldEndpointNamespacedName.Name) {
		if svc.Status.EffectiveAddress != "" || svc.Status.EffectivePort != 0 {
			log.V(1).Info(fmt.Sprintf("Proxyless service %s is now running on %s",
				svc.NamespacedName().Name,
				networking.AddressAndPort(svc.Status.EffectiveAddress, svc.Status.EffectivePort)),
			)
		}
		change |= statusChanged
	}

	return change
}

func (r *ServiceReconciler) getServiceEndpoints(ctx context.Context, svc *apiv1.Service, log logr.Logger) (apiv1.EndpointList, error) {
	var serviceEndpoints apiv1.EndpointList
	err := r.List(ctx, &serviceEndpoints, ctrl_client.MatchingFields{
		serviceNamespaceKey: svc.ObjectMeta.Namespace,
		serviceNameKey:      svc.ObjectMeta.Name,
	})
	if err != nil {
		log.Error(err, "Could not get associated endpoints")
		return apiv1.EndpointList{}, fmt.Errorf("could not get associated endpoints: %w", err)
	} else {
		return serviceEndpoints, nil
	}
}

// startProxyIfNeeded() starts all necessary proxies for the given service.
// No matter if an error occurs, a *serviceData is returned that is used for storing proxy information
// and count startup attempts for the service. The service data is stored in ServiceReconciler.serviceInfo
// before the method returns.
func (r *ServiceReconciler) startProxyIfNeeded(ctx context.Context, svc *apiv1.Service, log logr.Logger) (*serviceData, error) {
	psd, found := r.serviceInfo.Load(svc.NamespacedName())
	if !found {
		psd = &serviceData{}
	}

	requestedServiceAddress, requestedAddressErr := getRequestedServiceAddress(svc.Spec.Address, string(svc.Spec.AddressAllocationMode))

	if found && requestedAddressErr == nil && len(psd.proxies) > 0 {
		svc.Status.EffectiveAddress, svc.Status.EffectivePort = r.getEffectiveAddressAndPort(psd.proxies, requestedServiceAddress)
		return psd, nil
	}

	// Reset the overall status for the service
	svc.Status.ProxyProcessPid = apiv1.UnknownPID
	svc.Status.EffectiveAddress = ""
	svc.Status.EffectivePort = 0
	defer r.serviceInfo.Store(svc.NamespacedName(), psd)

	stopProxies(ctx, psd.proxies, log)
	psd.proxies = nil
	psd.startAttempts += 1

	if requestedAddressErr != nil {
		return psd, requestedAddressErr
	}

	proxyLog := r.Log.WithName("Proxy").WithValues("Service", svc.NamespacedName(), logger.RESOURCE_LOG_STREAM_ID, svc.GetResourceId())
	proxies, portAllocationErr := allocateServiceProxies(r.LifetimeCtx, r.config.CreateProxy, svc.Spec.Protocol, svc.Spec.Port, requestedServiceAddress, proxyLog)
	if portAllocationErr != nil {
		stopProxies(ctx, proxies, log)
		return psd, fmt.Errorf("could not create the proxy for the service: port allocation failed: %w", portAllocationErr)
	}

	for _, proxyInstanceData := range proxies {
		startErr := proxyInstanceData.proxy.Start()
		if startErr != nil {
			stopProxies(ctx, proxies, log)
			return psd, fmt.Errorf("could not start the proxy for the service: %w", startErr)
		} else {
			log.V(1).Info("Service proxy started",
				"ProxyListenAddress", proxyInstanceData.proxy.ListenAddress(),
				"ProxyListenPort", proxyInstanceData.proxy.ListenPort(),
				"ProxyEffectiveAddress", proxyInstanceData.proxy.EffectiveAddress(),
				"ProxyEffectivePort", proxyInstanceData.proxy.EffectivePort(),
			)
		}
	}

	svc.Status.EffectiveAddress, svc.Status.EffectivePort = r.getEffectiveAddressAndPort(proxies, requestedServiceAddress)
	log.V(1).Info("Service serving traffic",
		"IsProxied", svc.Spec.AddressAllocationMode != apiv1.AddressAllocationModeProxyless,
		"EffectiveAddress", svc.Status.EffectiveAddress,
		"EffectivePort", svc.Status.EffectivePort,
	)

	psd.proxies = proxies
	return psd, nil
}

// serviceStartFailureCause adds what is known about the port's state to the error that ended service startup attempts.
func serviceStartFailureCause(startErr error) error {
	switch {
	case errors.Is(startErr, statestore.ErrPortReservationHeld):
		return fmt.Errorf("another DCP instance has reserved the service port: %w", startErr)
	case networking.IsPortUnavailableError(startErr):
		return fmt.Errorf("the service port is in use by an unknown process or is restricted by the operating system: %w", startErr)
	default:
		return startErr
	}
}

// Allocates (but does not start) proxy instances for the given service.
func allocateServiceProxies(
	lifetimeCtx context.Context, createProxy proxy.ProxyFactory, protocol commonapi.PortProtocol,
	requestedPort int32, requestedServiceAddress string, log logr.Logger,
) ([]proxyInstanceData, error) {
	protocol = networking.NormalizePortProtocol(protocol)
	proxies := []proxyInstanceData{}
	reservations := &networking.PortReservationSet{}
	allocated := false
	defer func() {
		if !allocated {
			reservations.Release(lifetimeCtx, log)
		}
	}()

	var portAllocationErr error = nil

	ips, err := networking.GetPreferredHostIps(requestedServiceAddress)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("there is no available network interface for requested service address: %s", requestedServiceAddress)
	}

	// We will try to use the same port for all addresses if possible.
	var lastPort int32 = networking.InvalidPort
	usingSamePort := true

	for _, ip := range ips {
		proxyInstanceAddress := networking.IpToString(ip)

		proxyPort := requestedPort
		if proxyPort == 0 && usingSamePort {
			proxyPort = lastPort
		}
		if requestedPort != 0 {
			bindings, bindingsErr := portReservationBindings(protocol, proxyInstanceAddress, requestedPort)
			if bindingsErr != nil {
				portAllocationErr = errors.Join(portAllocationErr, bindingsErr)
				continue
			}
			if reserveErr := reservations.Reserve(lifetimeCtx, log, "", bindings...); reserveErr != nil {
				portAllocationErr = errors.Join(portAllocationErr, reserveErr)
				continue
			}
		} else if proxyPort != networking.InvalidPort {
			err = reservations.CheckPortAvailable(lifetimeCtx, protocol, proxyInstanceAddress, proxyPort, log)
			if err != nil {
				proxyPort = networking.InvalidPort
				usingSamePort = false
				log.Info("Could not use the same port for all addresses associated with requested service address, service will be reachable only using specific IP address",
					"AttemptedCommonPort", lastPort,
					"RequestedServiceAddress", requestedServiceAddress,
				)
			}
		}

		if proxyPort == networking.InvalidPort {
			proxyPort, err = reservations.GetFreePort(lifetimeCtx, protocol, proxyInstanceAddress, log)
			if err != nil {
				portAllocationErr = errors.Join(portAllocationErr, err)
				continue
			}
			lastPort = proxyPort
		}

		proxyCtx, cancelFunc := context.WithCancel(lifetimeCtx)
		proxies = append(proxies, proxyInstanceData{
			proxy:        createProxy(protocol, proxyInstanceAddress, proxyPort, proxyCtx, log),
			stopProxy:    cancelFunc,
			reservations: reservations,
		})
	}

	allocated = portAllocationErr == nil
	return proxies, portAllocationErr
}

func (r *ServiceReconciler) getEffectiveAddressAndPort(proxies []proxyInstanceData, requestedServiceAddress string) (string, int32) {
	if len(proxies) == 0 {
		return "", 0
	}

	eligibleProxies := slices.Select(proxies, func(pd proxyInstanceData) bool {
		return pd.proxy.State() == proxy.ProxyStateRunning
	})
	if len(eligibleProxies) == 0 {
		return "", 0
	}

	// We might bind to multiple addresses if the address specified by the service spec
	// is one of the pseudo-addresses (e.g. "localhost", "0.0.0.0.", or "[::]").

	// For any "hostname" style addresses (e.g. "localhost", "<machinename>"), we use "localhost" as the effective
	// address if possible.
	if _, parseErr := netip.ParseAddr(networking.ToStandaloneAddress(requestedServiceAddress)); parseErr != nil {
		portsInUse := make(map[int32]bool)
		for _, pd := range eligibleProxies {
			portsInUse[pd.proxy.EffectivePort()] = true
		}
		if len(portsInUse) == 1 {
			return networking.Localhost, eligibleProxies[0].proxy.EffectivePort()
		}
	}

	var isPreferredAddress func(string) bool
	switch networking.GetIpVersionPreference() {
	case networking.IpVersionPreference4:
		isPreferredAddress = networking.IsIPv4
	case networking.IpVersionPreference6:
		isPreferredAddress = networking.IsIPv6
	default:
		// We give preference to IPv4 because it is the safer default
		// (e.g. host.docker.internal resolves to IPv4 on dual-stack machines).
		isPreferredAddress = networking.IsIPv4
	}
	preferredProxies := slices.Select(eligibleProxies, func(pd proxyInstanceData) bool {
		return isPreferredAddress(pd.proxy.EffectiveAddress())
	})

	var sourceProxy proxy.Proxy
	if len(preferredProxies) > 0 {
		sourceProxy = preferredProxies[0].proxy
	} else {
		sourceProxy = eligibleProxies[0].proxy
	}

	return sourceProxy.EffectiveAddress(), sourceProxy.EffectivePort()
}

func getRequestedServiceAddress(address string, allocationMode string) (string, error) {
	requestedServiceAddress := address

	if requestedServiceAddress == "" {
		switch allocationMode {
		case string(apiv1.AddressAllocationModeLocalhost), "":
			requestedServiceAddress = networking.Localhost
		case string(apiv1.AddressAllocationModeIPv4ZeroOne):
			requestedServiceAddress = networking.IPv4LocalhostDefaultAddress
		case string(apiv1.AddressAllocationModeIPv4Loopback):
			// Use the standard LookupIP implementation because we want to specifically limit to IPv4 addresses
			ips, err := net.LookupIP(networking.Localhost)
			if err != nil {
				return "", fmt.Errorf("could not obtain IP address(es) for 'localhost': %w", err)
			}

			// Only select valid IPv4 addresses
			ips = slices.Select(ips, func(ip net.IP) bool {
				return ip.To4() != nil && nettest.SupportsIPv4()
			})

			if len(ips) == 0 {
				return "", fmt.Errorf("could not obtain valid IP address(es) for 'localhost': %w", err)
			}
			sort.Slice(ips, func(i, j int) bool { return ips[i].String() < ips[j].String() })
			requestedServiceAddress = networking.IpToString(ips[0])
		case string(apiv1.AddressAllocationModeIPv6ZeroOne):
			requestedServiceAddress = networking.IPv6LocalhostDefaultAddress
		case string(apiv1.AddressAllocationModeAllInterfaces):
			hostname, hostnameErr := networking.Hostname()
			if hostnameErr != nil {
				requestedServiceAddress = networking.Localhost
			} else {
				requestedServiceAddress = hostname
			}
		case string(apiv1.AddressAllocationModeIPv4AllInterfaces):
			requestedServiceAddress = networking.IPv4AllInterfaceAddress
		case string(apiv1.AddressAllocationModeIPv6AllInterfaces):
			requestedServiceAddress = networking.IPv6AllInterfaceAddress
		default:
			return "", fmt.Errorf("unsupported address allocation mode: %s", allocationMode)
		}
	}

	return requestedServiceAddress, nil
}

func stopProxies(ctx context.Context, proxies []proxyInstanceData, log logr.Logger) {
	if len(proxies) > 0 {
		log.V(1).Info("Stopping all proxies...")
		for _, proxyInstanceData := range proxies {
			proxyInstanceData.stopProxy()
		}
		for _, instance := range proxies {
			instance.reservations.Release(ctx, log)
		}
	}
}
