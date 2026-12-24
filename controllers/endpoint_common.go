/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package controllers

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	apiv1 "github.com/microsoft/dcp/api/v1"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/internal/statestore"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/logger"
	"github.com/microsoft/dcp/pkg/ports"
	"github.com/microsoft/dcp/pkg/slices"
	"github.com/microsoft/dcp/pkg/syncmap"
)

// The cache of endpoints created for a given workload and service combination.
var workloadEndpointCache *syncmap.Map[ServiceWorkloadEndpointKey, []apiv1.Endpoint] = &syncmap.Map[ServiceWorkloadEndpointKey, []apiv1.Endpoint]{}

type endpointPortReservationKey struct {
	owner   types.UID
	service types.NamespacedName
	// address is the producer's normalized bind address.
	address string
	port    int32
}

var endpointPortReservations syncmap.Map[endpointPortReservationKey, *networking.PortReservationSet]
var workloadPortReservations syncmap.Map[types.UID, *networking.PortReservationSet]

type ServiceWorkloadEndpointKey struct {
	commonapi.NamespacedNameWithKind
	ServiceName string
}

// serviceWorkloadEndpointKey resolves GVK from scheme when owner was loaded via an uncached
// reader that leaves TypeMeta empty, ensuring consistent cache keys across cached and uncached reconciliations.
func serviceWorkloadEndpointKey(
	scheme *runtime.Scheme,
	owner commonapi.DcpModelObject,
	serviceName string,
) ServiceWorkloadEndpointKey {
	nnk := commonapi.GetNamespacedNameWithKind(owner)
	if nnk.Kind.Empty() && scheme != nil {
		if gvk, gvkErr := apiutil.GVKForObject(owner, scheme); gvkErr == nil {
			nnk.Kind = gvk
		}
	}
	return ServiceWorkloadEndpointKey{
		NamespacedNameWithKind: nnk,
		ServiceName:            serviceName,
	}
}

type EndpointOwner[EndpointCreationContext any] interface {
	ctrl_client.Client

	// Creates (but does not persist) new Endpoint objects for the given Service
	// exposed by the workload object (owner parameter). The Service is represented by the serviceProducer parameter.
	// Additional context data needed for Endpoint creation is passed in the ecc parameter.
	// Existing Endpoints for the same workload and service combination are passed via the existingEndpoints parameter.
	// The function should ONLY create new Endpoints that are "missing", i.e. the existing Endpoint is not sufficient.
	createEndpoints(
		ctx context.Context,
		owner ctrl_client.Object,
		serviceProducer commonapi.ServiceProducer,
		existingEndpoints []*apiv1.Endpoint,
		ecc EndpointCreationContext,
		log logr.Logger,
	) ([]*apiv1.Endpoint, error)

	// Validates that the existing Endpoint objects correctly represent the Service exposed by the workload object.
	// Returns two lists: the first list contains valid existing Endpoints that can be kept as-is,
	// the second list contains invalid existing Endpoints that should be deleted.
	validateExistingEndpoints(
		ctx context.Context,
		owner ctrl_client.Object,
		serviceProducer commonapi.ServiceProducer,
		endpoints []*apiv1.Endpoint,
		ecc EndpointCreationContext,
		log logr.Logger,
	) ([]*apiv1.Endpoint, []*apiv1.Endpoint, error)
}

// serviceProducerServicesKey indexes workloads by the Services their service-producer annotation names.
const serviceProducerServicesKey = ".metadata.serviceProducerServices"

// serviceCreated passes only Service creation, which lets producers claim ports deferred until the Service existed.
var serviceCreated = predicate.Funcs{
	UpdateFunc:  func(event.UpdateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

// setupServiceProducerIndex indexes workload objects by the Services their service-producer annotation names.
func setupServiceProducerIndex(mgr ctrl.Manager, workload commonapi.DcpModelObject) error {
	return mgr.GetFieldIndexer().IndexField(context.Background(), workload, serviceProducerServicesKey, func(rawObj ctrl_client.Object) []string {
		// An invalid annotation is reported when the workload reconciles.
		producers, _ := commonapi.GetServiceProducersForObject(rawObj.(commonapi.DcpModelObject), logr.Discard())
		return slices.Map[string](producers, func(producer commonapi.ServiceProducer) string {
			return producer.ServiceNamespacedName().String()
		})
	})
}

// requestServiceProducers returns a map function that requests reconciliation of the workloads in list
// whose service-producer annotation names the mapped Service. The list must be indexed by setupServiceProducerIndex.
func requestServiceProducers(reader ctrl_client.Reader, list ctrl_client.ObjectList, log logr.Logger) handler.MapFunc {
	return func(ctx context.Context, service ctrl_client.Object) []reconcile.Request {
		serviceName := types.NamespacedName{Namespace: service.GetNamespace(), Name: service.GetName()}
		producers := list.DeepCopyObject().(ctrl_client.ObjectList)
		if listErr := reader.List(ctx, producers, ctrl_client.MatchingFields{serviceProducerServicesKey: serviceName.String()}); listErr != nil {
			log.Error(listErr, "Failed to list workloads producing Service", "Service", serviceName.String())
			return nil
		}
		items, extractErr := apimeta.ExtractList(producers)
		if extractErr != nil {
			log.Error(extractErr, "Failed to read workloads producing Service", "Service", serviceName.String())
			return nil
		}
		requests := make([]reconcile.Request, 0, len(items))
		for _, item := range items {
			if producer, isObject := item.(ctrl_client.Object); isObject {
				requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: producer.GetNamespace(), Name: producer.GetName()}})
			}
		}
		return requests
	}
}

func SetupEndpointIndexWithManager(mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(context.Background(), &apiv1.Endpoint{}, commonapi.WorkloadOwnerKey, func(rawObj ctrl_client.Object) []string {
		endpoint := rawObj.(*apiv1.Endpoint)
		return slices.Map[string](endpoint.OwnerReferences, func(ref metav1.OwnerReference) string {
			return string(ref.UID)
		})
	})
}

// reserveServiceProducerEndpointPort claims a producer's binding using its Service's protocol, retaining the claim
// under the producer's UID until releaseWorkloadPortReservations. A producer whose Service does not exist yet is not
// claimed; the claim is made once the Service is created and the producer reconciles again.
// resourceKey is the producer's lease key when it is a persistent resource, or empty.
func reserveServiceProducerEndpointPort(
	ctx context.Context,
	client ctrl_client.Reader,
	owner ctrl_client.Object,
	serviceProducer commonapi.ServiceProducer,
	address string,
	port int32,
	resourceKey string,
	log logr.Logger,
) error {
	normalizedAddress, addressErr := networking.NormalizePortAllocationAddress(address)
	if addressErr != nil {
		return addressErr
	}
	key := endpointPortReservationKey{owner: owner.GetUID(), service: serviceProducer.ServiceNamespacedName(), address: normalizedAddress, port: port}
	reservations, retained := endpointPortReservations.Load(key)
	bindings, bindingsErr := serviceProducerPortBindings(ctx, client, serviceProducer, address, port)
	if bindingsErr != nil {
		return bindingsErr
	}
	if len(bindings) == 0 {
		if !retained {
			log.V(1).Info("Deferring producer port reservation until its Service is available",
				"Service", serviceProducer.ServiceNamespacedName().String())
		}
		return nil // A retained claim keeps the producer's original binding after Service deletion.
	}
	if !retained {
		reservations = &networking.PortReservationSet{}
	}
	if reserveErr := reservations.Reserve(ctx, log, resourceKey, bindings...); reserveErr != nil {
		return reserveErr
	}
	endpointPortReservations.Store(key, reservations)
	return nil
}

// serviceProducerPortBindings returns the bindings of a producer listening on address and port, using its Service's
// protocol. It returns no bindings when the Service does not exist.
func serviceProducerPortBindings(
	ctx context.Context, client ctrl_client.Reader, serviceProducer commonapi.ServiceProducer, address string, port int32,
) ([]ports.Binding, error) {
	var svc apiv1.Service
	if getErr := client.Get(ctx, serviceProducer.ServiceNamespacedName(), &svc); getErr != nil {
		if apierrors.IsNotFound(getErr) {
			return nil, nil
		}
		return nil, fmt.Errorf("could not get Service for producer port reservation: %w", getErr)
	}
	return portReservationBindings(svc.Spec.Protocol, address, port)
}

// releaseReplacedPortReservations releases the claims other DCP instances recorded for a persistent resource this
// instance has replaced. A failure is logged only: the claims remain until their owner releases them or exits.
func releaseReplacedPortReservations(ctx context.Context, resourceKey string, log logr.Logger) {
	releaseErr := networking.ReleaseReplacedPortReservations(ctx, resourceKey, log)
	if errors.Is(releaseErr, statestore.ErrResourceLeaseNotHeld) {
		log.V(1).Info("Not releasing port reservations held for the replaced resource because this instance does not hold its lease", "ResourceKey", resourceKey)
	} else if releaseErr != nil {
		log.Error(releaseErr, "Could not release port reservations held for the replaced resource", "ResourceKey", resourceKey)
	}
}

// portReservationBindings returns the bindings claimed for a listener on address, one for each claimed IP.
func portReservationBindings(protocol commonapi.PortProtocol, address string, port int32) ([]ports.Binding, error) {
	ips, ipsErr := networking.PortReservationIPs(address)
	if ipsErr != nil {
		return nil, ipsErr
	}
	bindings := make([]ports.Binding, 0, len(ips))
	for _, ip := range ips {
		bindings = append(bindings, ports.Binding{Protocol: string(protocol), IP: ip, Port: port})
	}
	return bindings, nil
}

func releaseWorkloadPortReservations(ctx context.Context, ownerUID types.UID, log logr.Logger) {
	endpointPortReservations.Range(func(key endpointPortReservationKey, reservations *networking.PortReservationSet) bool {
		if key.owner == ownerUID {
			endpointPortReservations.Delete(key)
			reservations.Release(ctx, log)
		}
		return true
	})
	if reservations, found := workloadPortReservations.LoadAndDelete(ownerUID); found {
		reservations.Release(ctx, log)
	}
}

// Attempts to create Endpoint objects for all Services exposed by the given workload object (owner parameter).
// If reservedServicePorts is not nil, it is used to determine the port to use for each Service.
// The ecc parameter contains additional context data needed for Endpoint creation,
// which is passed to the EndpointOwner implementation when Endpoints are created.
// The function is generally goroutine-safe, i.e. it can be called concurrently for different workload objects,
// but it should NOT be called concurrently for the same workload object.
func ensureEndpointsForWorkload[EndpointCreationContext any](
	ctx context.Context,
	r EndpointOwner[EndpointCreationContext],
	owner commonapi.DcpModelObject,
	reservedServicePorts map[types.NamespacedName]int32,
	ecc EndpointCreationContext,
	log logr.Logger,
) objectChange {
	serviceProducers, err := commonapi.GetServiceProducersForObject(owner, log)
	if err != nil || len(serviceProducers) == 0 {
		return noChange
	}
	change := noChange

	var el apiv1.EndpointList
	if err = r.List(ctx, &el, ctrl_client.InNamespace(owner.GetNamespace()), ctrl_client.MatchingFields{commonapi.WorkloadOwnerKey: string(owner.GetUID())}); err != nil {
		log.Error(err, "Failed to list child Endpoint objects", "Workload", owner.NamespacedName().String())
		return additionalReconciliationNeeded
	}
	childEndpoints := toEndpointPointers(el.Items)

	for _, serviceProducer := range serviceProducers {
		// Check if we have already created an Endpoint for this workload.
		sweKey := serviceWorkloadEndpointKey(r.Scheme(), owner, serviceProducer.ServiceName)
		existingEndpoints := slices.Select(childEndpoints, func(e *apiv1.Endpoint) bool {
			return e.Spec.ServiceName == serviceProducer.ServiceName && e.Spec.ServiceNamespace == serviceProducer.ServiceNamespace
		})
		var cachedEndpoints []*apiv1.Endpoint
		usingCache := false
		if cached, found := workloadEndpointCache.Load(sweKey); found {
			cachedEndpoints = toEndpointPointers(cached)

			// Our cache (if filled) takes precedence because it is most up-to-date.
			diff := slices.DiffFunc(cachedEndpoints, existingEndpoints, func(a, b *apiv1.Endpoint) bool {
				return a.Spec == b.Spec
			})
			diff2 := slices.DiffFunc(existingEndpoints, cachedEndpoints, func(a, b *apiv1.Endpoint) bool {
				return a.Spec == b.Spec
			})
			usingCache = len(diff) > 0 || len(diff2) > 0
			if usingCache {
				existingEndpoints = cachedEndpoints
			} else {
				// Kubernetes client cache is up to date, we can release ours
				workloadEndpointCache.Delete(sweKey)
			}
		}
		invalidEndpoints := []*apiv1.Endpoint{}

		svcLog := log.WithValues(
			"ServiceName", serviceProducer.ServiceName,
			"Workload", owner.NamespacedName().String(),
		)

		if len(existingEndpoints) > 0 {
			var verr error
			existingEndpoints, invalidEndpoints, verr = r.validateExistingEndpoints(ctx, owner, serviceProducer, existingEndpoints, ecc, log)
			if verr != nil {
				svcLog.Error(verr, "Could not validate existing Endpoint object(s)")
				continue
			}
		}

		if len(invalidEndpoints) > 0 {
			for _, endpoint := range invalidEndpoints {
				deleteErr := r.Delete(ctx, endpoint, ctrl_client.PropagationPolicy(metav1.DeletePropagationBackground))
				if deleteErr != nil && !apierrors.IsNotFound(deleteErr) {
					svcLog.Error(deleteErr, "Could not delete Endpoint object",
						"Endpoint", endpoint.NamespacedName().String(),
					)
					existingEndpoints = append(existingEndpoints, endpoint)
					change |= additionalReconciliationNeeded
				}
			}
		}

		if reservedServicePorts != nil {
			if port, portFound := reservedServicePorts[serviceProducer.ServiceNamespacedName()]; portFound {
				serviceProducer.Port = port
			}
		}
		var newEndpoints []*apiv1.Endpoint
		newEndpoints, err = r.createEndpoints(ctx, owner, serviceProducer, existingEndpoints, ecc, svcLog)

		if err != nil {
			svcLog.Error(err, "Could not create Endpoint object(s)")
			continue
		}

		if len(newEndpoints) == 0 {
			// The cache takes precedence over the (possibly lagging) informer list, so store the validated result whenever
			// this pass used the cache or deleted invalid Endpoints. Otherwise a deleted Endpoint would stay cached and, once it
			// became valid again (e.g. same address and port), would count as existing and suppress its recreation indefinitely.
			// If neither happened, the informer list is authoritative and no cache entry is needed.
			if usingCache || len(invalidEndpoints) > 0 {
				workloadEndpointCache.Store(sweKey, toEndpointValues(existingEndpoints))
			}
			svcLog.V(1).Info("Endpoint(s) already exist for this workload and Service combination")
			continue
		}

		var createdEndpoints []*apiv1.Endpoint
		for _, endpoint := range newEndpoints {
			if err = ctrl.SetControllerReference(owner, endpoint, r.Scheme()); err != nil {
				svcLog.Error(err, "Failed to set owner for Endpoint")
				continue // Try to persist other endpoints
			}

			if err = r.Create(ctx, endpoint); err != nil {
				// Do not log an error if resource cleanup has started.
				if !apiv1.ResourceCreationProhibited.Load() {
					svcLog.Error(err, "Could not persist Endpoint object")
				}
				change |= additionalReconciliationNeeded
				continue
			}

			createdEndpoints = append(createdEndpoints, endpoint)
		}

		if len(createdEndpoints) > 0 {
			svcLog.V(1).Info("New Endpoint(s) created",
				"Endpoints", logger.FriendlyStringSlice(slices.Map[string](createdEndpoints, (*apiv1.Endpoint).String)),
			)
		}

		if usingCache || len(createdEndpoints) > 0 {
			workloadEndpointCache.Store(sweKey, toEndpointValues(append(existingEndpoints, createdEndpoints...)))
		}
	}
	return change
}

// Removes all Endpoint objects associated with the given workload object (owner parameter).
func removeEndpointsForWorkload(ctx context.Context, r ctrl_client.Client, owner commonapi.DcpModelObject, log logr.Logger) error {
	var childEndpoints apiv1.EndpointList
	listErr := r.List(ctx, &childEndpoints, ctrl_client.InNamespace(owner.GetNamespace()), ctrl_client.MatchingFields{commonapi.WorkloadOwnerKey: string(owner.GetUID())})
	if listErr != nil {
		log.Error(listErr, "Failed to list child Endpoint objects", "Workload", owner.NamespacedName().String())
		return fmt.Errorf("list child Endpoints for %q: %w", owner.NamespacedName().String(), listErr)
	}

	touchedServices := make(map[string]struct{})
	failedServices := make(map[string]struct{})
	var removalErr error

	for _, endpoint := range childEndpoints.Items {
		touchedServices[endpoint.Spec.ServiceName] = struct{}{}
		deleteErr := r.Delete(ctx, &endpoint, ctrl_client.PropagationPolicy(metav1.DeletePropagationBackground))
		if deleteErr != nil && !apierrors.IsNotFound(deleteErr) {
			log.Error(deleteErr, "Could not delete Endpoint object",
				"Endpoint", endpoint.NamespacedName().String(),
				"Workload", owner.NamespacedName().String(),
			)
			failedServices[endpoint.Spec.ServiceName] = struct{}{}
			removalErr = errors.Join(
				removalErr,
				fmt.Errorf("delete Endpoint %q: %w", endpoint.NamespacedName().String(), deleteErr),
			)
		}
	}

	for serviceName := range touchedServices {
		if _, failed := failedServices[serviceName]; !failed {
			sweKey := serviceWorkloadEndpointKey(r.Scheme(), owner, serviceName)
			workloadEndpointCache.Delete(sweKey)
		}
	}

	return removalErr
}

func toEndpointPointers(evs []apiv1.Endpoint) []*apiv1.Endpoint {
	return slices.Map[*apiv1.Endpoint](evs, func(e apiv1.Endpoint) *apiv1.Endpoint { return &e })
}

func toEndpointValues(eps []*apiv1.Endpoint) []apiv1.Endpoint {
	return slices.Map[apiv1.Endpoint](eps, func(e *apiv1.Endpoint) apiv1.Endpoint { return *e })
}
