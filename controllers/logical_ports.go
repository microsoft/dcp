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
	"reflect"
	"slices"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/internal/templating"
	"github.com/microsoft/dcp/pkg/commonapi"
)

var (
	errLogicalServiceDependencyFailed = errors.New("service dependency failed")
	errLogicalValuePreparationFailed  = errors.New("logical value preparation cannot complete")
)

type logicalPortRequest struct {
	binding apiv2.LogicalServiceBinding
	address string
	port    int32
}

type logicalPortData struct {
	templating.ServingPort
	serviceRef   string
	protocol     commonapi.PortProtocol
	reservations *networking.PortReservationSet
	// resourceKey is the owner's lease key recorded on fixed port claims when the owner is a persistent resource, or empty.
	resourceKey string
}

type logicalPortSelection struct {
	allocatedPort int32
	protocol      commonapi.PortProtocol
	reservations  *networking.PortReservationSet
	resourceKey   string
}

func logicalPortForSelection(owner ctrl_client.Object, request logicalPortRequest, selection logicalPortSelection) logicalPortData {
	serviceRef := commonapi.AsNamespacedName(request.binding.ServiceRef, owner.GetNamespace()).Name
	if request.binding.Service != nil {
		serviceRef = owner.GetName() + "-" + request.binding.Service.Name
	}
	address := request.address
	if address == "" {
		address = networking.Localhost
	}
	port := request.port
	if port == 0 {
		port = selection.allocatedPort
	}
	return logicalPortData{ServingPort: templating.ServingPort{Name: request.binding.Name, Address: address, Port: port},
		serviceRef: serviceRef, protocol: selection.protocol, reservations: selection.reservations, resourceKey: selection.resourceKey}
}

func logicalPortSelections(ports []logicalPortData, requests []logicalPortRequest) []logicalPortSelection {
	var selected []logicalPortSelection
	for portIndex, port := range ports {
		selection := logicalPortSelection{protocol: port.protocol, reservations: port.reservations, resourceKey: port.resourceKey}
		if requests[portIndex].port == 0 {
			selection.allocatedPort = port.Port
		}
		selected = append(selected, selection)
	}
	return selected
}

func (data *logicalContainerData) portData(container *apiv2.LogicalContainer) []logicalPortData {
	var ports []logicalPortData
	for portIndex, selected := range data.ports {
		declared := container.Spec.Ports[portIndex]
		ports = append(ports, logicalPortForSelection(container, logicalPortRequest{
			binding: declared.LogicalServiceBinding, address: declared.Address, port: declared.ContainerPort,
		}, selected))
	}
	return ports
}

func (data *logicalProcessData) portData(resource *apiv2.LogicalProcess) []logicalPortData {
	var ports []logicalPortData
	for portIndex, selected := range data.ports {
		declared := resource.Spec.Ports[portIndex]
		ports = append(ports, logicalPortForSelection(resource, logicalPortRequest{
			binding: declared.LogicalServiceBinding, address: declared.Address, port: declared.Port,
		}, selected))
	}
	return ports
}

func logicalPortResourceName(owner ctrl_client.Object, name string) string {
	return "logical-" + string(owner.GetUID()) + "-" + name
}

func prepareLogicalPorts(
	ctx context.Context, apiClient ctrl_client.Client, reader ctrl_client.Reader, owner commonapi.DcpModelObject,
	requested []logicalPortRequest, claimFixedPorts bool, resourceKey string, log logr.Logger,
) (prepared []logicalPortData, preparationErr error) {
	reservations := &networking.PortReservationSet{}
	defer func() {
		if preparationErr != nil {
			reservations.Release(ctx, log)
		}
	}()
	// Dynamic ports must not take a port the owner declares for another listener, whether or not it is claimed yet.
	var declaredPorts []int32
	for _, request := range requested {
		if request.port != 0 {
			declaredPorts = append(declaredPorts, request.port)
		}
	}
	prepared = make([]logicalPortData, 0, len(requested))
	for _, request := range requested {
		port := logicalPortForSelection(owner, request, logicalPortSelection{})
		service := &apiv2.LogicalService{}
		serviceName := commonapi.AsNamespacedName(port.serviceRef, owner.GetNamespace())
		getErr := reader.Get(ctx, serviceName, service)
		if getErr != nil {
			if request.binding.Service == nil || !apierrors.IsNotFound(getErr) {
				return prepared, fmt.Errorf("get port %q service: %w", request.binding.Name, getErr)
			}
			service.ObjectMeta = metav1.ObjectMeta{Name: serviceName.Name, Namespace: owner.GetNamespace()}
			service.Spec = request.binding.Service.LogicalServiceSpec
			createErr := apiClient.Create(ctx, service)
			if createErr != nil {
				if !apierrors.IsAlreadyExists(createErr) {
					return prepared, fmt.Errorf("create port %q service: %w", request.binding.Name, createErr)
				}
				if confirmationErr := reader.Get(ctx, serviceName, service); confirmationErr != nil {
					return prepared, fmt.Errorf("confirm port %q service after AlreadyExists: %w", request.binding.Name, confirmationErr)
				}
			}
		}
		if !service.DeletionTimestamp.IsZero() {
			return prepared, fmt.Errorf("%w: port %q service %q is terminating", errLogicalServiceDependencyFailed, request.binding.Name, serviceName)
		}
		if service.Status.Phase == apiv2.LogicalServicePhaseFailed {
			message := fmt.Sprintf("port %q service %q failed", request.binding.Name, serviceName)
			if condition := apimeta.FindStatusCondition(service.Status.Conditions, string(apiv2.ConditionReady)); condition != nil {
				message += fmt.Sprintf(": %s: %s", condition.Reason, condition.Message)
			}
			return prepared, fmt.Errorf("%w: %s", errLogicalServiceDependencyFailed, message)
		}
		if request.binding.Service != nil && !service.Spec.Equal(request.binding.Service.LogicalServiceSpec) {
			return prepared, fmt.Errorf("%w: service %q configuration does not match the template", errLogicalServiceDependencyFailed, serviceName)
		}
		port.protocol = service.Spec.EffectiveProtocol()
		port.reservations = reservations
		port.resourceKey = resourceKey
		if port.Port == 0 {
			allocatedPort, allocationErr := reservations.GetFreePort(ctx, port.protocol, port.Address, log, declaredPorts...)
			if allocationErr != nil {
				return prepared, fmt.Errorf("allocate logical port %q: %w", port.Name, allocationErr)
			}
			port.Port = allocatedPort
		} else if claimFixedPorts {
			if reserveErr := reserveLogicalFixedPort(ctx, port, log); reserveErr != nil {
				return prepared, reserveErr
			}
		}
		prepared = append(prepared, port)
	}
	return prepared, nil
}

// reserveLogicalFixedPort claims a declared port for a process this DCP instance will launch.
func reserveLogicalFixedPort(ctx context.Context, port logicalPortData, log logr.Logger) error {
	bindings, bindingsErr := portReservationBindings(port.protocol, port.Address, port.Port)
	if bindingsErr != nil {
		return bindingsErr
	}
	if reserveErr := port.reservations.Reserve(ctx, log, port.resourceKey, bindings...); reserveErr != nil {
		return fmt.Errorf("reserve logical port %q: %w", port.Name, reserveErr)
	}
	return nil
}

func releaseLogicalPortReservations(ctx context.Context, selections []logicalPortSelection, log logr.Logger) {
	for _, selection := range selections {
		selection.reservations.Release(ctx, log)
	}
}

func servingPorts(ports []logicalPortData) []templating.ServingPort {
	result := make([]templating.ServingPort, len(ports))
	for portIndex, port := range ports {
		result[portIndex] = port.ServingPort
	}
	return result
}

func projectLogicalPorts(ports []logicalPortData, destination *[]apiv2.LogicalPortStatus) objectChange {
	var projected []apiv2.LogicalPortStatus
	for _, port := range ports {
		projected = append(projected, apiv2.LogicalPortStatus{Name: port.Name, ServiceRef: port.serviceRef, Address: port.Address, Port: port.Port})
	}
	if reflect.DeepEqual(projected, *destination) {
		return noChange
	}
	*destination = projected
	return statusChanged
}

type logicalPortDataSource[Resource commonapi.DcpModelObject] interface {
	portData(Resource) []logicalPortData
}

// syncLogicalEndpoints computes publication data only when publish is true.
// The boolean reports whether every logical port has a publishable address.
func syncLogicalEndpoints[Resource commonapi.DcpModelObject](
	ctx context.Context, apiClient ctrl_client.Client, reader ctrl_client.Reader, owner Resource, data logicalPortDataSource[Resource],
	ownerUIDField string, pending *unobservedLogicalChildren, publish bool, mappings ...apiv2.PhysicalContainerPortMapping,
) (bool, error) {
	var ports []logicalPortData
	var addresses [][]apiv2.ServiceAddress
	if publish {
		ports = data.portData(owner)
		switch resource := any(owner).(type) {
		case *apiv2.LogicalProcess:
			addresses = processEndpointAddresses(ports)
		case *apiv2.LogicalContainer:
			addresses = containerEndpointAddresses(resource.Spec.Ports, ports, mappings)
		case *apiv2.ProjectProcess:
			addresses = processEndpointAddresses(ports)
		case *apiv2.ProjectContainer:
			addresses = containerEndpointAddresses(resource.Spec.Container.Ports, ports, mappings)
		default:
			return false, fmt.Errorf("unsupported logical endpoint resource %T", owner)
		}
	}
	addressesReady := publish
	desired := make(map[string]apiv2.ServiceEndpointSpec, len(ports))
	for portIndex, port := range ports {
		if portIndex >= len(addresses) || len(addresses[portIndex]) == 0 {
			addressesReady = false
			continue
		}
		desired[logicalPortResourceName(owner, port.Name)] = apiv2.ServiceEndpointSpec{
			ServiceRef: port.serviceRef, Addresses: addresses[portIndex],
		}
	}
	return addressesReady, syncOwnedServiceEndpoints(ctx, apiClient, reader, owner, ownerUIDField, pending, desired)
}

func syncOwnedServiceEndpoints(
	ctx context.Context, apiClient ctrl_client.Client, reader ctrl_client.Reader, owner commonapi.DcpModelObject,
	ownerUIDField string, pending *unobservedLogicalChildren, desired map[string]apiv2.ServiceEndpointSpec,
) error {
	var current apiv2.ServiceEndpointList
	if listErr := apiClient.List(ctx, &current, ctrl_client.InNamespace(owner.GetNamespace()),
		ctrl_client.MatchingFields{ownerUIDField: string(owner.GetUID())}); listErr != nil {
		return fmt.Errorf("list logical workload endpoints: %w", listErr)
	}
	var syncErr error
	for endpointIndex := range current.Items {
		endpoint := &current.Items[endpointIndex]
		spec, wanted := desired[endpoint.Name]
		if !metav1.IsControlledBy(endpoint, owner) {
			if wanted {
				delete(desired, endpoint.Name)
				syncErr = errors.Join(syncErr, fmt.Errorf("endpoint %q has a different owner", endpoint.NamespacedName()))
			}
			continue
		}
		(*pending).observeCached(endpoint)
		delete(desired, endpoint.Name)
		if wanted && endpoint.DeletionTimestamp.IsZero() && reflect.DeepEqual(endpoint.Spec, spec) {
			continue
		}
		if endpoint.DeletionTimestamp.IsZero() {
			uid := endpoint.UID
			deleteErr := apiClient.Delete(ctx, endpoint, ctrl_client.Preconditions{UID: &uid})
			if deleteErr != nil && !apierrors.IsNotFound(deleteErr) {
				syncErr = errors.Join(syncErr, fmt.Errorf("delete endpoint %q: %w", endpoint.NamespacedName(), deleteErr))
				continue
			}
		}
		if wanted {
			syncErr = errors.Join(syncErr, fmt.Errorf("endpoint %q is awaiting replacement after deletion", endpoint.NamespacedName()))
		}
	}
	for name, spec := range desired {
		endpoint := &apiv2.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: owner.GetNamespace()}, Spec: spec}
		if ownerErr := ctrl.SetControllerReference(owner, endpoint, apiClient.Scheme()); ownerErr != nil {
			syncErr = errors.Join(syncErr, fmt.Errorf("set endpoint %q owner: %w", name, ownerErr))
			continue
		}
		pending.recordCreateAttempt(endpoint)
		createErr := apiClient.Create(ctx, endpoint)
		if apierrors.IsAlreadyExists(createErr) {
			existing := &apiv2.ServiceEndpoint{}
			if lookupErr := reader.Get(ctx, endpoint.NamespacedName(), existing); lookupErr != nil {
				syncErr = errors.Join(syncErr, fmt.Errorf("get existing endpoint %q: %w", name, lookupErr))
			} else if !metav1.IsControlledBy(existing, owner) {
				syncErr = errors.Join(syncErr, fmt.Errorf("endpoint %q has a different owner", existing.NamespacedName()))
			} else if !existing.DeletionTimestamp.IsZero() || !reflect.DeepEqual(existing.Spec, spec) {
				syncErr = errors.Join(syncErr, fmt.Errorf("endpoint %q is awaiting replacement after deletion", existing.NamespacedName()))
			}
		} else if createErr != nil {
			syncErr = errors.Join(syncErr, fmt.Errorf("create endpoint %q: %w", name, createErr))
		}
	}
	return syncErr
}

func cleanupLogicalEndpoints(
	ctx context.Context, apiClient ctrl_client.Client, reader ctrl_client.Reader, owner commonapi.DcpModelObject,
	ownerUIDField string, pending unobservedLogicalChildren,
) (bool, error) {
	var current apiv2.ServiceEndpointList
	if listErr := apiClient.List(ctx, &current, ctrl_client.InNamespace(owner.GetNamespace()),
		ctrl_client.MatchingFields{ownerUIDField: string(owner.GetUID())}); listErr != nil {
		return false, fmt.Errorf("list logical workload endpoints before cleanup: %w", listErr)
	}
	if confirmationErr := resolveUnobservedLogicalChildren(ctx, reader, owner, pending, &current.Items); confirmationErr != nil {
		return false, confirmationErr
	}
	complete := true
	var cleanupErr error
	for endpointIndex := range current.Items {
		endpoint := &current.Items[endpointIndex]
		if !metav1.IsControlledBy(endpoint, owner) {
			continue
		}
		complete = false
		if endpoint.DeletionTimestamp.IsZero() {
			uid := endpoint.UID
			deleteErr := apiClient.Delete(ctx, endpoint, ctrl_client.Preconditions{UID: &uid})
			if deleteErr != nil && !apierrors.IsNotFound(deleteErr) {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("delete endpoint %q: %w", endpoint.NamespacedName(), deleteErr))
			}
		}
	}
	return complete, cleanupErr
}

// containerEndpointAddresses attributes published container bindings to logical ports,
// retaining all reachable addresses for each selected host port.
func containerEndpointAddresses(
	ports []apiv2.LogicalContainerPort, resolved []logicalPortData, mappings []apiv2.PhysicalContainerPortMapping,
) [][]apiv2.ServiceAddress {
	type containerPortProtocol struct {
		port     int32
		protocol commonapi.PortProtocol
	}
	// Reserve explicit host ports before assigning dynamic ports, regardless of declaration order.
	explicitHostPorts := make(map[containerPortProtocol]map[int32]struct{})
	availableHostPorts := make(map[containerPortProtocol][]int32)
	for portIndex, port := range resolved {
		key := containerPortProtocol{port: ports[portIndex].ContainerPort, protocol: port.protocol}
		if ports[portIndex].HostPort == 0 {
			availableHostPorts[key] = nil
			continue
		}
		if explicitHostPorts[key] == nil {
			explicitHostPorts[key] = make(map[int32]struct{})
		}
		explicitHostPorts[key][ports[portIndex].HostPort] = struct{}{}
	}
	// Build distinct, numerically ordered candidates so attribution is independent of inspection
	// order and multiple addresses for the same host port do not consume additional positions.
	for _, mapping := range mappings {
		if !networking.IsValidPort(int(mapping.HostPort)) {
			continue
		}
		key := containerPortProtocol{port: mapping.ContainerPort, protocol: mapping.Protocol}
		if _, dynamic := availableHostPorts[key]; !dynamic {
			continue
		}
		if _, explicit := explicitHostPorts[key][mapping.HostPort]; !explicit {
			availableHostPorts[key] = append(availableHostPorts[key], mapping.HostPort)
		}
	}
	for key, candidates := range availableHostPorts {
		slices.Sort(candidates)
		availableHostPorts[key] = slices.Compact(candidates)
	}
	// Assign dynamic declarations in spec order, preserving every address for the selected port
	// and translating wildcard bindings to reachable loopback addresses.
	addresses := make([][]apiv2.ServiceAddress, len(resolved))
	for portIndex, port := range resolved {
		hostPort := ports[portIndex].HostPort
		if hostPort == 0 {
			key := containerPortProtocol{port: ports[portIndex].ContainerPort, protocol: port.protocol}
			candidates := availableHostPorts[key]
			if len(candidates) == 0 {
				continue
			}
			hostPort = candidates[0]
			availableHostPorts[key] = candidates[1:]
		}
		for _, mapping := range mappings {
			if mapping.ContainerPort == ports[portIndex].ContainerPort && mapping.Protocol == port.protocol && mapping.HostPort == hostPort {
				address := mapping.HostIP
				switch address {
				case "", networking.IPv4AllInterfaceAddress:
					address = networking.IPv4LocalhostDefaultAddress
				case networking.IPv6AllInterfaceAddress, "::":
					address = networking.IPv6LocalhostDefaultAddress
				}
				if ip := net.ParseIP(address); ip != nil {
					address = networking.IpToString(ip)
				}
				if networking.IsValidPort(int(mapping.HostPort)) {
					addresses[portIndex] = append(addresses[portIndex], apiv2.ServiceAddress{Address: address, Port: mapping.HostPort})
				}

			}
		}
		// Keep immutable endpoint bindings stable across reordered or duplicate inspection results.
		slices.SortFunc(addresses[portIndex], func(left, right apiv2.ServiceAddress) int {
			if left.Address < right.Address {
				return -1
			}
			if left.Address > right.Address {
				return 1
			}
			return int(left.Port - right.Port)
		})
		addresses[portIndex] = slices.Compact(addresses[portIndex])
	}
	return addresses
}

func processEndpointAddresses(ports []logicalPortData) [][]apiv2.ServiceAddress {
	addresses := make([][]apiv2.ServiceAddress, len(ports))
	for portIndex, port := range ports {
		address := port.Address
		switch address {
		case networking.IPv4AllInterfaceAddress:
			address = networking.IPv4LocalhostDefaultAddress
		case networking.IPv6AllInterfaceAddress, "::":
			address = networking.IPv6LocalhostDefaultAddress
		}
		addresses[portIndex] = []apiv2.ServiceAddress{{Address: address, Port: port.Port}}
	}
	return addresses
}
