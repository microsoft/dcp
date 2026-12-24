/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package statestore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/microsoft/dcp/pkg/ports"
	"github.com/microsoft/dcp/pkg/process"
)

const (
	ipv4AddressBytes = 4
	ipv6AddressBytes = 16
)

var ErrPortReservationHeld = errors.New("port reservation conflicts with an active reservation")

// PortReservation describes a state-store claim on a protocol/IP/port tuple by a DCP owner process.
type PortReservation struct {
	ports.Binding
	OwnerProcess process.ProcessHandle
	UpdatedAt    time.Time
	// ResourceKey is the lease key of the persistent resource the claim was declared for, or empty.
	ResourceKey string
}

// PortReservationRequest identifies the protocol/IP/port tuple to reserve or release and the DCP
// owner process responsible for that claim.
type PortReservationRequest struct {
	ports.Binding
	OwnerProcess process.ProcessHandle
	// ResourceKey is the lease key of the persistent resource a declared claim is for, or empty.
	// The holder of that lease takes over other processes' claims recorded for the same resource.
	ResourceKey string
}

// PortReservationHeldError reports the active reservation conflicting with a requested binding.
type PortReservationHeldError struct {
	Reservation PortReservation
}

func (e *PortReservationHeldError) Error() string {
	return fmt.Sprintf("%s: %s/%s/%d owned by process %d (%s)", ErrPortReservationHeld,
		e.Reservation.Protocol, e.Reservation.IP, e.Reservation.Port,
		e.Reservation.OwnerProcess.Pid, timeString(e.Reservation.OwnerProcess.IdentityTime))
}

func (e *PortReservationHeldError) Unwrap() error {
	return ErrPortReservationHeld
}

// HeldPortReservation extracts the active reservation that blocked a reserve attempt.
func HeldPortReservation(err error) (*PortReservation, bool) {
	var heldErr *PortReservationHeldError
	if !errors.As(err, &heldErr) {
		return nil, false
	}

	reservation := heldErr.Reservation
	return &reservation, true
}

// CreatePortReservation creates a reservation for the requested protocol/IP/port tuple.
// It fails with ErrPortReservationHeld when any active owner, including the requesting owner, already reserves
// the same tuple or an overlapping wildcard tuple for that port. IPv6 wildcard claims also conflict with IPv4 bindings.
func (s *Store) CreatePortReservation(ctx context.Context, request PortReservationRequest) (*PortReservation, error) {
	reservations, reserveErr := s.reservePorts(ctx, []PortReservationRequest{request}, false)
	if reserveErr != nil {
		return nil, reserveErr
	}
	return reservations[0], nil
}

// CreatePortReservations creates all requested reservations in one transaction, or none of them.
// Each request follows the conflict rules of CreatePortReservation.
func (s *Store) CreatePortReservations(ctx context.Context, requests []PortReservationRequest) error {
	_, reserveErr := s.reservePorts(ctx, requests, false)
	return reserveErr
}

// CreateOrUpdatePortReservation creates a reservation for the requested protocol/IP/port tuple.
// Only another active owner's identical or overlapping reservation conflicts. The requesting owner's identical
// reservation is refreshed, and its overlapping reservations for other IPs are kept alongside the new one.
// When the request names a resource whose lease the requesting owner holds, another owner's conflicting reservation
// recorded for that resource is taken over instead: an identical reservation changes owner, and an overlapping one is deleted.
func (s *Store) CreateOrUpdatePortReservation(ctx context.Context, request PortReservationRequest) (*PortReservation, error) {
	reservations, reserveErr := s.reservePorts(ctx, []PortReservationRequest{request}, true)
	if reserveErr != nil {
		return nil, reserveErr
	}
	return reservations[0], nil
}

// CreateOrUpdatePortReservations creates or refreshes all requested reservations in one transaction, or none of them.
// Each request follows the conflict rules of CreateOrUpdatePortReservation.
func (s *Store) CreateOrUpdatePortReservations(ctx context.Context, requests []PortReservationRequest) error {
	_, reserveErr := s.reservePorts(ctx, requests, true)
	return reserveErr
}

// ReleaseReplacedPortReservations deletes every reservation that other owners recorded for resourceKey,
// as part of replacing that resource. It fails with ErrResourceLeaseNotHeld unless owner holds the resource's lease.
func (s *Store) ReleaseReplacedPortReservations(ctx context.Context, resourceKey string, owner process.ProcessHandle) error {
	resourceKey = strings.TrimSpace(resourceKey)
	if resourceKey == "" {
		return fmt.Errorf("%w: port reservation resource key cannot be empty", ErrInvalidArgument)
	}
	normalizedOwner, ownerErr := normalizeResourceLeaseOwner(owner)
	if ownerErr != nil {
		return fmt.Errorf("%w: %w", ErrInvalidArgument, ownerErr)
	}

	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if leaseErr := verifyResourceLeaseOwner(ctx, conn, resourceKey, normalizedOwner); leaseErr != nil {
			return leaseErr
		}
		_, deleteErr := conn.ExecContext(
			ctx,
			`DELETE FROM port_allocations
			 WHERE resource_key = ? AND NOT (owner_pid = ? AND owner_identity_time = ?)`,
			resourceKey,
			normalizedOwner.Pid,
			timeString(normalizedOwner.IdentityTime),
		)
		if deleteErr != nil {
			return fmt.Errorf("could not delete port reservations replaced for '%s': %w", resourceKey, deleteErr)
		}
		return nil
	})
}

// ReleasePort removes this owner process' exact protocol/IP/port reservation.
// Reservations held by other owners, or overlapping wildcard/specific reservations, are left intact.
func (s *Store) ReleasePort(ctx context.Context, request PortReservationRequest) error {
	normalizedRequest, requestErr := normalizePortReservationRequest(request)
	if requestErr != nil {
		return requestErr
	}

	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return deleteExactPortReservation(ctx, conn, normalizedRequest)
	})
}

// DeleteInactivePortReservations deletes reservations whose owner process identity is no longer
// active, allowing ports abandoned by exited DCP instances to be reused.
func (s *Store) DeleteInactivePortReservations(ctx context.Context) error {
	candidates, candidatesErr := s.inactivePortReservationCandidates(ctx)
	if candidatesErr != nil {
		return candidatesErr
	}
	if len(candidates) == 0 {
		return nil
	}

	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, candidate := range candidates {
			_, execErr := conn.ExecContext(
				ctx,
				`DELETE FROM port_allocations
				 WHERE protocol = ? AND ip = ? AND port = ?
					AND owner_pid = ? AND owner_identity_time = ?
					AND updated_at_unix_nano = ?`,
				candidate.Protocol,
				portReservationIPBytes(candidate.IP),
				candidate.Port,
				candidate.OwnerProcess.Pid,
				timeString(candidate.OwnerProcess.IdentityTime),
				unixNano(candidate.UpdatedAt),
			)
			if execErr != nil {
				return fmt.Errorf("could not delete inactive port reservation '%s/%s/%d': %w", candidate.Protocol, candidate.IP, candidate.Port, execErr)
			}
		}
		return nil
	})
}

// reservePorts applies every request in one transaction. With updateIfExisting, the requesting owner's own
// reservations never conflict; otherwise any active owner's reservation conflicts, including the requester's.
// Requests in the same batch never conflict with each other.
func (s *Store) reservePorts(ctx context.Context, requests []PortReservationRequest, updateIfExisting bool) ([]*PortReservation, error) {
	if len(requests) == 0 {
		return nil, fmt.Errorf("%w: at least one port reservation must be requested", ErrInvalidArgument)
	}
	normalizedRequests := make([]PortReservationRequest, len(requests))
	for requestIndex, request := range requests {
		normalizedRequest, requestErr := normalizePortReservationRequest(request)
		if requestErr != nil {
			return nil, requestErr
		}
		normalizedRequests[requestIndex] = normalizedRequest
	}

	now := time.Now().UTC()
	var reservations []*PortReservation
	txErr := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		reservations = make([]*PortReservation, 0, len(normalizedRequests))
		batchClaims := make(map[ports.Binding]struct{}, len(normalizedRequests))
		for _, normalizedRequest := range normalizedRequests {
			reservation, reserveErr := s.reservePortInTx(ctx, conn, normalizedRequest, updateIfExisting, batchClaims, now)
			if reserveErr != nil {
				return reserveErr
			}
			batchClaims[normalizedRequest.Binding] = struct{}{}
			reservations = append(reservations, reservation)
		}
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}

	return reservations, nil
}

// reservePortInTx applies one request; batchClaims holds the bindings already reserved by earlier requests in the transaction.
func (s *Store) reservePortInTx(
	ctx context.Context, conn *sql.Conn, normalizedRequest PortReservationRequest, updateIfExisting bool,
	batchClaims map[ports.Binding]struct{}, now time.Time,
) (*PortReservation, error) {
	requestKey := normalizedPortReservationKey{
		protocol: normalizedRequest.Protocol,
		ip:       normalizedRequest.IP,
		ipBytes:  portReservationIPBytes(normalizedRequest.IP),
		port:     normalizedRequest.Port,
	}

	conflictingReservations, conflictsErr := getConflictingPortReservations(ctx, conn, requestKey)
	if conflictsErr != nil {
		return nil, conflictsErr
	}

	removedReservations := make([]*PortReservation, 0, len(conflictingReservations))
	shouldUpdateExactReservation := false
	resourceKey := normalizedRequest.ResourceKey
	leaseChecked, replacingResource := false, false
	requesterReplacesResource := func() (bool, error) {
		if !leaseChecked {
			leaseErr := verifyResourceLeaseOwner(ctx, conn, normalizedRequest.ResourceKey, normalizedRequest.OwnerProcess)
			if leaseErr != nil && !errors.Is(leaseErr, ErrResourceLeaseNotHeld) {
				return false, leaseErr
			}
			leaseChecked, replacingResource = true, leaseErr == nil
		}
		return replacingResource, nil
	}
	for _, conflictingReservation := range conflictingReservations {
		exactIP := conflictingReservation.IP == normalizedRequest.IP
		if _, claimedByBatch := batchClaims[conflictingReservation.Binding]; claimedByBatch {
			shouldUpdateExactReservation = shouldUpdateExactReservation || exactIP
			continue
		}
		sameOwner := conflictingReservation.OwnerProcess.Pid == normalizedRequest.OwnerProcess.Pid &&
			conflictingReservation.OwnerProcess.IdentityTime.Equal(normalizedRequest.OwnerProcess.IdentityTime)
		if updateIfExisting && sameOwner {
			if exactIP {
				shouldUpdateExactReservation = true
				if resourceKey == "" {
					resourceKey = conflictingReservation.ResourceKey
				}
			}
			continue
		}
		if updateIfExisting && normalizedRequest.ResourceKey != "" && conflictingReservation.ResourceKey == normalizedRequest.ResourceKey {
			replacing, leaseErr := requesterReplacesResource()
			if leaseErr != nil {
				return nil, leaseErr
			}
			if replacing {
				if exactIP {
					shouldUpdateExactReservation = true
				} else {
					removedReservations = append(removedReservations, conflictingReservation)
				}
				continue
			}
		}
		if !s.resourceLeaseOwnerIsActive(conflictingReservation.OwnerProcess) {
			if exactIP {
				shouldUpdateExactReservation = true
			} else {
				removedReservations = append(removedReservations, conflictingReservation)
			}
			continue
		}

		return nil, &PortReservationHeldError{Reservation: *conflictingReservation}
	}
	for _, removedReservation := range removedReservations {
		if deleteErr := deletePortReservation(ctx, conn, removedReservation); deleteErr != nil {
			return nil, deleteErr
		}
	}
	normalizedRequest.ResourceKey = resourceKey
	if shouldUpdateExactReservation {
		if updateErr := updatePortReservation(ctx, conn, normalizedRequest, now); updateErr != nil {
			return nil, updateErr
		}
	} else if insertErr := insertPortReservation(ctx, conn, normalizedRequest, now); insertErr != nil {
		return nil, insertErr
	}
	reservation, _, readErr := getExactPortReservation(ctx, conn, normalizedRequest.Protocol, normalizedRequest.IP, normalizedRequest.Port)
	return reservation, readErr
}

func normalizePortReservationRequest(request PortReservationRequest) (PortReservationRequest, error) {
	key, keyErr := normalizePortReservationKey(request.Binding)
	if keyErr != nil {
		return PortReservationRequest{}, keyErr
	}
	normalizedOwner, ownerErr := normalizeResourceLeaseOwner(request.OwnerProcess)
	if ownerErr != nil {
		return PortReservationRequest{}, fmt.Errorf("%w: %w", ErrInvalidArgument, ownerErr)
	}

	return PortReservationRequest{
		Binding: ports.Binding{
			Protocol: key.protocol,
			IP:       key.ip,
			Port:     key.port,
		},
		OwnerProcess: normalizedOwner,
		ResourceKey:  strings.TrimSpace(request.ResourceKey),
	}, nil
}

type normalizedPortReservationKey struct {
	protocol string
	ip       netip.Addr
	ipBytes  []byte
	port     int32
}

func normalizePortReservationKey(binding ports.Binding) (normalizedPortReservationKey, error) {
	protocol := strings.ToUpper(strings.TrimSpace(binding.Protocol))
	if protocol == "" {
		return normalizedPortReservationKey{}, fmt.Errorf("%w: port reservation protocol cannot be empty", ErrInvalidArgument)
	}
	if !binding.IP.IsValid() {
		return normalizedPortReservationKey{}, fmt.Errorf("%w: port reservation ip cannot be empty", ErrInvalidArgument)
	}
	if !ports.IsValidPort(int(binding.Port)) {
		return normalizedPortReservationKey{}, fmt.Errorf("%w: port reservation port must be between 1 and 65535", ErrInvalidArgument)
	}
	addr := binding.IP.Unmap()
	return normalizedPortReservationKey{
		protocol: protocol,
		ip:       addr,
		ipBytes:  portReservationIPBytes(addr),
		port:     binding.Port,
	}, nil
}

func portReservationIPBytes(addr netip.Addr) []byte {
	if addr.Is4() {
		bytes := addr.As4()
		return append([]byte(nil), bytes[:]...)
	}
	bytes := addr.As16()
	return append([]byte(nil), bytes[:]...)
}

func portReservationAddrFromBytes(ipBytes []byte) (netip.Addr, error) {
	switch len(ipBytes) {
	case ipv4AddressBytes:
		var bytes [ipv4AddressBytes]byte
		copy(bytes[:], ipBytes)
		return netip.AddrFrom4(bytes), nil
	case ipv6AddressBytes:
		var bytes [ipv6AddressBytes]byte
		copy(bytes[:], ipBytes)
		return netip.AddrFrom16(bytes), nil
	default:
		return netip.Addr{}, fmt.Errorf("port reservation ip has invalid byte length %d", len(ipBytes))
	}
}

type portReservationScanner interface {
	Scan(dest ...any) error
}

type portReservationQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func getExactPortReservation(ctx context.Context, querier portReservationQuerier, protocol string, ip netip.Addr, port int32) (*PortReservation, bool, error) {
	key, keyErr := normalizePortReservationKey(ports.Binding{Protocol: protocol, IP: ip, Port: port})
	if keyErr != nil {
		return nil, false, keyErr
	}
	row := querier.QueryRowContext(
		ctx,
		`SELECT protocol, ip, port,
			owner_pid, owner_identity_time, updated_at_unix_nano, resource_key
		 FROM port_allocations
		 WHERE protocol = ? AND ip = ? AND port = ?`,
		key.protocol,
		key.ipBytes,
		key.port,
	)

	reservation, scanErr := scanPortReservation(row)
	if errors.Is(scanErr, sql.ErrNoRows) {
		return nil, false, nil
	}
	if scanErr != nil {
		return nil, false, fmt.Errorf("could not read port reservation '%s/%s/%d': %w", key.protocol, key.ip, key.port, scanErr)
	}
	return reservation, true, nil
}

func getConflictingPortReservations(ctx context.Context, querier portReservationQuerier, key normalizedPortReservationKey) ([]*PortReservation, error) {
	rows, queryErr := querier.QueryContext(
		ctx,
		`SELECT protocol, ip, port,
			owner_pid, owner_identity_time, updated_at_unix_nano, resource_key
		 FROM port_allocations
		 WHERE protocol = ? AND port = ?`,
		key.protocol,
		key.port,
	)
	if queryErr != nil {
		return nil, fmt.Errorf("could not list port reservations for '%s/%s/%d': %w", key.protocol, key.ip, key.port, queryErr)
	}
	defer func() {
		_ = rows.Close()
	}()

	reservations := []*PortReservation{}
	for rows.Next() {
		reservation, scanErr := scanPortReservation(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("could not read port reservation for '%s/%s/%d': %w", key.protocol, key.ip, key.port, scanErr)
		}
		if portReservationIPsConflict(key.ipBytes, portReservationIPBytes(reservation.IP)) {
			reservations = append(reservations, reservation)
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, fmt.Errorf("could not list port reservations for '%s/%s/%d': %w", key.protocol, key.ip, key.port, rowsErr)
	}

	return reservations, nil
}

func portReservationIPsConflict(requestedIP []byte, reservedIP []byte) bool {
	if bytes.Equal(requestedIP, reservedIP) {
		return true
	}
	requestedAddr, requestedErr := portReservationAddrFromBytes(requestedIP)
	if requestedErr != nil {
		return false
	}
	reservedAddr, reservedErr := portReservationAddrFromBytes(reservedIP)
	if reservedErr != nil {
		return false
	}

	if len(requestedIP) != len(reservedIP) {
		// IPv6 wildcard listeners may also bind IPv4, depending on the socket configuration.
		return (requestedAddr.Is6() && requestedAddr.IsUnspecified()) ||
			(reservedAddr.Is6() && reservedAddr.IsUnspecified())
	}

	return requestedAddr.IsUnspecified() || reservedAddr.IsUnspecified()
}

func scanPortReservation(row portReservationScanner) (*PortReservation, error) {
	var reservation PortReservation
	var ipBytes []byte
	var port int64
	var ownerPID int64
	var ownerIdentityTime string
	var updatedAtUnixNano int64

	scanErr := row.Scan(
		&reservation.Protocol,
		&ipBytes,
		&port,
		&ownerPID,
		&ownerIdentityTime,
		&updatedAtUnixNano,
		&reservation.ResourceKey,
	)
	if scanErr != nil {
		return nil, scanErr
	}
	if !ports.IsValidPort(int(port)) {
		return nil, fmt.Errorf("port reservation port is out of range: %d", port)
	}
	ip, ipErr := portReservationAddrFromBytes(ipBytes)
	if ipErr != nil {
		return nil, ipErr
	}
	reservation.IP = ip
	reservation.Port = int32(port)

	ownerProcess, ownerErr := resourceLeaseOwnerFromDB(ownerPID, ownerIdentityTime)
	if ownerErr != nil {
		return nil, fmt.Errorf("could not read port reservation owner: %w", ownerErr)
	}
	reservation.OwnerProcess = ownerProcess
	reservation.UpdatedAt = timeFromUnixNano(updatedAtUnixNano)
	return &reservation, nil
}

func insertPortReservation(ctx context.Context, conn *sql.Conn, request PortReservationRequest, now time.Time) error {
	_, insertErr := conn.ExecContext(
		ctx,
		`INSERT INTO port_allocations(
			protocol, ip, port,
			owner_pid, owner_identity_time, updated_at_unix_nano, resource_key
		 )
		 VALUES(?, ?, ?, ?, ?, ?, ?)`,
		request.Protocol,
		portReservationIPBytes(request.IP),
		request.Port,
		request.OwnerProcess.Pid,
		timeString(request.OwnerProcess.IdentityTime),
		unixNano(now),
		request.ResourceKey,
	)
	if insertErr != nil {
		return fmt.Errorf("could not insert port reservation '%s/%s/%d': %w", request.Protocol, request.IP, request.Port, insertErr)
	}
	return nil
}

func updatePortReservation(ctx context.Context, conn *sql.Conn, request PortReservationRequest, now time.Time) error {
	_, updateErr := conn.ExecContext(
		ctx,
		`UPDATE port_allocations
		 SET owner_pid = ?, owner_identity_time = ?, updated_at_unix_nano = ?, resource_key = ?
		 WHERE protocol = ? AND ip = ? AND port = ?`,
		request.OwnerProcess.Pid,
		timeString(request.OwnerProcess.IdentityTime),
		unixNano(now),
		request.ResourceKey,
		request.Protocol,
		portReservationIPBytes(request.IP),
		request.Port,
	)
	if updateErr != nil {
		return fmt.Errorf("could not update port reservation '%s/%s/%d': %w", request.Protocol, request.IP, request.Port, updateErr)
	}
	return nil
}

func deletePortReservation(ctx context.Context, conn *sql.Conn, reservation *PortReservation) error {
	_, deleteErr := conn.ExecContext(
		ctx,
		`DELETE FROM port_allocations
		 WHERE protocol = ? AND ip = ? AND port = ?
			AND owner_pid = ? AND owner_identity_time = ?`,
		reservation.Protocol,
		portReservationIPBytes(reservation.IP),
		reservation.Port,
		reservation.OwnerProcess.Pid,
		timeString(reservation.OwnerProcess.IdentityTime),
	)
	if deleteErr != nil {
		return fmt.Errorf("could not delete port reservation '%s/%s/%d': %w", reservation.Protocol, reservation.IP, reservation.Port, deleteErr)
	}
	return nil
}

func deleteExactPortReservation(ctx context.Context, conn *sql.Conn, request PortReservationRequest) error {
	_, deleteErr := conn.ExecContext(
		ctx,
		`DELETE FROM port_allocations
		 WHERE protocol = ? AND ip = ? AND port = ?
			AND owner_pid = ? AND owner_identity_time = ?`,
		request.Protocol,
		portReservationIPBytes(request.IP),
		request.Port,
		request.OwnerProcess.Pid,
		timeString(request.OwnerProcess.IdentityTime),
	)
	if deleteErr != nil {
		return fmt.Errorf("could not delete port reservation '%s/%s/%d': %w", request.Protocol, request.IP, request.Port, deleteErr)
	}
	return nil
}

func (s *Store) inactivePortReservationCandidates(ctx context.Context) ([]PortReservation, error) {
	db, dbErr := s.requireDB()
	if dbErr != nil {
		return nil, dbErr
	}

	rows, queryErr := db.QueryContext(
		ctx,
		`SELECT protocol, ip, port,
			owner_pid, owner_identity_time, updated_at_unix_nano, resource_key
		 FROM port_allocations`,
	)
	if queryErr != nil {
		return nil, fmt.Errorf("could not list port reservations for cleanup: %w", queryErr)
	}
	defer func() {
		_ = rows.Close()
	}()

	candidates := []PortReservation{}
	for rows.Next() {
		reservation, scanErr := scanPortReservation(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("could not read port reservation for cleanup: %w", scanErr)
		}
		if !s.resourceLeaseOwnerIsActive(reservation.OwnerProcess) {
			candidates = append(candidates, *reservation)
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, fmt.Errorf("could not list port reservations for cleanup: %w", rowsErr)
	}

	return candidates, nil
}
