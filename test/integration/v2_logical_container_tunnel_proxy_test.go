/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	stdproto "google.golang.org/protobuf/proto"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/controllers"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/dcppaths"
	"github.com/microsoft/dcp/internal/dcptun"
	dcptunproto "github.com/microsoft/dcp/internal/dcptun/proto"
	"github.com/microsoft/dcp/internal/networking"
	internal_testutil "github.com/microsoft/dcp/internal/testutil"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/concurrency"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

type logicalTunnelApplication struct {
	client   ctrl_client.Client
	executor *internal_testutil.TestProcessExecutor
	tunnels  *ctrl_testutil.TestTunnelControlClient
	server   *logicalTunnelServerSimulation
}

type logicalTunnelControlEndpoint struct {
	security dcptun.TunnelControlSecurityConfig
	port     int32
}

type logicalTunnelServerSimulation struct {
	t                 *testing.T
	ctx               context.Context
	tunnels           *ctrl_testutil.TestTunnelControlClient
	withholdReadiness bool
	startupError      error
	exitCode          *int32
	stopBlocked       atomic.Bool
	stopAttempted     atomic.Bool
	controlEndpoint   *concurrency.ValuePromise[logicalTunnelControlEndpoint]
}

type logicalTunnelServerDispatcher struct {
	client ctrl_client.Client
	once   sync.Once
	routes sync.Map
}

var logicalTunnelServerDispatchers sync.Map

func (dispatcher *logicalTunnelServerDispatcher) simulation(execution *internal_testutil.ProcessExecution) *logicalTunnelServerSimulation {
	output, isFile := execution.Cmd.Stdout.(*os.File)
	if !isFile {
		return nil
	}
	uid := strings.TrimPrefix(filepath.Base(output.Name()), "logical-tunnel_out_")
	if registered, found := dispatcher.routes.Load(uid); found {
		return registered.(*logicalTunnelServerSimulation)
	}
	var proxies apiv2.LogicalContainerTunnelProxyList
	lookupCtx, lookupCancel := context.WithTimeout(context.Background(), defaultIntegrationTestTimeout)
	defer lookupCancel()
	if listErr := dispatcher.client.List(lookupCtx, &proxies); listErr != nil {
		return nil
	}
	for _, proxy := range proxies.Items {
		if string(proxy.UID) != uid {
			continue
		}
		if registered, found := dispatcher.routes.Load(proxy.Namespace); found {
			dispatcher.routes.Store(uid, registered)
			return registered.(*logicalTunnelServerSimulation)
		}
	}
	return nil
}

func installLogicalTunnelServer(t *testing.T, application *logicalTunnelApplication, namespace string) {
	t.Helper()
	executable, pathErr := dcppaths.GetDcpExePath()
	require.NoError(t, pathErr)
	candidate := &logicalTunnelServerDispatcher{client: application.client}
	registered, _ := logicalTunnelServerDispatchers.LoadOrStore(application.executor, candidate)
	dispatcher := registered.(*logicalTunnelServerDispatcher)
	dispatcher.routes.Store(namespace, application.server)
	dispatcher.once.Do(func() {
		// Install longer prefixes first: criteria equality ignores predicates and treats an existing shorter prefix as equal.
		application.executor.InstallAutoExecution(internal_testutil.AutoExecution{
			Condition: internal_testutil.ProcessSearchCriteria{
				Command: []string{executable, "tunnel-server", networking.IPv4LocalhostDefaultAddress},
				Cond: func(execution *internal_testutil.ProcessExecution) bool {
					simulation := dispatcher.simulation(execution)
					return simulation != nil && simulation.startupError != nil
				},
			},
			StartupError: func(execution *internal_testutil.ProcessExecution) error {
				return dispatcher.simulation(execution).startupError
			},
		})
		runServer := func(execution *internal_testutil.ProcessExecution) int32 {
			simulation := dispatcher.simulation(execution)
			if simulation == nil {
				return 1
			}
			return simulation.run(execution)
		}
		application.executor.InstallAutoExecution(internal_testutil.AutoExecution{
			Condition: internal_testutil.ProcessSearchCriteria{
				Command: []string{executable, "tunnel-server", networking.IPv4LocalhostDefaultAddress},
				LastArg: "--control-security-stdin",
				Cond: func(execution *internal_testutil.ProcessExecution) bool {
					simulation := dispatcher.simulation(execution)
					return simulation != nil && simulation.stopBlocked.Load()
				},
			},
			RunCommand: runServer,
			StopError: func(execution *internal_testutil.ProcessExecution) error {
				dispatcher.simulation(execution).stopAttempted.Store(true)
				return errors.New("simulated tunnel server stop failure")
			},
		})
		application.executor.InstallAutoExecution(internal_testutil.AutoExecution{
			Condition:  internal_testutil.ProcessSearchCriteria{Command: []string{executable, "tunnel-server"}},
			RunCommand: runServer,
		})
	})
}

func (simulation *logicalTunnelServerSimulation) run(execution *internal_testutil.ProcessExecution) int32 {
	if simulation.exitCode != nil {
		return *simulation.exitCode
	}
	var security dcptun.TunnelControlSecurityConfig
	if decodeErr := json.NewDecoder(execution.Cmd.Stdin).Decode(&security); decodeErr != nil {
		simulation.t.Error(decodeErr)
		return 1
	}
	var handler dcptunproto.TunnelControlServer = &dcptunproto.UnimplementedTunnelControlServer{}
	if simulation.controlEndpoint != nil {
		handler = &testDelegatingTunnelControlServer{client: simulation.tunnels}
	}
	controlServer, serverErr := dcptun.NewControlServer(security, handler)
	if serverErr != nil {
		simulation.t.Error(serverErr)
		return 1
	}
	defer controlServer.Stop()
	listener, listenErr := (&net.ListenConfig{}).Listen(simulation.ctx, "tcp",
		networking.AddressAndPort(networking.IPv4LocalhostDefaultAddress, 0))
	if listenErr != nil {
		simulation.t.Error(listenErr)
		return 1
	}
	done := make(chan error, 1)
	go func() { done <- controlServer.Serve(listener) }()
	port := int32(listener.Addr().(*net.TCPAddr).Port)
	if simulation.controlEndpoint != nil {
		simulation.controlEndpoint.Set(logicalTunnelControlEndpoint{security: security, port: port})
	}
	lines := []any{dcptun.TunnelProxyConfig{ServerControlPort: port}}
	if !simulation.withholdReadiness {
		lines = append(lines, dcptun.TunnelProxyReadiness{ControlReady: true})
	}
	for _, line := range lines {
		encoded, encodeErr := json.Marshal(line)
		if encodeErr != nil {
			simulation.t.Error(encodeErr)
			return 1
		}
		if _, writeErr := execution.Cmd.Stdout.Write(osutil.WithNewline(encoded)); writeErr != nil {
			simulation.t.Error(writeErr)
			return 1
		}
	}
	select {
	case _, open := <-execution.Signal:
		if !open {
			simulation.t.Error("tunnel server signal channel closed unexpectedly")
		}
	case <-simulation.ctx.Done():
	}
	controlServer.Stop()
	// Stop can precede Serve when the server is signaled during startup.
	if serveErr := <-done; serveErr != nil && !errors.Is(serveErr, grpc.ErrServerStopped) {
		simulation.t.Error(serveErr)
	}
	return 0
}

func startLogicalTunnelApplication(
	t *testing.T, ctx context.Context, customOptions ...TestEnvironmentOptions,
) (*logicalTunnelApplication, *apiv2.LogicalContainerTunnelProxy) {
	t.Helper()
	application := &logicalTunnelApplication{
		client: client, executor: testProcessExecutor, tunnels: testTunnelControlClient,
	}
	if len(customOptions) > 0 {
		// Isolate authenticated gRPC, a short startup timeout, or cached-reader lag without changing shared controllers.
		server, environment, startupErr := StartTestEnvironmentWithOptions(t, ctx,
			LogicalContainerTunnelProxyController|LogicalServiceController, t.Name()+"-"+string(uuid.NewUUID()), t.TempDir(), customOptions[0])
		require.NoError(t, startupErr)
		application.client, application.executor, application.tunnels = server.Client, environment.TestProcessExecutor, environment.TestTunnelControlClient
	}
	// Simulated servers outlive the test body until cleanup stops them, so their context ends only after that.
	serverCtx, cancelServers := context.WithTimeout(context.WithoutCancel(ctx), defaultIntegrationTestTimeout)
	application.server = &logicalTunnelServerSimulation{t: t, ctx: serverCtx, tunnels: application.tunnels}
	namespace := createActiveV2NamespaceEx(t, ctx, application.client, "tunnel-"+string(uuid.NewUUID()))
	installLogicalTunnelServer(t, application, namespace.Name)
	network := &apiv2.LogicalContainerNetwork{ObjectMeta: metav1.ObjectMeta{Name: "network", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerNetworkSpec{Network: &apiv2.LogicalContainerNetworkConfig{}}}
	require.NoError(t, application.client.Create(ctx, network))
	host := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "host", Namespace: namespace.Name}}
	require.NoError(t, application.client.Create(ctx, host))
	allocated := waitObjectAssumesStateEx(t, ctx, application.client, host.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
		return len(current.Status.EffectiveAddresses) > 0, nil
	})
	address, found, selectionErr := networking.SelectServiceAddress(allocated.Status.EffectiveAddresses,
		networking.IpVersionPreferenceNone, networking.GetIpVersionPreference())
	require.NoError(t, selectionErr)
	require.True(t, found)
	application.tunnels.EnableTunnel(&dcptunproto.TunnelSpec{ServerAddress: stdproto.String(address.Address), ServerPort: stdproto.Int32(address.Port),
		ClientProxyPort: stdproto.Int32(address.Port)})
	containerService := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "client", Namespace: namespace.Name},
		Spec: apiv2.LogicalServiceSpec{AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}}
	require.NoError(t, application.client.Create(ctx, containerService))
	proxy := &apiv2.LogicalContainerTunnelProxy{ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: namespace.Name},
		Spec: apiv2.LogicalContainerTunnelProxySpec{NetworkRef: "network", BaseImage: "example.com/tunnel-base:" + namespace.Name,
			Aliases: []string{"host-tunnel"}, Tunnels: []apiv2.LogicalContainerTunnel{{
				Name: namespace.Name, ServerServiceRef: "host", ClientServiceRef: "client",
			}}}}
	t.Cleanup(func() {
		defer cancelServers()
		application.server.stopBlocked.Store(false)
		dispatcherValue, _ := logicalTunnelServerDispatchers.Load(application.executor)
		dispatcher := dispatcherValue.(*logicalTunnelServerDispatcher)
		// Stop this test's servers while their route still delivers the stop signal, so none runs after the test ends.
		executable, pathErr := dcppaths.GetDcpExePath()
		require.NoError(t, pathErr)
		running := application.executor.FindAll([]string{executable, "tunnel-server"}, "", func(execution *internal_testutil.ProcessExecution) bool {
			return execution.Running() && dispatcher.simulation(execution) == application.server
		})
		for _, execution := range running {
			stopErr := application.executor.StopProcess(serverCtx, process.NewHandle(execution.PID, execution.StartedAt))
			require.True(t, stopErr == nil || process.IsProcessGoneErr(stopErr), "%v", stopErr)
		}
		dispatcher.routes.Delete(namespace.Name)
		dispatcher.routes.Delete(string(proxy.UID))
	})
	return application, proxy
}

func createRunningLogicalTunnelProxy(
	t *testing.T, ctx context.Context, application *logicalTunnelApplication, proxy *apiv2.LogicalContainerTunnelProxy,
) *apiv2.LogicalContainerTunnelProxy {
	t.Helper()
	require.NoError(t, application.client.Create(ctx, proxy))
	return waitObjectAssumesStateEx(t, ctx, application.client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseRunning &&
			len(current.Status.TunnelStatuses) == 1 && current.Status.TunnelStatuses[0].State == apiv2.LogicalContainerTunnelStateReady, nil
	})
}

func logicalTunnelEndpointName(proxy *apiv2.LogicalContainerTunnelProxy) types.NamespacedName {
	return types.NamespacedName{Namespace: proxy.Namespace, Name: "logical-" + string(proxy.UID) + "-" + proxy.Spec.Tunnels[0].Name}
}

func tunnelProxyReadyReason(proxy *apiv2.LogicalContainerTunnelProxy) apiv2.ConditionReason {
	condition := apimeta.FindStatusCondition(proxy.Status.Conditions, string(apiv2.ConditionReady))
	if condition == nil {
		return ""
	}
	return apiv2.ConditionReason(condition.Reason)
}

func logicalTunnelServerExecutions(
	t *testing.T, application *logicalTunnelApplication, proxy *apiv2.LogicalContainerTunnelProxy,
) []*internal_testutil.ProcessExecution {
	t.Helper()
	executable, pathErr := dcppaths.GetDcpExePath()
	require.NoError(t, pathErr)
	var executions []*internal_testutil.ProcessExecution
	require.NoError(t, wait.PollUntilContextCancel(application.server.ctx, waitPollInterval, true, func(context.Context) (bool, error) {
		executions = application.executor.FindAll([]string{executable, "tunnel-server"}, "", func(execution *internal_testutil.ProcessExecution) bool {
			output, isFile := execution.Cmd.Stdout.(*os.File)
			return isFile && filepath.Base(output.Name()) == "logical-tunnel_out_"+string(proxy.UID)
		})
		return len(executions) > 0, nil
	}))
	return executions
}

func waitLogicalTunnelServerStopped(t *testing.T, ctx context.Context, application *logicalTunnelApplication, pid *int64) {
	t.Helper()
	require.NotNil(t, pid)
	serverPID, pidErr := process.Int64_ToPidT(*pid)
	require.NoError(t, pidErr)
	require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, true, func(context.Context) (bool, error) {
		_, findErr := application.executor.FindProcessHandle(serverPID)
		return errors.Is(findErr, process.ErrorProcessNotFound), nil
	}), "the host tunnel server must be stopped")
}

// Verifies that LogicalContainerTunnelProxy owns its physical resources, removes its built image archive, protects credentials,
// and publishes service endpoints.
// Tunnel removal and re-addition preserve the proxy pair, and deletion removes the server, children, and output.
func TestV2LogicalContainerTunnelProxyLifecycle(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	application, proxy := startLogicalTunnelApplication(t, ctx)
	running := createRunningLogicalTunnelProxy(t, ctx, application, proxy)
	require.NotEmpty(t, running.Status.ContainerID)
	require.NotNil(t, running.Status.PID)
	container, image := &apiv2.PhysicalContainer{}, &apiv2.PhysicalContainerImage{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: proxy.Namespace, Name: running.Status.PhysicalContainerRef}, container))
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: proxy.Namespace, Name: "logical-" + string(proxy.UID)}, image))
	for _, child := range []ctrl_client.Object{container, image} {
		require.True(t, metav1.IsControlledBy(child, proxy))
		require.Contains(t, child.GetFinalizers(), controllers.LogicalPhysicalHoldFinalizer)
	}
	require.Equal(t, []string{proxy.Spec.BaseImage}, image.Spec.Image.Build.BaseImages)
	buildArchive := image.Spec.Image.Build.ContextArchive.Source
	require.Equal(t, testSessionFolder, filepath.Dir(buildArchive))
	require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(context.Context) (bool, error) {
		_, statErr := os.Stat(buildArchive)
		return errors.Is(statErr, os.ErrNotExist), nil
	}), "the build archive should be removed once the image is built")
	require.Equal(t, proxy.Spec.Aliases, container.Spec.Container.Networks[0].Aliases)
	serverPID, pidErr := process.Int64_ToPidT(*running.Status.PID)
	require.NoError(t, pidErr)
	hostServer, serverFound := testProcessExecutor.FindByPid(serverPID)
	require.True(t, serverFound)
	require.Contains(t, hostServer.Cmd.Args, "--control-security-stdin")
	require.NotContains(t, hostServer.Cmd.Args, "--control-security-file")
	serverOutput := []string{hostServer.Cmd.Stdout.(*os.File).Name(), hostServer.Cmd.Stderr.(*os.File).Name()}
	for _, path := range serverOutput {
		require.Equal(t, testSessionFolder, filepath.Dir(path))
	}
	require.Len(t, container.Spec.Container.CreateFiles, 1)
	require.Len(t, container.Spec.Container.CreateFiles[0].Entries, 1)
	clientSecurityPath := container.Spec.Container.CreateFiles[0].Entries[0].Source
	clientSecurityJSON, clientReadErr := os.ReadFile(clientSecurityPath)
	require.NoError(t, clientReadErr)
	var clientSecurity dcptun.TunnelControlSecurityConfig
	require.NoError(t, json.Unmarshal(clientSecurityJSON, &clientSecurity))
	require.NoError(t, clientSecurity.ValidateServer())
	require.Empty(t, clientSecurity.PeerCACertBase64)
	require.Empty(t, clientSecurity.OutgoingToken)
	require.NotContains(t, strings.Join(container.Spec.Container.Command, " "), clientSecurity.ServerKeyBase64)
	require.NotContains(t, strings.Join(hostServer.Cmd.Args, " "), clientSecurity.ServerKeyBase64)
	endpointName := logicalTunnelEndpointName(proxy)
	endpoint := waitObjectAssumesStateEx(t, ctx, client, endpointName, func(current *apiv2.ServiceEndpoint) (bool, error) {
		return len(current.Spec.Addresses) > 0, nil
	})
	require.True(t, metav1.IsControlledBy(endpoint, proxy))
	require.Equal(t, running.Status.TunnelStatuses[0].ClientProxyAddresses, endpoint.Spec.Addresses)
	clientService := waitObjectAssumesStateEx(t, ctx, client, types.NamespacedName{Namespace: proxy.Namespace, Name: "client"}, func(current *apiv2.LogicalService) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Status.Phase == apiv2.LogicalServicePhaseRunning && ready != nil && ready.Status == metav1.ConditionTrue, nil
	})
	require.Equal(t, endpoint.Spec.Addresses, clientService.Status.EffectiveAddresses)
	require.NoError(t, retryOnConflictEx(ctx, client, proxy.NamespacedName(), func(updateCtx context.Context, current *apiv2.LogicalContainerTunnelProxy) error {
		current.Spec.Tunnels = nil
		return client.Update(updateCtx, current)
	}))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, endpoint)
	removed := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return len(current.Status.TunnelStatuses) == 0 && current.Status.TunnelConfigurationVersion > running.Status.TunnelConfigurationVersion, nil
	})
	require.NoError(t, retryOnConflictEx(ctx, client, proxy.NamespacedName(), func(updateCtx context.Context, current *apiv2.LogicalContainerTunnelProxy) error {
		current.Spec.Tunnels = slices.Clone(proxy.Spec.Tunnels)
		return client.Update(updateCtx, current)
	}))
	readded := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return len(current.Status.TunnelStatuses) == 1 && current.Status.TunnelStatuses[0].State == apiv2.LogicalContainerTunnelStateReady &&
			current.Status.TunnelConfigurationVersion > removed.Status.TunnelConfigurationVersion, nil
	})
	require.Equal(t, running.Status.ContainerID, readded.Status.ContainerID)
	require.Equal(t, running.Status.PID, readded.Status.PID)
	require.NoError(t, client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, container)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, image)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, endpoint)
	waitLogicalTunnelServerStopped(t, ctx, application, running.Status.PID)
	for _, path := range serverOutput {
		require.NoFileExists(t, path)
	}
	require.NoFileExists(t, clientSecurityPath)
	require.NoDirExists(t, filepath.Dir(clientSecurityPath))
	require.NoError(t, client.Get(ctx, clientService.NamespacedName(), &apiv2.LogicalService{}))
}

// Verifies that LogicalContainerTunnelProxy does not rewrite the status of a running proxy when a reconciliation finds
// nothing changed, so watchers do not receive a stream of modification events.
func TestV2LogicalContainerTunnelProxyStatusSettlesWhenRunning(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	application, proxy := startLogicalTunnelApplication(t, ctx)
	createRunningLogicalTunnelProxy(t, ctx, application, proxy)
	waitObjectAssumesStateEx(t, ctx, client, logicalTunnelEndpointName(proxy), func(current *apiv2.ServiceEndpoint) (bool, error) {
		return len(current.Spec.Addresses) > 0, nil
	})
	watchClient, watchClientErr := ctrl_client.NewWithWatch(clientConfig, ctrl_client.Options{Scheme: client.Scheme()})
	require.NoError(t, watchClientErr)
	// The API server does not filter watches by namespace, so events are matched by proxy UID.
	watcher, watchErr := watchClient.Watch(ctx, &apiv2.LogicalContainerTunnelProxyList{})
	require.NoError(t, watchErr)
	defer watcher.Stop()
	for observed := false; !observed; {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for the watch to report the tunnel proxy: %v", ctx.Err())
		case event, isOpen := <-watcher.ResultChan():
			require.True(t, isOpen, "the tunnel proxy watch closed before reporting the proxy")
			require.NotEqual(t, watch.Error, event.Type, "the tunnel proxy watch failed: %v", event.Object)
			current, isProxy := event.Object.(*apiv2.LogicalContainerTunnelProxy)
			observed = isProxy && current.UID == proxy.UID && event.Type == watch.Added
		}
	}
	// Updating a referenced service reconciles the running proxy without changing anything it reports.
	hostName := types.NamespacedName{Namespace: proxy.Namespace, Name: proxy.Spec.Tunnels[0].ServerServiceRef}
	require.NoError(t, retryOnConflictEx(ctx, client, hostName, func(updateCtx context.Context, current *apiv2.LogicalService) error {
		if current.Annotations == nil {
			current.Annotations = map[string]string{}
		}
		current.Annotations["tests.dcp.microsoft.com/reconcile"] = "true"
		return client.Update(updateCtx, current)
	}))
	quietPeriod := time.NewTimer(2 * time.Second)
	defer quietPeriod.Stop()
	for settled := false; !settled; {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out observing the running tunnel proxy: %v", ctx.Err())
		case <-quietPeriod.C:
			settled = true
		case event, isOpen := <-watcher.ResultChan():
			require.True(t, isOpen, "the tunnel proxy watch closed while observing the running proxy")
			require.NotEqual(t, watch.Error, event.Type, "the tunnel proxy watch failed: %v", event.Object)
			current, isProxy := event.Object.(*apiv2.LogicalContainerTunnelProxy)
			require.False(t, isProxy && current.UID == proxy.UID && event.Type == watch.Modified,
				"a running tunnel proxy must not rewrite an unchanged status")
		}
	}
	require.NoError(t, client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
}

// Verifies that LogicalContainerTunnelProxy prepares and deletes tunnels over authenticated gRPC and rejects a wrong-role token.
func TestV2LogicalContainerTunnelProxyAuthenticatesWithRealControlServer(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	// This environment routes the controller through a real authenticated gRPC client instead of the shared fake.
	application, proxy := startLogicalTunnelApplication(t, ctx, TestEnvironmentOptions{
		ConfigureLogicalTunnelProxy: func(config *controllers.LogicalContainerTunnelProxyReconcilerConfig) {
			config.MakeTunnelControlClient = dcptunproto.NewTunnelControlClient
		},
	})
	controlEndpoint := concurrency.NewValuePromise[logicalTunnelControlEndpoint]()
	application.server.controlEndpoint = controlEndpoint
	createRunningLogicalTunnelProxy(t, ctx, application, proxy)
	require.True(t, application.tunnels.HasPreparedTunnel(proxy.Spec.Tunnels[0].Name))
	endpoint := controlEndpoint.Get()
	wrongHopSecurity := dcptun.TunnelControlSecurityConfig{
		// Trust the leaf certificate so the request reaches bearer-token verification.
		PeerCACertBase64: endpoint.security.ServerCertBase64, OutgoingToken: endpoint.security.OutgoingToken,
	}
	wrongDialOptions, wrongOptionsErr := wrongHopSecurity.ClientDialOptions()
	require.NoError(t, wrongOptionsErr)
	wrongConnection, wrongConnectionErr := grpc.NewClient(
		networking.AddressAndPort(networking.IPv4LocalhostDefaultAddress, endpoint.port), wrongDialOptions...)
	require.NoError(t, wrongConnectionErr)
	defer func() { _ = wrongConnection.Close() }()
	_, wrongAuthErr := dcptunproto.NewTunnelControlClient(wrongConnection).DeleteTunnel(ctx, &dcptunproto.TunnelRef{TunnelId: stdproto.Uint32(1)})
	require.Equal(t, codes.Unauthenticated, status.Code(wrongAuthErr))
	require.NoError(t, retryOnConflictEx(ctx, application.client, proxy.NamespacedName(), func(updateCtx context.Context, current *apiv2.LogicalContainerTunnelProxy) error {
		current.Spec.Tunnels = nil
		return application.client.Update(updateCtx, current)
	}))
	waitObjectAssumesStateEx(t, ctx, application.client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return len(current.Status.TunnelStatuses) == 0 && !application.tunnels.HasPreparedTunnel(proxy.Spec.Tunnels[0].Name), nil
	})
}

// Verifies that LogicalContainerTunnelProxy reports preparation failure for a tunnel without failing the proxy pair or publishing an endpoint.
func TestV2LogicalContainerTunnelProxyFailsTunnelAfterPreparationAttempts(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	application, proxy := startLogicalTunnelApplication(t, ctx)
	resetFailure := testTunnelControlClient.FailPrepareTunnel(proxy.Spec.Tunnels[0].Name, errors.New("simulated tunnel preparation failure"))
	defer resetFailure()
	require.NoError(t, client.Create(ctx, proxy))
	failed := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return len(current.Status.TunnelStatuses) == 1 && current.Status.TunnelStatuses[0].State == apiv2.LogicalContainerTunnelStateFailed, nil
	})
	require.Equal(t, apiv2.LogicalContainerTunnelProxyPhaseRunning, failed.Status.Phase)
	require.Contains(t, failed.Status.TunnelStatuses[0].ErrorMessage, "simulated tunnel preparation failure")
	endpointErr := client.Get(ctx, logicalTunnelEndpointName(proxy), &apiv2.ServiceEndpoint{})
	require.True(t, apierrors.IsNotFound(endpointErr), "a failed tunnel must not publish its endpoint: %v", endpointErr)
	require.NoError(t, application.client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
}

// Verifies that LogicalContainerTunnelProxy withdraws an unavailable service's endpoint and suspends forwarding.
// Recreating the service resumes the same listener and republishes its endpoint, and a failed retargeting
// update keeps the tunnel NotReady without an endpoint until the update succeeds.
func TestV2LogicalContainerTunnelProxySuspendsAndResumesUnavailableTunnel(t *testing.T) {
	t.Parallel()
	for _, updateFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("update-fails-%t", updateFails), func(t *testing.T) {
			t.Parallel()
			suspendAndResumeUnavailableLogicalTunnel(t, updateFails)
		})
	}
}

func suspendAndResumeUnavailableLogicalTunnel(t *testing.T, updateFails bool) {
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	application, proxy := startLogicalTunnelApplication(t, ctx)
	running := createRunningLogicalTunnelProxy(t, ctx, application, proxy)
	published := running.Status.TunnelStatuses[0]
	endpointName := logicalTunnelEndpointName(proxy)
	endpoint := waitObjectAssumesStateEx(t, ctx, client, endpointName,
		func(current *apiv2.ServiceEndpoint) (bool, error) { return len(current.Spec.Addresses) > 0, nil })
	host := &apiv2.LogicalService{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: proxy.Namespace, Name: "host"}, host))
	require.NoError(t, client.Delete(ctx, host))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, host)
	suspended := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		accepting, found := testTunnelControlClient.TunnelAccepting(published.TunnelID)
		return found && !accepting && len(current.Status.TunnelStatuses) == 1 &&
			current.Status.TunnelStatuses[0].State == apiv2.LogicalContainerTunnelStateNotReady, nil
	})
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, endpoint)
	require.Equal(t, published.TunnelID, suspended.Status.TunnelStatuses[0].TunnelID)
	require.Equal(t, published.ClientProxyAddresses, suspended.Status.TunnelStatuses[0].ClientProxyAddresses)
	require.Contains(t, suspended.Status.TunnelStatuses[0].ErrorMessage, "Tunnel services are unavailable")
	port, portErr := networking.GetFreePort(ctx, commonapi.PortProtocolTCP, networking.IPv4LocalhostDefaultAddress, testLog)
	require.NoError(t, portErr)
	replacement := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: host.Name, Namespace: host.Namespace},
		Spec: apiv2.LogicalServiceSpec{Port: port}}
	if updateFails {
		resetUpdate := testTunnelControlClient.FailUpdateTunnel(proxy.Spec.Tunnels[0].Name, nil)
		defer resetUpdate()
		require.NoError(t, client.Create(ctx, replacement))
		failedUpdate := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
			return len(current.Status.TunnelStatuses) == 1 &&
				current.Status.TunnelStatuses[0].State == apiv2.LogicalContainerTunnelStateNotReady &&
				strings.Contains(current.Status.TunnelStatuses[0].ErrorMessage, "Failed to update the tunnel server endpoint"), nil
		})
		require.Equal(t, published.TunnelID, failedUpdate.Status.TunnelStatuses[0].TunnelID)
		withdrawn := &apiv2.ServiceEndpoint{}
		require.True(t, apierrors.IsNotFound(client.Get(ctx, endpointName, withdrawn)))
		resetUpdate()
	} else {
		require.NoError(t, client.Create(ctx, replacement))
	}
	resumed := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return len(current.Status.TunnelStatuses) == 1 && current.Status.TunnelStatuses[0].State == apiv2.LogicalContainerTunnelStateReady, nil
	})
	require.Equal(t, published.TunnelID, resumed.Status.TunnelStatuses[0].TunnelID)
	require.Equal(t, published.ClientProxyAddresses, resumed.Status.TunnelStatuses[0].ClientProxyAddresses)
	require.Empty(t, resumed.Status.TunnelStatuses[0].ErrorMessage)
	accepting, found := testTunnelControlClient.TunnelAccepting(published.TunnelID)
	require.True(t, found)
	require.True(t, accepting)
	allocated := &apiv2.LogicalService{}
	require.NoError(t, client.Get(ctx, replacement.NamespacedName(), allocated))
	address, addressFound, selectionErr := networking.SelectServiceAddress(allocated.Status.EffectiveAddresses,
		networking.IpVersionPreferenceNone, networking.GetIpVersionPreference())
	require.NoError(t, selectionErr)
	require.True(t, addressFound)
	retargeted := testTunnelControlClient.GetTunnelSpec(dcptunproto.TunnelRequestFingerprint{
		ServerAddress: address.Address, ServerPort: port, ClientProxyPort: published.ClientProxyAddresses[0].Port,
	})
	require.Equal(t, published.TunnelID, retargeted.GetTunnelRef().GetTunnelId())
	republished := waitObjectAssumesStateEx(t, ctx, client, endpointName,
		func(current *apiv2.ServiceEndpoint) (bool, error) { return len(current.Spec.Addresses) > 0, nil })
	require.Equal(t, endpoint.Spec.Addresses, republished.Spec.Addresses)
	require.NoError(t, client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
}

// Verifies that LogicalContainerTunnelProxy reports non-Proxyless clients and non-TCP services without preparing tunnels or publishing endpoints.
func TestV2LogicalContainerTunnelProxyReportsMisconfiguredServices(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		reason string
	}{
		{name: "client-not-proxyless", reason: "tunnel client service must be Proxyless"},
		{name: "udp-server", reason: "tunnel services must use TCP"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			_, proxy := startLogicalTunnelApplication(t, ctx)
			misconfigured := &apiv2.LogicalService{ObjectMeta: metav1.ObjectMeta{Name: "misconfigured", Namespace: proxy.Namespace}}
			if scenario.name == "udp-server" {
				misconfigured.Spec.Protocol = commonapi.PortProtocolUDP
				proxy.Spec.Tunnels[0].ServerServiceRef = misconfigured.Name
			} else {
				proxy.Spec.Tunnels[0].ClientServiceRef = misconfigured.Name
			}
			require.NoError(t, client.Create(ctx, misconfigured))
			require.NoError(t, client.Create(ctx, proxy))
			notReady := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
				return len(current.Status.TunnelStatuses) == 1 && current.Status.TunnelStatuses[0].State == apiv2.LogicalContainerTunnelStateNotReady &&
					strings.Contains(current.Status.TunnelStatuses[0].ErrorMessage, scenario.reason), nil
			})
			require.Equal(t, apiv2.LogicalContainerTunnelProxyPhaseRunning, notReady.Status.Phase)
			require.Zero(t, notReady.Status.TunnelStatuses[0].TunnelID)
			require.False(t, testTunnelControlClient.HasPreparedTunnel(proxy.Spec.Tunnels[0].Name))
			endpointErr := client.Get(ctx, logicalTunnelEndpointName(proxy), &apiv2.ServiceEndpoint{})
			require.True(t, apierrors.IsNotFound(endpointErr), "a NotReady tunnel must not publish its endpoint: %v", endpointErr)
			require.NoError(t, client.Delete(ctx, proxy))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
		})
	}
}

// Verifies that LogicalContainerTunnelProxy withdraws endpoints and stops running, paused, or unknown clients after its host server exits.
func TestV2LogicalContainerTunnelProxyServerExit(t *testing.T) {
	for _, scenario := range []string{"running", "paused", "unknown"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			application, proxy := startLogicalTunnelApplication(t, ctx)
			running := createRunningLogicalTunnelProxy(t, ctx, application, proxy)
			endpoint := waitObjectAssumesStateEx(t, ctx, client, logicalTunnelEndpointName(proxy),
				func(current *apiv2.ServiceEndpoint) (bool, error) { return len(current.Spec.Addresses) > 0, nil })
			if scenario != "running" {
				clientState, expectedReason := containers.ContainerStatusPaused, apiv2.LogicalContainerTunnelProxyReasonPaused
				if scenario == "unknown" {
					clientState, expectedReason = containers.ContainerStatus("test-unrecognized"), apiv2.LogicalContainerTunnelProxyReasonLookupFailed
				}
				require.NoError(t, containerOrchestrator.SimulateContainerStatus(ctx, running.Status.ContainerID, clientState))
				waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
					return tunnelProxyReadyReason(current) == expectedReason, nil
				})
			}
			pid, pidErr := process.Int64_ToPidT(*running.Status.PID)
			require.NoError(t, pidErr)
			testProcessExecutor.SimulateProcessExit(t, pid, 1)
			waitObjectAssumesStateEx(t, ctx, client, types.NamespacedName{Namespace: proxy.Namespace, Name: running.Status.PhysicalContainerRef},
				func(current *apiv2.PhysicalContainer) (bool, error) { return current.Spec.Stop, nil })
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, endpoint)
			if scenario != "running" {
				waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
					condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
					return tunnelProxyReadyReason(current) == apiv2.LogicalContainerTunnelProxyReasonStopping && condition != nil &&
						strings.Contains(condition.Message, "Host server process exited with code 1"), nil
				})
				// The simulated runtime only auto-stops running containers.
				require.NoError(t, containerOrchestrator.SimulateContainerExit(ctx, running.Status.ContainerID, 0))
			}
			waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
				condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
				return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseExited && condition != nil &&
					condition.Reason == string(apiv2.LogicalContainerTunnelProxyReasonCompleted) &&
					strings.Contains(condition.Message, "Host server process exited with code 1") &&
					len(current.Status.TunnelStatuses) == 1 && current.Status.TunnelStatuses[0].State == apiv2.LogicalContainerTunnelStateFailed, nil
			})
			require.NoError(t, client.Delete(ctx, proxy))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
		})
	}
}

// Verifies that LogicalContainerTunnelProxy reports FailedToStart when control readiness times out and removes the stopped server's output.
func TestV2LogicalContainerTunnelProxyServerStartupTimeout(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	// This environment needs a short control startup timeout.
	application, proxy := startLogicalTunnelApplication(t, ctx, TestEnvironmentOptions{
		ConfigureLogicalTunnelProxy: func(config *controllers.LogicalContainerTunnelProxyReconcilerConfig) {
			config.ControlStartupTimeout = time.Second
		},
	})
	application.server.withholdReadiness = true
	require.NoError(t, application.client.Create(ctx, proxy))
	failed := waitObjectAssumesStateEx(t, ctx, application.client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseFailed &&
			tunnelProxyReadyReason(current) == apiv2.LogicalContainerTunnelProxyReasonFailedToStart, nil
	})
	require.Contains(t, apimeta.FindStatusCondition(failed.Status.Conditions, string(apiv2.ConditionReady)).Message,
		"The host tunnel server did not become ready")
	executions := logicalTunnelServerExecutions(t, application, proxy)
	require.Len(t, executions, 1)
	serverPID := int64(executions[0].PID)
	waitLogicalTunnelServerStopped(t, ctx, application, &serverPID)
	for _, output := range []any{executions[0].Cmd.Stdout, executions[0].Cmd.Stderr} {
		path := output.(*os.File).Name()
		require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, true, func(context.Context) (bool, error) {
			_, statErr := os.Stat(path)
			return errors.Is(statErr, os.ErrNotExist), nil
		}))
	}
}

// Verifies that LogicalContainerTunnelProxy reports FailedToStart without an exit-code suffix when its starting host server exits with an unknown code.
func TestV2LogicalContainerTunnelProxyServerStartupExitWithUnknownCode(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	application, proxy := startLogicalTunnelApplication(t, ctx)
	application.server.withholdReadiness = true
	require.NoError(t, client.Create(ctx, proxy))
	waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return condition != nil && condition.Message == "Waiting for the host tunnel server to report control readiness.", nil
	})
	executions := logicalTunnelServerExecutions(t, application, proxy)
	require.Len(t, executions, 1)
	testProcessExecutor.SimulateProcessExit(t, executions[0].PID, process.UnknownExitCode)
	failed := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseFailed &&
			tunnelProxyReadyReason(current) == apiv2.LogicalContainerTunnelProxyReasonFailedToStart, nil
	})
	message := apimeta.FindStatusCondition(failed.Status.Conditions, string(apiv2.ConditionReady)).Message
	require.True(t, strings.HasPrefix(message, "Host server process exited. "), "unexpected failure message %q", message)
	require.NotContains(t, message, "code -1")
	require.NoError(t, client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
}

// Verifies that LogicalContainerTunnelProxy deletion cancels startup, stops the server, and removes output without reporting FailedToStart.
func TestV2LogicalContainerTunnelProxyDeletionCancelsServerStartup(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	application, proxy := startLogicalTunnelApplication(t, ctx)
	application.server.withholdReadiness = true
	const hold = "tests.dcp.microsoft.com/observe"
	proxy.Finalizers = []string{hold}
	require.NoError(t, client.Create(ctx, proxy))
	removeDependencyHoldOnCleanup(t, ctx, &apiv2.LogicalContainerTunnelProxy{ObjectMeta: metav1.ObjectMeta{Name: proxy.Name, Namespace: proxy.Namespace}}, hold)
	waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhasePending && condition != nil &&
			condition.Message == "Waiting for the host tunnel server to report control readiness.", nil
	})
	executions := logicalTunnelServerExecutions(t, application, proxy)
	require.Len(t, executions, 1)
	serverPID := int64(executions[0].PID)
	serverOutput := []string{executions[0].Cmd.Stdout.(*os.File).Name(), executions[0].Cmd.Stderr.(*os.File).Name()}
	require.NoError(t, client.Delete(ctx, proxy))
	released := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		require.NotEqual(t, apiv2.LogicalContainerTunnelProxyReasonFailedToStart, tunnelProxyReadyReason(current))
		return slices.Equal(current.Finalizers, []string{hold}), nil
	})
	require.NotEqual(t, apiv2.LogicalContainerTunnelProxyPhaseFailed, released.Status.Phase)
	waitLogicalTunnelServerStopped(t, ctx, application, &serverPID)
	for _, path := range serverOutput {
		require.NoFileExists(t, path)
	}
	require.NoError(t, retryOnConflictEx(ctx, client, proxy.NamespacedName(), func(updateCtx context.Context, current *apiv2.LogicalContainerTunnelProxy) error {
		current.Finalizers = slices.DeleteFunc(current.Finalizers, func(value string) bool { return value == hold })
		return client.Update(updateCtx, current)
	}))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
}

// Verifies that LogicalContainerTunnelProxy keeps deletion pending after a host-server stop failure, clears tunnel listeners, and finishes when stopping succeeds.
func TestV2LogicalContainerTunnelProxyRetriesServerStop(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	application, proxy := startLogicalTunnelApplication(t, ctx)
	application.server.stopBlocked.Store(true)
	defer application.server.stopBlocked.Store(false)
	running := createRunningLogicalTunnelProxy(t, ctx, application, proxy)
	require.NotEmpty(t, running.Status.TunnelStatuses[0].ClientProxyAddresses)
	require.NoError(t, client.Delete(ctx, proxy))
	failed := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return application.server.stopAttempted.Load() && len(current.Status.TunnelStatuses) == 1 &&
			current.Status.TunnelStatuses[0].State == apiv2.LogicalContainerTunnelStateFailed, nil
	})
	require.False(t, failed.DeletionTimestamp.IsZero())
	require.NotEmpty(t, failed.Finalizers)
	require.Zero(t, failed.Status.TunnelStatuses[0].TunnelID)
	require.Empty(t, failed.Status.TunnelStatuses[0].ClientProxyAddresses)
	application.server.stopBlocked.Store(false)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
	waitLogicalTunnelServerStopped(t, ctx, application, running.Status.PID)
}

// Verifies that LogicalContainerTunnelProxy deletion orders container cleanup before image cleanup and preserves running, unknown, completed, stopping, and failed-start outcomes.
func TestV2LogicalContainerTunnelProxyDeletionLifecycle(t *testing.T) {
	for _, scenario := range []string{"running", "unknown", "completed", "stopping", "failed-to-start"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			application, proxy := startLogicalTunnelApplication(t, ctx)
			if scenario == "stopping" {
				application.server.stopBlocked.Store(true)
				defer application.server.stopBlocked.Store(false)
			}
			if scenario == "failed-to-start" {
				application.server.startupError = errors.New("simulated tunnel server launch failure")
			}
			require.NoError(t, client.Create(ctx, proxy))
			initialPhase, initialReason := apiv2.LogicalContainerTunnelProxyPhaseRunning, apiv2.LogicalContainerTunnelProxyReasonRunning
			if scenario == "failed-to-start" {
				initialPhase, initialReason = apiv2.LogicalContainerTunnelProxyPhaseFailed, apiv2.LogicalContainerTunnelProxyReasonFailedToStart
			}
			initial := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
				return current.Status.Phase == initialPhase && tunnelProxyReadyReason(current) == initialReason, nil
			})
			if scenario == "completed" {
				pid, pidErr := process.Int64_ToPidT(*initial.Status.PID)
				require.NoError(t, pidErr)
				testProcessExecutor.SimulateProcessExit(t, pid, 1)
				initialPhase, initialReason = apiv2.LogicalContainerTunnelProxyPhaseExited, apiv2.LogicalContainerTunnelProxyReasonCompleted
				initial = waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
					return current.Status.Phase == initialPhase && tunnelProxyReadyReason(current) == initialReason, nil
				})
			}
			if scenario == "unknown" {
				require.NoError(t, containerOrchestrator.SimulateContainerStatus(ctx, initial.Status.ContainerID, containers.ContainerStatus("test-unrecognized")))
				waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
					return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseUnknown &&
						tunnelProxyReadyReason(current) == apiv2.LogicalContainerTunnelProxyReasonLookupFailed, nil
				})
			}
			if scenario == "stopping" {
				require.NoError(t, containerOrchestrator.SimulateContainerExit(ctx, initial.Status.ContainerID, 3))
				initialPhase, initialReason = apiv2.LogicalContainerTunnelProxyPhaseExited, apiv2.LogicalContainerTunnelProxyReasonCompleted
				initial = waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
					condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
					return tunnelProxyReadyReason(current) == apiv2.LogicalContainerTunnelProxyReasonStopping && condition != nil &&
						condition.Message == "Client container exited with code 3.", nil
				})
			}
			physicalName := types.NamespacedName{Namespace: proxy.Namespace, Name: "logical-" + string(proxy.UID)}
			container := &apiv2.PhysicalContainer{}
			require.NoError(t, client.Get(ctx, physicalName, container))
			runtimeName := container.Spec.Container.ContainerName
			releaseRemoval := containerOrchestrator.BlockRemoveContainer(runtimeName)
			defer releaseRemoval()
			const hold = "tests.dcp.microsoft.com/observe"
			require.NoError(t, retryOnConflictEx(ctx, client, physicalName, func(updateCtx context.Context, current *apiv2.PhysicalContainerImage) error {
				current.Finalizers = append(current.Finalizers, hold)
				return client.Update(updateCtx, current)
			}))
			removeDependencyHoldOnCleanup(t, ctx, &apiv2.PhysicalContainerImage{ObjectMeta: metav1.ObjectMeta{Name: physicalName.Name, Namespace: physicalName.Namespace}}, hold)
			require.NoError(t, client.Delete(ctx, proxy))
			waitObjectAssumesStateEx(t, ctx, client, physicalName, func(current *apiv2.PhysicalContainer) (bool, error) {
				return !current.DeletionTimestamp.IsZero() && containerOrchestrator.RemoveContainerCallCount(runtimeName) > 0, nil
			})
			application.server.stopBlocked.Store(false)
			if initial.Status.PID != nil {
				waitLogicalTunnelServerStopped(t, ctx, application, initial.Status.PID)
			}
			image := &apiv2.PhysicalContainerImage{}
			require.NoError(t, client.Get(ctx, physicalName, image))
			require.True(t, image.DeletionTimestamp.IsZero())
			releaseRemoval()
			if scenario == "running" || scenario == "unknown" {
				initialPhase, initialReason = apiv2.LogicalContainerTunnelProxyPhaseExited, apiv2.LogicalContainerTunnelProxyReasonStopped
			}
			preserved := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
				return current.Status.Phase == initialPhase && tunnelProxyReadyReason(current) == initialReason, nil
			})
			if scenario == "completed" || scenario == "stopping" || scenario == "failed-to-start" {
				require.Equal(t, apimeta.FindStatusCondition(initial.Status.Conditions, string(apiv2.ConditionReady)).Message,
					apimeta.FindStatusCondition(preserved.Status.Conditions, string(apiv2.ConditionReady)).Message)
			}
			waitObjectAssumesStateEx(t, ctx, client, physicalName, func(current *apiv2.PhysicalContainerImage) (bool, error) {
				return !current.DeletionTimestamp.IsZero(), nil
			})
			require.NoError(t, retryOnConflictEx(ctx, client, physicalName, func(updateCtx context.Context, current *apiv2.PhysicalContainerImage) error {
				current.Finalizers = slices.DeleteFunc(current.Finalizers, func(value string) bool { return value == hold })
				return client.Update(updateCtx, current)
			}))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
		})
	}
}

// Verifies that LogicalContainerTunnelProxy namespace cleanup removes the proxy and its owned physical resources without deadlocking logical holds.
func TestV2LogicalContainerTunnelProxyNamespaceCleanup(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	application, proxy := startLogicalTunnelApplication(t, ctx)
	createRunningLogicalTunnelProxy(t, ctx, application, proxy)
	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: proxy.Namespace}}
	require.NoError(t, client.Delete(ctx, namespace))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
}

// Verifies that LogicalContainerTunnelProxy acquires its image while waiting for a missing network and can be deleted without creating a runtime container.
func TestV2LogicalContainerTunnelProxyPendingDeletion(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	_, proxy := startLogicalTunnelApplication(t, ctx)
	proxy.Spec.NetworkRef = "missing"
	require.NoError(t, client.Create(ctx, proxy))
	waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhasePending && current.Status.PhysicalImageRef != "", nil
	})
	require.NoError(t, client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
	var children apiv2.PhysicalContainerList
	require.NoError(t, client.List(ctx, &children, ctrl_client.InNamespace(proxy.Namespace)))
	require.Empty(t, children.Items)
}

// Verifies that LogicalContainerTunnelProxy reports client-container exit as Completed, withdraws endpoints, and stops its host server.
func TestV2LogicalContainerTunnelProxyContainerExit(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	application, proxy := startLogicalTunnelApplication(t, ctx)
	running := createRunningLogicalTunnelProxy(t, ctx, application, proxy)
	endpoint := waitObjectAssumesStateEx(t, ctx, client, logicalTunnelEndpointName(proxy),
		func(current *apiv2.ServiceEndpoint) (bool, error) { return len(current.Spec.Addresses) > 0, nil })
	require.NoError(t, containerOrchestrator.SimulateContainerExit(ctx, running.Status.ContainerID, 1))
	waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseExited && condition != nil &&
			condition.Reason == string(apiv2.LogicalContainerTunnelProxyReasonCompleted) &&
			strings.Contains(condition.Message, "Client container exited with code 1"), nil
	})
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, endpoint)
	waitLogicalTunnelServerStopped(t, ctx, application, running.Status.PID)
	require.NoError(t, client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
}

// Verifies that LogicalContainerTunnelProxy reports a paused client as not ready without withdrawing endpoints and restores readiness on resume.
func TestV2LogicalContainerTunnelProxyPausedContainer(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	application, proxy := startLogicalTunnelApplication(t, ctx)
	running := createRunningLogicalTunnelProxy(t, ctx, application, proxy)
	endpointName := logicalTunnelEndpointName(proxy)
	waitObjectAssumesStateEx(t, ctx, client, endpointName, func(current *apiv2.ServiceEndpoint) (bool, error) {
		return len(current.Spec.Addresses) > 0, nil
	})
	require.NoError(t, containerOrchestrator.SimulateContainerStatus(ctx, running.Status.ContainerID, containers.ContainerStatusPaused))
	paused := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseRunning &&
			tunnelProxyReadyReason(current) == apiv2.LogicalContainerTunnelProxyReasonPaused, nil
	})
	requireReadyCondition(t, paused.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalContainerTunnelProxyReasonPaused)
	require.NoError(t, client.Get(ctx, endpointName, &apiv2.ServiceEndpoint{}))
	require.NoError(t, containerOrchestrator.SimulateContainerStatus(ctx, running.Status.ContainerID, containers.ContainerStatusRunning))
	resumed := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseRunning &&
			tunnelProxyReadyReason(current) == apiv2.LogicalContainerTunnelProxyReasonRunning, nil
	})
	requireReadyCondition(t, resumed.Status.Conditions, metav1.ConditionTrue, apiv2.LogicalContainerTunnelProxyReasonRunning)
	require.Equal(t, running.Status.ContainerID, resumed.Status.ContainerID)
	require.NoError(t, client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
}

// Verifies that LogicalContainerTunnelProxy reports launch errors and exits before readiness as FailedToStart and remains deletable.
func TestV2LogicalContainerTunnelProxyServerLaunchFailure(t *testing.T) {
	for _, scenario := range []string{"launch-error", "exit-before-ready"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			application, proxy := startLogicalTunnelApplication(t, ctx)
			message := "simulated tunnel server launch failure"
			if scenario == "launch-error" {
				application.server.startupError = errors.New(message)
			} else {
				exitCode := int32(3)
				application.server.exitCode = &exitCode
				message = "Host server process exited with code 3."
			}
			require.NoError(t, client.Create(ctx, proxy))
			waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
				condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
				return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseFailed && condition != nil &&
					condition.Reason == string(apiv2.LogicalContainerTunnelProxyReasonFailedToStart) &&
					strings.Contains(condition.Message, message), nil
			})
			require.NoError(t, client.Delete(ctx, proxy))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
		})
	}
}

// Verifies that LogicalContainerTunnelProxy keeps an active build's archive after failure and removes it once image work settles, before proxy deletion.
func TestV2LogicalContainerTunnelProxyRemovesArchiveAfterImageSettles(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	application, proxy := startLogicalTunnelApplication(t, ctx)
	plan, planErr := dcptun.PrepareClientProxyImageBuild(ctx, testSessionFolder, proxy.Spec.BaseImage)
	require.NoError(t, planErr)
	defer func() { _ = os.Remove(plan.BuildContextArchive.Source) }()
	releaseBuild := containerOrchestrator.BlockBuildImage(plan.Image)
	defer releaseBuild()
	runtimeName := proxy.Namespace + "-collision"
	_, runtimeErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: runtimeName})
	require.NoError(t, runtimeErr)
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), defaultIntegrationTestTimeout)
		defer cleanupCancel()
		_, _ = containerOrchestrator.RemoveNetworks(cleanupCtx, containers.RemoveNetworksOptions{Networks: []string{runtimeName}})
	}()
	network := &apiv2.LogicalContainerNetwork{ObjectMeta: metav1.ObjectMeta{Name: "failed-network", Namespace: proxy.Namespace},
		Spec: apiv2.LogicalContainerNetworkSpec{NetworkName: runtimeName, Network: &apiv2.LogicalContainerNetworkConfig{}}}
	require.NoError(t, client.Create(ctx, network))
	waitObjectAssumesStateEx(t, ctx, client, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseFailed, nil
	})
	proxy.Spec.NetworkRef = network.Name
	require.NoError(t, client.Create(ctx, proxy))
	waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return containerOrchestrator.BuildImageCallCount(plan.Image) > 0 &&
			current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseFailed &&
			tunnelProxyReadyReason(current) == apiv2.LogicalContainerTunnelProxyReasonFailedToStart, nil
	})
	imageName := types.NamespacedName{Namespace: proxy.Namespace, Name: "logical-" + string(proxy.UID)}
	image := &apiv2.PhysicalContainerImage{}
	require.NoError(t, client.Get(ctx, imageName, image))
	require.False(t, image.Status.LogsComplete)
	archive := image.Spec.Image.Build.ContextArchive.Source
	require.FileExists(t, archive)
	releaseBuild()
	require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, true, func(context.Context) (bool, error) {
		_, statErr := os.Stat(archive)
		return errors.Is(statErr, os.ErrNotExist), nil
	}))
	settled := &apiv2.PhysicalContainerImage{}
	require.NoError(t, client.Get(ctx, imageName, settled))
	require.True(t, settled.Status.LogsComplete)
	failed := &apiv2.LogicalContainerTunnelProxy{}
	require.NoError(t, application.client.Get(ctx, proxy.NamespacedName(), failed))
	require.True(t, failed.DeletionTimestamp.IsZero())
	require.Equal(t, apiv2.LogicalContainerTunnelProxyPhaseFailed, failed.Status.Phase)
	require.NoError(t, client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
}

// Verifies that LogicalContainerTunnelProxy reports a failed network as FailedToStart without declaring its physical container.
func TestV2LogicalContainerTunnelProxyNetworkFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	_, proxy := startLogicalTunnelApplication(t, ctx)
	runtimeName := proxy.Namespace + "-collision"
	_, runtimeErr := containerOrchestrator.CreateNetwork(ctx, containers.CreateNetworkOptions{Name: runtimeName})
	require.NoError(t, runtimeErr)
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), defaultIntegrationTestTimeout)
		defer cleanupCancel()
		_, _ = containerOrchestrator.RemoveNetworks(cleanupCtx, containers.RemoveNetworksOptions{Networks: []string{runtimeName}})
	}()
	network := &apiv2.LogicalContainerNetwork{ObjectMeta: metav1.ObjectMeta{Name: "failed-network", Namespace: proxy.Namespace},
		Spec: apiv2.LogicalContainerNetworkSpec{NetworkName: runtimeName, Network: &apiv2.LogicalContainerNetworkConfig{}}}
	require.NoError(t, client.Create(ctx, network))
	waitObjectAssumesStateEx(t, ctx, client, network.NamespacedName(), func(current *apiv2.LogicalContainerNetwork) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerNetworkPhaseFailed, nil
	})
	proxy.Spec.NetworkRef = network.Name
	require.NoError(t, client.Create(ctx, proxy))
	failed := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseFailed &&
			tunnelProxyReadyReason(current) == apiv2.LogicalContainerTunnelProxyReasonFailedToStart, nil
	})
	require.Empty(t, failed.Status.PhysicalContainerRef)
	require.NoError(t, client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
}

// Verifies that LogicalContainerTunnelProxy reports an unknown runtime state and recovers readiness with the same container and host server.
func TestV2LogicalContainerTunnelProxyRecoversUnknownContainer(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	application, proxy := startLogicalTunnelApplication(t, ctx)
	running := createRunningLogicalTunnelProxy(t, ctx, application, proxy)
	require.NoError(t, containerOrchestrator.SimulateContainerStatus(ctx, running.Status.ContainerID, containers.ContainerStatus("test-unrecognized")))
	waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseUnknown &&
			tunnelProxyReadyReason(current) == apiv2.LogicalContainerTunnelProxyReasonLookupFailed, nil
	})
	require.NoError(t, containerOrchestrator.SimulateContainerStatus(ctx, running.Status.ContainerID, containers.ContainerStatusRunning))
	recovered := waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseRunning &&
			tunnelProxyReadyReason(current) == apiv2.LogicalContainerTunnelProxyReasonRunning, nil
	})
	require.Equal(t, running.Status.ContainerID, recovered.Status.ContainerID)
	require.Equal(t, running.Status.PID, recovered.Status.PID)
	waitObjectAssumesStateEx(t, ctx, client, logicalTunnelEndpointName(proxy), func(current *apiv2.ServiceEndpoint) (bool, error) {
		return len(current.Spec.Addresses) > 0, nil
	})
	require.NoError(t, client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
}

// Verifies that LogicalContainerTunnelProxy waits for a missing namespace without declaring physical resources and remains deletable.
func TestV2LogicalContainerTunnelProxyNamespaceAdmission(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	proxy := &apiv2.LogicalContainerTunnelProxy{ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: "missing-tunnel-" + string(uuid.NewUUID())},
		Spec: apiv2.LogicalContainerTunnelProxySpec{NetworkRef: "network"}}
	require.NoError(t, client.Create(ctx, proxy))
	waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhasePending && condition != nil &&
			condition.Reason == string(apiv2.LogicalContainerTunnelProxyReasonStarting) &&
			strings.Contains(condition.Message, "does not exist"), nil
	})
	for _, list := range []ctrl_client.ObjectList{&apiv2.PhysicalContainerList{}, &apiv2.PhysicalContainerImageList{}} {
		require.NoError(t, client.List(ctx, list, ctrl_client.InNamespace(proxy.Namespace)))
		objects, extractErr := apimeta.ExtractList(list)
		require.NoError(t, extractErr)
		require.Empty(t, objects)
	}
	require.NoError(t, client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
}

type tunnelChildVisibilityClient struct {
	ctrl_client.Client
	hidden      atomic.Bool
	createdOnce atomic.Bool
	created     chan *apiv2.PhysicalContainer
	hiddenChild chan struct{}
}

func (boundary *tunnelChildVisibilityClient) Create(ctx context.Context, object ctrl_client.Object, options ...ctrl_client.CreateOption) error {
	createErr := boundary.Client.Create(ctx, object, options...)
	container, isContainer := object.(*apiv2.PhysicalContainer)
	owner := metav1.GetControllerOf(object)
	if createErr == nil && isContainer && owner != nil && owner.Kind == "LogicalContainerTunnelProxy" &&
		boundary.createdOnce.CompareAndSwap(false, true) {
		boundary.created <- container.DeepCopy()
	}
	return createErr
}

func (boundary *tunnelChildVisibilityClient) List(ctx context.Context, objects ctrl_client.ObjectList, options ...ctrl_client.ListOption) error {
	listErr := boundary.Client.List(ctx, objects, options...)
	if listErr != nil || !boundary.hidden.Load() {
		return listErr
	}
	listOptions := (&ctrl_client.ListOptions{}).ApplyOptions(options)
	children, isContainerList := objects.(*apiv2.PhysicalContainerList)
	if isContainerList && listOptions.FieldSelector != nil && len(children.Items) > 0 {
		children.Items = nil
		select {
		case boundary.hiddenChild <- struct{}{}:
		default:
		}
	}
	return nil
}

// Verifies that LogicalContainerTunnelProxy recovers from delayed cached visibility of its created container without replacing or duplicating physical resources.
func TestV2LogicalContainerTunnelProxyRecoversPhysicalVisibility(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	var boundary *tunnelChildVisibilityClient
	// This environment decorates the cached reader to hide a just-created child and exercise controller cache lag.
	application, proxy := startLogicalTunnelApplication(t, ctx, TestEnvironmentOptions{
		DecorateAPIClient: func(apiClient ctrl_client.Client) ctrl_client.Client {
			boundary = &tunnelChildVisibilityClient{Client: apiClient,
				created: make(chan *apiv2.PhysicalContainer, 1), hiddenChild: make(chan struct{}, 1)}
			boundary.hidden.Store(true)
			return boundary
		},
	})
	defer boundary.hidden.Store(false)
	require.NoError(t, application.client.Create(ctx, proxy))
	var committed *apiv2.PhysicalContainer
	select {
	case observed, open := <-boundary.created:
		require.True(t, open)
		require.NotNil(t, observed)
		committed = observed
	case <-ctx.Done():
		t.Fatal("physical child was not created")
	}
	select {
	case <-boundary.hiddenChild:
	case <-ctx.Done():
		t.Fatal("physical child visibility was not delayed")
	}
	boundary.hidden.Store(false)
	waitObjectAssumesStateEx(t, ctx, application.client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseRunning &&
			len(current.Status.TunnelStatuses) == 1 && current.Status.TunnelStatuses[0].State == apiv2.LogicalContainerTunnelStateReady, nil
	})
	recovered := &apiv2.PhysicalContainer{}
	require.NoError(t, application.client.Get(ctx, committed.NamespacedName(), recovered))
	require.Equal(t, committed.UID, recovered.UID)
	require.True(t, metav1.IsControlledBy(recovered, proxy))
	for _, list := range []ctrl_client.ObjectList{&apiv2.PhysicalContainerImageList{}, &apiv2.PhysicalContainerList{}} {
		require.NoError(t, application.client.List(ctx, list, ctrl_client.InNamespace(proxy.Namespace)))
		physicalResources, extractErr := apimeta.ExtractList(list)
		require.NoError(t, extractErr)
		require.Len(t, physicalResources, 1)
	}
	require.NoError(t, application.client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, application.client, proxy)
	ctrl_testutil.WaitObjectDeleted(t, ctx, application.client, committed)
}

// Verifies that LogicalContainerTunnelProxy waits for a terminating network without declaring a container and starts after network replacement.
func TestV2LogicalContainerTunnelProxyWaitsForTerminatingNetwork(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	_, proxy := startLogicalTunnelApplication(t, ctx)
	name := types.NamespacedName{Namespace: proxy.Namespace, Name: "network"}
	const hold = "tests.dcp.microsoft.com/observe"
	require.NoError(t, retryOnConflictEx(ctx, client, name, func(updateCtx context.Context, current *apiv2.LogicalContainerNetwork) error {
		current.Finalizers = append(current.Finalizers, hold)
		return client.Update(updateCtx, current)
	}))
	removeDependencyHoldOnCleanup(t, ctx, &apiv2.LogicalContainerNetwork{ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace}}, hold)
	network := &apiv2.LogicalContainerNetwork{}
	require.NoError(t, client.Get(ctx, name, network))
	require.NoError(t, client.Delete(ctx, network))
	require.NoError(t, client.Create(ctx, proxy))
	waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhasePending && condition != nil &&
			strings.Contains(condition.Message, "is terminating"), nil
	})
	var children apiv2.PhysicalContainerList
	require.NoError(t, client.List(ctx, &children, ctrl_client.InNamespace(proxy.Namespace)))
	require.Empty(t, children.Items)
	require.NoError(t, retryOnConflictEx(ctx, client, name, func(updateCtx context.Context, current *apiv2.LogicalContainerNetwork) error {
		current.Finalizers = slices.DeleteFunc(current.Finalizers, func(value string) bool { return value == hold })
		return client.Update(updateCtx, current)
	}))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, network)
	replacement := &apiv2.LogicalContainerNetwork{ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace},
		Spec: apiv2.LogicalContainerNetworkSpec{Network: &apiv2.LogicalContainerNetworkConfig{}}}
	require.NoError(t, client.Create(ctx, replacement))
	waitObjectAssumesStateEx(t, ctx, client, proxy.NamespacedName(), func(current *apiv2.LogicalContainerTunnelProxy) (bool, error) {
		return current.Status.Phase == apiv2.LogicalContainerTunnelProxyPhaseRunning, nil
	})
	require.NoError(t, client.Delete(ctx, proxy))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, proxy)
}
