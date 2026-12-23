/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package networking

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os"
	std_slices "slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/microsoft/dcp/internal/statestore"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/concurrency"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/ports"
	"github.com/microsoft/dcp/pkg/process"
)

type stateStorePortAllocationConfig struct {
	store                 *statestore.Store
	owner                 process.ProcessHandle
	mode                  string
	portRanges            indexedPortRanges
	allowEphemeralOverlap bool
	allocationTimeout     time.Duration
	scans                 map[portAllocationScope]*stateStorePortAllocationScan // Protected by stateStorePortReservationLock.
}

type portAllocationScope struct {
	protocol commonapi.PortProtocol
	ip       netip.Addr
}

const (
	defaultStateStorePortAllocationRangeStart = 20000
	defaultStateStorePortAllocationRangeEnd   = 32767
)

// stateStorePortReservationLock protects shared scans and serializes bind probes with reservation writes.
// Do not hold portAllocatorLock while acquiring stateStorePortReservationLock, or vice versa.
var stateStorePortReservationLock = concurrency.NewContextAwareLock()

func getStateStorePortAllocationConfig(log logr.Logger) (*stateStorePortAllocationConfig, bool, error) {
	portAllocatorLock.Lock()
	defer portAllocatorLock.Unlock()
	if !stateStoreConfigLoaded {
		stateStoreConfig, stateStoreConfigFallback, stateStoreConfigErr = loadStateStorePortAllocationConfig(log)
		stateStoreConfigLoaded = true
	}
	return stateStoreConfig, stateStoreConfigFallback, stateStoreConfigErr
}

func loadStateStorePortAllocationConfig(log logr.Logger) (*stateStorePortAllocationConfig, bool, error) {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv(DCP_PORT_ALLOCATOR)))
	if mode == "" {
		mode = portAllocatorModeStateStoreWithFallback
	}
	switch mode {
	case portAllocatorModeMru:
		return nil, true, fmt.Errorf("state store port allocation is disabled")
	case portAllocatorModeStateStore, portAllocatorModeStateStoreWithFallback:
	default:
		return nil, false, fmt.Errorf("unsupported port allocator mode '%s'", mode)
	}

	store := packageStateStore
	owner := packageStateStoreOwner
	shouldFallback := mode == portAllocatorModeStateStoreWithFallback

	if store == nil {
		return nil, shouldFallback, fmt.Errorf("state store port allocator is not configured")
	}

	params := defaultMruPortFileUsageParameters()
	allowEphemeralOverlap := osutil.EnvVarSwitchEnabled(DCP_PORT_ALLOCATION_ALLOW_EPHEMERAL_OVERLAP)
	ranges, rangesErr := configuredPortAllocationRanges(allowEphemeralOverlap, log)
	if rangesErr != nil {
		return nil, shouldFallback, rangesErr
	}

	return &stateStorePortAllocationConfig{
		store:                 store,
		owner:                 owner,
		mode:                  mode,
		portRanges:            ranges,
		allowEphemeralOverlap: allowEphemeralOverlap,
		allocationTimeout:     params.portAllocationTimeout,
	}, false, nil
}

// allocatePortFromStateStoreRange claims a port other than excludedPorts on every IP after verifying that it is
// bindable on each of them.
// Claims are strict: a candidate overlapping any active claim, including this process's own, is skipped.
func allocatePortFromStateStoreRange(
	ctx context.Context, protocol commonapi.PortProtocol, ips []netip.Addr, excludedPorts []int32, log logr.Logger,
) (int32, *stateStorePortAllocationConfig, bool, error) {
	config, shouldFallback, configErr := getStateStorePortAllocationConfig(log)
	if configErr != nil {
		return 0, nil, shouldFallback, configErr
	}
	shouldFallback = config.mode == portAllocatorModeStateStoreWithFallback

	allocationCtx, cancel := context.WithTimeout(ctx, config.allocationTimeout)
	defer cancel()

	if lockErr := stateStorePortReservationLock.Lock(allocationCtx); lockErr != nil {
		return 0, nil, shouldFallback, lockErr
	}
	defer stateStorePortReservationLock.Unlock()

	candidates := config.getPortAllocationScan(protocol, ips[0])
	additionalScans := make([]*stateStorePortAllocationScan, 0, len(ips)-1)
	for _, ip := range ips[1:] {
		additionalScans = append(additionalScans, config.getPortAllocationScan(protocol, ip))
	}
	clear(candidates.attemptedPorts)
	// Attempted ports are skipped only for this allocation, so excluded ports remain available to other owners.
	for _, excludedPort := range excludedPorts {
		candidates.attemptedPorts[excludedPort] = struct{}{}
	}
	for {
		if ctxErr := allocationCtx.Err(); ctxErr != nil {
			return 0, nil, shouldFallback, ctxErr
		}
		candidate, hasCandidate := candidates.Next()
		if !hasCandidate {
			break
		}
		if std_slices.ContainsFunc(additionalScans, func(scan *stateStorePortAllocationScan) bool {
			_, reserved := scan.reservedPorts[candidate]
			return reserved
		}) {
			continue
		}
		if checkErr := checkPortCurrentlyBindable(protocol, ips, candidate); checkErr != nil {
			if !isPortUnavailableError(checkErr) {
				// Probe failures unrelated to the port, such as descriptor exhaustion or a vanished address, would otherwise exclude the entire range.
				return 0, nil, shouldFallback, fmt.Errorf("could not probe port %d: %w", candidate, checkErr)
			}
			candidates.excludedPorts[candidate] = struct{}{}
			continue
		}
		requests := make([]statestore.PortReservationRequest, 0, len(ips))
		for _, ip := range ips {
			requests = append(requests, stateStorePortReservationRequest(ports.Binding{Protocol: string(protocol), IP: ip, Port: candidate}, config.owner))
		}
		reserveErr := config.store.CreatePortReservations(allocationCtx, requests)
		if reserveErr == nil {
			candidates.RecordAllocation(candidate)
			for _, scan := range additionalScans {
				scan.reservedPorts[candidate] = struct{}{}
			}
			return candidate, config, false, nil
		}
		if errors.Is(reserveErr, statestore.ErrPortReservationHeld) {
			continue
		}
		return 0, nil, shouldFallback, reserveErr
	}

	return 0, nil, shouldFallback, fmt.Errorf("could not find an available port in configured DCP port allocation range")
}

// checkPortAvailableWithStateStore claims an explicit port on every IP after verifying that it is bindable on each of them.
// Like allocation, the claim conflicts with any active overlapping claim, including this process's own.
func checkPortAvailableWithStateStore(
	ctx context.Context, protocol commonapi.PortProtocol, ips []netip.Addr, port int32, log logr.Logger,
) (*stateStorePortAllocationConfig, []ports.Binding, bool, error) {
	bindings := make([]ports.Binding, 0, len(ips))
	for _, ip := range ips {
		bindings = append(bindings, ports.Binding{Protocol: string(protocol), IP: ip, Port: port})
	}
	probe := func() error { return checkPortCurrentlyBindable(protocol, ips, port) }
	return reserveSpecificStateStorePorts(ctx, bindings, probe, false, "", log)
}

// reserveSpecificStateStorePorts claims every binding outside the excluded ephemeral range in one transaction, or none.
// A non-nil probe must succeed before claiming. With updateIfExisting, only another process's claims conflict.
// It returns the bindings that were claimed.
func reserveSpecificStateStorePorts(
	ctx context.Context, bindings []ports.Binding, probe func() error, updateIfExisting bool, resourceKey string, log logr.Logger,
) (*stateStorePortAllocationConfig, []ports.Binding, bool, error) {
	config, shouldFallback, configErr := getStateStorePortAllocationConfig(log)
	if configErr != nil {
		return nil, nil, shouldFallback, configErr
	}
	shouldFallback = config.mode == portAllocatorModeStateStoreWithFallback

	reservationCtx, cancel := context.WithTimeout(ctx, config.allocationTimeout)
	defer cancel()

	if lockErr := stateStorePortReservationLock.Lock(reservationCtx); lockErr != nil {
		return nil, nil, shouldFallback, lockErr
	}
	defer stateStorePortReservationLock.Unlock()

	if probe != nil {
		if checkErr := probe(); checkErr != nil {
			return nil, nil, false, checkErr
		}
	}
	claimed := std_slices.DeleteFunc(std_slices.Clone(bindings), func(binding ports.Binding) bool {
		return IsEphemeralPort(binding.Port) && !config.allowEphemeralOverlap
	})
	if len(claimed) == 0 {
		return nil, nil, false, nil
	}

	requests := make([]statestore.PortReservationRequest, 0, len(claimed))
	for _, binding := range claimed {
		request := stateStorePortReservationRequest(binding, config.owner)
		request.ResourceKey = resourceKey
		requests = append(requests, request)
	}
	reserve := config.store.CreatePortReservations
	if updateIfExisting {
		reserve = config.store.CreateOrUpdatePortReservations
	}
	if reserveErr := reserve(reservationCtx, requests); reserveErr != nil {
		if errors.Is(reserveErr, statestore.ErrPortReservationHeld) {
			return nil, nil, false, fmt.Errorf("could not reserve %s: %w", formatPortBindings(claimed), reserveErr)
		}
		return nil, nil, shouldFallback, reserveErr
	}
	for _, binding := range claimed {
		config.getPortAllocationScan(commonapi.PortProtocol(binding.Protocol), binding.IP).reservedPorts[binding.Port] = struct{}{}
	}
	return config, claimed, false, nil
}

// ReleaseReplacedPortReservations releases the claims other DCP instances recorded for a persistent resource
// that this instance, holding the resource's lease, has replaced. It does nothing when state store allocation is unavailable.
func ReleaseReplacedPortReservations(ctx context.Context, resourceKey string, log logr.Logger) error {
	config, _, configErr := getStateStorePortAllocationConfig(log)
	if configErr != nil {
		return nil // Only state store claims record their resource.
	}

	releaseCtx, cancel := context.WithTimeout(ctx, config.allocationTimeout)
	defer cancel()
	if lockErr := stateStorePortReservationLock.Lock(releaseCtx); lockErr != nil {
		return lockErr
	}
	defer stateStorePortReservationLock.Unlock()
	return config.store.ReleaseReplacedPortReservations(releaseCtx, resourceKey, config.owner)
}

func formatPortBindings(bindings []ports.Binding) string {
	formatted := make([]string, 0, len(bindings))
	for _, binding := range bindings {
		formatted = append(formatted, fmt.Sprintf("%s/%s/%d", binding.Protocol, binding.IP, binding.Port))
	}
	return strings.Join(formatted, ", ")
}

func (config *stateStorePortAllocationConfig) getPortAllocationScan(protocol commonapi.PortProtocol, ip netip.Addr) *stateStorePortAllocationScan {
	scope := portAllocationScope{protocol: protocol, ip: ip.Unmap()}
	if candidates, found := config.scans[scope]; found {
		return candidates
	}
	if config.scans == nil {
		config.scans = make(map[portAllocationScope]*stateStorePortAllocationScan)
	}
	candidates := newStateStorePortAllocationScan(config.portRanges)
	config.scans[scope] = candidates
	return candidates
}

func stateStorePortReservationRequest(binding ports.Binding, owner process.ProcessHandle) statestore.PortReservationRequest {
	return statestore.PortReservationRequest{
		Binding:      binding,
		OwnerProcess: owner,
	}
}

func configuredPortAllocationRanges(allowEphemeralOverlap bool, log logr.Logger) (indexedPortRanges, error) {
	configuredRange := strings.TrimSpace(os.Getenv(DCP_PORT_ALLOCATION_RANGE))
	// Default to the upper half of the registered port range: it has a low chance of colliding with
	// well-known service ports and stays below the default ephemeral range on almost all supported OSes.
	ranges := []portRange{{Start: defaultStateStorePortAllocationRangeStart, End: defaultStateStorePortAllocationRangeEnd}}
	if configuredRange != "" {
		parsedRanges, parseErr := parsePortAllocationRanges(configuredRange)
		if parseErr != nil {
			return indexedPortRanges{}, parseErr
		}
		ranges = parsedRanges
	}

	if allowEphemeralOverlap {
		return newIndexedPortRanges(ranges), nil
	}

	ephemeralStart, ephemeralEnd, matched := GetEphemeralPortRange()
	if !matched {
		ephemeralStart = DefaultEphemeralPortRangeStart
		ephemeralEnd = DefaultEphemeralPortRangeEnd
	}
	filteredRanges, overlapped := subtractPortRange(ranges, portRange{Start: ephemeralStart, End: ephemeralEnd})
	if overlapped {
		reportPortRangeOverlapWarning(log, ephemeralStart, ephemeralEnd)
	}
	if len(filteredRanges) == 0 {
		return indexedPortRanges{}, fmt.Errorf("configured DCP port allocation range overlaps the system ephemeral port range %d-%d; set %s=true to allow overlap", ephemeralStart, ephemeralEnd, DCP_PORT_ALLOCATION_ALLOW_EPHEMERAL_OVERLAP)
	}
	return newIndexedPortRanges(filteredRanges), nil
}

func parsePortAllocationRanges(value string) ([]portRange, error) {
	parts := strings.Split(value, ",")
	ranges := make([]portRange, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		bounds := strings.Split(part, "-")
		if len(bounds) != 2 {
			return nil, fmt.Errorf("invalid DCP port allocation range '%s'", part)
		}
		start, startErr := strconv.Atoi(strings.TrimSpace(bounds[0]))
		if startErr != nil {
			return nil, fmt.Errorf("invalid DCP port allocation range start '%s': %w", bounds[0], startErr)
		}
		end, endErr := strconv.Atoi(strings.TrimSpace(bounds[1]))
		if endErr != nil {
			return nil, fmt.Errorf("invalid DCP port allocation range end '%s': %w", bounds[1], endErr)
		}
		if start > end || !IsValidPort(start) || !IsValidPort(end) {
			return nil, fmt.Errorf("invalid DCP port allocation range '%s'", part)
		}
		ranges = append(ranges, portRange{Start: start, End: end})
	}
	if len(ranges) == 0 {
		return nil, fmt.Errorf("DCP port allocation range cannot be empty")
	}
	return ranges, nil
}

func subtractPortRange(ranges []portRange, excluded portRange) ([]portRange, bool) {
	filteredRanges := []portRange{}
	overlapped := false
	for _, candidate := range ranges {
		if candidate.End < excluded.Start || candidate.Start > excluded.End {
			filteredRanges = append(filteredRanges, candidate)
			continue
		}

		overlapped = true
		if candidate.Start < excluded.Start {
			filteredRanges = append(filteredRanges, portRange{Start: candidate.Start, End: excluded.Start - 1})
		}
		if candidate.End > excluded.End {
			filteredRanges = append(filteredRanges, portRange{Start: excluded.End + 1, End: candidate.End})
		}
	}
	return filteredRanges, overlapped
}

func reportPortRangeOverlapWarning(log logr.Logger, ephemeralStart int, ephemeralEnd int) {
	if portRangeOverlapReported {
		return
	}
	portRangeOverlapReported = true
	log.Info("Configured DCP port allocation range overlaps the system ephemeral port range; overlapping ports will be ignored",
		"EphemeralRange", fmt.Sprintf("%d-%d", ephemeralStart, ephemeralEnd),
		"AllowOverlapEnvVar", DCP_PORT_ALLOCATION_ALLOW_EPHEMERAL_OVERLAP)
}

type indexedPortRanges struct {
	ranges []portRange
	total  int
}

func newIndexedPortRanges(ranges []portRange) indexedPortRanges {
	if len(ranges) == 0 {
		return indexedPortRanges{}
	}

	normalizedRanges := append([]portRange{}, ranges...)
	sort.Slice(normalizedRanges, func(i int, j int) bool {
		if normalizedRanges[i].Start == normalizedRanges[j].Start {
			return normalizedRanges[i].End < normalizedRanges[j].End
		}
		return normalizedRanges[i].Start < normalizedRanges[j].Start
	})

	mergedRanges := make([]portRange, 0, len(normalizedRanges))
	for _, candidateRange := range normalizedRanges {
		if len(mergedRanges) == 0 {
			mergedRanges = append(mergedRanges, candidateRange)
			continue
		}

		lastRangeIndex := len(mergedRanges) - 1
		if candidateRange.Start <= mergedRanges[lastRangeIndex].End+1 {
			if candidateRange.End > mergedRanges[lastRangeIndex].End {
				mergedRanges[lastRangeIndex].End = candidateRange.End
			}
			continue
		}
		mergedRanges = append(mergedRanges, candidateRange)
	}

	total := 0
	for _, candidateRange := range mergedRanges {
		total += candidateRange.End - candidateRange.Start + 1
	}

	return indexedPortRanges{
		ranges: mergedRanges,
		total:  total,
	}
}

func (ranges indexedPortRanges) Len() int {
	return ranges.total
}

func (ranges indexedPortRanges) PortAt(index int) (int32, bool) {
	if index < 0 || index >= ranges.total {
		return 0, false
	}

	candidateIndex := index
	for _, candidateRange := range ranges.ranges {
		rangeLength := candidateRange.End - candidateRange.Start + 1
		if candidateIndex < rangeLength {
			return int32(candidateRange.Start + candidateIndex), true
		}
		candidateIndex -= rangeLength
	}

	return 0, false
}

type stateStorePortAllocationScan struct {
	ranges           indexedPortRanges
	randomWalkCursor int
	randomWalkStep   int
	nextCandidate    int
	currentCandidate int
	reservedPorts    map[int32]struct{}
	excludedPorts    map[int32]struct{}
	attemptedPorts   map[int32]struct{}
}

// newStateStorePortAllocationScan creates a hybrid scan that advances incrementally after
// successful allocations and resumes an exhaustive random walk after a candidate is unavailable.
func newStateStorePortAllocationScan(ranges indexedPortRanges) *stateStorePortAllocationScan {
	scan := &stateStorePortAllocationScan{
		ranges:         ranges,
		nextCandidate:  -1,
		reservedPorts:  make(map[int32]struct{}),
		excludedPorts:  make(map[int32]struct{}),
		attemptedPorts: make(map[int32]struct{}),
	}
	if total := ranges.Len(); total > 0 {
		scan.randomWalkCursor = rand.IntN(total)
		scan.randomWalkStep = stateStorePortAllocationCandidateStep(total)
	}
	return scan
}

// Next returns a candidate that is neither reserved, excluded, nor attempted in the current allocation.
func (scan *stateStorePortAllocationScan) Next() (int32, bool) {
	total := scan.ranges.Len()
	if scan.nextCandidate >= 0 {
		start := scan.nextCandidate
		scan.nextCandidate = -1
		for offset := 0; offset < total; offset++ {
			if candidate, available := scan.takeCandidate((start + offset) % total); available {
				return candidate, true
			}
		}
		return 0, false
	}

	for attempts := 0; attempts < total; attempts++ {
		candidateIndex := scan.randomWalkCursor
		scan.randomWalkCursor = (scan.randomWalkCursor + scan.randomWalkStep) % total
		if candidate, available := scan.takeCandidate(candidateIndex); available {
			return candidate, true
		}
	}
	return 0, false
}

func (scan *stateStorePortAllocationScan) takeCandidate(index int) (int32, bool) {
	candidate, valid := scan.ranges.PortAt(index)
	if !valid {
		return 0, false
	}
	if _, reserved := scan.reservedPorts[candidate]; reserved {
		return 0, false
	}
	if _, excluded := scan.excludedPorts[candidate]; excluded {
		return 0, false
	}
	if _, attempted := scan.attemptedPorts[candidate]; attempted {
		return 0, false
	}
	scan.attemptedPorts[candidate] = struct{}{}
	scan.currentCandidate = index
	return candidate, true
}

// RecordAllocation retains the selected port and switches the next search to incremental scanning.
func (scan *stateStorePortAllocationScan) RecordAllocation(port int32) {
	scan.reservedPorts[port] = struct{}{}
	scan.nextCandidate = (scan.currentCandidate + 1) % scan.ranges.Len()
}

// stateStorePortAllocationCandidateStep returns a pseudo-random step that is coprime with the
// number of candidates. A coprime step guarantees the modular walk visits every candidate exactly
// once instead of cycling through a subset of the range.
func stateStorePortAllocationCandidateStep(total int) int {
	if total <= 1 {
		return 1
	}

	for {
		step := rand.IntN(total-1) + 1
		if gcd(step, total) == 1 {
			return step
		}
	}
}

// gcd computes the greatest common divisor using Euclid's algorithm.
func gcd(a int, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	if a < 0 {
		return -a
	}
	return a
}
