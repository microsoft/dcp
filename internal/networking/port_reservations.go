/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package networking

import (
	"context"
	"fmt"
	std_slices "slices"

	"github.com/go-logr/logr"

	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/concurrency"
	"github.com/microsoft/dcp/pkg/ports"
)

// PortReservationSet retains an owner's port claims until Release is called.
// The zero value is usable. Sets must not be copied after first use.
type PortReservationSet struct {
	bindings map[portReservationKey]struct{}
}

type portReservationKey struct {
	binding ports.Binding
	config  *stateStorePortAllocationConfig // nil identifies the MRU backend.
}

var portReservations = struct {
	*concurrency.ContextAwareLock
	owners map[portReservationKey]map[*PortReservationSet]struct{}
}{
	ContextAwareLock: concurrency.NewContextAwareLock(),
	owners:           make(map[portReservationKey]map[*PortReservationSet]struct{}),
}

// GetFreePort allocates a port and retains its exact bindings and allocation backend for release.
// Localhost and an omitted address are claimed on every loopback IP, together or not at all.
// The allocation never selects excludedPorts, such as ports the owner declares for its other listeners.
func (reservations *PortReservationSet) GetFreePort(
	ctx context.Context, protocol commonapi.PortProtocol, address string, log logr.Logger, excludedPorts ...int32,
) (int32, error) {
	protocol = NormalizePortProtocol(protocol)
	ips, ipsErr := PortReservationIPs(address)
	if ipsErr != nil {
		return 0, ipsErr
	}
	if lockErr := portReservations.Lock(ctx); lockErr != nil {
		return 0, lockErr
	}
	defer portReservations.Unlock()
	port, config, fallback, allocationErr := allocatePortFromStateStoreRange(ctx, protocol, ips, excludedPorts, log)
	if allocationErr != nil && fallback {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		log.V(1).Info("State store port allocation unavailable, using MRU allocation", "Error", allocationErr)
		port, allocationErr = allocateRandomEphemeralPortWithMruFile(ctx, protocol, ips, excludedPorts, log)
	}
	if allocationErr != nil {
		return 0, allocationErr
	}
	if config == nil {
		// The MRU backend records the preferred IP only.
		reservations.retain(portReservationKey{binding: ports.Binding{Protocol: string(protocol), IP: ips[0], Port: port}})
		return port, nil
	}
	for _, ip := range ips {
		reservations.retain(portReservationKey{binding: ports.Binding{Protocol: string(protocol), IP: ip, Port: port}, config: config})
	}
	return port, nil
}

// Reserve retains declared bindings without requiring them to be currently bindable, claiming all of them or none.
// Declared claims conflict only with other DCP processes' claims; this process's overlapping claims are accepted.
// A non-empty resourceKey records the lease key of the persistent resource the bindings are declared for; while this
// process holds that lease, other processes' claims recorded for the same resource are taken over instead of conflicting.
func (reservations *PortReservationSet) Reserve(ctx context.Context, log logr.Logger, resourceKey string, bindings ...ports.Binding) error {
	normalized := make([]ports.Binding, 0, len(bindings))
	for _, binding := range bindings {
		binding.IP = binding.IP.Unmap()
		binding.Protocol = string(NormalizePortProtocol(commonapi.PortProtocol(binding.Protocol)))
		if !binding.IP.IsValid() || !IsValidPort(int(binding.Port)) {
			return fmt.Errorf("invalid port reservation binding: %s/%s/%d", binding.Protocol, binding.IP, binding.Port)
		}
		normalized = append(normalized, binding)
	}
	if lockErr := portReservations.Lock(ctx); lockErr != nil {
		return lockErr
	}
	defer portReservations.Unlock()
	pending := std_slices.DeleteFunc(normalized, reservations.retains)
	if len(pending) == 0 {
		return nil
	}
	config, claimed, fallback, reserveErr := reserveSpecificStateStorePorts(ctx, pending, nil, true, resourceKey, log)
	if reserveErr != nil {
		if !fallback {
			return reserveErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.V(1).Info("State store port reservation unavailable, retaining legacy allocation behavior", "Error", reserveErr)
		return nil // Declared ports do not create MRU records.
	}
	for _, binding := range claimed {
		reservations.retain(portReservationKey{binding: binding, config: config})
	}
	return nil
}

// CheckPortAvailable checks bindability and retains the port on every IP of address if available.
// Like allocation, it fails when any active claim overlaps, including claims made by this process.
func (reservations *PortReservationSet) CheckPortAvailable(
	ctx context.Context, protocol commonapi.PortProtocol, address string, port int32, log logr.Logger,
) error {
	protocol = NormalizePortProtocol(protocol)
	ips, ipsErr := PortReservationIPs(address)
	if ipsErr != nil {
		return ipsErr
	}
	if lockErr := portReservations.Lock(ctx); lockErr != nil {
		return lockErr
	}
	defer portReservations.Unlock()
	config, claimed, fallback, checkErr := checkPortAvailableWithStateStore(ctx, protocol, ips, port, log)
	if checkErr != nil {
		if !fallback {
			return checkErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.V(1).Info("State store port check unavailable, using MRU availability check", "Error", checkErr)
		return checkPortAvailableWithMruFile(ctx, protocol, ips, port, log)
	}
	for _, binding := range claimed {
		reservations.retain(portReservationKey{binding: binding, config: config})
	}
	return nil
}

// Release relinquishes this owner's claims without retrying failed backend releases.
// Claims shared with another owner remain reserved.
// Lock acquisition ignores cancellation so ownership is discarded; ctx still applies to backend cleanup.
func (reservations *PortReservationSet) Release(ctx context.Context, log logr.Logger) {
	if reservations == nil {
		return
	}
	if lockErr := portReservations.Lock(context.WithoutCancel(ctx)); lockErr != nil {
		log.Error(lockErr, "Could not acquire port reservation lock for release")
		return
	}
	defer portReservations.Unlock()
	for key := range reservations.bindings {
		owners := portReservations.owners[key]
		delete(owners, reservations)
		if len(owners) == 0 {
			delete(portReservations.owners, key)
			var releaseErr error
			if key.config == nil {
				releaseErr = releaseSpecificPortWithMruFile(ctx, key.binding.IP, key.binding.Port, log)
			} else {
				releaseCtx, cancel := context.WithTimeout(ctx, key.config.allocationTimeout)
				releaseErr = stateStorePortReservationLock.Lock(releaseCtx)
				if releaseErr == nil {
					releaseErr = key.config.store.ReleasePort(releaseCtx, stateStorePortReservationRequest(key.binding, key.config.owner))
					if releaseErr == nil {
						scope := portAllocationScope{protocol: commonapi.PortProtocol(key.binding.Protocol), ip: key.binding.IP}
						if candidates, found := key.config.scans[scope]; found {
							delete(candidates.reservedPorts, key.binding.Port)
						}
					}
					stateStorePortReservationLock.Unlock()
				}
				cancel()
			}
			if releaseErr != nil {
				log.Error(releaseErr, "Could not release port reservation", "Binding", key.binding)
			}
		}
	}
	reservations.bindings = nil
}

// retains reports whether this set holds binding with any backend. Callers hold the portReservations lock.
func (reservations *PortReservationSet) retains(binding ports.Binding) bool {
	for retained := range reservations.bindings {
		if retained.binding == binding {
			return true
		}
	}
	return false
}

func (reservations *PortReservationSet) retain(key portReservationKey) {
	if reservations.bindings == nil {
		reservations.bindings = make(map[portReservationKey]struct{})
	}
	reservations.bindings[key] = struct{}{}
	if portReservations.owners[key] == nil {
		portReservations.owners[key] = make(map[*PortReservationSet]struct{})
	}
	portReservations.owners[key][reservations] = struct{}{}
}
