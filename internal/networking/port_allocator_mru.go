/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package networking

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	std_slices "slices"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/microsoft/dcp/internal/dcppaths"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/osutil"
)

// ephemeralPortProbeAttempts bounds retries when an OS-selected port is occupied on another probe address.
const ephemeralPortProbeAttempts = 5

// allocateRandomEphemeralPortWithMruFile allocates a port other than excludedPorts that is bindable on every IP,
// and records it in the MRU file for ips[0].
func allocateRandomEphemeralPortWithMruFile(
	ctx context.Context, protocol commonapi.PortProtocol, ips []netip.Addr, excludedPorts []int32, log logr.Logger,
) (int32, error) {
	if callerErr := ctx.Err(); callerErr != nil {
		return 0, callerErr
	}
	address := addrToAddressString(ips[0])
	portFileLock.Lock()
	portFileErr := ensurePackageMruPortFile(log)
	portFileLock.Unlock()
	var allocatedPort int32 = 0

	bestEffortPortAllocation := func(err error) (int32, error) {
		if callerErr := ctx.Err(); callerErr != nil {
			return 0, callerErr
		}
		if packageMruPortFile.params.failOnPortFileError {
			return 0, err
		} else {
			return getRandomBindableEphemeralPort(protocol, ips, excludedPorts)
		}
	}

	if portFileErr != nil {
		// Error will be logged by ensurePackageMruPortFile()
		log.V(1).Info("Warning: port allocation check: could not check the most recently used ports file for conflicts")
		return bestEffortPortAllocation(portFileErr)
	}

	mruPortsAllocCtx, cancel := context.WithTimeout(ctx, packageMruPortFile.params.portAllocationTimeout)
	defer cancel()

	pollWaitErr := wait.PollUntilContextCancel(mruPortsAllocCtx, packageMruPortFile.params.portAllocationRoundDelay, true /* poll immediately */, func(roundCtx context.Context) (bool, error) {
		if callerErr := ctx.Err(); callerErr != nil {
			return false, callerErr
		}
		portFileLock.Lock()
		defer portFileLock.Unlock()

		usedPorts, usedPortsErr := packageMruPortFile.tryLockAndRead(mruPortsAllocCtx)
		if usedPortsErr != nil {
			return false, usedPortsErr
		}
		defer func() {
			if unlockErr := packageMruPortFile.Unlock(); unlockErr != nil {
				log.Error(unlockErr, "Could not unlock the most recently used ports file") // Should never happen
				if packageMruPortFile.params.failOnPortFileError {
					panic(unlockErr)
				}
			}
		}()

		for i := 0; i < packageMruPortFile.params.portAllocationsPerRound; i++ {
			port, portErr := getRandomBindableEphemeralPort(protocol, ips, excludedPorts)
			if portErr != nil {
				return false, portErr
			}

			_, recentlyUsed := std_slices.BinarySearchFunc(usedPorts, AddressAndPort(address, port), matchAddressAndPort)

			if !recentlyUsed {
				allocatedPort = port
				usedPorts = append(usedPorts, mruPortFileRecord{
					Address:        address,
					Port:           allocatedPort,
					AddressAndPort: AddressAndPort(address, allocatedPort),
					Timestamp:      time.Now(),
					Instance:       programInstanceID,
				})
				if writeErr := packageMruPortFile.WriteAndUnlock(roundCtx, usedPorts); writeErr != nil {
					log.Error(writeErr, "Could not write to the most recently used ports file")
					if packageMruPortFile.params.failOnPortFileError {
						return false, writeErr
					}
				}
				return true, nil
			}
		}

		return false, nil // Keep trying
	})

	if pollWaitErr == nil {
		return allocatedPort, nil
	} else {
		log.V(1).Info("Warning: port allocation check: could not check the most recently used ports file for conflicts",
			"Error", pollWaitErr.Error())
		return bestEffortPortAllocation(pollWaitErr)
	}
}

// checkPortAvailableWithMruFile checks that port is bindable on every IP and not recorded for ips[0] by another DCP instance.
func checkPortAvailableWithMruFile(
	ctx context.Context, protocol commonapi.PortProtocol, ips []netip.Addr, port int32, log logr.Logger,
) error {
	portFileLock.Lock()
	defer portFileLock.Unlock()

	portFileErr := ensurePackageMruPortFile(log)
	bestEffortCheck := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		} else if packageMruPortFile.params.failOnPortFileError {
			return err
		} else {
			// Do best-effort check without considering the most recently used ports
			return checkPortCurrentlyBindable(protocol, ips, port)
		}
	}

	if portFileErr != nil {
		// Error will be logged by ensurePackageMruPortFile()
		return bestEffortCheck(portFileErr)
	}

	// Check if the port was allocated by one of the DCP instances
	mruPortsCheckCtx, cancel := context.WithTimeout(ctx, packageMruPortFile.params.portAvailableCheckTimeout)
	defer cancel()

	usedPorts, usedPortsErr := packageMruPortFile.tryLockAndRead(mruPortsCheckCtx)
	if usedPortsErr != nil {
		log.V(1).Info("Warning: port availability check: could not check the most recently used ports file for conflicts", "Error", usedPortsErr.Error())
		return bestEffortCheck(usedPortsErr)
	}

	// Since we are not going to write anything to the file, we can unlock it immediately
	unlockErr := packageMruPortFile.Unlock()
	if unlockErr != nil {
		log.Error(unlockErr, "Could not unlock the most recently used ports file") // Should never happen
	}

	desired := AddressAndPort(addrToAddressString(ips[0]), port)
	i, found := std_slices.BinarySearchFunc(usedPorts, desired, matchAddressAndPort)
	if found && usedPorts[i].Instance != programInstanceID {
		return fmt.Errorf("port %d is already in use by another process", port)
	} else {
		return checkPortCurrentlyBindable(protocol, ips, port)
	}
}

func releaseSpecificPortWithMruFile(ctx context.Context, ip netip.Addr, port int32, log logr.Logger) error {
	portFileLock.Lock()
	defer portFileLock.Unlock()

	portFileErr := ensurePackageMruPortFile(log)
	params := defaultMruPortFileUsageParameters()
	if packageMruPortFile != nil {
		params = packageMruPortFile.params
	}
	bestEffortRelease := func(err error) error {
		if params.failOnPortFileError {
			return err
		}
		return nil
	}

	if portFileErr != nil {
		// Error will be logged by ensurePackageMruPortFile()
		return bestEffortRelease(portFileErr)
	}

	mruPortsReleaseCtx, cancel := context.WithTimeout(ctx, packageMruPortFile.params.portAvailableCheckTimeout)
	defer cancel()

	usedPorts, usedPortsErr := packageMruPortFile.tryLockAndRead(mruPortsReleaseCtx)
	if usedPortsErr != nil {
		log.V(1).Info("Warning: port release: could not check the most recently used ports file for conflicts", "Error", usedPortsErr.Error())
		return bestEffortRelease(usedPortsErr)
	}

	desired := AddressAndPort(addrToAddressString(ip), port)
	filteredPorts := usedPorts[:0]
	released := false
	for _, usedPort := range usedPorts {
		if usedPort.AddressAndPort == desired && usedPort.Instance == programInstanceID {
			released = true
			continue
		}
		filteredPorts = append(filteredPorts, usedPort)
	}

	if !released {
		unlockErr := packageMruPortFile.Unlock()
		if unlockErr != nil {
			log.Error(unlockErr, "Could not unlock the most recently used ports file")
			return bestEffortRelease(unlockErr)
		}
		return nil
	}

	writeErr := packageMruPortFile.WriteAndUnlock(mruPortsReleaseCtx, filteredPorts)
	if writeErr != nil {
		log.Error(writeErr, "Could not write to the most recently used ports file")
		return bestEffortRelease(writeErr)
	}
	return nil
}

// checkPortCurrentlyBindable verifies that port can currently be bound on every IP.
func checkPortCurrentlyBindable(protocol commonapi.PortProtocol, ips []netip.Addr, port int32) error {
	for _, ip := range ips {
		if _, bindErr := bindAndClose(protocol, netip.AddrPortFrom(ip, uint16(port))); bindErr != nil {
			return bindErr
		}
	}
	return nil
}

// getRandomBindableEphemeralPort returns an OS-selected port other than excludedPorts on ips[0] that is bindable on every IP.
func getRandomBindableEphemeralPort(protocol commonapi.PortProtocol, ips []netip.Addr, excludedPorts []int32) (int32, error) {
	var probeErr error
	for attempt := 0; attempt < ephemeralPortProbeAttempts; attempt++ {
		port, portErr := bindAndClose(protocol, netip.AddrPortFrom(ips[0], 0))
		if portErr != nil {
			return 0, portErr
		}
		if std_slices.Contains(excludedPorts, port) {
			probeErr = fmt.Errorf("port %d is excluded from this allocation", port)
			continue
		}
		probeErr = checkPortCurrentlyBindable(protocol, ips, port)
		if probeErr == nil {
			return port, nil
		}
	}
	return 0, fmt.Errorf("could not find an ephemeral port bindable on all requested addresses: %w", probeErr)
}

// bindAndClose binds a listener to addrPort and returns its bound port; port zero selects an OS-assigned port.
func bindAndClose(protocol commonapi.PortProtocol, addrPort netip.AddrPort) (int32, error) {
	if protocol == commonapi.PortProtocolUDP {
		listener, listenErr := net.ListenUDP("udp", net.UDPAddrFromAddrPort(addrPort))
		if listenErr != nil {
			return 0, listenErr
		}
		port := int32(listener.LocalAddr().(*net.UDPAddr).Port)
		_ = listener.Close()
		return port, nil
	}
	listener, listenErr := net.ListenTCP("tcp", net.TCPAddrFromAddrPort(addrPort))
	if listenErr != nil {
		return 0, listenErr
	}
	port := int32(listener.Addr().(*net.TCPAddr).Port)
	_ = listener.Close()
	return port, nil
}

// Used by tests, makes the use of the most recently used ports file mandatory.
func EnableStrictMruPortHandling(log logr.Logger) {
	err := ensurePackageMruPortFile(log)
	if err != nil {
		panic("could not create the most recently used ports file; network port conflicts may occur")
	}
	packageMruPortFile.params.failOnPortFileError = true
}

// Creates the (default) most-recently-used ports file.
// Assumes mruPortFileLock is held (this function is not goroutine-safe).
func ensurePackageMruPortFile(log logr.Logger) error {
	if packageMruPortFile != nil {
		return nil
	}

	err := func() error {
		dcpFolder, dcpFolderErr := dcppaths.EnsureUserDcpDir()
		if dcpFolderErr != nil {
			return dcpFolderErr
		}

		isAdmin, isAdminErr := osutil.IsAdmin()
		if isAdminErr != nil {
			return isAdminErr
		}

		var lockfilePath string
		if isAdmin {
			lockfilePath = filepath.Join(dcpFolder, "mruPorts.elevated.list")
		} else {
			lockfilePath = filepath.Join(dcpFolder, "mruPorts.list")
		}

		var creationErr error
		packageMruPortFile, creationErr = newMruPortFile(lockfilePath, defaultMruPortFileUsageParameters())
		return creationErr
	}()

	if err != nil && !portFileErrorReported {
		portFileErrorReported = true
		log.Error(err, "Could not create the most recently used ports file; network port conflicts may occur")
	}

	return err
}
