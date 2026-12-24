/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/nettest"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv1 "github.com/microsoft/dcp/api/v1"
	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/apiserver"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/internal/proxy"
	"github.com/microsoft/dcp/internal/statestore"
	internal_testutil "github.com/microsoft/dcp/internal/testutil"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	dcpio "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/ports"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

func reservationDatabase(t *testing.T, environment *TestEnvironmentInfo) *sql.DB {
	t.Helper()
	db, openErr := sql.Open("sqlite", environment.StateStore.Path())
	require.NoError(t, openErr)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

func waitPortReservationCount(t *testing.T, ctx context.Context, db *sql.DB, expected int) {
	t.Helper()
	require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, true, func(ctx context.Context) (bool, error) {
		var count int
		queryErr := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM port_allocations").Scan(&count)
		return count == expected, queryErr
	}))
}

func requirePortReservationBinding(t *testing.T, ctx context.Context, db *sql.DB, binding ports.Binding) {
	t.Helper()
	var protocol string
	var ipBytes []byte
	var port int32
	require.NoError(t, db.QueryRowContext(ctx, "SELECT protocol, ip, port FROM port_allocations").
		Scan(&protocol, &ipBytes, &port))
	ip, validIP := netip.AddrFromSlice(ipBytes)
	require.True(t, validIP)
	require.Equal(t, binding, ports.Binding{Protocol: protocol, IP: ip, Port: port})
}

// Verifies that API-server automatic and explicit bindings have SQLite claims in state-store
// mode, explicit claims release on shutdown, and MRU mode does not write SQLite claims.
func TestApiServerPortReservationLifecycle(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		mode       string
		preference string
		port       int32
	}{
		{"automatic", "statestore", "IPv4", 0},
		{"explicit-ipv4", "statestore", "IPv4", 26101},
		{"explicit-ipv6", "statestore", "IPv6", 26101},
		{"explicit-mru", "mru", "IPv4", 26101},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.preference == "IPv6" && !nettest.SupportsIPv6() {
				t.Skip("IPv6 is unavailable")
			}
			t.Setenv(networking.DCP_PORT_ALLOCATOR, testCase.mode)
			t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26100-26120")
			t.Setenv("DCP_IP_VERSION_PREFERENCE", testCase.preference)
			t.Setenv(dcpio.DCP_PRESERVE_EXECUTABLE_LOGS, "true")
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			sessionFolder, sessionErr := testutil.CreateTestSessionDir()
			require.NoError(t, sessionErr)
			server, startupErr := ctrl_testutil.StartApiServerWithOptions(ctx,
				ctrl_testutil.ApiServerOptions{Port: testCase.port}, testutil.NewLogForTesting(t.Name()), sessionFolder)
			require.NoError(t, startupErr)
			t.Cleanup(server.Dispose)
			db, openErr := sql.Open("sqlite", filepath.Join(sessionFolder, "state.sqlite3"))
			require.NoError(t, openErr)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			serverURL, urlErr := url.Parse(server.ClientConfig.Host)
			require.NoError(t, urlErr)
			ip, ipErr := netip.ParseAddr(serverURL.Hostname())
			require.NoError(t, ipErr)
			require.Equal(t, testCase.preference == "IPv4", ip.Is4())
			port, portErr := strconv.Atoi(serverURL.Port())
			require.NoError(t, portErr)
			if testCase.port != 0 {
				require.Equal(t, int(testCase.port), port)
			} else {
				require.GreaterOrEqual(t, port, 26100)
				require.LessOrEqual(t, port, 26120)
			}
			expectedClaims := 1
			if testCase.mode == "mru" {
				expectedClaims = 0
			}
			var claimCount int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM port_allocations").Scan(&claimCount))
			require.Equal(t, expectedClaims, claimCount)
			if expectedClaims != 0 {
				requirePortReservationBinding(t, ctx, db, ports.Binding{Protocol: "TCP", IP: ip, Port: int32(port)})
				var ownerPID int64
				require.NoError(t, db.QueryRowContext(ctx, "SELECT owner_pid FROM port_allocations").Scan(&ownerPID))
				require.Equal(t, int64(server.ApiServerPID), ownerPID)
			}
			require.NoError(t, apiserver.RequestApiServerShutdown(ctx, server.RestClient))
			select {
			case <-server.ApiServerExited.Wait():
			case <-ctx.Done():
				t.Fatal("API server did not finish shutting down")
			}
			if testCase.port != 0 {
				waitPortReservationCount(t, ctx, db, 0)
			}
		})
	}
}

// Verifies that Executable template allocation and Endpoint publication share the wildcard
// bind claim, while exposing a loopback client address and defaulting omitted protocols to TCP.
func TestExecutableTemplatePortReservationUsesBindAddress(t *testing.T) {
	for _, testCase := range []struct {
		bindAddress     string
		endpointAddress string
		protocol        commonapi.PortProtocol
	}{
		{networking.IPv4AllInterfaceAddress, networking.IPv4LocalhostDefaultAddress, ""},
		{networking.IPv6AllInterfaceAddress, networking.IPv6LocalhostDefaultAddress, commonapi.PortProtocolTCP},
	} {
		t.Run(testCase.bindAddress, func(t *testing.T) {
			if testCase.bindAddress == networking.IPv6AllInterfaceAddress && !nettest.SupportsIPv6() {
				t.Skip("IPv6 is unavailable")
			}
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
				ServiceController|ExecutableController, t.Name(), t.TempDir(),
				TestEnvironmentOptions{ConfigurePortAllocator: true})
			require.NoError(t, startupErr)
			t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
			t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26100-26120")
			db := reservationDatabase(t, environment)
			service := &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "producer"},
				Spec: apiv1.ServiceSpec{Protocol: testCase.protocol, AddressAllocationMode: apiv1.AddressAllocationModeProxyless}}
			require.NoError(t, server.Client.Create(ctx, service))
			executable := &apiv1.Executable{ObjectMeta: metav1.ObjectMeta{Name: "producer",
				Annotations: map[string]string{commonapi.ServiceProducerAnnotation: fmt.Sprintf(
					`[{"serviceName":"producer","address":%q}]`, testCase.bindAddress)}},
				Spec: apiv1.ExecutableSpec{ExecutablePath: "wildcard-template-producer",
					Args: []string{`{{portForServing "producer"}}`}}}
			require.NoError(t, server.Client.Create(ctx, executable))
			running := waitObjectAssumesStateEx(t, ctx, server.Client, executable.NamespacedName(), func(current *apiv1.Executable) (bool, error) {
				return current.Status.State == apiv1.ExecutableStateRunning, nil
			})
			ready := waitObjectAssumesStateEx(t, ctx, server.Client, service.NamespacedName(), func(current *apiv1.Service) (bool, error) {
				return current.Status.State == apiv1.ServiceStateReady, nil
			})
			require.Len(t, running.Status.EffectiveArgs, 1)
			require.Equal(t, fmt.Sprint(ready.Status.EffectivePort), running.Status.EffectiveArgs[0])
			var endpoints apiv1.EndpointList
			require.NoError(t, server.Client.List(ctx, &endpoints))
			require.Len(t, endpoints.Items, 1)
			require.Equal(t, testCase.endpointAddress, endpoints.Items[0].Spec.Address)
			waitPortReservationCount(t, ctx, db, 1)
			requirePortReservationBinding(t, ctx, db, ports.Binding{Protocol: "TCP",
				IP: netip.MustParseAddr(networking.ToStandaloneAddress(testCase.bindAddress)), Port: ready.Status.EffectivePort})
			require.NoError(t, server.Client.Delete(ctx, executable))
			ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, executable)
			waitPortReservationCount(t, ctx, db, 0)
		})
	}
}

type containerCreationReservationObserver struct {
	containers.ContainerOrchestrator
	db               *sql.DB
	claimsAtCreation atomic.Int32
	creationError    error
}

func (orchestrator *containerCreationReservationObserver) CreateContainer(
	ctx context.Context, options containers.CreateContainerOptions,
) (string, error) {
	var count int
	if queryErr := orchestrator.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM port_allocations").Scan(&count); queryErr != nil {
		return "", queryErr
	}
	orchestrator.claimsAtCreation.Store(int32(count))
	if orchestrator.creationError != nil {
		return "", orchestrator.creationError
	}
	return orchestrator.ContainerOrchestrator.CreateContainer(ctx, options)
}

// Verifies that Container reserves fixed host bindings before creation, claims an omitted HostIP on IPv4 loopback
// where container orchestrators publish it, and keeps the bind address when Endpoints expose a loopback client address.
func TestContainerProducerPortReservationUsesBindAddress(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		hostIP    string
		hostPort  int32
		claimedIP string
	}{
		{"fixed-wildcard", networking.IPv4AllInterfaceAddress, 26102, networking.IPv4AllInterfaceAddress},
		{"fixed-unspecified", "", 26102, networking.IPv4LocalhostDefaultAddress},
		{"dynamic-wildcard", networking.IPv4AllInterfaceAddress, 0, networking.IPv4AllInterfaceAddress},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			var observed *containerCreationReservationObserver
			server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
				ServiceController|ContainerController, t.Name(), t.TempDir(),
				TestEnvironmentOptions{ConfigurePortAllocator: true,
					DecorateContainerOrchestrator: func(orchestrator containers.ContainerOrchestrator, store *statestore.Store) containers.ContainerOrchestrator {
						observed = &containerCreationReservationObserver{ContainerOrchestrator: orchestrator,
							db: reservationDatabase(t, &TestEnvironmentInfo{StateStore: store})}
						return observed
					}})
			require.NoError(t, startupErr)
			t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
			t.Setenv(networking.DCP_PORT_ALLOCATION_ALLOW_EPHEMERAL_OVERLAP, "true")
			db := reservationDatabase(t, environment)
			service := &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "producer"},
				Spec: apiv1.ServiceSpec{AddressAllocationMode: apiv1.AddressAllocationModeProxyless}}
			require.NoError(t, server.Client.Create(ctx, service))
			container := &apiv1.Container{ObjectMeta: metav1.ObjectMeta{Name: "producer",
				Annotations: map[string]string{commonapi.ServiceProducerAnnotation: `[{"serviceName":"producer","port":8080}]`}},
				Spec: apiv1.ContainerSpec{Image: "producer-image",
					Ports: []apiv1.ContainerPort{{ContainerPort: 8080, HostPort: testCase.hostPort, HostIP: testCase.hostIP}}}}
			require.NoError(t, server.Client.Create(ctx, container))
			ensureContainerRunningEx(t, ctx, server.Client, server.ContainerOrchestrator, container)
			var expectedClaimsAtCreation int32
			if testCase.hostPort != 0 {
				expectedClaimsAtCreation = 1
			}
			require.Equal(t, expectedClaimsAtCreation, observed.claimsAtCreation.Load())
			ready := waitObjectAssumesStateEx(t, ctx, server.Client, service.NamespacedName(), func(current *apiv1.Service) (bool, error) {
				return current.Status.State == apiv1.ServiceStateReady, nil
			})
			var endpoints apiv1.EndpointList
			require.NoError(t, server.Client.List(ctx, &endpoints))
			require.Len(t, endpoints.Items, 1)
			require.Equal(t, networking.IPv4LocalhostDefaultAddress, endpoints.Items[0].Spec.Address)
			waitPortReservationCount(t, ctx, db, 1)
			requirePortReservationBinding(t, ctx, db, ports.Binding{Protocol: "TCP",
				IP: netip.MustParseAddr(testCase.claimedIP), Port: ready.Status.EffectivePort})
			require.NoError(t, server.Client.Delete(ctx, container))
			ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, container)
			waitPortReservationCount(t, ctx, db, 0)
		})
	}
}

// Verifies that Executable reserves fixed and dynamic producer ports before launch and releases
// them on settled startup failure, including uncertain cleanup, or deletion during templating.
func TestExecutableTemplatePortReservationsReleasedBeforePublication(t *testing.T) {
	for _, outcome := range []struct {
		name              string
		fixed             bool
		uncertain         bool
		deleteBeforeStart bool
	}{
		{name: "startup-failure"},
		{name: "fixed-startup-failure", fixed: true},
		{name: "uncertain-fixed-startup-failure", fixed: true, uncertain: true},
		{name: "deletion-while-templating", deleteBeforeStart: true},
		{name: "fixed-deletion-while-templating", fixed: true, deleteBeforeStart: true},
	} {
		t.Run(outcome.name, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
				ServiceController|ExecutableController, t.Name(), t.TempDir(),
				TestEnvironmentOptions{ConfigurePortAllocator: true})
			require.NoError(t, startupErr)
			t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
			t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26100-26120")
			db := reservationDatabase(t, environment)
			service := &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "producer"},
				Spec: apiv1.ServiceSpec{AddressAllocationMode: apiv1.AddressAllocationModeProxyless}}
			require.NoError(t, server.Client.Create(ctx, service))
			var claimsAtFailure atomic.Int32
			environment.TestProcessExecutor.InstallAutoExecution(internal_testutil.AutoExecution{
				Condition: internal_testutil.ProcessSearchCriteria{Command: []string{"template-port-startup-failure"}},
				StartupError: func(_ *internal_testutil.ProcessExecution) error {
					var claimCount int
					if queryErr := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM port_allocations").Scan(&claimCount); queryErr != nil {
						return queryErr
					}
					claimsAtFailure.Store(int32(claimCount))
					if outcome.uncertain {
						return fmt.Errorf("injected Executable startup failure: %w", process.ErrProcessStartUncertain)
					}
					return errors.New("injected Executable startup failure")
				},
			})
			executable := &apiv1.Executable{ObjectMeta: metav1.ObjectMeta{Name: "producer",
				Annotations: map[string]string{commonapi.ServiceProducerAnnotation: `[{"serviceName":"producer","address":"0.0.0.0"}]`}},
				Spec: apiv1.ExecutableSpec{ExecutablePath: "template-port-startup-failure",
					Args:               []string{`{{portForServing "producer"}}`},
					AmbientEnvironment: apiv1.AmbientEnvironment{Behavior: apiv1.EnvironmentBehaviorDoNotInherit}}}
			if outcome.fixed {
				executable.Annotations[commonapi.ServiceProducerAnnotation] = `[{"serviceName":"producer","address":"0.0.0.0","port":26102}]`
				executable.Spec.Args = nil
			}
			if outcome.deleteBeforeStart {
				executable.Spec.Args = append(executable.Spec.Args, `{{portFor "missing"}}`)
			}
			require.NoError(t, server.Client.Create(ctx, executable))
			if !outcome.deleteBeforeStart {
				waitObjectAssumesStateEx(t, ctx, server.Client, executable.NamespacedName(), func(current *apiv1.Executable) (bool, error) {
					return current.Status.State == apiv1.ExecutableStateFailedToStart, nil
				})
				require.Equal(t, int32(1), claimsAtFailure.Load())
				waitPortReservationCount(t, ctx, db, 0)
			} else {
				waitPortReservationCount(t, ctx, db, 1)
			}
			require.NoError(t, server.Client.Delete(ctx, executable))
			ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, executable)
			waitPortReservationCount(t, ctx, db, 0)
		})
	}
}

// Verifies that Container retains fixed host-port claims across template retries and releases
// them on failed runtime creation or deletion before any runtime container is created.
func TestContainerFixedPortReservationsReleasedBeforeCreation(t *testing.T) {
	for _, outcome := range []string{"creation-failure", "deletion-while-templating", "persistent-deletion-while-templating"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			var observed *containerCreationReservationObserver
			server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
				ServiceController|ContainerController, t.Name(), t.TempDir(),
				TestEnvironmentOptions{ConfigurePortAllocator: true,
					DecorateContainerOrchestrator: func(orchestrator containers.ContainerOrchestrator, store *statestore.Store) containers.ContainerOrchestrator {
						observed = &containerCreationReservationObserver{ContainerOrchestrator: orchestrator,
							db:            reservationDatabase(t, &TestEnvironmentInfo{StateStore: store}),
							creationError: errors.New("injected container creation failure")}
						return observed
					}})
			require.NoError(t, startupErr)
			t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
			db := reservationDatabase(t, environment)
			container := &apiv1.Container{ObjectMeta: metav1.ObjectMeta{Name: "producer"},
				Spec: apiv1.ContainerSpec{Image: "producer-image",
					Args:  []string{`{{portFor "missing"}}`},
					Ports: []apiv1.ContainerPort{{ContainerPort: 8080, HostPort: 26102}}}}
			if outcome == "persistent-deletion-while-templating" {
				container.Spec.Mode = apiv1.ContainerModePersistent
				container.Spec.ContainerName = "persistent-producer"
			}
			require.NoError(t, server.Client.Create(ctx, container))
			waitPortReservationCount(t, ctx, db, 1)
			requirePortReservationBinding(t, ctx, db, ports.Binding{
				Protocol: "TCP", IP: netip.MustParseAddr(networking.IPv4LocalhostDefaultAddress), Port: 26102})
			if outcome == "creation-failure" {
				service := &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "missing"},
					Spec: apiv1.ServiceSpec{Address: "127.0.0.1", Port: 26103}}
				require.NoError(t, server.Client.Create(ctx, service))
				waitObjectAssumesStateEx(t, ctx, server.Client, container.NamespacedName(), func(current *apiv1.Container) (bool, error) {
					return current.Status.State == apiv1.ContainerStateFailedToStart, nil
				})
				require.Equal(t, int32(2), observed.claimsAtCreation.Load())
				waitPortReservationCount(t, ctx, db, 1)
				requirePortReservationBinding(t, ctx, db, ports.Binding{
					Protocol: "TCP", IP: netip.MustParseAddr("127.0.0.1"), Port: 26103})
				require.NoError(t, server.Client.Delete(ctx, service))
				ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, service)
			}
			require.NoError(t, server.Client.Delete(ctx, container))
			ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, container)
			waitPortReservationCount(t, ctx, db, 0)
			if outcome == "persistent-deletion-while-templating" {
				require.ErrorIs(t, environment.StateStore.VerifyResourceLeaseHeld(ctx, container, environment.ResourceLeaseOwner),
					statestore.ErrResourceLeaseNotHeld)
			}
		})
	}
}

// startForeignPortReservationOwner starts a live process that can own conflicting state-store claims.
func startForeignPortReservationOwner(t *testing.T) process.ProcessHandle {
	t.Helper()
	delayPath, pathErr := internal_testutil.GetTestToolPath("delay")
	require.NoError(t, pathErr)
	cmd := exec.Command(delayPath, "--delay=3m")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	handle, handleErr := process.ProcessHandleFromCmd(cmd)
	require.NoError(t, handleErr)
	return handle
}

// waitPortReservationOwnedBy waits until binding is claimed by owner.
func waitPortReservationOwnedBy(t *testing.T, ctx context.Context, db *sql.DB, binding ports.Binding, owner process.ProcessHandle) {
	t.Helper()
	ipBytes := binding.IP.AsSlice()
	require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, true, func(ctx context.Context) (bool, error) {
		var count int
		queryErr := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM port_allocations WHERE protocol = ? AND ip = ? AND port = ? AND owner_pid = ?",
			binding.Protocol, ipBytes, binding.Port, owner.Pid).Scan(&count)
		return count == 1, queryErr
	}))
}

// Verifies that Container and Executable startup waits while another DCP instance holds one of its fixed ports, without
// claiming the others meanwhile, and starts with all of them claimed once that port is released.
func TestHeldFixedPortRetriesStartup(t *testing.T) {
	for _, kind := range []string{"container", "executable"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
				ServiceController|ContainerController|ExecutableController, t.Name(), t.TempDir(),
				TestEnvironmentOptions{ConfigurePortAllocator: true})
			require.NoError(t, startupErr)
			t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
			db := reservationDatabase(t, environment)
			foreignOwner := startForeignPortReservationOwner(t)
			loopback := netip.MustParseAddr(networking.IPv4LocalhostDefaultAddress)
			free := ports.Binding{Protocol: "TCP", IP: loopback, Port: 26106}
			held := ports.Binding{Protocol: "TCP", IP: loopback, Port: 26107}
			heldRequest := statestore.PortReservationRequest{Binding: held, OwnerProcess: foreignOwner}
			_, claimErr := environment.StateStore.CreatePortReservation(ctx, heldRequest)
			require.NoError(t, claimErr)
			_, tableErr := db.ExecContext(ctx, "CREATE TABLE partial_claims (port INTEGER NOT NULL)")
			require.NoError(t, tableErr)
			// Reserving both ports in one transaction rolls the recorded row back when the held port is rejected.
			_, triggerErr := db.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER record_partial_claims AFTER INSERT ON port_allocations
				WHEN NEW.port = %d AND EXISTS (SELECT 1 FROM port_allocations WHERE port = %d AND owner_pid = %d)
				BEGIN INSERT INTO partial_claims (port) VALUES (NEW.port); END`, free.Port, held.Port, foreignOwner.Pid))
			require.NoError(t, triggerErr)

			container := &apiv1.Container{ObjectMeta: metav1.ObjectMeta{Name: "held-port"},
				Spec: apiv1.ContainerSpec{Image: "held-port-image", Ports: []apiv1.ContainerPort{
					{ContainerPort: 8080, HostPort: free.Port}, {ContainerPort: 8081, HostPort: held.Port}}}}
			executable := &apiv1.Executable{ObjectMeta: metav1.ObjectMeta{Name: "held-port",
				Annotations: map[string]string{commonapi.ServiceProducerAnnotation: fmt.Sprintf(
					`[{"serviceName":"first","address":"127.0.0.1","port":%d},{"serviceName":"second","address":"127.0.0.1","port":%d}]`,
					free.Port, held.Port)}},
				Spec: apiv1.ExecutableSpec{ExecutablePath: "held-port-producer"}}
			if kind == "container" {
				require.NoError(t, server.Client.Create(ctx, container))
				waitObjectAssumesStateEx(t, ctx, server.Client, container.NamespacedName(), func(current *apiv1.Container) (bool, error) {
					return current.Status.State == apiv1.ContainerStateStarting, nil
				})
			} else {
				for _, name := range []string{"first", "second"} {
					require.NoError(t, server.Client.Create(ctx, &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: name},
						Spec: apiv1.ServiceSpec{AddressAllocationMode: apiv1.AddressAllocationModeProxyless}}))
				}
				require.NoError(t, server.Client.Create(ctx, executable))
				waitObjectAssumesStateEx(t, ctx, server.Client, executable.NamespacedName(), func(current *apiv1.Executable) (bool, error) {
					return current.Status.State == apiv1.ExecutableStateStarting, nil
				})
			}

			require.NoError(t, environment.StateStore.ReleasePort(ctx, heldRequest))
			if kind == "container" {
				ensureContainerRunningEx(t, ctx, server.Client, server.ContainerOrchestrator, container)
				waitPortReservationOwnedBy(t, ctx, db, free, environment.ResourceLeaseOwner)
				waitPortReservationOwnedBy(t, ctx, db, held, environment.ResourceLeaseOwner)
				require.NoError(t, server.Client.Delete(ctx, container))
				ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, container)
			} else {
				waitObjectAssumesStateEx(t, ctx, server.Client, executable.NamespacedName(), func(current *apiv1.Executable) (bool, error) {
					return current.Status.State == apiv1.ExecutableStateRunning, nil
				})
				waitPortReservationOwnedBy(t, ctx, db, free, environment.ResourceLeaseOwner)
				waitPortReservationOwnedBy(t, ctx, db, held, environment.ResourceLeaseOwner)
				require.NoError(t, server.Client.Delete(ctx, executable))
				ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, executable)
			}
			waitPortReservationCount(t, ctx, db, 0)
			var partialClaims int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM partial_claims").Scan(&partialClaims))
			require.Zero(t, partialClaims, "the free port must not be claimed while the other port is held")
		})
	}
}

// Verifies that a persistent Executable whose live process record has a different lifecycle key drops the port claimed
// while evaluating that key, both when it replaces the process and when stopping the process fails.
func TestPersistentExecutableReplacementReleasesEvaluationClaims(t *testing.T) {
	for _, stopFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopFails=%t", stopFails), func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
				ServiceController|ExecutableController, t.Name(), t.TempDir(), TestEnvironmentOptions{ConfigurePortAllocator: true})
			require.NoError(t, startupErr)
			t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
			t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26100-26120")
			db := reservationDatabase(t, environment)
			require.NoError(t, server.Client.Create(ctx, &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "producer"},
				Spec: apiv1.ServiceSpec{AddressAllocationMode: apiv1.AddressAllocationModeProxyless}}))
			executable := &apiv1.Executable{ObjectMeta: metav1.ObjectMeta{Name: "replaced-producer",
				Annotations: map[string]string{commonapi.ServiceProducerAnnotation: `[{"serviceName":"producer","address":"127.0.0.1"}]`}},
				Spec: apiv1.ExecutableSpec{ExecutablePath: "replacement-producer", Mode: apiv1.ExecutableModePersistent,
					Args: []string{`{{portForServing "producer"}}`}}}
			const previousCommand = "previous-producer"
			previous, _, startErr := environment.TestProcessExecutor.StartProcess(ctx, exec.Command(previousCommand),
				nil, process.CreationFlagsNone, nil)
			require.NoError(t, startErr)
			if stopFails {
				previousProcess := internal_testutil.ProcessSearchCriteria{Command: []string{previousCommand}}
				environment.TestProcessExecutor.InstallAutoExecution(internal_testutil.AutoExecution{
					Condition: previousProcess,
					StopError: func(*internal_testutil.ProcessExecution) error { return errors.New("simulated stop failure") },
				})
				t.Cleanup(func() {
					environment.TestProcessExecutor.RemoveAutoExecution(previousProcess)
					_ = environment.TestProcessExecutor.StopProcess(context.WithoutCancel(ctx), previous)
				})
			}
			require.NoError(t, environment.StateStore.UpsertPersistentProcess(ctx, statestore.PersistentProcessRecord{
				ResourceKey: executable.GetLeaseKey(), LifecycleKey: "previous-lifecycle", PID: previous.Pid,
				IdentityTime: previous.IdentityTime, RunID: strconv.Itoa(int(previous.Pid)),
				StdOutFile: "replaced-producer.out", StdErrFile: "replaced-producer.err", LifecycleMetadata: "{}",
			}))
			require.NoError(t, server.Client.Create(ctx, executable))

			expectedState, expectedClaims := apiv1.ExecutableStateRunning, 1
			if stopFails {
				expectedState, expectedClaims = apiv1.ExecutableStateFailedToStart, 0
			}
			current := waitObjectAssumesStateEx(t, ctx, server.Client, executable.NamespacedName(), func(current *apiv1.Executable) (bool, error) {
				return current.Status.State == expectedState && len(current.Status.EffectiveArgs) == 1, nil
			})
			waitPortReservationCount(t, ctx, db, expectedClaims)
			if !stopFails {
				port, parseErr := strconv.ParseInt(current.Status.EffectiveArgs[0], 10, 32)
				require.NoError(t, parseErr)
				waitPortReservationOwnedBy(t, ctx, db, ports.Binding{Protocol: "TCP",
					IP: netip.MustParseAddr(networking.IPv4LocalhostDefaultAddress), Port: int32(port)}, environment.ResourceLeaseOwner)
			}
			require.NoError(t, server.Client.Delete(ctx, executable))
			ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, executable)
			waitPortReservationCount(t, ctx, db, 0)
		})
	}
}

// Verifies that a LogicalService whose fixed port stays reserved by another DCP instance fails after its startup
// attempts are exhausted, and that its Ready condition says so.
func TestLogicalServiceHeldPortFailureNamesOtherInstance(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
		NamespaceController|LogicalServiceController, t.Name(), t.TempDir(), TestEnvironmentOptions{ConfigurePortAllocator: true})
	require.NoError(t, startupErr)
	t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
	held := ports.Binding{Protocol: "TCP", IP: netip.MustParseAddr(networking.IPv4LocalhostDefaultAddress), Port: 26109}
	_, claimErr := environment.StateStore.CreatePortReservation(ctx, statestore.PortReservationRequest{
		Binding: held, OwnerProcess: startForeignPortReservationOwner(t)})
	require.NoError(t, claimErr)
	namespace := createActiveV2NamespaceEx(t, ctx, server.Client, "held-service-port")
	service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "held", Namespace: namespace.Name},
		Spec: apiv2.LogicalServiceSpec{Address: networking.IPv4LocalhostDefaultAddress, Port: held.Port}}
	require.NoError(t, server.Client.Create(ctx, service))
	failed := waitObjectAssumesStateEx(t, ctx, server.Client, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return current.Status.Phase == apiv2.LogicalServicePhaseFailed, nil
	})
	readyCondition := apimeta.FindStatusCondition(failed.Status.Conditions, string(apiv2.ConditionReady))
	require.NotNil(t, readyCondition)
	require.Contains(t, readyCondition.Message, "another DCP instance has reserved the service port")
	require.NoError(t, server.Client.Delete(ctx, service))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, service)
}

// Verifies that a Container with no HostIP claims its fixed host port only on IPv4 loopback, where container
// orchestrators publish it, so another DCP instance's claim of the same port on a different address does not block it.
func TestContainerOmittedHostIPDoesNotConflictWithOtherAddresses(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
		ServiceController|ContainerController, t.Name(), t.TempDir(), TestEnvironmentOptions{ConfigurePortAllocator: true})
	require.NoError(t, startupErr)
	t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
	db := reservationDatabase(t, environment)
	foreignOwner := startForeignPortReservationOwner(t)
	_, claimErr := environment.StateStore.CreatePortReservation(ctx, statestore.PortReservationRequest{
		Binding:      ports.Binding{Protocol: "TCP", IP: netip.MustParseAddr("192.0.2.1"), Port: 26108},
		OwnerProcess: foreignOwner,
	})
	require.NoError(t, claimErr)
	container := &apiv1.Container{ObjectMeta: metav1.ObjectMeta{Name: "loopback-producer"},
		Spec: apiv1.ContainerSpec{Image: "loopback-producer-image", Ports: []apiv1.ContainerPort{{ContainerPort: 8080, HostPort: 26108}}}}
	require.NoError(t, server.Client.Create(ctx, container))
	ensureContainerRunningEx(t, ctx, server.Client, server.ContainerOrchestrator, container)
	waitPortReservationOwnedBy(t, ctx, db, ports.Binding{Protocol: "TCP",
		IP: netip.MustParseAddr(networking.IPv4LocalhostDefaultAddress), Port: 26108}, environment.ResourceLeaseOwner)
	require.NoError(t, server.Client.Delete(ctx, container))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, container)
	waitPortReservationCount(t, ctx, db, 1)
}

// Verifies that V1 Executable and Container controllers release a workload's claims once they stop tracking it:
// when a persistent workload is deleted while waiting or running, and when a container disappears outside DCP.
func TestV1WorkloadClaimsReleasedWhenNoLongerTracked(t *testing.T) {
	for _, scenario := range []string{
		"persistent-executable-deleted-while-templating",
		"persistent-executable-deleted-while-running",
		"persistent-container-deleted-while-running",
		"container-removed-externally",
	} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
				ServiceController|ContainerController|ExecutableController, t.Name(), t.TempDir(),
				TestEnvironmentOptions{ConfigurePortAllocator: true})
			require.NoError(t, startupErr)
			t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
			db := reservationDatabase(t, environment)

			switch scenario {
			case "persistent-executable-deleted-while-templating", "persistent-executable-deleted-while-running":
				require.NoError(t, server.Client.Create(ctx, &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "producer"},
					Spec: apiv1.ServiceSpec{AddressAllocationMode: apiv1.AddressAllocationModeProxyless}}))
				executable := &apiv1.Executable{ObjectMeta: metav1.ObjectMeta{Name: "persistent-producer",
					Annotations: map[string]string{commonapi.ServiceProducerAnnotation: `[{"serviceName":"producer","address":"127.0.0.1","port":26106}]`}},
					Spec: apiv1.ExecutableSpec{ExecutablePath: "persistent-port-producer", Mode: apiv1.ExecutableModePersistent}}
				if scenario == "persistent-executable-deleted-while-templating" {
					executable.Spec.Args = []string{`{{portFor "missing"}}`}
				}
				require.NoError(t, server.Client.Create(ctx, executable))
				if scenario == "persistent-executable-deleted-while-running" {
					waitObjectAssumesStateEx(t, ctx, server.Client, executable.NamespacedName(), func(current *apiv1.Executable) (bool, error) {
						return current.Status.State == apiv1.ExecutableStateRunning, nil
					})
				}
				waitPortReservationCount(t, ctx, db, 1)
				require.NoError(t, server.Client.Delete(ctx, executable))
				ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, executable)
			case "persistent-container-deleted-while-running", "container-removed-externally":
				container := &apiv1.Container{ObjectMeta: metav1.ObjectMeta{Name: "tracked-producer"},
					Spec: apiv1.ContainerSpec{Image: "tracked-producer-image", Ports: []apiv1.ContainerPort{{ContainerPort: 8080, HostPort: 26106}}}}
				if scenario == "persistent-container-deleted-while-running" {
					container.Spec.Mode = apiv1.ContainerModePersistent
					container.Spec.ContainerName = "tracked-producer"
				}
				require.NoError(t, server.Client.Create(ctx, container))
				_, inspected := ensureContainerRunningEx(t, ctx, server.Client, server.ContainerOrchestrator, container)
				waitPortReservationCount(t, ctx, db, 1)
				if scenario == "container-removed-externally" {
					_, removeErr := server.ContainerOrchestrator.RemoveContainers(ctx, containers.RemoveContainersOptions{
						Containers: []string{inspected.Id}, Force: true})
					require.NoError(t, removeErr)
					waitObjectAssumesStateEx(t, ctx, server.Client, container.NamespacedName(), func(current *apiv1.Container) (bool, error) {
						return current.Status.State == apiv1.ContainerStateUnknown, nil
					})
					waitPortReservationCount(t, ctx, db, 0)
				}
				require.NoError(t, server.Client.Delete(ctx, container))
				ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, container)
			}
			waitPortReservationCount(t, ctx, db, 0)
		})
	}
}

// Verifies that a persistent Executable re-evaluating templates while adopting a live process record keeps at most
// one claim per template port across retries, instead of claiming another port on every pass.
func TestPersistentExecutableTemplateRetriesDoNotAccumulateClaims(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
		ServiceController|ExecutableController, t.Name(), t.TempDir(), TestEnvironmentOptions{ConfigurePortAllocator: true})
	require.NoError(t, startupErr)
	t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
	t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26100-26120")
	db := reservationDatabase(t, environment)
	require.NoError(t, server.Client.Create(ctx, &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "producer"},
		Spec: apiv1.ServiceSpec{AddressAllocationMode: apiv1.AddressAllocationModeProxyless}}))
	executable := &apiv1.Executable{ObjectMeta: metav1.ObjectMeta{Name: "retrying-producer",
		Annotations: map[string]string{commonapi.ServiceProducerAnnotation: `[{"serviceName":"producer","address":"127.0.0.1"}]`}},
		Spec: apiv1.ExecutableSpec{ExecutablePath: "retrying-producer", Mode: apiv1.ExecutableModePersistent,
			Args: []string{`{{portForServing "producer"}}`, `{{portFor "missing"}}`}}}
	handle, _, startErr := environment.TestProcessExecutor.StartProcess(ctx, exec.Command(executable.Spec.ExecutablePath),
		nil, process.CreationFlagsNone, nil)
	require.NoError(t, startErr)
	t.Cleanup(func() { _ = environment.TestProcessExecutor.StopProcess(context.WithoutCancel(ctx), handle) })
	require.NoError(t, environment.StateStore.UpsertPersistentProcess(ctx, statestore.PersistentProcessRecord{
		ResourceKey: executable.GetLeaseKey(), LifecycleKey: "previous-lifecycle", PID: handle.Pid,
		IdentityTime: handle.IdentityTime, RunID: strconv.Itoa(int(handle.Pid)),
		StdOutFile: "retrying-producer.out", StdErrFile: "retrying-producer.err", LifecycleMetadata: "{}",
	}))
	_, logTableErr := db.ExecContext(ctx, "CREATE TABLE claim_insertions (port INTEGER NOT NULL)")
	require.NoError(t, logTableErr)
	_, triggerErr := db.ExecContext(ctx, `CREATE TRIGGER record_claim_insertions AFTER INSERT ON port_allocations
		BEGIN INSERT INTO claim_insertions (port) VALUES (NEW.port); END`)
	require.NoError(t, triggerErr)
	require.NoError(t, server.Client.Create(ctx, executable))

	// Each pass claims a template port, so several recorded insertions show that several passes have run.
	require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, true, func(ctx context.Context) (bool, error) {
		var insertions int
		queryErr := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM claim_insertions").Scan(&insertions)
		return insertions >= 3, queryErr
	}))
	var claims int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM port_allocations").Scan(&claims))
	require.LessOrEqual(t, claims, 1, "template retries must not accumulate claims")
	require.NoError(t, server.Client.Delete(ctx, executable))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, executable)
	waitPortReservationCount(t, ctx, db, 0)
}

// Verifies that PhysicalContainer claims every fixed host port it will publish, including each port of a range and
// an omitted HostIP on IPv4 loopback, before waiting on its image, keeps the claims while created but not started,
// and releases them once stopped.
func TestPhysicalContainerFixedHostPortClaimLifecycle(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
		NamespaceController|PhysicalContainerController|PhysicalContainerImageController, t.Name(), t.TempDir(),
		TestEnvironmentOptions{ConfigurePortAllocator: true})
	require.NoError(t, startupErr)
	t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
	db := reservationDatabase(t, environment)
	namespace := createActiveV2NamespaceEx(t, ctx, server.Client, "physical-port-claims")
	start := false
	container := &apiv2.PhysicalContainer{ObjectMeta: metav1.ObjectMeta{Name: "claimed", Namespace: namespace.Name},
		Spec: apiv2.PhysicalContainerSpec{Start: &start, Container: &apiv2.PhysicalContainerConfig{
			ImageRef: "pending-image", ContainerName: "physical-port-claims",
			Ports: []apiv2.ContainerPort{
				{ContainerPort: 8080, HostPort: 26110},
				{ContainerPort: 9100, RangeSize: 3, HostIP: networking.IPv4LocalhostDefaultAddress, HostPort: 26111},
				{ContainerPort: 7000},
			}}}}
	require.NoError(t, server.Client.Create(ctx, container))
	waitObjectAssumesStateEx(t, ctx, server.Client, container.NamespacedName(), func(current *apiv2.PhysicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.PhysicalContainerPhasePending, nil
	})
	waitPortReservationCount(t, ctx, db, 4)
	for _, port := range []int32{26110, 26111, 26112, 26113} {
		waitPortReservationOwnedBy(t, ctx, db, ports.Binding{Protocol: "TCP",
			IP: netip.MustParseAddr(networking.IPv4LocalhostDefaultAddress), Port: port}, environment.ResourceLeaseOwner)
	}

	createReadyV2PhysicalContainerImageEx(t, ctx, server.Client, namespace.Name, "pending-image", "pending-image")
	created := waitObjectAssumesStateEx(t, ctx, server.Client, container.NamespacedName(), func(current *apiv2.PhysicalContainer) (bool, error) {
		return current.Status.ContainerID != "", nil
	})
	require.Equal(t, apiv2.PhysicalContainerPhasePending, created.Status.Phase, "the container is created but not started")
	waitPortReservationCount(t, ctx, db, 4)

	require.NoError(t, retryOnConflictEx[apiv2.PhysicalContainer](ctx, server.Client, container.NamespacedName(), func(ctx context.Context, current *apiv2.PhysicalContainer) error {
		current.Spec.Stop = true
		return server.Client.Update(ctx, current)
	}))
	waitObjectAssumesStateEx(t, ctx, server.Client, container.NamespacedName(), func(current *apiv2.PhysicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.PhysicalContainerPhaseExited, nil
	})
	waitPortReservationCount(t, ctx, db, 0)
	require.NoError(t, server.Client.Delete(ctx, container))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, container)
}

// Verifies that a LogicalContainer's fixed host port is claimed before its runtime container is created and released
// when the LogicalContainer is deleted.
func TestLogicalContainerFixedHostPortClaimedBeforeCreation(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	var observed *containerCreationReservationObserver
	server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
		NamespaceController|LogicalServiceController|LogicalContainerController|PhysicalContainerController|PhysicalContainerImageController,
		t.Name(), t.TempDir(),
		TestEnvironmentOptions{ConfigurePortAllocator: true,
			DecorateContainerOrchestrator: func(orchestrator containers.ContainerOrchestrator, store *statestore.Store) containers.ContainerOrchestrator {
				observed = &containerCreationReservationObserver{ContainerOrchestrator: orchestrator,
					db: reservationDatabase(t, &TestEnvironmentInfo{StateStore: store})}
				return observed
			}})
	require.NoError(t, startupErr)
	t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
	db := reservationDatabase(t, environment)
	namespace := createActiveV2NamespaceEx(t, ctx, server.Client, "logical-port-claims")
	service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "http", Namespace: namespace.Name},
		Spec: apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}}
	require.NoError(t, server.Client.Create(ctx, service))
	container := &apiv2.LogicalContainer{ObjectMeta: metav1.ObjectMeta{Name: "fixed", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerSpec{
			Container: &apiv2.LogicalContainerConfig{Image: &apiv2.PhysicalContainerImageConfig{Image: "logical-port-image"}},
			Ports: []apiv2.LogicalContainerPort{{LogicalServiceBinding: apiv2.LogicalServiceBinding{Name: "http", ServiceRef: service.Name},
				ContainerPort: 8080, HostPort: 26114}}}}
	require.NoError(t, server.Client.Create(ctx, container))
	waitObjectAssumesStateEx(t, ctx, server.Client, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
	})
	require.Equal(t, int32(1), observed.claimsAtCreation.Load())
	waitPortReservationOwnedBy(t, ctx, db, ports.Binding{Protocol: "TCP",
		IP: netip.MustParseAddr(networking.IPv4LocalhostDefaultAddress), Port: 26114}, environment.ResourceLeaseOwner)
	require.NoError(t, server.Client.Delete(ctx, container))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, container)
	waitPortReservationCount(t, ctx, db, 0)
}

// Verifies that a persistent LogicalContainer replacing a runtime container takes over the fixed host port claim another
// live DCP instance recorded for the same container while this instance holds its lease, and releases that instance's
// remaining claims for the container once the replaced runtime container is removed.
func TestPersistentLogicalContainerReplacementTakesOverPortClaims(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
		NamespaceController|LogicalServiceController|LogicalContainerController|PhysicalContainerController|PhysicalContainerImageController,
		t.Name(), t.TempDir(), TestEnvironmentOptions{ConfigurePortAllocator: true})
	require.NoError(t, startupErr)
	t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
	db := reservationDatabase(t, environment)
	namespace := createActiveV2NamespaceEx(t, ctx, server.Client, "replaced-port-claims")
	image := createReadyV2PhysicalContainerImageEx(t, ctx, server.Client, namespace.Name, "image", "replaced-port-claims-image")
	const runtimeName = "replaced-port-claims-runtime"
	existingID, runErr := server.ContainerOrchestrator.RunContainer(ctx, containers.RunContainerOptions{
		CreateContainerOptions: containers.CreateContainerOptions{Name: runtimeName, Image: image.Status.ImageID,
			Labels: map[string]string{"com.microsoft.developer.usvc-dev.build": "test", "com.microsoft.developer.usvc-dev.lifecycle-key": "previous"}},
	})
	require.NoError(t, runErr)

	loopback := netip.MustParseAddr(networking.IPv4LocalhostDefaultAddress)
	fixed := ports.Binding{Protocol: "TCP", IP: loopback, Port: 26120}
	outdated := ports.Binding{Protocol: "TCP", IP: loopback, Port: 26121}
	foreignOwner := startForeignPortReservationOwner(t)
	require.NoError(t, environment.StateStore.CreateOrUpdatePortReservations(ctx, []statestore.PortReservationRequest{
		{Binding: fixed, OwnerProcess: foreignOwner, ResourceKey: "containers/" + runtimeName},
		{Binding: outdated, OwnerProcess: foreignOwner, ResourceKey: "containers/" + runtimeName},
	}))

	service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "http", Namespace: namespace.Name},
		Spec: apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}}
	require.NoError(t, server.Client.Create(ctx, service))
	monitorPID := int64(environment.ResourceLeaseOwner.Pid)
	container := &apiv2.LogicalContainer{ObjectMeta: metav1.ObjectMeta{Name: "persistent", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerSpec{
			Mode: apiv2.LogicalContainerModePersistent, ContainerName: runtimeName, LifecycleKey: "desired",
			MonitorPID: &monitorPID, MonitorTimestamp: metav1.NewMicroTime(environment.ResourceLeaseOwner.IdentityTime),
			Container: &apiv2.LogicalContainerConfig{Image: &apiv2.PhysicalContainerImageConfig{Image: "replaced-port-claims-image"}},
			Ports: []apiv2.LogicalContainerPort{{LogicalServiceBinding: apiv2.LogicalServiceBinding{Name: "http", ServiceRef: service.Name},
				ContainerPort: 8080, HostPort: fixed.Port}}}}
	require.NoError(t, server.Client.Create(ctx, container))
	running := waitObjectAssumesStateEx(t, ctx, server.Client, container.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerPhaseRunning, nil
	})
	require.NotEqual(t, existingID, running.Status.ContainerID, "the existing runtime container is replaced")
	waitPortReservationOwnedBy(t, ctx, db, fixed, environment.ResourceLeaseOwner)
	waitPortReservationCount(t, ctx, db, 1)

	require.NoError(t, server.Client.Delete(ctx, container))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, container)
	waitPortReservationCount(t, ctx, db, 0)
}

// Verifies that Container, Executable, and LogicalProcess controllers publish adopted resources
// without claiming their ports, even when another live DCP owner already claims those bindings.
func TestAdoptedResourcesDoNotClaimPorts(t *testing.T) {
	for _, kind := range []string{"container", "executable", "logical-process"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			controllersToStart := ServiceController | ContainerController | ExecutableController
			if kind == "logical-process" {
				controllersToStart = LogicalProcessController | PhysicalProcessController
			}
			server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
				controllersToStart, t.Name(), t.TempDir(), TestEnvironmentOptions{ConfigurePortAllocator: true})
			require.NoError(t, startupErr)
			t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
			db := reservationDatabase(t, environment)
			foreignOwner := startForeignPortReservationOwner(t)
			claimForeignBinding := func(address string, port int32) {
				_, claimErr := environment.StateStore.CreatePortReservation(ctx, statestore.PortReservationRequest{
					Binding:      ports.Binding{Protocol: "TCP", IP: netip.MustParseAddr(address), Port: port},
					OwnerProcess: foreignOwner,
				})
				require.NoError(t, claimErr)
			}

			switch kind {
			case "container":
				claimForeignBinding(networking.IPv4AllInterfaceAddress, 26102)
				service := &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "adopted-container"},
					Spec: apiv1.ServiceSpec{AddressAllocationMode: apiv1.AddressAllocationModeProxyless}}
				require.NoError(t, server.Client.Create(ctx, service))
				container := &apiv1.Container{ObjectMeta: metav1.ObjectMeta{Name: "adopted-container",
					Annotations: map[string]string{commonapi.ServiceProducerAnnotation: `[{"serviceName":"adopted-container","port":8080}]`}},
					Spec: apiv1.ContainerSpec{ContainerName: "adopted-container", Mode: apiv1.ContainerModeExisting,
						Ports: []apiv1.ContainerPort{{ContainerPort: 8080, HostPort: 26102}}}}
				seedSpec := container.Spec
				seedSpec.Image = "adopted-container-image"
				createOptions := createContainerOptionsFromV1Spec(seedSpec)
				createOptions.Name = container.Spec.ContainerName
				containerID, createErr := server.ContainerOrchestrator.CreateContainer(ctx, createOptions)
				require.NoError(t, createErr)
				_, startErr := server.ContainerOrchestrator.StartContainers(ctx, containers.StartContainersOptions{Containers: []string{containerID}})
				require.NoError(t, startErr)
				require.NoError(t, server.Client.Create(ctx, container))
				ensureContainerRunningEx(t, ctx, server.Client, server.ContainerOrchestrator, container)
				waitObjectAssumesStateEx(t, ctx, server.Client, service.NamespacedName(), func(current *apiv1.Service) (bool, error) {
					return current.Status.State == apiv1.ServiceStateReady, nil
				})
				require.NoError(t, server.Client.Delete(ctx, container))
				ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, container)
			case "executable":
				claimForeignBinding(networking.IPv4LocalhostDefaultAddress, 26103)
				service := &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "adopted-executable"},
					Spec: apiv1.ServiceSpec{AddressAllocationMode: apiv1.AddressAllocationModeProxyless}}
				require.NoError(t, server.Client.Create(ctx, service))
				executable := &apiv1.Executable{ObjectMeta: metav1.ObjectMeta{Name: "adopted-executable",
					Annotations: map[string]string{commonapi.ServiceProducerAnnotation: `[{"serviceName":"adopted-executable","address":"127.0.0.1","port":26103}]`}},
					Spec: apiv1.ExecutableSpec{ExecutablePath: "adopted-executable", Mode: apiv1.ExecutableModePersistent}}
				handle, _, startErr := environment.TestProcessExecutor.StartProcess(ctx, exec.Command(executable.Spec.ExecutablePath),
					nil, process.CreationFlagsNone, nil)
				require.NoError(t, startErr)
				t.Cleanup(func() { _ = environment.TestProcessExecutor.StopProcess(context.WithoutCancel(ctx), handle) })
				lifecycleKey, _, lifecycleKeyErr := executable.GetLifecycleKey()
				require.NoError(t, lifecycleKeyErr)
				require.NoError(t, environment.StateStore.UpsertPersistentProcess(ctx, statestore.PersistentProcessRecord{
					ResourceKey: executable.GetLeaseKey(), LifecycleKey: lifecycleKey, PID: handle.Pid,
					IdentityTime: handle.IdentityTime, RunID: strconv.Itoa(int(handle.Pid)),
					StdOutFile: "adopted-executable.out", StdErrFile: "adopted-executable.err", LifecycleMetadata: "{}",
				}))
				require.NoError(t, server.Client.Create(ctx, executable))
				running := waitObjectAssumesStateEx(t, ctx, server.Client, executable.NamespacedName(), func(current *apiv1.Executable) (bool, error) {
					return current.Status.State == apiv1.ExecutableStateRunning, nil
				})
				require.Equal(t, strconv.Itoa(int(handle.Pid)), running.Status.ExecutionID)
				waitObjectAssumesStateEx(t, ctx, server.Client, service.NamespacedName(), func(current *apiv1.Service) (bool, error) {
					return current.Status.State == apiv1.ServiceStateReady, nil
				})
				require.NoError(t, server.Client.Delete(ctx, executable))
				ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, executable)
			case "logical-process":
				claimForeignBinding(networking.IPv4LocalhostDefaultAddress, 26104)
				namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "adopted-ports"}}
				require.NoError(t, server.Client.Create(ctx, namespace))
				service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "adopted-process", Namespace: namespace.Name},
					Spec: apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}}
				require.NoError(t, server.Client.Create(ctx, service))
				handle, _, startErr := environment.TestProcessExecutor.StartProcess(ctx, exec.Command("adopted-logical-process"),
					nil, process.CreationFlagsNone, nil)
				require.NoError(t, startErr)
				t.Cleanup(func() { _ = environment.TestProcessExecutor.StopProcess(context.WithoutCancel(ctx), handle) })
				pid := int64(handle.Pid)
				resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "adopted-process", Namespace: namespace.Name},
					Spec: apiv2.LogicalProcessSpec{Mode: apiv2.LogicalProcessModeExisting, PID: &pid,
						IdentityTimestamp: metav1.NewMicroTime(handle.IdentityTime),
						Ports: []apiv2.LogicalProcessPort{{LogicalServiceBinding: apiv2.LogicalServiceBinding{
							Name: "http", ServiceRef: service.Name}, Address: networking.IPv4LocalhostDefaultAddress, Port: 26104}}}}
				require.NoError(t, server.Client.Create(ctx, resource))
				waitObjectAssumesStateEx(t, ctx, server.Client, resource.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
					return current.Status.Phase == apiv2.LogicalProcessPhaseRunning, nil
				})
				require.NoError(t, server.Client.Delete(ctx, resource))
				ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, resource)
			}

			var claimCount int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM port_allocations").Scan(&claimCount))
			require.Equal(t, 1, claimCount)
			var ownerPID int64
			require.NoError(t, db.QueryRowContext(ctx, "SELECT owner_pid FROM port_allocations").Scan(&ownerPID))
			require.Equal(t, int64(foreignOwner.Pid), ownerPID)
		})
	}
}

// Verifies that LogicalProcess, after deciding to replace a stale persistent process, takes over the fixed port claim
// another live DCP instance recorded for the same process, and owns it until the replacement stops.
func TestLogicalProcessPersistentReplacementClaimsFixedPort(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
		LogicalProcessController|PhysicalProcessController, t.Name(), t.TempDir(),
		TestEnvironmentOptions{ConfigurePortAllocator: true})
	require.NoError(t, startupErr)
	t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
	db := reservationDatabase(t, environment)
	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "replacement-ports"}}
	require.NoError(t, server.Client.Create(ctx, namespace))
	service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "replacement", Namespace: namespace.Name},
		Spec: apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}}
	require.NoError(t, server.Client.Create(ctx, service))
	previous, _, startErr := environment.TestProcessExecutor.StartProcess(ctx, exec.Command("persistent-port-previous"),
		nil, process.CreationFlagsNone, nil)
	require.NoError(t, startErr)
	t.Cleanup(func() { _ = environment.TestProcessExecutor.StopProcess(context.WithoutCancel(ctx), previous) })
	resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "replacement", Namespace: namespace.Name},
		Spec: apiv2.LogicalProcessSpec{Mode: apiv2.LogicalProcessModePersistent, ProcessName: "replacement-ports",
			Process: &apiv2.LogicalProcessConfig{ExecutablePath: "persistent-port-replacement"},
			Ports: []apiv2.LogicalProcessPort{{LogicalServiceBinding: apiv2.LogicalServiceBinding{
				Name: "http", ServiceRef: service.Name}, Address: networking.IPv4LocalhostDefaultAddress, Port: 26105}}}}
	require.NoError(t, environment.StateStore.UpsertPersistentProcess(ctx, statestore.PersistentProcessRecord{
		ResourceKey: resource.GetLeaseKey(), LifecycleKey: "previous-lifecycle", PID: previous.Pid,
		IdentityTime: previous.IdentityTime, RunID: "previous-run",
	}))
	require.NoError(t, environment.StateStore.CreateOrUpdatePortReservations(ctx, []statestore.PortReservationRequest{{
		Binding: ports.Binding{Protocol: "TCP",
			IP: netip.MustParseAddr(networking.IPv4LocalhostDefaultAddress), Port: 26105},
		OwnerProcess: startForeignPortReservationOwner(t), ResourceKey: resource.GetLeaseKey(),
	}}))
	require.NoError(t, server.Client.Create(ctx, resource))
	running := waitObjectAssumesStateEx(t, ctx, server.Client, resource.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
		return current.Status.Phase == apiv2.LogicalProcessPhaseRunning, nil
	})
	require.NotEqual(t, int64(previous.Pid), *running.Status.PID)
	waitPortReservationCount(t, ctx, db, 1)
	requirePortReservationBinding(t, ctx, db, ports.Binding{Protocol: "TCP",
		IP: netip.MustParseAddr(networking.IPv4LocalhostDefaultAddress), Port: 26105})
	var ownerPID int64
	var resourceKey string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT owner_pid, resource_key FROM port_allocations").Scan(&ownerPID, &resourceKey))
	require.Equal(t, int64(environment.ResourceLeaseOwner.Pid), ownerPID)
	require.Equal(t, resource.GetLeaseKey(), resourceKey)
	require.NoError(t, retryOnConflictEx[apiv2.LogicalProcess](ctx, server.Client, resource.NamespacedName(), func(ctx context.Context, current *apiv2.LogicalProcess) error {
		current.Spec.Stop = true
		return server.Client.Update(ctx, current)
	}))
	waitObjectAssumesStateEx(t, ctx, server.Client, resource.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
		return current.Status.Phase == apiv2.LogicalProcessPhaseExited, nil
	})
	waitPortReservationCount(t, ctx, db, 0)
	require.NoError(t, server.Client.Delete(ctx, resource))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, resource)
}

// Verifies that both Service APIs default unspecified protocols to TCP, stop fixed/dynamic
// listeners, and finish deletion despite a failed SQLite release without retrying it.
func TestServicePortReservationReleaseDoesNotBlockDeletion(t *testing.T) {
	for _, version := range []string{"v1", "v2"} {
		for _, fixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fixed=%t", version, fixed), func(t *testing.T) {
				ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
				defer cancel()
				recorder := &serviceProxyRecorder{}
				server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
					ServiceController|LogicalServiceController, t.Name(), t.TempDir(),
					TestEnvironmentOptions{ConfigurePortAllocator: true,
						CreateServiceProxy: recorder.create, CreateLogicalServiceProxy: recorder.create})
				require.NoError(t, startupErr)
				t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
				t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26100-26120")
				db := reservationDatabase(t, environment)
				var port int32
				if fixed {
					port = 26101
				}
				var service ctrl_client.Object
				if version == "v1" {
					service = &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "release"},
						Spec: apiv1.ServiceSpec{Address: "127.0.0.1", Port: port}}
				} else {
					namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "reservations"}}
					require.NoError(t, server.Client.Create(ctx, namespace))
					service = &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "release", Namespace: namespace.Name},
						Spec: apiv2.LogicalServiceSpec{Address: "127.0.0.1", Port: port}}
				}
				require.NoError(t, server.Client.Create(ctx, service))
				waitPortReservationCount(t, ctx, db, 1)
				require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, true, func(context.Context) (bool, error) {
					proxies := recorder.snapshot()
					return len(proxies) > 0 && proxies[0].State() == proxy.ProxyStateRunning, nil
				}))
				_, triggerErr := db.ExecContext(ctx, `CREATE TRIGGER fail_release BEFORE DELETE ON port_allocations
					BEGIN SELECT RAISE(FAIL, 'injected release failure'); END`)
				require.NoError(t, triggerErr)
				require.NoError(t, server.Client.Delete(ctx, service))
				switch typed := service.(type) {
				case *apiv1.Service:
					ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, typed)
				case *apiv2.LogicalService:
					ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, typed)
				}
				for _, recorded := range recorder.snapshot() {
					require.Equal(t, proxy.ProxyStateFinished, recorded.State())
				}
				waitPortReservationCount(t, ctx, db, 1)
				_, dropErr := db.ExecContext(ctx, "DROP TRIGGER fail_release")
				require.NoError(t, dropErr)
				waitPortReservationCount(t, ctx, db, 1)
			})
		}
	}
}

type endpointReservationFailureClient struct {
	ctrl_client.Client
	failures atomic.Int32
	fail     atomic.Bool
}

func (apiClient *endpointReservationFailureClient) Create(ctx context.Context, object ctrl_client.Object, options ...ctrl_client.CreateOption) error {
	if _, endpoint := object.(*apiv1.Endpoint); endpoint && apiClient.fail.Load() {
		apiClient.failures.Add(1)
		return errors.New("injected Endpoint creation failure")
	}
	return apiClient.Client.Create(ctx, object, options...)
}

// Verifies that workload-owned claims survive Service deletion, are released without looking
// the Service up again, and remain owned while Endpoint publication fails.
func TestEndpointPortReservationOwnedByWorkload(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	var decorated *endpointReservationFailureClient
	server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
		ServiceController|ExecutableController, t.Name(), t.TempDir(),
		TestEnvironmentOptions{ConfigurePortAllocator: true, DecorateAPIClient: func(apiClient ctrl_client.Client) ctrl_client.Client {
			decorated = &endpointReservationFailureClient{Client: apiClient}
			return decorated
		}})
	require.NoError(t, startupErr)
	t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
	t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26100-26120")
	db := reservationDatabase(t, environment)
	service := &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "producer"},
		Spec: apiv1.ServiceSpec{Protocol: commonapi.PortProtocolTCP, AddressAllocationMode: apiv1.AddressAllocationModeProxyless}}
	executable := &apiv1.Executable{ObjectMeta: metav1.ObjectMeta{Name: "producer",
		Annotations: map[string]string{commonapi.ServiceProducerAnnotation: `[{"serviceName":"producer","address":"127.0.0.1","port":26102}]`}},
		Spec: apiv1.ExecutableSpec{ExecutablePath: "port-reservation-producer"}}
	require.NoError(t, server.Client.Create(ctx, executable))
	waitObjectAssumesStateEx(t, ctx, server.Client, executable.NamespacedName(), func(current *apiv1.Executable) (bool, error) {
		return current.Status.State == apiv1.ExecutableStateRunning, nil
	})
	require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, true, func(ctx context.Context) (bool, error) {
		var endpoints apiv1.EndpointList
		listErr := server.Client.List(ctx, &endpoints)
		return len(endpoints.Items) == 1, listErr
	}))
	waitPortReservationCount(t, ctx, db, 0)
	require.NoError(t, server.Client.Create(ctx, service))
	waitObjectAssumesStateEx(t, ctx, server.Client, service.NamespacedName(), func(current *apiv1.Service) (bool, error) {
		return current.Status.State == apiv1.ServiceStateReady, nil
	})
	waitPortReservationCount(t, ctx, db, 1)
	require.NoError(t, server.Client.Delete(ctx, service))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, service)
	waitPortReservationCount(t, ctx, db, 1)
	require.NoError(t, server.Client.Delete(ctx, executable))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, executable)
	waitPortReservationCount(t, ctx, db, 0)

	decorated.fail.Store(true)
	failedService := service.DeepCopy()
	failedService.ObjectMeta = metav1.ObjectMeta{Name: "publication-failure"}
	require.NoError(t, server.Client.Create(ctx, failedService))
	failedExecutable := executable.DeepCopy()
	failedExecutable.ObjectMeta = metav1.ObjectMeta{Name: "publication-failure",
		Annotations: map[string]string{commonapi.ServiceProducerAnnotation: `[{"serviceName":"publication-failure","address":"127.0.0.1","port":26102}]`}}
	require.NoError(t, server.Client.Create(ctx, failedExecutable))
	waitObjectAssumesStateEx(t, ctx, server.Client, failedExecutable.NamespacedName(), func(current *apiv1.Executable) (bool, error) {
		return current.Status.State == apiv1.ExecutableStateRunning && decorated.failures.Load() > 0, nil
	})
	waitPortReservationCount(t, ctx, db, 1)
	decorated.fail.Store(false)
	waitObjectAssumesStateEx(t, ctx, server.Client, failedService.NamespacedName(), func(current *apiv1.Service) (bool, error) {
		return current.Status.State == apiv1.ServiceStateReady, nil
	})
	waitPortReservationCount(t, ctx, db, 1)
	require.NoError(t, server.Client.Delete(ctx, failedExecutable))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, failedExecutable)
	waitPortReservationCount(t, ctx, db, 0)
}

type delayedProducerContainerStop struct {
	containers.ContainerOrchestrator
	started chan struct{}
	resume  <-chan struct{}
}

func (orchestrator *delayedProducerContainerStop) StopContainers(
	ctx context.Context, options containers.StopContainersOptions,
) ([]string, error) {
	select {
	case orchestrator.started <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-orchestrator.resume:
		return orchestrator.ContainerOrchestrator.StopContainers(ctx, options)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Verifies that withdrawing Endpoints during asynchronous workload stopping does not release
// the producer's reservation until the process or container has actually stopped.
func TestProducerPortReservationRetainedUntilStopCompletes(t *testing.T) {
	for _, kind := range []string{"executable", "container"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			stopGate, completeStop := context.WithCancel(ctx)
			defer completeStop()
			started := make(chan struct{}, 1)
			options := TestEnvironmentOptions{ConfigurePortAllocator: true}
			if kind == "container" {
				options.DecorateContainerOrchestrator = func(orchestrator containers.ContainerOrchestrator, _ *statestore.Store) containers.ContainerOrchestrator {
					return &delayedProducerContainerStop{ContainerOrchestrator: orchestrator, started: started, resume: stopGate.Done()}
				}
			}
			server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
				ServiceController|ExecutableController|ContainerController, t.Name(), t.TempDir(), options)
			require.NoError(t, startupErr)
			t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
			t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26100-26120")
			db := reservationDatabase(t, environment)
			service := &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "producer"},
				Spec: apiv1.ServiceSpec{Protocol: commonapi.PortProtocolTCP, AddressAllocationMode: apiv1.AddressAllocationModeProxyless}}
			require.NoError(t, server.Client.Create(ctx, service))
			metadata := metav1.ObjectMeta{Name: "producer", Annotations: map[string]string{
				commonapi.ServiceProducerAnnotation: `[{"serviceName":"producer","address":"127.0.0.1","port":26102}]`}}
			var workload ctrl_client.Object
			if kind == "executable" {
				const executablePath = "port-reservation-delayed-stop"
				environment.TestProcessExecutor.InstallAutoExecution(internal_testutil.AutoExecution{
					Condition: internal_testutil.ProcessSearchCriteria{Command: []string{executablePath}},
					RunCommand: func(execution *internal_testutil.ProcessExecution) int32 {
						select {
						case _, open := <-execution.Signal:
							if !open {
								return 0
							}
						case <-ctx.Done():
							return 0
						}
						select {
						case started <- struct{}{}:
						case <-ctx.Done():
							return 0
						}
						<-stopGate.Done()
						return 0
					},
				})
				metadata.Annotations[commonapi.ServiceProducerAnnotation] = `[{"serviceName":"producer","address":"127.0.0.1"}]`
				executable := &apiv1.Executable{ObjectMeta: metadata,
					Spec: apiv1.ExecutableSpec{ExecutablePath: executablePath, Args: []string{`{{portForServing "producer"}}`}}}
				require.NoError(t, server.Client.Create(ctx, executable))
				waitObjectAssumesStateEx(t, ctx, server.Client, executable.NamespacedName(), func(current *apiv1.Executable) (bool, error) {
					return current.Status.State == apiv1.ExecutableStateRunning, nil
				})
				workload = executable
			} else {
				container := &apiv1.Container{ObjectMeta: metadata, Spec: apiv1.ContainerSpec{
					Image: "producer-image",
					Ports: []apiv1.ContainerPort{{ContainerPort: 26102, HostPort: 26102, HostIP: "127.0.0.1"}},
				}}
				require.NoError(t, server.Client.Create(ctx, container))
				ensureContainerRunningEx(t, ctx, server.Client, server.ContainerOrchestrator, container)
				workload = container
			}
			require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, true, func(ctx context.Context) (bool, error) {
				var endpoints apiv1.EndpointList
				listErr := server.Client.List(ctx, &endpoints)
				return len(endpoints.Items) == 1, listErr
			}))
			waitPortReservationCount(t, ctx, db, 1)
			require.NoError(t, server.Client.Delete(ctx, workload))
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("workload stop operation did not start")
			}
			require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, true, func(ctx context.Context) (bool, error) {
				var endpoints apiv1.EndpointList
				listErr := server.Client.List(ctx, &endpoints)
				return len(endpoints.Items) == 0, listErr
			}))
			require.NoError(t, server.Client.Get(ctx, ctrl_client.ObjectKeyFromObject(workload), workload))
			require.NotNil(t, workload.GetDeletionTimestamp())
			require.NotEmpty(t, workload.GetFinalizers())
			var heldReservations int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM port_allocations").Scan(&heldReservations))
			require.Equal(t, 1, heldReservations, "the stopping workload still owns its port")
			completeStop()
			switch typed := workload.(type) {
			case *apiv1.Executable:
				ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, typed)
			case *apiv1.Container:
				ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, typed)
			}
			waitPortReservationCount(t, ctx, db, 0)
		})
	}
}

// Verifies that LogicalProcess releases dynamically selected ports when
// subsequent argument template evaluation fails, before their API resources are deleted.
func TestLogicalProcessPortReservationsReleasedOnTemplateFailure(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
		LogicalProcessController, t.Name(), t.TempDir(),
		TestEnvironmentOptions{ConfigurePortAllocator: true})
	require.NoError(t, startupErr)
	t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
	t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26100-26101")
	db := reservationDatabase(t, environment)
	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "reservations"}}
	require.NoError(t, server.Client.Create(ctx, namespace))
	service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "producer", Namespace: namespace.Name},
		Spec: apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}}
	require.NoError(t, server.Client.Create(ctx, service))
	resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "producer", Namespace: namespace.Name},
		Spec: apiv2.LogicalProcessSpec{
			Process: &apiv2.LogicalProcessConfig{ExecutablePath: "template-failure", Args: []string{`{{portFor ""}}`}},
			Ports: []apiv2.LogicalProcessPort{{LogicalServiceBinding: apiv2.LogicalServiceBinding{
				Name: "http", ServiceRef: service.Name}, Address: "127.0.0.1"}},
		}}
	require.NoError(t, server.Client.Create(ctx, resource))
	failed := waitObjectAssumesStateEx(t, ctx, server.Client, resource.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
		return current.Status.Phase == apiv2.LogicalProcessPhaseFailed, nil
	})
	requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalProcessReasonFailedToStart)
	waitPortReservationCount(t, ctx, db, 0)
	require.NoError(t, server.Client.Delete(ctx, resource))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, resource)
}

// Verifies that failed V2 port preparation releases earlier dynamic selections before retrying,
// and that deletion releases successful selections after the backing has settled.
func TestLogicalProcessPortReservationPreparationAndDeletion(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
		LogicalProcessController|PhysicalProcessController, t.Name(), t.TempDir(),
		TestEnvironmentOptions{ConfigurePortAllocator: true})
	require.NoError(t, startupErr)
	t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
	t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26100-26101")
	db := reservationDatabase(t, environment)
	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "reservations"}}
	require.NoError(t, server.Client.Create(ctx, namespace))
	service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: namespace.Name},
		Spec: apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}}
	require.NoError(t, server.Client.Create(ctx, service))
	process := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "producer", Namespace: namespace.Name},
		Spec: apiv2.LogicalProcessSpec{Process: &apiv2.LogicalProcessConfig{ExecutablePath: "logical-port-reservation"},
			Ports: []apiv2.LogicalProcessPort{
				{LogicalServiceBinding: apiv2.LogicalServiceBinding{Name: "first", ServiceRef: service.Name}, Address: "127.0.0.1"},
				{LogicalServiceBinding: apiv2.LogicalServiceBinding{Name: "second", ServiceRef: "missing"}, Address: "127.0.0.1"},
			}}}
	require.NoError(t, server.Client.Create(ctx, process))
	waitObjectAssumesStateEx(t, ctx, server.Client, process.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
		return current.Status.Phase == apiv2.LogicalProcessPhasePending && len(current.Status.Conditions) > 0, nil
	})
	waitPortReservationCount(t, ctx, db, 0)
	missing := service.DeepCopy()
	missing.ObjectMeta = metav1.ObjectMeta{Name: "missing", Namespace: namespace.Name}
	require.NoError(t, server.Client.Create(ctx, missing))
	waitObjectAssumesStateEx(t, ctx, server.Client, process.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
		return current.Status.Phase == apiv2.LogicalProcessPhaseRunning, nil
	})
	waitPortReservationCount(t, ctx, db, 2)
	require.NoError(t, server.Client.Delete(ctx, process))
	ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, process)
	waitPortReservationCount(t, ctx, db, 0)
}

// Verifies that terminal LogicalProcess outcomes release selected ports while preserving
// published metadata, including launch failures and completed stops with uncertain cleanup.
func TestLogicalProcessTerminalReleasesPortReservations(t *testing.T) {
	for _, outcome := range []string{"exit", "stop", "launch-failure", "uncertain-launch-failure", "cleanup-unconfirmed"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			completionCtx, complete := context.WithCancel(ctx)
			defer complete()
			server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
				LogicalProcessController|PhysicalProcessController, t.Name(), t.TempDir(),
				TestEnvironmentOptions{ConfigurePortAllocator: true})
			require.NoError(t, startupErr)
			t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
			t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26100-26100")
			db := reservationDatabase(t, environment)
			const executablePath = "logical-port-terminal"
			var claimsAtFailure, stopAttempts atomic.Int32
			autoExecution := internal_testutil.AutoExecution{
				Condition: internal_testutil.ProcessSearchCriteria{Command: []string{executablePath}},
				RunCommand: func(execution *internal_testutil.ProcessExecution) int32 {
					select {
					case _, open := <-execution.Signal:
						if !open {
							return 0
						}
					case <-completionCtx.Done():
					}
					return 0
				},
			}
			failedLaunch := outcome == "launch-failure" || outcome == "uncertain-launch-failure"
			if failedLaunch {
				autoExecution.StartupError = func(*internal_testutil.ProcessExecution) error {
					var count int
					if queryErr := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM port_allocations").Scan(&count); queryErr != nil {
						return queryErr
					}
					claimsAtFailure.Store(int32(count))
					if outcome == "uncertain-launch-failure" {
						return process.ErrProcessStartUncertain
					}
					return errors.New("injected LogicalProcess startup failure")
				}
			}
			if outcome == "cleanup-unconfirmed" {
				autoExecution.StopError = func(*internal_testutil.ProcessExecution) error {
					if stopAttempts.Add(1) == 1 {
						return process.ErrIncompleteProcessTree
					}
					return nil
				}
			}
			environment.TestProcessExecutor.InstallAutoExecution(autoExecution)
			namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "reservations"}}
			require.NoError(t, server.Client.Create(ctx, namespace))
			service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "producer", Namespace: namespace.Name},
				Spec: apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}}
			require.NoError(t, server.Client.Create(ctx, service))
			resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "producer", Namespace: namespace.Name},
				Spec: apiv2.LogicalProcessSpec{
					Process: &apiv2.LogicalProcessConfig{ExecutablePath: executablePath,
						Args:               []string{`{{portForServing "http"}}`},
						AmbientEnvironment: apiv2.AmbientEnvironment{Behavior: apiv2.EnvironmentBehaviorDoNotInherit}},
					Ports: []apiv2.LogicalProcessPort{{LogicalServiceBinding: apiv2.LogicalServiceBinding{
						Name: "http", ServiceRef: service.Name}, Address: "127.0.0.1"}},
				}}
			require.NoError(t, server.Client.Create(ctx, resource))
			phase := apiv2.LogicalProcessPhaseFailed
			if !failedLaunch {
				running := waitObjectAssumesStateEx(t, ctx, server.Client, resource.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
					return current.Status.Phase == apiv2.LogicalProcessPhaseRunning, nil
				})
				waitPortReservationCount(t, ctx, db, 1)
				require.Len(t, running.Status.Ports, 1)
				require.Equal(t, int32(26100), running.Status.Ports[0].Port)
				if outcome == "exit" {
					complete()
				} else {
					require.NoError(t, retryOnConflictEx[apiv2.LogicalProcess](ctx, server.Client, resource.NamespacedName(), func(ctx context.Context, current *apiv2.LogicalProcess) error {
						current.Spec.Stop = true
						return server.Client.Update(ctx, current)
					}))
				}
				phase = apiv2.LogicalProcessPhaseExited
			}
			terminal := waitObjectAssumesStateEx(t, ctx, server.Client, resource.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
				return current.Status.Phase == phase, nil
			})
			if failedLaunch {
				require.Equal(t, int32(1), claimsAtFailure.Load())
			}
			if outcome == "cleanup-unconfirmed" {
				physical := &apiv2.PhysicalProcess{}
				require.NoError(t, server.Client.Get(ctx, ctrl_client.ObjectKey{
					Namespace: resource.Namespace, Name: terminal.Status.PhysicalProcessRef}, physical))
				requireReadyCondition(t, physical.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalProcessReasonDescendantCleanupUnconfirmed)
			}
			waitPortReservationCount(t, ctx, db, 0)
			require.True(t, terminal.DeletionTimestamp.IsZero())
			require.Len(t, terminal.Status.Ports, 1)
			require.Equal(t, apiv2.LogicalPortStatus{Name: "http", ServiceRef: service.Name, Address: "127.0.0.1", Port: 26100},
				terminal.Status.Ports[0])
			require.Equal(t, []string{"26100"}, terminal.Status.EffectiveArgs)
			replacement := &networking.PortReservationSet{}
			t.Cleanup(func() { replacement.Release(context.WithoutCancel(ctx), environment.Log) })
			selected, allocationErr := replacement.GetFreePort(ctx, commonapi.PortProtocolTCP, "127.0.0.1", environment.Log)
			require.NoError(t, allocationErr)
			require.Equal(t, int32(26100), selected)
		})
	}
}

// Verifies that ProjectProcess claims its dynamic and fixed host ports while its run can still start,
// and releases them after stop or deletion while the selected port numbers remain published.
func TestProjectProcessPortReservationLifecycle(t *testing.T) {
	for _, outcome := range []string{"stop", "delete"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
				NamespaceController|ProjectController, t.Name(), t.TempDir(),
				TestEnvironmentOptions{ConfigurePortAllocator: true})
			require.NoError(t, startupErr)
			t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
			t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26100-26100")
			db := reservationDatabase(t, environment)
			namespace := createActiveV2NamespaceEx(t, ctx, server.Client, "project-ports")
			service := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "producer", Namespace: namespace.Name},
				Spec: apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}}
			require.NoError(t, server.Client.Create(ctx, service))
			resource := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
				Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()},
					Process: apiv2.ProjectProcessTemplate{
						LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "project-port-application"},
						Ports: []apiv2.LogicalProcessPort{
							{LogicalServiceBinding: apiv2.LogicalServiceBinding{Name: "dynamic", ServiceRef: service.Name}, Address: "127.0.0.1"},
							{LogicalServiceBinding: apiv2.LogicalServiceBinding{Name: "fixed", ServiceRef: service.Name}, Address: "127.0.0.1", Port: 26107},
						}},
					DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}
			require.NoError(t, server.Client.Create(ctx, resource))
			ready := waitProjectPhase(t, ctx, server.Client, resource, apiv2.ProjectPhaseReady)
			require.Len(t, ready.Status.Ports, 2)
			require.Equal(t, int32(26100), ready.Status.Ports[0].Port)
			waitPortReservationCount(t, ctx, db, 2)

			if outcome == "stop" {
				require.NoError(t, server.Client.Patch(ctx, resource, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
				stopped := waitProjectPhase(t, ctx, server.Client, resource, apiv2.ProjectPhaseStopped)
				waitPortReservationCount(t, ctx, db, 0)
				require.Equal(t, ready.Status.Ports, stopped.Status.Ports)
			}
			require.NoError(t, server.Client.Delete(ctx, resource))
			ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, resource)
			waitPortReservationCount(t, ctx, db, 0)
		})
	}
}
