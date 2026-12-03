/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"fmt"
	"math"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"

	apiv1 "github.com/microsoft/dcp/api/v1"
	"github.com/microsoft/dcp/controllers"
	"github.com/microsoft/dcp/internal/containers"
	dcptunproto "github.com/microsoft/dcp/internal/dcptun/proto"
	"github.com/microsoft/dcp/internal/health"
	"github.com/microsoft/dcp/internal/statestore"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/concurrency"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/resiliency"
	"github.com/microsoft/dcp/pkg/testutil"
)

// AdvancedTestEnvironmentInfo provides information about the test environment created via StartAdvancedTestEnvironment().
type AdvancedTestEnvironmentInfo struct {
	ProcessExecutor process.Executor
	*ctrl_testutil.TestProcessExecutableRunner
	Log logr.Logger
}

// AdvancedTestEnvironmentOptions customizes the API server and container orchestrator used by an advanced test environment.
type AdvancedTestEnvironmentOptions struct {
	// ReconciliationTiming overrides the default fast V2 controller timing for timing-sensitive tests.
	ReconciliationTiming  *controllers.ReconciliationTiming
	ApiServerFlags        ctrl_testutil.ApiServerFlag
	ContainerOrchestrator containers.ContainerOrchestrator
}

// Starts an test environment for advanced tests that use real process executor and true container orchestrator (Docker or Podman).
// Note that the Executable controller (if included in the mix) only supports process execution (no IDE execution).
func StartAdvancedTestEnvironment(
	ctx context.Context,
	inclCtrl IncludedController,
	instanceTag string,
	testTempDir string,
) (
	*ctrl_testutil.ApiServerInfo,
	*AdvancedTestEnvironmentInfo,
	error,
) {
	return StartAdvancedTestEnvironmentWithOptions(ctx, inclCtrl, instanceTag, testTempDir, AdvancedTestEnvironmentOptions{
		ApiServerFlags: ctrl_testutil.ApiServerUseTrueContainerOrchestrator,
	})
}

// StartAdvancedTestEnvironmentWithFlags is the same as StartAdvancedTestEnvironment but allows callers to customize the
// ApiServerFlag used to start the API server. Tests that do not require a real container orchestrator can pass
// ctrl_testutil.ApiServerFlagsNone to avoid the dependency.
func StartAdvancedTestEnvironmentWithFlags(
	ctx context.Context,
	inclCtrl IncludedController,
	instanceTag string,
	testTempDir string,
	apiServerFlags ctrl_testutil.ApiServerFlag,
) (
	*ctrl_testutil.ApiServerInfo,
	*AdvancedTestEnvironmentInfo,
	error,
) {
	return StartAdvancedTestEnvironmentWithOptions(ctx, inclCtrl, instanceTag, testTempDir, AdvancedTestEnvironmentOptions{
		ApiServerFlags: apiServerFlags,
	})
}

// StartAdvancedTestEnvironmentWithOptions starts an advanced test environment with explicit options.
func StartAdvancedTestEnvironmentWithOptions(
	ctx context.Context,
	inclCtrl IncludedController,
	instanceTag string,
	testTempDir string,
	options AdvancedTestEnvironmentOptions,
) (
	*ctrl_testutil.ApiServerInfo,
	*AdvancedTestEnvironmentInfo,
	error,
) {
	timing := testReconciliationTiming
	if options.ReconciliationTiming != nil {
		timing = *options.ReconciliationTiming
	}
	inclCtrl |= NamespaceController
	if inclCtrl&ContainerNetworkTunnelProxyController != 0 {
		inclCtrl |= PhysicalContainerImageController | PhysicalContainerController | PhysicalContainerNetworkController
	}

	sessionFolder, sessionFolderErr := testutil.CreateTestSessionDir()
	if sessionFolderErr != nil {
		return nil, nil, fmt.Errorf("failed to create session folder for API server instance: %w", sessionFolderErr)
	}

	log := testutil.NewLogWithResourceSinkForTesting(instanceTag, sessionFolder)
	ctrl.SetLogger(log)

	serverInfo, serverErr := ctrl_testutil.StartApiServerWithOptions(ctx, ctrl_testutil.ApiServerOptions{
		Flags:                 options.ApiServerFlags,
		ContainerOrchestrator: options.ContainerOrchestrator,
	}, log, sessionFolder)
	if serverErr != nil {
		return nil, nil, fmt.Errorf("failed to start the API server: %w", serverErr)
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
	pe := process.NewOSExecutor(log)
	exeRunner := ctrl_testutil.NewTestProcessExecutableRunner(pe)

	managerDone := concurrency.NewAutoResetEvent(true)
	_ = context.AfterFunc(ctx, func() {
		// We are going to stop the API server only after all the controller manager is done.
		// This avoids a bunch of shutdown errors from the manager.
		<-managerDone.Wait()

		// Test resources are released before the API server disposal completes, so a completed
		// shutdown guarantees that they are released, but never while the manager is still running.
		pe.Dispose()
		stateStoreCleanup()
		serverInfo.Dispose()
	})

	opts := controllers.NewControllerManagerOptions(ctx, serverInfo.Client.Scheme(), log)
	mgr, err := ctrl.NewManager(serverInfo.ClientConfig, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize controller manager: %w", err)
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
			},
			hpSet,
			controllers.ExecutableReconcilerConfig{
				StateStore:         stateStore,
				ResourceLeaseOwner: leaseOwner,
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
		go harvester.Harvest(ctx, serverInfo.ContainerOrchestrator, log.WithName("ResourceCleanup"))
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
				MaxParallelContainerStarts: math.MaxUint8,
				StateStore:                 stateStore,
				ResourceLeaseOwner:         leaseOwner,
				ProcessExecutor:            pe,
			},
		)
		if err = containerR.SetupWithManager(mgr, instanceTag+"-ContainerReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize Container reconciler: %w", err)
		}
	}

	if inclCtrl&LogicalContainerController != 0 {
		logicalContainerR := controllers.NewLogicalContainerReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			log.WithName("LogicalContainerReconciler"),
			serverInfo.ContainerOrchestrator,
			controllers.LogicalContainerReconcilerConfig{
				StateStore: stateStore, ResourceLeaseOwner: leaseOwner,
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
			ctx, mgr.GetClient(), mgr.GetAPIReader(), log.WithName("LogicalContainerNetworkReconciler"),
			serverInfo.ContainerOrchestrator, harvester,
			controllers.LogicalContainerNetworkReconcilerConfig{
				StateStore: stateStore, ResourceLeaseOwner: leaseOwner,
			},
		)
		if timingErr := logicalNetworkR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure LogicalContainerNetwork reconciliation timing: %w", timingErr)
		}
		if logicalNetworkSetupErr := logicalNetworkR.SetupWithManager(mgr, instanceTag+"-LogicalContainerNetworkReconciler"); logicalNetworkSetupErr != nil {
			return nil, nil, fmt.Errorf("failed to initialize LogicalContainerNetwork reconciler: %w", logicalNetworkSetupErr)
		}
	}

	outputCleanupQueue := resiliency.NewWorkQueue(ctx, controllers.MaxConcurrentReconciles)
	if inclCtrl&LogicalProcessController != 0 {
		logicalProcessR := controllers.NewLogicalProcessReconciler(
			ctx, mgr.GetClient(), mgr.GetAPIReader(), log.WithName("LogicalProcessReconciler"), pe,
			outputCleanupQueue,
			controllers.LogicalProcessReconcilerConfig{
				StateStore: stateStore, ResourceLeaseOwner: leaseOwner,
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
		projectProcessR := controllers.NewProjectProcessReconciler(ctx, mgr.GetClient(), mgr.GetAPIReader(), log.WithName("ProjectProcessReconciler"), pe)
		if timingErr := projectProcessR.ConfigureReconciliationTiming(timing); timingErr != nil {
			return nil, nil, fmt.Errorf("failed to configure ProjectProcess reconciliation timing: %w", timingErr)
		}
		if setupErr := projectProcessR.SetupWithManager(mgr, instanceTag+"-ProjectProcessReconciler"); setupErr != nil {
			return nil, nil, fmt.Errorf("failed to initialize ProjectProcess reconciler: %w", setupErr)
		}
		projectContainerR := controllers.NewProjectContainerReconciler(ctx, mgr.GetClient(), mgr.GetAPIReader(), log.WithName("ProjectContainerReconciler"), pe, serverInfo.ContainerOrchestrator.Name())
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
			mgr.GetAPIReader(),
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
			mgr.GetAPIReader(),
			log.WithName("PhysicalContainerReconciler"),
			serverInfo.ContainerOrchestrator,
			pe,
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
		physicalProcessR := controllers.NewPhysicalProcessReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			log.WithName("PhysicalProcessReconciler"),
			pe,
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
			ctx, mgr.GetClient(), mgr.GetAPIReader(), log.WithName("PhysicalContainerExecReconciler"), serverInfo.ContainerOrchestrator,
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
			ctx, mgr.GetClient(), mgr.GetAPIReader(), log.WithName("LogicalContainerExecReconciler"),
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
			},
		)
		if err = volumeR.SetupWithManager(mgr, instanceTag+"-VolumeReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize ContainerVolume reconciler: %w", err)
		}
	}

	if inclCtrl&LogicalServiceController != 0 {
		logicalServiceR := controllers.NewLogicalServiceReconciler(ctx, mgr.GetClient(), mgr.GetAPIReader(), log.WithName("LogicalServiceReconciler"), nil)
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
				ProcessExecutor:               pe,
				AdditionalReconciliationDelay: controllers.TestDelay,
			},
		)
		if err = serviceR.SetupWithManager(mgr, instanceTag+"-ServiceReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize Service reconciler: %w", err)
		}
	}

	if inclCtrl&ContainerNetworkTunnelProxyController != 0 {
		tprOpts := controllers.ContainerNetworkTunnelProxyReconcilerConfig{
			ProcessExecutor:              pe,
			BuildContextDir:              sessionFolder,
			MakeTunnelControlClient:      dcptunproto.NewTunnelControlClient,
			MaxTunnelPreparationAttempts: 2,
		}

		tunnelProxyR := controllers.NewContainerNetworkTunnelProxyReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetAPIReader(),
			tprOpts,
			log.WithName("TunnelProxyReconciler"),
		)
		if err = tunnelProxyR.SetupWithManager(mgr, instanceTag+"-ContainerNetworkTunnelProxyReconciler"); err != nil {
			return nil, nil, fmt.Errorf("failed to initialize ContainerNetworkTunnelProxy reconciler: %w", err)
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

	teInfo := &AdvancedTestEnvironmentInfo{
		ProcessExecutor:             pe,
		TestProcessExecutableRunner: exeRunner,
		Log:                         log,
	}
	return serverInfo, teInfo, nil
}
