/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc"
	clientgorest "k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrl_cache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv1 "github.com/microsoft/dcp/api/v1"
	"github.com/microsoft/dcp/controllers"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/dcpproc"
	dcptunproto "github.com/microsoft/dcp/internal/dcptun/proto"
	"github.com/microsoft/dcp/internal/health"
	"github.com/microsoft/dcp/internal/proxy"
	"github.com/microsoft/dcp/internal/statestore"
	internal_testutil "github.com/microsoft/dcp/internal/testutil"
	"github.com/microsoft/dcp/internal/testutil/ctrlutil"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/concurrency"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/resiliency"
	"github.com/microsoft/dcp/pkg/testutil"
)

// TestEnvironmentInfo provides information about the test environment created via StartTestEnvironment().
type TestEnvironmentInfo struct {
	*internal_testutil.TestProcessExecutor
	*ctrl_testutil.TestProcessExecutableRunner
	*ctrl_testutil.TestIdeRunner
	*ctrl_testutil.TestTunnelControlClient
	TerminalProcessFactoryDispatcher *ctrl_testutil.TerminalProcessFactoryDispatcher
	ContainerAttachFactoryDispatcher *ctrl_testutil.ContainerAttachFactoryDispatcher
	StateStore                       *statestore.Store
	ResourceLeaseOwner               process.ProcessHandle
	OutputCleanupQueue               *resiliency.WorkQueue
	Log                              logr.Logger
	SessionFolder                    string
	// Cache exposes the manager's cache for registering informer event handlers.
	Cache             ctrl_cache.Cache
	afterShutdownLock sync.Mutex
	afterShutdown     []func()
}

type TestEnvironmentOptions struct {
	// ReconciliationTiming overrides the default fast V2 controller timing for timing-sensitive tests.
	ReconciliationTiming            *controllers.ReconciliationTiming
	DecoratePhysicalProcessExecutor func(process.Executor) process.Executor
	ConfigureTunnelProxy            func(*controllers.ContainerNetworkTunnelProxyReconcilerConfig)
	ConfigureLogicalTunnelProxy     func(*controllers.LogicalContainerTunnelProxyReconcilerConfig)
	DecorateTunnelProxyClient       func(ctrl_client.Client) ctrl_client.Client
	DecorateTunnelProxyAPIReader    func(ctrl_client.Reader) ctrl_client.Reader
	DecorateAPIClient               func(ctrl_client.Client) ctrl_client.Client
	DecorateLogger                  func(logr.Logger) logr.Logger
	WorkloadID                      commonapi.WorkloadID
	DecorateContainerOrchestrator   func(containers.ContainerOrchestrator, *statestore.Store) containers.ContainerOrchestrator
	// DecorateAPIReader wraps the uncached API reader of one controller. It is called once for each included controller
	// among LogicalContainer, LogicalContainerNetwork, LogicalProcess, PhysicalContainerImage, PhysicalContainer,
	// PhysicalContainerExec, LogicalContainerExec, and LogicalContainerTunnelProxy. Return the reader unchanged to leave
	// a controller undecorated, and return the same decorator instance for controllers that must share decorator state.
	// Returning nil fails the environment startup.
	DecorateAPIReader           func(IncludedController, ctrl_client.Reader) ctrl_client.Reader
	CreateLogicalServiceProxy   proxy.ProxyFactory
	DecorateTunnelControlClient func(dcptunproto.TunnelControlClient) dcptunproto.TunnelControlClient
	// ConfigureCacheInformers registers handlers before the manager starts.
	ConfigureCacheInformers func(context.Context, ctrl_cache.Informers) error
}

func (tei *TestEnvironmentInfo) addAfterShutdown(callback func()) {
	tei.afterShutdownLock.Lock()
	defer tei.afterShutdownLock.Unlock()
	tei.afterShutdown = append(tei.afterShutdown, callback)
}

func (tei *TestEnvironmentInfo) runAfterShutdown() {
	tei.afterShutdownLock.Lock()
	callbacks := tei.afterShutdown
	tei.afterShutdown = nil
	tei.afterShutdownLock.Unlock()

	for callbackIndex := len(callbacks) - 1; callbackIndex >= 0; callbackIndex-- {
		callbacks[callbackIndex]()
	}
}

// Starts the DCP API server (separate process) and standard controllers (in-proc).
func StartTestEnvironment(
	t testing.TB,
	parentCtx context.Context,
	inclCtrl IncludedController,
	instanceTag string,
	testTempDir string,
) (
	*ctrl_testutil.ApiServerInfo,
	*TestEnvironmentInfo,
	error,
) {
	return StartTestEnvironmentWithOptions(t, parentCtx, inclCtrl, instanceTag, testTempDir, TestEnvironmentOptions{})
}

func StartTestEnvironmentWithOptions(
	t testing.TB,
	parentCtx context.Context,
	inclCtrl IncludedController,
	instanceTag string,
	testTempDir string,
	options TestEnvironmentOptions,
) (
	*ctrl_testutil.ApiServerInfo,
	*TestEnvironmentInfo,
	error,
) {
	ctx := parentCtx
	timing := testReconciliationTiming
	if options.ReconciliationTiming != nil {
		timing = *options.ReconciliationTiming
	}
	var serverInfo *ctrl_testutil.ApiServerInfo
	var testEnvironmentInfo *TestEnvironmentInfo
	if t != nil {
		t.Helper()
		var cancelEnvironment context.CancelFunc
		ctx, cancelEnvironment = context.WithCancel(parentCtx)
		t.Cleanup(func() {
			shutdownTestEnvironment(t, serverInfo, cancelEnvironment)
			if testEnvironmentInfo != nil {
				testEnvironmentInfo.runAfterShutdown()
			}
		})
	}

	inclCtrl |= NamespaceController
	if inclCtrl&ContainerNetworkTunnelProxyController != 0 {
		inclCtrl |= PhysicalContainerImageController | PhysicalContainerController | PhysicalContainerNetworkController
	}
	if inclCtrl&LogicalContainerTunnelProxyController != 0 {
		inclCtrl |= PhysicalContainerImageController | PhysicalContainerController | PhysicalContainerNetworkController | LogicalContainerNetworkController
	}

	sessionFolder, sessionFolderErr := testutil.CreateTestSessionDir()
	if sessionFolderErr != nil {
		return nil, nil, fmt.Errorf("failed to create session folder for API server instance: %w", sessionFolderErr)
	}

	baseLog := testutil.NewLogWithResourceSinkForTesting(instanceTag, sessionFolder)
	ctrl.SetLogger(baseLog)
	log := baseLog
	if options.DecorateLogger != nil {
		log = options.DecorateLogger(log)
	}

	startedServerInfo, serverStartErr := ctrl_testutil.StartApiServer(ctx, ctrl_testutil.ApiServerFlagsNone, log, sessionFolder)
	serverInfo = startedServerInfo
	if serverStartErr != nil {
		return nil, nil, fmt.Errorf("failed to start the API server: %w", serverStartErr)
	}

	stateStore, stateStoreCleanup, stateStoreErr := createTestStateStore(ctx, testTempDir)
	if stateStoreErr != nil {
		serverInfo.Dispose()
		return nil, nil, fmt.Errorf("failed to initialize state store: %w", stateStoreErr)
	}
	leaseOwner, leaseOwnerErr := statestore.CurrentResourceLeaseOwner()
	if leaseOwnerErr != nil {
		serverInfo.Dispose()
		stateStoreCleanup()
		return nil, nil, fmt.Errorf("failed to initialize state store lease owner identity: %w", leaseOwnerErr)
	}
	if options.DecorateContainerOrchestrator != nil {
		decoratedOrchestrator := options.DecorateContainerOrchestrator(serverInfo.ContainerOrchestrator, stateStore)
		if decoratedOrchestrator == nil {
			serverInfo.Dispose()
			stateStoreCleanup()
			return nil, nil, fmt.Errorf("container orchestrator decorator returned nil")
		}
		serverInfo.ContainerOrchestrator = decoratedOrchestrator
	}
	pex := internal_testutil.NewTestProcessExecutor(ctx)
	// On Windows the process Executable runner uses the dcp stop-process-tree subcommand, so we need to simulate that.
	pex.InstallAutoExecution(internal_testutil.AutoExecution{
		Condition: internal_testutil.ProcessSearchCriteria{
			Command: []string{"dcp", "stop-process-tree"},
		},
		RunCommand: dcpproc.SimulateStopProcessTreeCommand,
	})

	exeRunner := ctrlutil.NewTestProcessExecutableRunner(pex)
	terminalDispatcher := ctrl_testutil.NewTerminalProcessFactoryDispatcher(exeRunner)
	ir := ctrl_testutil.NewTestIdeRunner(ctx)

	// Wire a container attach dispatcher onto the TestContainerOrchestrator if
	// the API server created one. With a real container orchestrator (e.g. in
	// advanced_test_env.go) this stays nil; per-test container terminal tests
	// must request the standard environment to use this hook.
	var containerAttachDispatcher *ctrl_testutil.ContainerAttachFactoryDispatcher
	if tco, ok := serverInfo.ContainerOrchestrator.(*ctrl_testutil.TestContainerOrchestrator); ok {
		containerAttachDispatcher = ctrl_testutil.NewContainerAttachFactoryDispatcher(tco)
	}

	// This is initially set to allow quick and clean shutdown if some of the initialization code below fails,
	// but we will reset when the manager starts.
	managerDone := concurrency.NewAutoResetEvent(true)

	_ = context.AfterFunc(ctx, func() {
		// We are going to stop the API server only after all the controller manager is done.
		// This avoids a bunch of shutdown errors from the manager.
		<-managerDone.Wait()

		// Test resources are released before the API server disposal completes, so a completed
		// shutdown guarantees that they are released, but never while the manager is still running.
		tpeCloseErr := pex.Close()
		if tpeCloseErr != nil {
			log.Error(tpeCloseErr, "Failed to close the test process executor")
		}

		stateStoreCleanup()
		serverInfo.Dispose()
	})

	opts := controllers.NewControllerManagerOptions(ctx, serverInfo.Client.Scheme(), log)
	if options.DecorateAPIClient != nil {
		opts.NewClient = func(config *clientgorest.Config, clientOptions ctrl_client.Options) (ctrl_client.Client, error) {
			apiClient, clientErr := ctrl_client.New(config, clientOptions)
			if clientErr != nil {
				return nil, clientErr
			}
			decoratedClient := options.DecorateAPIClient(apiClient)
			if decoratedClient == nil {
				return nil, fmt.Errorf("API client decorator returned nil")
			}
			return decoratedClient, nil
		}
	}
	mgr, err := ctrl.NewManager(serverInfo.ClientConfig, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize controller manager: %w", err)
	}

	if options.ConfigureCacheInformers != nil {
		configureErr := options.ConfigureCacheInformers(ctx, mgr.GetCache())
		if configureErr != nil {
			return nil, nil, fmt.Errorf("failed to configure cache informers: %w", configureErr)
		}
	}

	hpSet := health.NewHealthProbeSet(
		ctx,
		log.WithName("HealthProbeSet"),
		map[apiv1.HealthProbeType]health.HealthProbeExecutor{
			apiv1.HealthProbeTypeHttp: health.NewHttpProbeExecutor(mgr.GetClient(), log.WithName("HttpProbeExecutor")),
		},
	)

	if inclCtrl&NamespaceController != 0 {
		namespaceR := controllers.NewNamespaceReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			log.WithName("NamespaceReconciler"),
		)
		if timingErr := namespaceR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure Namespace reconciliation timing: %w", timingErr)
		}
		if err = namespaceR.SetupWithManager(mgr, instanceTag+"-NamespaceReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize Namespace reconciler: %w", err)
		}
	}

	if inclCtrl&ExecutableController != 0 {
		execR := controllers.NewExecutableReconcilerWithConfig(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			log.WithName("ExecutableReconciler"),
			map[apiv1.ExecutionType]controllers.ExecutableRunner{
				apiv1.ExecutionTypeProcess: exeRunner,
				apiv1.ExecutionTypeIDE:     ir,
			},
			hpSet,
			controllers.ExecutableReconcilerConfig{
				StateStore:         stateStore,
				ResourceLeaseOwner: leaseOwner,
				WorkloadID:         options.WorkloadID,
			},
		)
		if err = execR.SetupWithManager(mgr, instanceTag+"-ExecutableReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize Executable reconciler: %w", err)
		}
	}

	if inclCtrl&ExecutableReplicaSetController != 0 {
		execrsR := controllers.NewExecutableReplicaSetReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			log.WithName("ExecutableReplicaSetReconciler"),
		)
		if err = execrsR.SetupWithManager(mgr, instanceTag+"-ExecutableReplicaSetReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize ExecutableReplicaSet reconciler: %w", err)
		}
	}

	harvester := controllers.NewResourceHarvester()
	if inclCtrl&(NetworkController|LogicalContainerNetworkController) != 0 {
		// Run the harvester in a separate goroutine to ensure that it does not block controller startup
		go harvester.MockHarvest(ctx, 2*time.Second, log.WithName("ResourceCleanup"))
	}

	if inclCtrl&NetworkController != 0 {
		networkR := controllers.NewNetworkReconcilerWithConfig(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			log.WithName("NetworkReconciler"),
			serverInfo.ContainerOrchestrator,
			harvester,
			controllers.NetworkReconcilerConfig{
				StateStore:         stateStore,
				ResourceLeaseOwner: leaseOwner,
				WorkloadID:         options.WorkloadID,
			},
		)
		if err = networkR.SetupWithManager(mgr, instanceTag+"-NetworkReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize Network reconciler: %w", err)
		}
	}

	if inclCtrl&ContainerController != 0 {
		containerR := controllers.NewContainerReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			log.WithName("ContainerReconciler"),
			serverInfo.ContainerOrchestrator,
			hpSet,
			controllers.ContainerReconcilerConfig{
				MaxParallelContainerStarts:      math.MaxUint8,
				ContainerStartupTimeoutOverride: 2 * time.Second,
				StateStore:                      stateStore,
				ResourceLeaseOwner:              leaseOwner,
				ProcessExecutor:                 pex,
				WorkloadID:                      options.WorkloadID,
			},
		)
		if err = containerR.SetupWithManager(mgr, instanceTag+"-ContainerReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize Container reconciler: %w", err)
		}
	}

	outputCleanupQueue := resiliency.NewWorkQueue(ctx, controllers.MaxConcurrentReconciles)
	controllerAPIReaders := make(map[IncludedController]ctrl_client.Reader)
	for _, controller := range []IncludedController{
		LogicalContainerController, LogicalContainerNetworkController, LogicalProcessController, PhysicalContainerImageController,
		PhysicalContainerController, PhysicalContainerExecController, LogicalContainerExecController, ProjectController,
		LogicalContainerTunnelProxyController,
	} {
		if inclCtrl&controller == 0 {
			continue
		}
		controllerAPIReader := mgr.GetAPIReader()
		if options.DecorateAPIReader != nil {
			controllerAPIReader = options.DecorateAPIReader(controller, controllerAPIReader)
			if controllerAPIReader == nil {
				return nil, nil, fmt.Errorf("api reader decorator returned nil")
			}
		}
		controllerAPIReaders[controller] = controllerAPIReader
	}
	if inclCtrl&LogicalContainerController != 0 {
		logicalContainerR := controllers.NewLogicalContainerReconciler(
			ctx,
			mgr.GetClient(),
			controllerAPIReaders[LogicalContainerController],
			log.WithName("LogicalContainerReconciler"),
			serverInfo.ContainerOrchestrator,
			controllers.LogicalContainerReconcilerConfig{
				StateStore: stateStore, ResourceLeaseOwner: leaseOwner, WorkloadID: options.WorkloadID,
			},
		)
		if timingErr := logicalContainerR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure LogicalContainer reconciliation timing: %w", timingErr)
		}
		if logicalContainerSetupErr := logicalContainerR.SetupWithManager(mgr, instanceTag+"-LogicalContainerReconciler"); logicalContainerSetupErr != nil {
			return nil, nil, fmt.Errorf("failed to initialize LogicalContainer reconciler: %w", logicalContainerSetupErr)
		}
	}

	if inclCtrl&LogicalContainerNetworkController != 0 {
		logicalNetworkR := controllers.NewLogicalContainerNetworkReconciler(
			ctx, mgr.GetClient(), controllerAPIReaders[LogicalContainerNetworkController], log.WithName("LogicalContainerNetworkReconciler"),
			serverInfo.ContainerOrchestrator, harvester,
			controllers.LogicalContainerNetworkReconcilerConfig{
				StateStore: stateStore, ResourceLeaseOwner: leaseOwner, WorkloadID: options.WorkloadID,
			},
		)
		if timingErr := logicalNetworkR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure LogicalContainerNetwork reconciliation timing: %w", timingErr)
		}
		if logicalNetworkSetupErr := logicalNetworkR.SetupWithManager(mgr, instanceTag+"-LogicalContainerNetworkReconciler"); logicalNetworkSetupErr != nil {
			return nil, nil, fmt.Errorf("failed to initialize LogicalContainerNetwork reconciler: %w", logicalNetworkSetupErr)
		}
	}

	if inclCtrl&LogicalProcessController != 0 {
		logicalProcessR := controllers.NewLogicalProcessReconciler(
			ctx, mgr.GetClient(), controllerAPIReaders[LogicalProcessController], log.WithName("LogicalProcessReconciler"), pex,
			outputCleanupQueue,
			controllers.LogicalProcessReconcilerConfig{
				StateStore: stateStore, ResourceLeaseOwner: leaseOwner, WorkloadID: options.WorkloadID,
			},
		)
		if timingErr := logicalProcessR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure LogicalProcess reconciliation timing: %w", timingErr)
		}
		if logicalProcessSetupErr := logicalProcessR.SetupWithManager(mgr, instanceTag+"-LogicalProcessReconciler"); logicalProcessSetupErr != nil {
			return nil, nil, fmt.Errorf("failed to initialize LogicalProcess reconciler: %w", logicalProcessSetupErr)
		}
	}

	if inclCtrl&ProjectController != 0 {
		projectExecutor := process.NewOSExecutor(log.WithName("ProjectProcessExecutor"))
		_ = context.AfterFunc(ctx, projectExecutor.Dispose)
		projectProcessR := controllers.NewProjectProcessReconciler(ctx, mgr.GetClient(), controllerAPIReaders[ProjectController], log.WithName("ProjectProcessReconciler"), projectExecutor)
		if timingErr := projectProcessR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure ProjectProcess reconciliation timing: %w", timingErr)
		}
		if setupErr := projectProcessR.SetupWithManager(mgr, instanceTag+"-ProjectProcessReconciler"); setupErr != nil {
			return nil, nil, fmt.Errorf("failed to initialize ProjectProcess reconciler: %w", setupErr)
		}
		projectContainerR := controllers.NewProjectContainerReconciler(ctx, mgr.GetClient(), controllerAPIReaders[ProjectController], log.WithName("ProjectContainerReconciler"), serverInfo.ContainerOrchestrator.Name())
		if timingErr := projectContainerR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure ProjectContainer reconciliation timing: %w", timingErr)
		}
		if setupErr := projectContainerR.SetupWithManager(mgr, instanceTag+"-ProjectContainerReconciler"); setupErr != nil {
			return nil, nil, fmt.Errorf("failed to initialize ProjectContainer reconciler: %w", setupErr)
		}
	}

	if inclCtrl&PhysicalContainerImageController != 0 {
		physicalContainerImageR := controllers.NewPhysicalContainerImageReconciler(
			ctx,
			mgr.GetClient(),
			controllerAPIReaders[PhysicalContainerImageController],
			log.WithName("PhysicalContainerImageReconciler"),
			serverInfo.ContainerOrchestrator,
			outputCleanupQueue,
			controllers.PhysicalContainerImageReconcilerConfig{StateStore: stateStore, ResourceLeaseOwner: leaseOwner},
		)
		if timingErr := physicalContainerImageR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure PhysicalContainerImage reconciliation timing: %w", timingErr)
		}
		if err = physicalContainerImageR.SetupWithManager(mgr, instanceTag+"-PhysicalContainerImageReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize PhysicalContainerImage reconciler: %w", err)
		}
	}

	if inclCtrl&PhysicalContainerController != 0 {
		physicalContainerR := controllers.NewPhysicalContainerReconciler(
			ctx,
			mgr.GetClient(),
			controllerAPIReaders[PhysicalContainerController],
			log.WithName("PhysicalContainerReconciler"),
			serverInfo.ContainerOrchestrator,
			pex,
		)
		if timingErr := physicalContainerR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure PhysicalContainer reconciliation timing: %w", timingErr)
		}
		if err = physicalContainerR.SetupWithManager(mgr, instanceTag+"-PhysicalContainerReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize PhysicalContainer reconciler: %w", err)
		}
	}

	if inclCtrl&PhysicalContainerNetworkController != 0 {
		physicalContainerNetworkR := controllers.NewPhysicalContainerNetworkReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			log.WithName("PhysicalContainerNetworkReconciler"),
			serverInfo.ContainerOrchestrator,
		)
		if timingErr := physicalContainerNetworkR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure PhysicalContainerNetwork reconciliation timing: %w", timingErr)
		}
		if err = physicalContainerNetworkR.SetupWithManager(mgr, instanceTag+"-PhysicalContainerNetworkReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize PhysicalContainerNetwork reconciler: %w", err)
		}
	}

	if inclCtrl&PhysicalContainerVolumeController != 0 {
		physicalContainerVolumeR := controllers.NewPhysicalContainerVolumeReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			log.WithName("PhysicalContainerVolumeReconciler"),
			serverInfo.ContainerOrchestrator,
		)
		if timingErr := physicalContainerVolumeR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure PhysicalContainerVolume reconciliation timing: %w", timingErr)
		}
		if err = physicalContainerVolumeR.SetupWithManager(mgr, instanceTag+"-PhysicalContainerVolumeReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize PhysicalContainerVolume reconciler: %w", err)
		}
	}

	if inclCtrl&PhysicalProcessController != 0 {
		var physicalExecutor process.Executor = pex
		if options.DecoratePhysicalProcessExecutor != nil {
			physicalExecutor = options.DecoratePhysicalProcessExecutor(physicalExecutor)
		}
		physicalProcessR := controllers.NewPhysicalProcessReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			log.WithName("PhysicalProcessReconciler"),
			physicalExecutor,
			outputCleanupQueue,
		)
		if timingErr := physicalProcessR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure PhysicalProcess reconciliation timing: %w", timingErr)
		}
		if err = physicalProcessR.SetupWithManager(mgr, instanceTag+"-PhysicalProcessReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize PhysicalProcess reconciler: %w", err)
		}
	}

	if inclCtrl&PhysicalContainerExecController != 0 {
		physicalExecR := controllers.NewPhysicalContainerExecReconciler(
			ctx, mgr.GetClient(), controllerAPIReaders[PhysicalContainerExecController], log.WithName("PhysicalContainerExecReconciler"), serverInfo.ContainerOrchestrator,
			outputCleanupQueue,
		)
		if timingErr := physicalExecR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure PhysicalContainerExec reconciliation timing: %w", timingErr)
		}
		if physicalExecSetupErr := physicalExecR.SetupWithManager(mgr, instanceTag+"-PhysicalContainerExecReconciler"); physicalExecSetupErr != nil {
			return nil, nil, fmt.Errorf("failed to initialize PhysicalContainerExec reconciler: %w", physicalExecSetupErr)
		}
	}
	if inclCtrl&LogicalContainerExecController != 0 {
		logicalExecR := controllers.NewLogicalContainerExecReconciler(
			ctx, mgr.GetClient(), controllerAPIReaders[LogicalContainerExecController], log.WithName("LogicalContainerExecReconciler"),
		)
		if timingErr := logicalExecR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure LogicalContainerExec reconciliation timing: %w", timingErr)
		}
		if logicalExecSetupErr := logicalExecR.SetupWithManager(mgr, instanceTag+"-LogicalContainerExecReconciler"); logicalExecSetupErr != nil {
			return nil, nil, fmt.Errorf("failed to initialize LogicalContainerExec reconciler: %w", logicalExecSetupErr)
		}
	}

	if inclCtrl&ContainerExecController != 0 {
		containerExecR := controllers.NewContainerExecReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			log.WithName("ContainerExecReconciler"),
			serverInfo.ContainerOrchestrator,
		)
		if err = containerExecR.SetupWithManager(mgr, instanceTag+"-ContainerExecReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize ContainerExec reconciler: %w", err)
		}
	}

	if inclCtrl&VolumeController != 0 {
		volumeR := controllers.NewVolumeReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			log.WithName("VolumeReconciler"),
			serverInfo.ContainerOrchestrator,
			controllers.VolumeReconcilerConfig{
				StateStore:         stateStore,
				ResourceLeaseOwner: leaseOwner,
				WorkloadID:         options.WorkloadID,
			},
		)
		if err = volumeR.SetupWithManager(mgr, instanceTag+"-VolumeReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize ContainerVolume reconciler: %w", err)
		}
	}

	if inclCtrl&LogicalServiceController != 0 {
		createServiceProxy := options.CreateLogicalServiceProxy
		if createServiceProxy == nil {
			createServiceProxy = ctrl_testutil.NewTestProxy
		}
		logicalServiceR := controllers.NewLogicalServiceReconciler(ctx, mgr.GetClient(), mgr.GetAPIReader(), log.WithName("LogicalServiceReconciler"), createServiceProxy)
		if timingErr := logicalServiceR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure LogicalService reconciliation timing: %w", timingErr)
		}
		if setupErr := logicalServiceR.SetupWithManager(mgr, instanceTag+"-LogicalServiceReconciler"); setupErr != nil {
			return nil, nil, fmt.Errorf("failed to initialize LogicalService reconciler: %w", setupErr)
		}
	}
	if inclCtrl&ServiceController != 0 {
		serviceR := controllers.NewServiceReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			log.WithName("ServiceReconciler"),
			controllers.ServiceReconcilerConfig{
				ProcessExecutor:               pex,
				CreateProxy:                   ctrl_testutil.NewTestProxy,
				AdditionalReconciliationDelay: controllers.TestDelay,
			},
		)
		if err = serviceR.SetupWithManager(mgr, instanceTag+"-ServiceReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize Service reconciler: %w", err)
		}
	}

	var tcc *ctrl_testutil.TestTunnelControlClient
	var tunnelControlClient dcptunproto.TunnelControlClient
	if inclCtrl&(ContainerNetworkTunnelProxyController|LogicalContainerTunnelProxyController) != 0 {
		tcc = ctrl_testutil.NewTestTunnelControlClient()
		tunnelControlClient = tcc
		if options.DecorateTunnelControlClient != nil {
			tunnelControlClient = options.DecorateTunnelControlClient(tunnelControlClient)
			if tunnelControlClient == nil {
				return nil, nil, fmt.Errorf("tunnel control client decorator returned nil")
			}
		}
	}

	if inclCtrl&ContainerNetworkTunnelProxyController != 0 {
		tunnelProxyClient := mgr.GetClient()
		if options.DecorateTunnelProxyClient != nil {
			tunnelProxyClient = options.DecorateTunnelProxyClient(tunnelProxyClient)
			if tunnelProxyClient == nil {
				return nil, nil, fmt.Errorf("tunnel proxy API client decorator returned nil")
			}
		}
		tprOpts := controllers.ContainerNetworkTunnelProxyReconcilerConfig{
			ProcessExecutor:              pex,
			BuildContextDir:              sessionFolder,
			MakeTunnelControlClient:      func(_ grpc.ClientConnInterface) dcptunproto.TunnelControlClient { return tunnelControlClient },
			MaxTunnelPreparationAttempts: 2,
			// Keeps the shutdown drain well within the time shutdownTestEnvironment waits for test environment shutdown.
			WorkQueueDrainTimeout: 5 * time.Second,
		}
		if options.ConfigureTunnelProxy != nil {
			options.ConfigureTunnelProxy(&tprOpts)
		}
		tunnelProxyAPIReader := mgr.GetAPIReader()
		if options.DecorateTunnelProxyAPIReader != nil {
			tunnelProxyAPIReader = options.DecorateTunnelProxyAPIReader(tunnelProxyAPIReader)
			if tunnelProxyAPIReader == nil {
				return nil, nil, fmt.Errorf("tunnel proxy API reader decorator returned nil")
			}
		}
		tunnelProxyR := controllers.NewContainerNetworkTunnelProxyReconciler(
			ctx,
			tunnelProxyClient,
			tunnelProxyAPIReader,
			tprOpts,
			log.WithName("TunnelProxyReconciler"),
		)
		if err = tunnelProxyR.SetupWithManager(mgr, instanceTag+"-ContainerNetworkTunnelProxyReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize ContainerNetworkTunnelProxy reconciler: %w", err)
		}
	}

	if inclCtrl&LogicalContainerTunnelProxyController != 0 {
		logicalTunnelConfig := controllers.LogicalContainerTunnelProxyReconcilerConfig{
			ProcessExecutor: pex, BuildContextDir: sessionFolder, MaxTunnelPreparationAttempts: 2,
			MakeTunnelControlClient: func(_ grpc.ClientConnInterface) dcptunproto.TunnelControlClient { return tunnelControlClient },
		}
		if options.ConfigureLogicalTunnelProxy != nil {
			options.ConfigureLogicalTunnelProxy(&logicalTunnelConfig)
		}
		logicalTunnelR := controllers.NewLogicalContainerTunnelProxyReconciler(
			ctx, mgr.GetClient(), controllerAPIReaders[LogicalContainerTunnelProxyController], log.WithName("LogicalContainerTunnelProxyReconciler"), logicalTunnelConfig)
		if timingErr := logicalTunnelR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure LogicalContainerTunnelProxy reconciliation timing: %w", timingErr)
		}
		if setupErr := logicalTunnelR.SetupWithManager(mgr, instanceTag+"-LogicalContainerTunnelProxyReconciler"); setupErr != nil {
			return nil, nil, fmt.Errorf("initialize LogicalContainerTunnelProxy reconciler: %w", setupErr)
		}
	}

	if err = controllers.SetupEndpointIndexWithManager(mgr); err != nil {
		return nil, nil, fmt.Errorf("failed to initialize Endpoint index: %w", err)
	}

	// Starts the controller manager and all the associated controllers
	managerDone.Clear()
	go func() {
		defer managerDone.Set()
		if managerRunErr := controllers.StartControllerManager(ctx, mgr); managerRunErr != nil {
			log.Error(managerRunErr, "Controller manager failed")
		}
	}()

	testEnvironmentInfo = &TestEnvironmentInfo{
		TestProcessExecutor:              pex,
		TestProcessExecutableRunner:      exeRunner,
		TestIdeRunner:                    ir,
		TestTunnelControlClient:          tcc,
		TerminalProcessFactoryDispatcher: terminalDispatcher,
		ContainerAttachFactoryDispatcher: containerAttachDispatcher,
		StateStore:                       stateStore,
		ResourceLeaseOwner:               leaseOwner,
		OutputCleanupQueue:               outputCleanupQueue,
		Log:                              log,
		SessionFolder:                    sessionFolder,
		Cache:                            mgr.GetCache(),
	}
	return serverInfo, testEnvironmentInfo, nil
}

func shutdownTestEnvironment(
	t testing.TB,
	serverInfo *ctrl_testutil.ApiServerInfo,
	cancel context.CancelFunc,
) {
	t.Helper()
	cancel()
	if serverInfo == nil {
		return
	}

	shutdownTimer := time.NewTimer(20 * time.Second)
	defer shutdownTimer.Stop()

	select {
	case <-serverInfo.ApiServerDisposalComplete.Wait():
	case <-shutdownTimer.C:
		t.Errorf("timed out waiting for test environment shutdown")
	}
}
