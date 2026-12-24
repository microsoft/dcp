/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package networking

import (
	"context"
	"fmt"
	"net/netip"
	std_slices "slices"

	"github.com/go-logr/logr"

	"github.com/microsoft/dcp/pkg/commonapi"
)

// Gets a free TCP or UDP port for a given address (defaults to localhost).
// Even if this method is called twice in a row, it should not return the same port.
func GetFreePort(ctx context.Context, protocol commonapi.PortProtocol, address string, log logr.Logger) (int32, error) {
	protocol = NormalizePortProtocol(protocol)
	ips, ipsErr := PortReservationIPs(address)
	if ipsErr != nil {
		return 0, ipsErr
	}

	stateStorePort, _, shouldFallback, stateStoreErr := allocatePortFromStateStoreRange(ctx, protocol, ips, nil, log)
	if stateStoreErr == nil {
		return stateStorePort, nil
	}
	if !shouldFallback {
		return 0, stateStoreErr
	}
	log.V(1).Info("Warning: state store port allocation failed, falling back to MRU port allocation", "Error", stateStoreErr.Error())
	return allocateRandomEphemeralPortWithMruFile(ctx, protocol, ips, nil, log)
}

func CheckPortAvailable(ctx context.Context, protocol commonapi.PortProtocol, address string, port int32, log logr.Logger) error {
	protocol = NormalizePortProtocol(protocol)
	ips, ipsErr := PortReservationIPs(address)
	if ipsErr != nil {
		return ipsErr
	}

	_, _, shouldFallback, stateStoreErr := checkPortAvailableWithStateStore(ctx, protocol, ips, port, log)
	if stateStoreErr == nil {
		return nil
	}
	if !shouldFallback {
		return stateStoreErr
	}
	log.V(1).Info("Warning: state store port availability check failed, falling back to MRU port availability check", "Error", stateStoreErr.Error())
	return checkPortAvailableWithMruFile(ctx, protocol, ips, port, log)
}

// PortReservationIPs returns the IPs that a listener bound to address must be able to bind, and on which its port is claimed.
// Localhost and an omitted address resolve to every loopback IP that localhost resolves to, because listeners commonly
// bind each of them; other addresses resolve to their single normalized IP. The preferred IP comes first: it selects
// the allocator's scan state and is the only address the MRU backend records.
func PortReservationIPs(address string) ([]netip.Addr, error) {
	normalizedAddress, normalizeErr := NormalizePortAllocationAddress(address)
	if normalizeErr != nil {
		return nil, normalizeErr
	}
	preferredIP, parseErr := netip.ParseAddr(ToStandaloneAddress(normalizedAddress))
	if parseErr != nil {
		return nil, fmt.Errorf("could not parse port allocation IP '%s': %w", normalizedAddress, parseErr)
	}
	ips := []netip.Addr{preferredIP.Unmap()}
	if address != "" && address != Localhost {
		return ips, nil
	}

	loopbackIps, lookupErr := LookupIP(Localhost)
	if lookupErr != nil {
		return nil, fmt.Errorf("could not resolve localhost addresses for port allocation: %w", lookupErr)
	}
	for _, loopbackIP := range loopbackIps {
		ip, valid := addrFromNetIP(loopbackIP)
		if !valid {
			return nil, fmt.Errorf("could not parse localhost IP address: %s", loopbackIP.String())
		}
		if ip = ip.Unmap(); !std_slices.Contains(ips, ip) {
			ips = append(ips, ip)
		}
	}
	return ips, nil
}
