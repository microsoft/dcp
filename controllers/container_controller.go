/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package controllers

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"
	controller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	apiv1 "github.com/microsoft/dcp/api/v1"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/dcpproc"
	"github.com/microsoft/dcp/internal/health"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/internal/statestore"
	"github.com/microsoft/dcp/internal/templating"
	"github.com/microsoft/dcp/internal/termpty"
	"github.com/microsoft/dcp/internal/version"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/concurrency"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/logger"
	"github.com/microsoft/dcp/pkg/maps"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/pointers"
	"github.com/microsoft/dcp/pkg/ports"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/resiliency"
	"github.com/microsoft/dcp/pkg/slices"
)

const (
	DefaultMaxParallelContainerStarts uint8 = 6

	startupRetryDelay  = 1 * time.Second
	startupWithNoDelay = 0 * time.Second

	// How long the container orchestrator will wait for a container to stop before killing it
	stopContainerTimeoutSeconds = 10
	containerInspectionTimeout  = 6 * time.Second

	ownerKey             = ".metadata.controllerOwner" // client index key for controller-owned network connections
	dcpBuildLabel        = "com.microsoft.developer.usvc-dev.build"
	groupVersionLabel    = "com.microsoft.developer.usvc-dev.group-version"
	nameLabel            = "com.microsoft.developer.usvc-dev.name"
	uidLabel             = "com.microsoft.developer.usvc-dev.uid"
	lifecycleKeyLabel    = "com.microsoft.developer.usvc-dev.lifecycle-key"
	envLabel             = "com.microsoft.developer.usvc-dev.env"
	mountsLabel          = "com.microsoft.developer.usvc-dev.mountsLabel"
	portsLabel           = "com.microsoft.developer.usvc-dev.ports"
	createFilesLabel     = "com.microsoft.developer.usvc-dev.createFiles"
	pemCertificatesLabel = "com.microsoft.developer.usvc-dev.pemCertificates"
	imageLayersLabel     = "com.microsoft.developer.usvc-dev.imageLayers"
)

var (
	containerFinalizer string = fmt.Sprintf("%s/container-reconciler", apiv1.GroupVersion.Group)
	containerKind             = apiv1.GroupVersion.WithKind(reflect.TypeOf(apiv1.Container{}).Name())

	errInitialContainerNetworksNotReady = errors.New("initial container networks are not ready")

	containerStateInitializers = map[apiv1.ContainerState]containerStateInitializerFunc{
		apiv1.ContainerStateEmpty:            handleNewContainer,
		apiv1.ContainerStatePending:          handleNewContainer,
		apiv1.ContainerStateRuntimeUnhealthy: handleNewContainer,
		apiv1.ContainerStateBuilding:         ensureContainerBuildingState,
		apiv1.ContainerStateStarting:         ensureContainerStartingState,
		apiv1.ContainerStateNotFound:         handleNewContainer,
		apiv1.ContainerStateFailedToStart:    ensureContainerFailedToStartState,
		apiv1.ContainerStateRunning:          ensureContainerRunningState,
		apiv1.ContainerStatePaused:           ensureContainerRunningState,
		apiv1.ContainerStateExited:           ensureContainerExitedState,
		apiv1.ContainerStateUnknown:          ensureContainerUnknownState,
		apiv1.ContainerStateStopping:         ensureContainerStoppingState,
	}

	winNamedPipeRegex = regexp.MustCompile(`^(\\\\.pipe\\|//.pipe/)`)
)

type ContainerReconcilerConfig struct {
	MaxParallelContainerStarts      uint8
	ContainerStartupTimeoutOverride time.Duration
	StateStore                      *statestore.Store
	ResourceLeaseOwner              process.ProcessHandle
	ProcessExecutor                 process.Executor
	WorkloadID                      commonapi.WorkloadID
}

type containerStateInitializerFunc = stateInitializerFunc[
	apiv1.Container, *apiv1.Container,
	ContainerReconciler, *ContainerReconciler,
	apiv1.ContainerState,
	runningContainerData, *runningContainerData,
]

type runningContainersMap = ObjectStateMap[containerID, runningContainerData, *runningContainerData, *apiv1.Container]

type ContainerReconciler struct {
	*ReconcilerBase[apiv1.Container, *apiv1.Container]
	*ContainerWatcher[apiv1.Container]

	orchestrator containers.ContainerOrchestrator

	// A map that stores information about containers (the real things run by the container orchestrator).
	// It is searchable by Container object name (first key) or container ID (second key).
	// Usually both keys are valid, but when the container is starting, we do not have the real container ID yet,
	// so we use a "placeholder" random string that is replaced by real container ID once we know the container outcome.
	runningContainers *runningContainersMap

	// A WorkQueue used for building, starting and stopping containers,
	// which are long-running operations that we do in parallel, with limited concurrency.
	startupQueue *resiliency.WorkQueue

	// Health probe set used to execute health probes on containers.
	hpSet *health.HealthProbeSet
	// Channel used to receive health probe events
	healthProbeCh *concurrency.UnboundedChan[health.HealthProbeReport]

	// Lock to protect the reconciler data that requires synchronized access
	lock *sync.Mutex

	// Additional configuration for the reconciler
	config ContainerReconcilerConfig
}

func NewContainerReconciler(
	lifetimeCtx context.Context,
	client ctrl_client.Client,
	noCacheClient ctrl_client.Reader,
	log logr.Logger,
	orchestrator containers.ContainerOrchestrator,
	healthProbeSet *health.HealthProbeSet,
	config ContainerReconcilerConfig,
) *ContainerReconciler {
	lock := &sync.Mutex{}
	base := NewReconcilerBase[apiv1.Container](client, noCacheClient, log, lifetimeCtx)
	containerWatcher := NewContainerWatcher[apiv1.Container](orchestrator, lock, lifetimeCtx)

	r := ContainerReconciler{
		ReconcilerBase:    base,
		ContainerWatcher:  containerWatcher,
		orchestrator:      orchestrator,
		runningContainers: NewObjectStateMap[containerID, runningContainerData, *runningContainerData, *apiv1.Container](),
		startupQueue:      resiliency.NewWorkQueue(lifetimeCtx, config.MaxParallelContainerStarts),
		hpSet:             healthProbeSet,
		healthProbeCh:     concurrency.NewUnboundedChan[health.HealthProbeReport](lifetimeCtx),
		lock:              lock,
		config:            config,
	}
	containerWatcher.ProcessContainerEvent = r.processContainerEvent
	containerWatcher.ProcessNetworkEvent = r.processNetworkEvent

	go r.onShutdown()
	go r.handleHealthProbeResults()
	_, subErr := r.hpSet.Subscribe(r.healthProbeCh.In, containerKind)
	if subErr != nil {
		// Should never happen
		log.Error(subErr, "Could not subscribe to health probe results, the health of Containers will never be correctly reported")
	}

	return &r
}

func (r *ContainerReconciler) SetupWithManager(mgr ctrl.Manager, name string) error {
	// Setup a client side index to allow quickly finding all ContainerNetworkConnections owned by a Container.
	// Behind the scenes this is using listers and informers to keep an index on an internal cache owned by
	// the Manager up to date.
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &apiv1.ContainerNetworkConnection{}, ownerKey, func(rawObj ctrl_client.Object) []string {
		cnc := rawObj.(*apiv1.ContainerNetworkConnection)
		owner := metav1.GetControllerOf(cnc)

		if owner == nil {
			return nil
		}

		// Ignore any ContainerNetworkConnections that aren't owned by a Container
		if owner.APIVersion != apiv1.GroupVersion.String() || owner.Kind != "Container" {
			return nil
		}

		return []string{owner.Name}
	}); err != nil {
		r.Log.Error(err, "Failed to create index for ContainerNetworkConnection", "IndexField", ownerKey)
		return err
	}
	if indexErr := setupServiceProducerIndex(mgr, &apiv1.Container{}); indexErr != nil {
		r.Log.Error(indexErr, "Failed to create index for Container", "IndexField", serviceProducerServicesKey)
		return indexErr
	}

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: MaxConcurrentReconciles}).
		For(&apiv1.Container{}).
		Owns(&apiv1.Endpoint{}).
		Owns(&apiv1.ContainerNetworkConnection{}).
		Watches(&apiv1.Service{}, handler.EnqueueRequestsFromMapFunc(requestServiceProducers(r.Client, &apiv1.ContainerList{}, r.Log)),
			builder.WithPredicates(serviceCreated)).
		WatchesRawSource(r.GetReconciliationEventSource()).
		Named(name).
		Complete(r)
}

func (r *ContainerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reader, log := r.StartReconciliation(req)

	if ctx.Err() != nil {
		log.V(1).Info("Request context expired, nothing to do...")
		return ctrl.Result{}, nil
	}

	container := apiv1.Container{}
	err := reader.Get(ctx, req.NamespacedName, &container)

	if err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info("The Container object was not found")
			getNotFoundCounter.Add(ctx, 1)
			return ctrl.Result{}, nil
		} else {
			log.Error(err, "Failed to Get() the Container object")
			getFailedCounter.Add(ctx, 1)
			return ctrl.Result{}, err
		}
	} else {
		getSucceededCounter.Add(ctx, 1)
	}

	log = log.WithValues(logger.RESOURCE_LOG_STREAM_ID, container.GetResourceId())

	if container.Status.ContainerID != "" {
		log = log.WithValues("ContainerID", GetShortId(container.Status.ContainerID))
	}

	if container.Status.ContainerName != "" {
		log = log.WithValues("ContainerName", container.Status.ContainerName)
	} else if strings.TrimSpace(container.Spec.ContainerName) != "" {
		log = log.WithValues("ContainerName", strings.TrimSpace(container.Spec.ContainerName))
	}

	r.runningContainers.RunDeferredOps(req.NamespacedName, &container)

	var change objectChange
	patch := ctrl_client.MergeFromWithOptions(container.DeepCopy(), ctrl_client.MergeFromWithOptimisticLock{})

	// Check for deletion first; it trumps all other types of state changes.
	if container.DeletionTimestamp != nil && !container.DeletionTimestamp.IsZero() {
		change = r.handleDeletionRequest(ctx, &container, log)
	} else if change = ensureFinalizer(&container, containerFinalizer, log); change != noChange {
		// If we need to put the finalizer on the Container object, we'll do any additional changes during next reconciliation.
	} else {
		change = r.manageContainer(ctx, &container, log)
	}

	additionalReconcileDelay := StandardDelay
	if container.Status.State == apiv1.ContainerStateRuntimeUnhealthy {
		additionalReconcileDelay = LongDelay
	} else if _, rcd := r.runningContainers.BorrowByNamespacedName(container.NamespacedName()); rcd != nil &&
		errors.Is(rcd.startupError, statestore.ErrPortReservationHeld) {
		additionalReconcileDelay = LongDelay
	}

	result, saveErr := r.SaveChangesWithDelay(ctx, &container, patch, change, additionalReconcileDelay, nil, log)
	return result, saveErr
}

func (r *ContainerReconciler) manageContainer(ctx context.Context, container *apiv1.Container, log logr.Logger) objectChange {
	targetContainerState := container.Status.State
	_, rcd := r.runningContainers.BorrowByNamespacedName(container.NamespacedName())
	if rcd != nil {
		// In-memory container state is not subject to issues related to caching and
		// status updates failed due to conflict, so it is fresher and has precedence.
		targetContainerState = rcd.containerState
	}

	// Even if the new container state is (as it is usually the case) the same as the target state,
	// we still want to run the state handler to ensure that the Container object Status,
	// and the real-world resources associated with the Container object, are up to date.
	initalizer := getStateInitializer(containerStateInitializers, targetContainerState, log)
	change := initalizer(ctx, r, container, targetContainerState, rcd, log)

	if rcd != nil {
		r.runningContainers.Update(container.NamespacedName(), containerID(rcd.containerID), rcd)
	}

	return change
}

func (r *ContainerReconciler) handleDeletionRequest(ctx context.Context, container *apiv1.Container, log logr.Logger) objectChange {
	_, rcd := r.runningContainers.BorrowByNamespacedName(container.NamespacedName())

	var change objectChange

	switch {
	case rcd == nil:
		if container.Spec.EffectiveMode() == apiv1.ContainerModeCleanup && container.Status.State != apiv1.ContainerStateNotFound {
			log.V(1).Info("Container is being deleted, resolving cleanup target before deleting finalizer")
			return handleNewContainer(ctx, r, container, apiv1.ContainerStateEmpty, nil, log) | additionalReconciliationNeeded
		}

		log.V(1).Info("Container is being deleted (deleting finalizer only)...")
		releaseWorkloadPortReservations(ctx, container.UID, log)
		change = deleteFinalizer(container, containerFinalizer, log)

	case rcd.containerState == apiv1.ContainerStateBuilding || rcd.containerState == apiv1.ContainerStateStarting || rcd.containerState == apiv1.ContainerStateStopping:
		log.V(1).Info("Container is being deleted, waiting for it to exit transient state...", "CurrentState", rcd.containerState)
		change = r.manageContainer(ctx, container, log)

	case (rcd.containerState == apiv1.ContainerStateRunning || rcd.containerState == apiv1.ContainerStatePaused) && container.Spec.EffectiveMode().ShouldDeleteContainer():
		log.V(1).Info("Container is being deleted, but it needs to be stopped first...", "CurrentState", rcd.containerState)
		rcd.containerState = apiv1.ContainerStateStopping
		stoppingInitializer := getStateInitializer(containerStateInitializers, apiv1.ContainerStateStopping, log)
		change = stoppingInitializer(ctx, r, container, apiv1.ContainerStateStopping, rcd, log)
		r.runningContainers.Update(container.NamespacedName(), rcd.containerID, rcd)

	default:
		log.V(1).Info("Container is being deleted (in initial or final state; releasing resources and deleting finalizer)...", "CurrentState", rcd.containerState)
		r.cleanupContainerResources(ctx, container, rcd, log)
		change = deleteFinalizer(container, containerFinalizer, log)
		r.runningContainers.DeleteByNamespacedName(container.NamespacedName())
	}

	return change
}

// STATE INITIALIZER FUNCTIONS

func handleNewContainer(
	ctx context.Context,
	r *ContainerReconciler,
	container *apiv1.Container,
	_ apiv1.ContainerState,
	_ *runningContainerData,
	log logr.Logger,
) objectChange {
	change := noChange

	status := r.orchestrator.CheckStatus(ctx, containers.CachedRuntimeStatusAllowed)
	if !status.IsHealthy() {
		// If the runtime isn't healthy, we will attempt to start the container later (in case the runtime recovers).
		log.V(1).Info("Container runtime is not healthy, retrying reconciliation later...")
		return r.setContainerState(container, apiv1.ContainerStateRuntimeUnhealthy)
	}

	effectiveMode := container.Spec.EffectiveMode()
	if effectiveMode == apiv1.ContainerModePersistent {
		leaseErr := r.acquirePersistentContainerResourceLease(ctx, container, log)
		if leaseErr != nil {
			if !errors.Is(leaseErr, statestore.ErrResourceLeaseHeld) {
				log.Error(leaseErr, "Could not acquire persistent container resource lease")
				return r.setContainerState(container, apiv1.ContainerStateFailedToStart)
			}
			return change | additionalReconciliationNeeded
		}

	}

	if effectiveMode.ShouldReuseExisting() {
		// Check for an existing container
		inspected, inspectedErr := inspectContainerIfExists(ctx, r.orchestrator, container.Spec.ContainerName)
		if inspectedErr != nil && !errors.Is(inspectedErr, containers.ErrNotFound) {
			log.Error(inspectedErr, "Could not inspect existing container")
			return change | additionalReconciliationNeeded
		}

		if inspected != nil {
			log = log.WithValues("ContainerID", GetShortId(inspected.Id))

			if container.Spec.Stop {
				stopRcd := newRunningContainerData(container)
				stopRcd.updateFromInspectedContainer(inspected)
				stopRcd.ensureStartupLogFiles(container, log)
				if !inspected.StartedAt.IsZero() {
					stopRcd.startAttemptFinishedAt = metav1.NewMicroTime(inspected.StartedAt)
				}

				r.runningContainers.Store(container.NamespacedName(), stopRcd.containerID, stopRcd)
				r.EnsureContainerWatchForResource(container.UID, log)
				_ = r.releasePersistentContainerResourceLease(ctx, container, log, false)

				if inspected.Status == containers.ContainerStatusRunning ||
					inspected.Status == containers.ContainerStatusPaused ||
					inspected.Status == containers.ContainerStatusRestarting {
					stopRcd.containerState = apiv1.ContainerStateStopping
					return change | ensureContainerStoppingState(ctx, r, container, apiv1.ContainerStateStopping, stopRcd, log)
				}

				stopRcd.containerState = apiv1.ContainerStateExited
				change |= stopRcd.applyTo(container, log)
				r.disableEndpointsAndHealthProbes(ctx, container, stopRcd, log)
				return change
			}

			// Produce a candidate RCD; this will only be persisted if we find an existing valid container.
			rcd := newRunningContainerData(container)

			if effectiveMode.ShouldCreateIfMissing() {
				// We compute the effective environment and invocation args here because we need them
				// to generate a stable lifecycle key.
				envErr := r.computeEffectiveEnvironment(ctx, container, rcd, log)
				if envErr != nil {
					if templating.IsTransientTemplateError(envErr) {
						log.Info("Could not compute effective environment for the Container, retrying startup...", "Cause", envErr.Error())
						return change | additionalReconciliationNeeded
					} else {
						log.Error(envErr, "Could not compute effective environment for the Container")
						_ = r.releasePersistentContainerResourceLease(ctx, container, log, false)
						return r.setContainerState(container, apiv1.ContainerStateFailedToStart)
					}
				}

				invocErr := r.computeEffectiveInvocationArgs(ctx, container, rcd, log)
				if invocErr != nil {
					if templating.IsTransientTemplateError(invocErr) {
						log.Info("Could not compute effective invocation arguments for the Container, retrying startup...", "Cause", invocErr.Error())
						return change | additionalReconciliationNeeded
					} else {
						log.Error(invocErr, "Could not compute effective invocation arguments for the Container")
						_ = r.releasePersistentContainerResourceLease(ctx, container, log, false)
						return r.setContainerState(container, apiv1.ContainerStateFailedToStart)
					}
				}

				lifecycleKey, hasDefaultLifecycleKey, hashErr := rcd.runSpec.GetLifecycleKey()
				if hashErr != nil {
					log.Error(hashErr, "Could not calculate lifecycle key")
					return change | additionalReconciliationNeeded
				}

				if container.Status.LifecycleKey == "" {
					container.Status.LifecycleKey = lifecycleKey
					change |= statusChanged
				}

				_, dcpManaged := inspected.Labels[dcpBuildLabel]
				oldLifecycleKey, found := inspected.Labels[lifecycleKeyLabel]
				if dcpManaged && ((found && oldLifecycleKey != lifecycleKey) || (!found && lifecycleKey != "")) {
					// We need to recreate this DCP managed container because the lifecycle key has changed
					if hasDefaultLifecycleKey {
						mounts, ports, env, other := calculatePersistentContainerChanges(rcd, inspected)
						log.Info("Found existing Container, but calculated lifecycle key doesn't match", "OldLifecycleKey", oldLifecycleKey, "NewLifecycleKey", lifecycleKey, "MountChanges", mounts, "PortChanges", ports, "EnvChanges", env, "OtherChanges", other)
					} else {
						log.Info("Found existing Container, but custom lifecycle key doesn't match", "OldLifecycleKey", oldLifecycleKey, "NewLifecycleKey", lifecycleKey)
					}
				} else if dcpManaged && inspected.Status != containers.ContainerStatusRunning {
					log.V(1).Info("Found existing Container that is not running", "ContainerStatus", inspected.Status)
				} else {
					return change | r.adoptExistingContainer(ctx, container, rcd, inspected, log)
				}
			} else {
				return change | r.adoptExistingContainer(ctx, container, rcd, inspected, log)
			}

			if container.ShouldStart() && effectiveMode.ShouldCreateIfMissing() {
				log.V(1).Info("Removing existing container")
				if removeErr := r.removeExistingContainer(ctx, containerID(inspected.Id), inspected, log); removeErr != nil {
					log.Error(removeErr, "Could not remove existing container")
					return change | additionalReconciliationNeeded
				}
				if resourceKey := containerPortResourceKey(container); resourceKey != "" {
					releaseReplacedPortReservations(ctx, resourceKey, log)
				}
			}
		}
	}

	if !effectiveMode.ShouldCreateIfMissing() {
		_ = r.releasePersistentContainerResourceLease(ctx, container, log, false)
		return change | r.setContainerState(container, apiv1.ContainerStateNotFound) | additionalReconciliationNeeded
	}

	if !container.ShouldStart() {
		// We should wait to create a container until the user clears Start = false
		log.V(1).Info("Waiting for the container to be started")
		_ = r.releasePersistentContainerResourceLease(ctx, container, log, false)
		return change
	}

	if container.Spec.Stop {
		// The container was created with an inconsistent desired state: start it and stop it at the same time.
		return r.setContainerState(container, apiv1.ContainerStateFailedToStart)
	}

	if container.Spec.Build != nil {
		// Container has a build context, so need to build it first.
		return change | r.setContainerState(container, apiv1.ContainerStateBuilding)
	} else {
		// Initiate startup sequence.
		return change | r.setContainerState(container, apiv1.ContainerStateStarting)
	}
}

func (r *ContainerReconciler) adoptExistingContainer(
	ctx context.Context,
	container *apiv1.Container,
	rcd *runningContainerData,
	inspected *containers.InspectedContainer,
	log logr.Logger,
) objectChange {
	log.Info("Found existing Container")

	rcd.updateFromInspectedContainer(inspected)
	r.runContainerLifecycleMonitor(rcd, log)

	rcd.ensureStartupLogFiles(container, log)
	rcd.startAttemptFinishedAt = metav1.NewMicroTime(inspected.StartedAt)
	rcd.containerState = apiv1.ContainerStateRunning

	r.runningContainers.Store(container.NamespacedName(), rcd.containerID, rcd)
	r.EnsureContainerWatchForResource(container.UID, log)

	change := rcd.applyTo(container, log)

	_ = r.releasePersistentContainerResourceLease(ctx, container, log, false)
	return change | r.setContainerState(container, apiv1.ContainerStateRunning)
}

func ensureContainerBuildingState(
	ctx context.Context,
	r *ContainerReconciler,
	container *apiv1.Container,
	_ apiv1.ContainerState,
	rcd *runningContainerData,
	log logr.Logger,
) objectChange {
	change := r.setContainerState(container, apiv1.ContainerStateBuilding)

	if rcd == nil {
		// This is a brand new Container and we need to build it.
		if leaseErr := r.verifyPersistentContainerResourceLeaseHeld(ctx, container, log); leaseErr != nil {
			return r.setContainerState(container, apiv1.ContainerStateFailedToStart)
		}

		rcd = newRunningContainerData(container)
		rcd.containerState = apiv1.ContainerStateBuilding
		rcd.ensureStartupLogFiles(container, log)
		r.EnsureContainerWatchForResource(container.UID, log)

		log.V(1).Info("Scheduling image build")
		err := r.startupQueue.Enqueue(r.buildImageWithOrchestrator(container, rcd.Clone(), log))
		if err != nil {
			log.Error(err, "Image was not built, possibly because the workload is shutting down")
			_ = r.releasePersistentContainerResourceLease(ctx, container, log, false)
			rcd.containerState = apiv1.ContainerStateFailedToStart
			rcd.startupError = err
			rcd.startAttemptFinishedAt = metav1.NowMicro()
		}

		r.runningContainers.Store(container.NamespacedName(), rcd.containerID, rcd)
		change |= statusChanged
	}

	// The attempt to build the container is generally asynchronous, but it may fail or succeed immediately.
	// The former could be due to some non-transient error from the container orchestrator.
	// The latter could be because we are dealing with a persistent Container and we found a matching, existing container resource.
	// Either way, even if we are just waiting for the container to build, the Status of the Container object may be stale.
	// It might be just a caching issue, but it also might be because of a write conflict during last update,
	// so we need to make sure it is what it should be.
	// Bottom line we always want to apply the changes to the Container object.
	change |= rcd.applyTo(container, log)

	return change
}

func ensureContainerStartingState(
	ctx context.Context,
	r *ContainerReconciler,
	container *apiv1.Container,
	_ apiv1.ContainerState,
	rcd *runningContainerData,
	log logr.Logger,
) objectChange {
	change := r.setContainerState(container, apiv1.ContainerStateStarting)

	switch {
	case rcd == nil:
		// This is brand new Container and we need to start it.
		rcd = newRunningContainerData(container)
		rcd.containerState = apiv1.ContainerStateStarting
		rcd.ensureStartupLogFiles(container, log)

		r.runningContainers.Store(container.NamespacedName(), rcd.containerID, rcd.Clone())
		r.EnsureContainerWatchForResource(container.UID, log)
		r.scheduleContainerCreation(ctx, container, rcd, log, startupWithNoDelay)

		// We need to update the runningContainers map with the new data here
		// because the caller did not have a runningContainerData instance.
		_ = r.runningContainers.Update(container.NamespacedName(), rcd.containerID, rcd)

		change |= statusChanged

	case !rcd.startupAttempted:
		// We haven't attempted to start the Container yet (likely we're here after build completed).

		rcd.ensureStartupLogFiles(container, log)

		r.scheduleContainerCreation(ctx, container, rcd, log, startupWithNoDelay)
		change |= statusChanged

	case templating.IsTransientTemplateError(rcd.startupError), errors.Is(rcd.startupError, statestore.ErrResourceLeaseHeld),
		errors.Is(rcd.startupError, errInitialContainerNetworksNotReady), errors.Is(rcd.startupError, statestore.ErrPortReservationHeld):
		// Retry startup after a transient error, while another DCP instance is creating the persistent container,
		// or while another DCP instance holds a fixed host port.

		if !container.DeletionTimestamp.IsZero() {
			log.Info("Container is being deleted while waiting for startup dependencies, aborting startup", "Cause", rcd.startupError.Error())
			_ = r.releasePersistentContainerResourceLease(ctx, container, log, false)
			rcd.containerState = apiv1.ContainerStateFailedToStart
			change |= additionalReconciliationNeeded
			break
		}

		retryDelay := startupRetryDelay
		if errors.Is(rcd.startupError, statestore.ErrPortReservationHeld) {
			// Another instance usually holds the port for a while, so retry no sooner than the long reconciliation delay.
			if time.Now().Before(rcd.startAttemptFinishedAt.Add(r.ReconciliationDelay(LongDelay))) {
				change |= additionalReconciliationNeeded
				break
			}
			log.Info("Retrying Container startup after a fixed host port was reserved by another DCP instance", "Cause", rcd.startupError.Error())
			retryDelay = startupWithNoDelay
		}

		rcd.startupError = nil
		rcd.startAttemptFinishedAt = metav1.MicroTime{}
		rcd.containerName = ""

		r.scheduleContainerCreation(ctx, container, rcd, log, retryDelay)
		change |= statusChanged

	}

	// The attempt to start the container is generally asynchronous, but it may fail or succeed immediately.
	// The former could be due to some non-transient error from the container orchestrator.
	// The latter could be because we are dealing with a persistent Container and we found a matching, existing container resource.
	// Either way, even if we are just waiting for the container to start, the Status of the Container object may be stale.
	// It might be just a caching issue, but it also might be because of a write conflict during last update,
	// so we need to make sure it is what it should be.
	// Bottom line we always want to apply the changes to the Container object.
	change |= rcd.applyTo(container, log)

	return change
}

func ensureContainerFailedToStartState(
	ctx context.Context,
	r *ContainerReconciler,
	container *apiv1.Container,
	_ apiv1.ContainerState,
	rcd *runningContainerData,
	log logr.Logger,
) objectChange {
	change := r.setContainerState(container, apiv1.ContainerStateFailedToStart)

	if rcd == nil {
		// Can happen if the container was created with Spec.Stop = true
		if container.Status.FinishTimestamp.IsZero() {
			container.Status.FinishTimestamp = metav1.NowMicro()
			change |= statusChanged
		}
	} else {
		change |= rcd.applyTo(container, log)
		rcd.closeStartupLogFiles(log)

		// The process of connecting the container to desired network(s) begins before startup attempt,
		// so we need to update the Container.Status accordingly even if the container failed to start.
		if rcd.hasValidContainerID() && container.Spec.Networks != nil {
			connectedNetworks, networkRelatedChange := r.handleContainerNetworkConnections(ctx, container, nil, rcd, log)
			change |= networkRelatedChange
			if networkRelatedChange&statusChanged != 0 {
				container.Status.Networks = connectedNetworks
			}
		}
	}

	releaseWorkloadPortReservations(ctx, container.UID, log)
	return change
}

// Handles both Running and Paused states.
func ensureContainerRunningState(
	ctx context.Context,
	r *ContainerReconciler,
	container *apiv1.Container,
	desiredState apiv1.ContainerState,
	rcd *runningContainerData,
	log logr.Logger,
) objectChange {
	if rcd == nil {
		// Should never happen--the runningContainers map should have the data about the Container object.
		log.Error(fmt.Errorf("the data about the container resource is missing (current container state is '%s')", desiredState), "")
		return ensureContainerUnknownState(ctx, r, container, desiredState, nil, log)
	}

	log.V(1).Info("Inspecting container resource...")
	inspected, err := inspectContainer(ctx, r.orchestrator, string(rcd.containerID))
	if err != nil {
		if errors.Is(err, containers.ErrNotFound) {
			log.Info("Container resource not found, assuming it was removed...")
			return ensureContainerUnknownState(ctx, r, container, desiredState, rcd, log)
		} else {
			log.Info("Container resource could not be inspected", "Error", err.Error())
			// Could be a transient error, so for know we keep the rest of the status as-is.
			// Don't try to reconcile again unconditionally (that might result in an infinite loop),
			// but instead wait for another event from the container watcher.
			return noChange
		}
	}

	// We're able to inspect the container, so we can update the runningContainerData.
	// This lets us reconcile against the latest container state
	rcd.updateFromInspectedContainer(inspected)
	change := noChange

	if container.Spec.Stop {
		// Start the stopping sequence
		rcd.containerState = apiv1.ContainerStateStopping
		change |= r.setContainerState(container, apiv1.ContainerStateStopping)
		return change
	}

	if desiredState != apiv1.ContainerStateRunning {
		r.disableEndpointsAndHealthProbes(ctx, container, rcd, log)
	} else {
		if inspected.Status != containers.ContainerStatusRunning {
			log.V(1).Info("Container is not running, delaying Endpoint creation...")
			change |= additionalReconciliationNeeded
		} else {
			change |= r.enableEndpointsAndHealthProbes(ctx, container, rcd, inspected, log)
		}
	}

	change |= rcd.applyTo(container, log)

	if container.Spec.Networks != nil {
		connectedNetworks, networkRelatedChange := r.handleContainerNetworkConnections(ctx, container, inspected, rcd, log)
		change |= networkRelatedChange
		if networkRelatedChange&statusChanged != 0 {
			container.Status.Networks = connectedNetworks
		}
	}

	return change
}

func ensureContainerExitedState(ctx context.Context,
	r *ContainerReconciler,
	container *apiv1.Container,
	_ apiv1.ContainerState,
	rcd *runningContainerData,
	log logr.Logger,
) objectChange {
	change := r.setContainerState(container, apiv1.ContainerStateExited)

	if rcd == nil {
		// Should never happen--the runningContainers map should have the data about the Container object.
		log.Error(fmt.Errorf("the data about the container resource is missing (current container state is '%s')", apiv1.ContainerStateExited), "")
		return ensureContainerUnknownState(ctx, r, container, apiv1.ContainerStateUnknown, nil, log)
	}

	rcd.closeStartupLogFiles(log)
	rcd.closeTerminalResources(ctx, r.config.ProcessExecutor, log)
	r.disableEndpointsAndHealthProbes(ctx, container, rcd, log)
	releaseWorkloadPortReservations(ctx, container.UID, log)

	log.V(1).Info("Inspecting container resource...")
	inspected, err := inspectContainer(ctx, r.orchestrator, string(rcd.containerID))
	if err != nil {
		log.Info("Container resource could not be inspected, might have been removed...", "Error", err.Error())
		return change // Best effort--skipping the rest.
	}

	rcd.updateFromInspectedContainer(inspected)
	change |= rcd.applyTo(container, log)

	if container.Spec.Networks != nil {
		connectedNetworks, networkRelatedChange := r.handleContainerNetworkConnections(ctx, container, inspected, rcd, log)
		change |= networkRelatedChange
		if networkRelatedChange&statusChanged != 0 {
			container.Status.Networks = connectedNetworks
		}
	}

	return change
}

func ensureContainerUnknownState(
	ctx context.Context,
	r *ContainerReconciler,
	container *apiv1.Container,
	_ apiv1.ContainerState,
	rcd *runningContainerData,
	log logr.Logger,
) objectChange {
	change := r.setContainerState(container, apiv1.ContainerStateUnknown)
	if change != noChange {
		log.Error(fmt.Errorf("the state of the Container became undetermined"), "")
	}
	if container.Status.FinishTimestamp.IsZero() {
		container.Status.FinishTimestamp = metav1.NowMicro()
		change |= statusChanged
	}

	if len(container.Status.Networks) > 0 {
		container.Status.Networks = nil
		change |= statusChanged
	}

	// We do not really know what has happened to the container, so we clean up DCP-managed resources here,
	// and do best-effort clean up of orchestrator-managed resources when the Container object is deleted,
	// or when DCP is shutting down.
	r.cleanupDcpContainerResources(ctx, container, log)
	// Claims express intended use, so an undetermined container releases them like any other final state.
	releaseWorkloadPortReservations(ctx, container.UID, log)
	if rcd != nil {
		rcd.containerState = apiv1.ContainerStateUnknown
		rcd.closeStartupLogFiles(log)
		rcd.closeTerminalResources(ctx, r.config.ProcessExecutor, log)
	}

	return change
}

func ensureContainerStoppingState(
	ctx context.Context,
	r *ContainerReconciler,
	container *apiv1.Container,
	_ apiv1.ContainerState,
	rcd *runningContainerData,
	log logr.Logger,
) objectChange {
	change := r.setContainerState(container, apiv1.ContainerStateStopping)

	if rcd == nil {
		// Should never happen--the runningContainers map should have the data about the Container object.
		log.Error(fmt.Errorf("the data about the container resource is missing (current container state is '%s')", apiv1.ContainerStateStopping), "")
		return ensureContainerUnknownState(ctx, r, container, apiv1.ContainerStateUnknown, nil, log)
	}

	rcd.closeStartupLogFiles(log)

	if !rcd.stopAttemptInitiated {
		rcd.stopAttemptInitiated = true
		err := r.startupQueue.Enqueue(r.stopContainerFunc(container, rcd.Clone(), log))
		if err != nil {
			log.Error(err, "Could not stop the container")
			change |= ensureContainerUnknownState(ctx, r, container, apiv1.ContainerStateUnknown, rcd, log)
			return change
		}
	}

	change |= rcd.applyTo(container, log)
	r.disableEndpointsAndHealthProbes(ctx, container, rcd, log)
	return change
}

// CONTAINER START/STOP HELPER METHODS

// Stops the container resource. If the container resource is already in one of the "effectively stopped"
// states (Exited, Stopped, or Dead), the method does nothing and returns no error.
// Returns containers.ErrNotFound if the container resource was not found.
// Returns an error if the container resource could not be stopped.
// On success, the most recent inspected container data is returned (nil if the container is gone).
func (r *ContainerReconciler) stopContainerIfNecessary(
	ctx context.Context,
	containerID containerID,
	inspected *containers.InspectedContainer,
	log logr.Logger,
) (*containers.InspectedContainer, error) {
	needsStopping := func() bool {
		if inspected == nil {
			return true // Assume the container needs stopping, worst case the stop attempt will fail/time out.
		}
		return inspected.Status == containers.ContainerStatusRunning ||
			inspected.Status == containers.ContainerStatusPaused ||
			inspected.Status == containers.ContainerStatusRestarting
	}

	if inspected == nil {
		var inspectErr error
		inspected, inspectErr = inspectContainer(ctx, r.orchestrator, string(containerID))
		if inspectErr != nil {
			if errors.Is(inspectErr, containers.ErrNotFound) {
				log.Info("Container resource not found, assuming it was removed... ")
				return nil, containers.ErrNotFound
			}
		}
	}

	if needsStopping() {
		log.V(1).Info("Calling container orchestrator to stop the existing container...")
		stopInspected, stopErr := stopContainer(ctx, r.orchestrator, string(containerID))
		if stopErr != nil {
			log.Error(stopErr, "Could not stop the running container")
			return nil, stopErr
		}
		if stopInspected != nil {
			inspected = stopInspected
		}
	}

	return inspected, nil
}

func createContainerOptionsFromV1Spec(spec apiv1.ContainerSpec) containers.CreateContainerOptions {
	return containers.CreateContainerOptions{
		Image:          spec.Image,
		Entrypoint:     spec.Command,
		Command:        spec.Args,
		Env:            spec.Env,
		EnvFiles:       spec.EnvFiles,
		Ports:          v1PortsToCreateContainerPorts(spec.Ports),
		VolumeMounts:   v1VolumeMountsToCreateContainerVolumeMounts(spec.VolumeMounts),
		Labels:         v1LabelsToMap(spec.Labels),
		RestartPolicy:  containers.ContainerRestartPolicy(spec.RestartPolicy),
		PullPolicy:     containers.ImagePullPolicy(spec.PullPolicy),
		RunArgs:        spec.RunArgs,
		AttachTerminal: spec.Terminal != nil,
	}
}

func v1LabelsToMap(labels []apiv1.ContainerLabel) map[string]string {
	return maps.SliceToMap(labels, func(label apiv1.ContainerLabel) (string, string) {
		return label.Key, label.Value
	})
}

func v1PortsToCreateContainerPorts(ports []apiv1.ContainerPort) []containers.CreateContainerPort {
	return slices.Map[containers.CreateContainerPort](ports, func(port apiv1.ContainerPort) containers.CreateContainerPort {
		return containers.CreateContainerPort{
			HostPort:      port.HostPort,
			ContainerPort: port.ContainerPort,
			Protocol:      string(port.Protocol),
			HostIP:        port.HostIP,
		}
	})
}

func v1VolumeMountsToCreateContainerVolumeMounts(mounts []apiv1.VolumeMount) []containers.CreateContainerVolumeMount {
	retval := make([]containers.CreateContainerVolumeMount, len(mounts))
	for i, mount := range mounts {
		retval[i] = containers.CreateContainerVolumeMount{
			Type:     containers.VolumeMountType(mount.Type),
			Source:   mount.Source,
			Target:   mount.Target,
			ReadOnly: mount.ReadOnly,
		}
	}
	return retval
}

func v1BuildContextToContainerBuildContext(build *apiv1.ContainerBuildContext) *containers.ContainerBuildContext {
	if build == nil {
		return nil
	}

	return &containers.ContainerBuildContext{
		Context:    build.Context,
		Dockerfile: build.Dockerfile,
		Tags:       build.Tags,
		Args:       build.Args,
		Secrets: slices.Map[containers.ContainerBuildSecret](build.Secrets, func(secret apiv1.ContainerBuildSecret) containers.ContainerBuildSecret {
			return containers.ContainerBuildSecret{
				Type:   containers.BuildSecretType(secret.Type),
				ID:     secret.ID,
				Source: secret.Source,
				Value:  secret.Value,
			}
		}),
		Stage:    build.Stage,
		Labels:   v1LabelsToMap(build.Labels),
		Platform: build.Platform,
	}
}

func v1ImageLayersToContainerImageLayers(layers []apiv1.ImageLayer) []containers.ImageLayer {
	return slices.Map[containers.ImageLayer](layers, func(layer apiv1.ImageLayer) containers.ImageLayer {
		return containers.ImageLayer{
			Digest:      layer.Digest,
			Source:      layer.Source,
			SHA256:      layer.SHA256,
			RawContents: layer.RawContents,
		}
	})
}

func v1FileSystemEntriesToContainerFileSystemEntries(entries []apiv1.FileSystemEntry) []containers.FileSystemEntry {
	return slices.Map[containers.FileSystemEntry](entries, func(entry apiv1.FileSystemEntry) containers.FileSystemEntry {
		return containers.FileSystemEntry{
			Type:            containers.FileSystemEntryType(entry.Type),
			Name:            entry.Name,
			Owner:           entry.Owner,
			Group:           entry.Group,
			Mode:            entry.Mode,
			Source:          entry.Source,
			Target:          entry.Target,
			Contents:        entry.Contents,
			RawContents:     entry.RawContents,
			ContinueOnError: entry.ContinueOnError,
			Entries:         v1FileSystemEntriesToContainerFileSystemEntries(entry.Entries),
		}
	})
}

func (r *ContainerReconciler) removeExistingContainer(
	ctx context.Context,
	containerID containerID,
	inspected *containers.InspectedContainer,
	log logr.Logger,
) error {
	_, stopErr := r.stopContainerIfNecessary(ctx, containerID, inspected, log)
	if errors.Is(stopErr, containers.ErrNotFound) {
		// Already logged (at info level) by stopExistingContainer()
		return nil // Nothing to do
	}

	// Try to remove the container even if stop error occurred.
	removeErr := removeContainer(ctx, r.orchestrator, string(containerID))
	if removeErr != nil {
		// Log any unexpected error, but attempt to continue with creation of the new container
		log.Error(removeErr, "Could not remove the running container")
		return removeErr
	}

	return nil
}

// Schedules creation of a container resource. If Container is persistent, it will attempt to find and reuse an existing container.
func (r *ContainerReconciler) scheduleContainerCreation(
	ctx context.Context,
	container *apiv1.Container,
	rcd *runningContainerData,
	log logr.Logger,
	delay time.Duration,
) {
	containerName := strings.TrimSpace(container.Spec.ContainerName)

	rcd.startupAttempted = true

	if leaseErr := r.verifyPersistentContainerResourceLeaseHeld(ctx, container, log); leaseErr != nil {
		rcd.startupError = leaseErr
		rcd.startAttemptFinishedAt = metav1.NowMicro()
		rcd.containerState = apiv1.ContainerStateFailedToStart
		return
	}

	log.V(1).Info("Scheduling container start", "Image", container.SpecifiedImageNameOrDefault())

	if containerName == "" {
		uniqueContainerName, _, err := MakeUniqueName(container.Name)
		if err != nil {
			log.Error(err, "Could not generate a unique container name")
			_ = r.releasePersistentContainerResourceLease(ctx, container, log, false)
			rcd.containerState = apiv1.ContainerStateFailedToStart
			rcd.startupError = err
			rcd.startAttemptFinishedAt = metav1.NowMicro()
			return
		}

		containerName = uniqueContainerName

		log = log.WithValues("ContainerName", containerName)
	}

	err := r.startupQueue.Enqueue(r.startContainerWithOrchestrator(container, rcd.Clone(), containerName, log, delay))
	if err != nil {
		log.Error(err, "Container was not started, probably because the workload is shutting down")
		_ = r.releasePersistentContainerResourceLease(ctx, container, log, false)
		rcd.containerState = apiv1.ContainerStateFailedToStart
		rcd.startupError = err
		rcd.startAttemptFinishedAt = metav1.NowMicro()
	}
}

func (r *ContainerReconciler) getInitialCreateContainerNetworks(
	ctx context.Context,
	container *apiv1.Container,
	runSpec *apiv1.ContainerSpec,
	log logr.Logger,
) ([]containers.CreateContainerNetworkOptions, bool, error) {
	if runSpec.Networks == nil {
		return nil, true, nil
	}

	createNetworks := make([]containers.CreateContainerNetworkOptions, 0, len(*runSpec.Networks))
	for _, networkConfig := range *runSpec.Networks {
		namespacedNetworkName := commonapi.AsNamespacedName(networkConfig.Name, container.Namespace)

		var network apiv1.ContainerNetwork
		getErr := r.Get(ctx, namespacedNetworkName, &network)
		if apierrors.IsNotFound(getErr) {
			log.V(1).Info("Initial Container network is not available yet", "Network", namespacedNetworkName.String())
			return nil, false, nil
		}
		if getErr != nil {
			log.Error(getErr, "Failed to get initial Container network", "Network", namespacedNetworkName.String())
			return nil, false, getErr
		}

		if network.Status.State != apiv1.ContainerNetworkStateRunning || network.Status.ID == "" || network.Status.NetworkName == "" {
			log.V(1).Info("Initial Container network is not ready yet",
				"Network", namespacedNetworkName.String(),
				"NetworkState", network.Status.State,
			)
			return nil, false, nil
		}

		aliases := make([]string, len(networkConfig.Aliases))
		copy(aliases, networkConfig.Aliases)
		createNetworks = append(createNetworks, containers.CreateContainerNetworkOptions{
			Name:    network.Status.ID,
			Aliases: aliases,
		})
	}

	return createNetworks, true, nil
}

// Returns a function that builds the Container image.
// The method is called as part of the reconciliation loop, but the returned function is executed asynchronously.
// The passed runningContainerData should be a clone independent from what is stored in the runningContainers map.
func (r *ContainerReconciler) buildImageWithOrchestrator(container *apiv1.Container, rcd *runningContainerData, log logr.Logger) func(context.Context) {
	return func(buildCtx context.Context) {
		err := func() error {
			if leaseErr := r.verifyPersistentContainerResourceLeaseHeld(buildCtx, container, log); leaseErr != nil {
				return leaseErr
			}

			log.V(1).Info("Building image", "Dockerfile", container.Spec.Build.Dockerfile, "Context", container.Spec.Build.Context)

			rcd.runSpec.Build.Tags = append(rcd.runSpec.Build.Tags, container.SpecifiedImageNameOrDefault())
			rcd.runSpec.Build.Labels = append(rcd.runSpec.Build.Labels, []apiv1.ContainerLabel{
				{
					Key:   dcpBuildLabel,
					Value: version.ProductVersion,
				},
				{
					Key:   groupVersionLabel,
					Value: apiv1.GroupVersion.String(),
				},
			}...)

			buildOptions := containers.BuildImageOptions{
				Pull:                  container.Spec.PullPolicy == apiv1.PullPolicyAlways,
				ContainerBuildContext: v1BuildContextToContainerBuildContext(rcd.runSpec.Build),
			}
			startupStdoutWriter, startupStderrWriter := rcd.getStartupLogWriters()
			buildOptions.StreamCommandOptions = getStartupCommandOptions(startupStdoutWriter, startupStderrWriter)

			buildErr := r.orchestrator.BuildImage(buildCtx, buildOptions)
			startupTaskFinished(startupStdoutWriter, startupStderrWriter)
			if buildErr != nil {
				log.Error(buildErr, "Could not build the image")
				return buildErr
			}

			rcd.containerState = apiv1.ContainerStateStarting

			return nil
		}()

		if err != nil {
			_ = r.releasePersistentContainerResourceLease(context.WithoutCancel(buildCtx), container, log, false)
			rcd.startupError = err
			rcd.startAttemptFinishedAt = metav1.NowMicro()
			rcd.containerState = apiv1.ContainerStateFailedToStart
		}

		rcMap := r.runningContainers
		r.runningContainers.QueueDeferredOp(container.NamespacedName(), func(containerObjectName types.NamespacedName, id containerID, _ *apiv1.Container) {
			rcMap.Update(containerObjectName, id, rcd)
		})
		r.ScheduleReconciliation(container.NamespacedName())
	}
}

func calculatePersistentContainerChanges(rcd *runningContainerData, inspected *containers.InspectedContainer) (mounts []string, ports []string, env []string, other []string) {
	// For the default lifecycle key behavior, we want to provide diagnostic logging on what configurations seem to have changed
	changeList := []string{}

	// Calculate differences in the image name
	if rcd.runSpec.Image != inspected.Image {
		if rcd.runSpec.Build != nil {
			changeList = append(changeList, "Container was rebuilt due to Dockerfile or context changes")
		} else {
			changeList = append(changeList, fmt.Sprintf("Container image name changed from %s to %s", inspected.Image, rcd.runSpec.Image))
		}
	}

	// Track the set of changed mounts (added, modified, or removed)
	changedMounts := map[string]bool{}

	// Calculate differences between mounts
	missingSpecMounts := slices.Select(rcd.runSpec.VolumeMounts, func(specMount apiv1.VolumeMount) bool {
		return !slices.Any(inspected.Mounts, func(inspectedMount containers.VolumeMount) bool {
			return string(specMount.Type) == string(inspectedMount.Type) &&
				specMount.Source == inspectedMount.Source &&
				specMount.Target == inspectedMount.Target &&
				specMount.ReadOnly == inspectedMount.ReadOnly
		})
	})

	for _, mount := range missingSpecMounts {
		changedMounts[fmt.Sprintf("type=%s,src=%s", mount.Type, mount.Source)] = true
	}

	containerSpecMount := map[string]bool{}
	if mountsLabelKeys, found := inspected.Labels[mountsLabel]; found && mountsLabelKeys != "" {
		for _, mount := range strings.Split(mountsLabelKeys, "\n") {
			containerSpecMount[mount] = true
		}
	}

	for containerMount := range containerSpecMount {
		if !slices.Any(rcd.runSpec.VolumeMounts, func(mount apiv1.VolumeMount) bool {
			return fmt.Sprintf("type=%s,src=%s", mount.Type, mount.Source) == containerMount
		}) {
			changedMounts[containerMount] = true
		}
	}

	// Track the set of changed ports (added, modified, or removed)
	changedPorts := map[string]bool{}

	// Calculate differences between ports
	for _, port := range rcd.runSpec.Ports {
		protocol := "tcp"
		if port.Protocol != "" {
			protocol = strings.ToLower(string(port.Protocol))
		}
		containerBinding := fmt.Sprintf("%d/%s", port.ContainerPort, protocol)

		hostIP := networking.IPv4LocalhostDefaultAddress
		if port.HostIP != "" {
			hostIP = port.HostIP
		}

		hostPort := fmt.Sprintf("%d", port.HostPort)

		found := false
		for inspectedContainerBinding, inspectedHostBinding := range inspected.Ports {
			if containerBinding == inspectedContainerBinding {
				if hostIP == inspectedHostBinding[0].HostIp && (port.HostPort == 0 || hostPort == inspectedHostBinding[0].HostPort) {
					found = true
					break
				}
			}
		}

		if !found {
			changedPorts[containerBinding] = true
		}
	}

	containerSpecPort := map[string]bool{}
	if portsLabelKeys, found := inspected.Labels[portsLabel]; found && portsLabelKeys != "" {
		for _, port := range strings.Split(portsLabelKeys, "\n") {
			containerSpecPort[port] = true
		}
	}

	for portBinding := range containerSpecPort {
		if !slices.Any(rcd.runSpec.Ports, func(port apiv1.ContainerPort) bool {
			protocol := "tcp"
			if port.Protocol != "" {
				protocol = strings.ToLower(string(port.Protocol))
			}
			containerBinding := fmt.Sprintf("%d/%s", port.ContainerPort, protocol)

			return containerBinding == portBinding
		}) {
			containerSpecPort[portBinding] = true
		}
	}

	// Track the set of changed environment variables (added, modified, or removed)
	changedEnv := map[string]bool{}

	// Calculate differences between environment variables
	specEnv := map[string]string{}
	for _, env := range rcd.runSpec.Env {
		specEnv[env.Name] = env.Value
	}

	containerSpecEnv := map[string]bool{}
	if envLabelKeys, found := inspected.Labels[envLabel]; found && envLabelKeys != "" {
		for _, env := range strings.Split(envLabelKeys, "\n") {
			containerSpecEnv[env] = true
		}
	}

	// Look for missing or modified environment
	for k, v := range specEnv {
		inspectedValue, found := inspected.Env[k]
		if !found {
			changedEnv[k] = true
		} else if v != inspectedValue {
			changedEnv[k] = true
		}
	}

	// Look for environment that was removed between runs
	for k := range containerSpecEnv {
		_, found := specEnv[k]
		if !found {
			changedEnv[k] = true
		}
	}

	// Check that create files match the previous configuration
	if createFilesLabelHash, found := inspected.Labels[createFilesLabel]; found {
		if len(rcd.runSpec.CreateFiles) == 0 {
			// The previous container had create files entries, but the new one doesn't
			changeList = append(changeList, "Container create files entries changed")
		} else {
			specCreateFilesHash := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%v", rcd.runSpec.CreateFiles))))

			if createFilesLabelHash != specCreateFilesHash {
				// The contents of the create files entries have changed
				changeList = append(changeList, "Container create files entries changed")
			}
		}
	} else if len(rcd.runSpec.CreateFiles) > 0 {
		// The previous container didn't have any create files entries, but the new one does
		changeList = append(changeList, "Container create files entries changed")
	}

	// Check that PEM certificates match the previous configuration
	if pemCertificatesLabelHash, found := inspected.Labels[pemCertificatesLabel]; found {
		if rcd.runSpec.PemCertificates == nil {
			// The previous container had PEM certificates entries, but the new one doesn't
			changeList = append(changeList, "Container PEM certificates entries changed")
		} else {
			specPemCertificatesHash := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%v", rcd.runSpec.PemCertificates))))
			if pemCertificatesLabelHash != specPemCertificatesHash {
				// The contents of the PEM certificates entries have changed
				changeList = append(changeList, "Container PEM certificates entries changed")
			}
		}
	} else if rcd.runSpec.PemCertificates != nil {
		// The previous container didn't have any PEM certificates entries, but the new one does
		changeList = append(changeList, "Container PEM certificates entries changed")
	}

	return maps.Keys(changedMounts), maps.Keys(changedPorts), maps.Keys(changedEnv), changeList
}

// Returns a function that attempts to start a container resource.
// If Container is persistent, it will attempt to find and reuse an existing container.
// The method is called as part of the reconciliation loop, but the returned function is executed asynchronously.
// The passed runningContainerData should be a clone independent from what is stored in the runningContainers map.
func (r *ContainerReconciler) startContainerWithOrchestrator(container *apiv1.Container, rcd *runningContainerData, containerName string, log logr.Logger, delay time.Duration) func(context.Context) {
	return func(startupCtx context.Context) {
		if delay > 0 {
			time.Sleep(delay)
		}

		placeholderContainerID := rcd.containerID

		err := func() error {
			if leaseErr := r.verifyPersistentContainerResourceLeaseHeld(startupCtx, container, log); leaseErr != nil {
				return leaseErr
			}

			var fixedBindings []ports.Binding
			for _, port := range rcd.runSpec.Ports {
				if port.HostPort == 0 {
					continue
				}
				address := port.HostIP
				if address == "" {
					// Container orchestrators publish ports without a host IP on IPv4 loopback.
					address = networking.IPv4LocalhostDefaultAddress
				}
				portBindings, bindingsErr := portReservationBindings(port.Protocol, address, port.HostPort)
				if bindingsErr != nil {
					return bindingsErr
				}
				fixedBindings = append(fixedBindings, portBindings...)
			}
			if len(fixedBindings) > 0 {
				reservations, _ := workloadPortReservations.LoadOrStore(container.UID, &networking.PortReservationSet{})
				if reserveErr := reservations.Reserve(startupCtx, log, containerPortResourceKey(container), fixedBindings...); reserveErr != nil {
					return fmt.Errorf("reserve fixed container host port: %w", reserveErr)
				}
			}

			// Compute effective environment and invocation arguments for the container
			err := r.computeContainerStartupInputs(startupCtx, container, rcd, log)
			if err != nil {
				return err
			}

			// Process any bind mounts to ensure there are valid sources on the host
			err = ensureContainerBindMountSources(container, log)
			if err != nil {
				return err
			}

			log.V(1).Info("Starting container", "Image", container.SpecifiedImageNameOrDefault())

			createNetworks, networksReady, networkErr := r.getInitialCreateContainerNetworks(startupCtx, container, rcd.runSpec, log)
			if networkErr != nil {
				return networkErr
			}
			if !networksReady {
				return errInitialContainerNetworksNotReady
			}

			// Add labels to the container for lifecycle management and other metadata
			lifecycleKey, hashErr := r.addContainerCreationLabels(container, rcd, log)
			if hashErr != nil {
				return hashErr
			}

			// Apply any image layers that are specified in the container spec, and get the effective image to use for container creation
			effectiveImage, imageLayersErr := r.applyContainerImageLayers(startupCtx, rcd, lifecycleKey, log)
			if imageLayersErr != nil {
				return imageLayersErr
			}

			// Get the writers for the startup log files and prepare the stream options for container creation
			startupStdoutWriter, startupStderrWriter := rcd.getStartupLogWriters()
			streamOptions := getStartupCommandOptions(startupStdoutWriter, startupStderrWriter)

			// Use the effective image (original or derived) for container creation
			runSpecForCreation := *rcd.runSpec
			runSpecForCreation.Image = effectiveImage
			if effectiveImage != rcd.runSpec.Image {
				// The derived image only exists locally; prevent docker create from
				// attempting to pull it from a registry.
				runSpecForCreation.PullPolicy = apiv1.PullPolicyNever
			}

			// Create the container using the active orchestrator.
			// Persistent container reuse happens only in handleNewContainer before startup is scheduled.
			creationOptions := createContainerOptionsFromV1Spec(runSpecForCreation)
			creationOptions.Name = containerName
			creationOptions.Networks = createNetworks
			creationOptions.StreamCommandOptions = streamOptions
			inspected, createErr := createContainer(startupCtx, r.orchestrator, creationOptions)

			// Close the startup log writers to ensure all output is flushed and resources are released
			startupTaskFinished(startupStdoutWriter, startupStderrWriter)
			if createErr != nil {
				log.Error(createErr, "Could not create the container")
				return createErr
			}

			log = log.WithValues("ContainerID", GetShortId(inspected.Id))

			log.V(1).Info("Container created")
			rcd.updateFromInspectedContainer(inspected)
			if persistErr := r.upsertPersistentContainerRecord(startupCtx, container, rcd, log); persistErr != nil {
				removeErr := r.removeExistingContainer(context.WithoutCancel(startupCtx), rcd.containerID, inspected, log)
				return errors.Join(persistErr, removeErr)
			}
			if rcd.runSpec.EffectiveMode() != apiv1.ContainerModePersistent {
				r.runContainerLifecycleMonitor(rcd, log)
			}

			// Copy any general files specified in the container spec to the container's filesystem
			fileModTime := time.Now()
			copyFilesErr := r.copyContainerCreateFiles(startupCtx, rcd, inspected, fileModTime, log)
			if copyFilesErr != nil {
				return copyFilesErr
			}

			// Copy any PEM certificates specified in the container spec to the container's filesystem
			copyCertsErr := r.copyContainerPemCertificates(startupCtx, rcd, inspected, fileModTime, log)
			if copyCertsErr != nil {
				return copyCertsErr
			}

			// Finish the container startup process, including any finalization steps
			finishErr := r.finishCreatedContainerStartup(startupCtx, container, containerName, rcd, streamOptions, startupStdoutWriter, startupStderrWriter, log)
			if finishErr != nil {
				return finishErr
			}
			if rcd.runSpec.EffectiveMode() == apiv1.ContainerModePersistent {
				r.runContainerLifecycleMonitor(rcd, log)
			}

			return nil
		}()

		retryableErr := templating.IsTransientTemplateError(err) || errors.Is(err, statestore.ErrResourceLeaseHeld) ||
			errors.Is(err, errInitialContainerNetworksNotReady) || errors.Is(err, statestore.ErrPortReservationHeld)
		if !retryableErr && !errors.Is(err, statestore.ErrResourceLeaseNotHeld) {
			releaseErr := r.releasePersistentContainerResourceLease(context.WithoutCancel(startupCtx), container, log, false)
			err = errors.Join(err, releaseErr)
		}

		if err != nil {
			rcd.startupError = err
			rcd.startAttemptFinishedAt = metav1.NowMicro()

			// Keep in "starting" state if the error is transient, otherwise initiate the transition to "failed to start".
			if !retryableErr {
				rcd.containerState = apiv1.ContainerStateFailedToStart
			}
		}

		rcMap := r.runningContainers
		r.runningContainers.QueueDeferredOp(container.NamespacedName(), func(containerObjectName types.NamespacedName, containerID containerID, _ *apiv1.Container) {
			rcMap.UpdateChangingStateKey(containerObjectName, placeholderContainerID, rcd.containerID, rcd)
		})
		r.ScheduleReconciliation(container.NamespacedName())
	}
}

// computeContainerStartupInputs resolves environment variables and invocation args before container creation.
func (r *ContainerReconciler) computeContainerStartupInputs(ctx context.Context, container *apiv1.Container, rcd *runningContainerData, log logr.Logger) error {
	envErr := r.computeEffectiveEnvironment(ctx, container, rcd, log)
	if envErr != nil {
		if templating.IsTransientTemplateError(envErr) {
			log.Info("Could not compute effective environment for the Container, retrying startup...", "Cause", envErr.Error())
		} else {
			log.Error(envErr, "Could not compute effective environment for the Container")
		}

		return envErr
	}

	invocErr := r.computeEffectiveInvocationArgs(ctx, container, rcd, log)
	if invocErr != nil {
		if templating.IsTransientTemplateError(invocErr) {
			log.Info("Could not compute effective invocation arguments for the Container, retrying startup...", "Cause", invocErr.Error())
		} else {
			log.Error(invocErr, "Could not compute effective invocation arguments for the Container")
		}

		return invocErr
	}

	return nil
}

// ensureContainerBindMountSources creates missing host paths for valid bind-mount sources.
func ensureContainerBindMountSources(container *apiv1.Container, log logr.Logger) error {
	for _, volume := range container.Spec.VolumeMounts {
		if volume.Type != apiv1.BindMount {
			continue
		}

		isValid := filepath.IsAbs(volume.Source)
		if runtime.GOOS == "windows" {
			isValid = isValid && !winNamedPipeRegex.MatchString(volume.Source)
		}
		if !isValid {
			// This seems to be an invalid bind mount or a named pipe, so don't try to create it.
			// May be a reference to a linux mount point on Windows.
			log.Info("Skipping creation of bind mount because the source path appears invalid on this platform", "Source", volume.Source, "Target", volume.Target)
			continue
		}

		_, volErr := os.Stat(volume.Source)
		if errors.Is(volErr, os.ErrNotExist) {
			mkdirErr := os.MkdirAll(volume.Source, osutil.PermissionDirectoryOthersRead)
			if mkdirErr != nil {
				log.Error(mkdirErr, "Could not create bind mount source path", "Source", volume.Source, "Target", volume.Target)
				return mkdirErr
			}
		} else if volErr != nil {
			log.Error(volErr, "Could not verify existence of bind mount source path", "Volume", volume.Source, "Target", volume.Target)
			return volErr
		}
	}

	return nil
}

// addContainerCreationLabels adds lifecycle and diagnostic labels used to manage or inspect the container later.
func (r *ContainerReconciler) addContainerCreationLabels(container *apiv1.Container, rcd *runningContainerData, log logr.Logger) (string, error) {
	lifecycleKey, _, hashErr := rcd.runSpec.GetLifecycleKey()
	if hashErr != nil {
		log.Error(hashErr, "Could not compute lifecycle key for the container")
		return "", hashErr
	}

	rcd.runSpec.Labels = append(rcd.runSpec.Labels, []apiv1.ContainerLabel{
		{
			Key:   dcpBuildLabel,
			Value: version.ProductVersion,
		},
		{
			Key:   groupVersionLabel,
			Value: apiv1.GroupVersion.String(),
		},
		{
			Key:   uidLabel,
			Value: string(container.UID),
		},
		{
			Key:   nameLabel,
			Value: string(container.Name),
		},
		{
			Key:   lifecycleKeyLabel,
			Value: lifecycleKey,
		},
		{
			Key:   PersistentLabel,
			Value: fmt.Sprintf("%t", rcd.runSpec.EffectiveMode() == apiv1.ContainerModePersistent),
		},
	}...)

	thisProcess, thisProcessErr := process.This()
	if thisProcessErr != nil {
		log.Error(thisProcessErr, "Could not get the current process information; container will not have creator process information")
	} else {
		rcd.runSpec.Labels = append(rcd.runSpec.Labels, apiv1.ContainerLabel{
			Key:   CreatorProcessIdLabel,
			Value: fmt.Sprintf("%d", thisProcess.Pid),
		})
		rcd.runSpec.Labels = append(rcd.runSpec.Labels, apiv1.ContainerLabel{
			Key:   CreatorProcessStartTimeLabel,
			Value: thisProcess.IdentityTime.Format(osutil.RFC3339MiliTimestampFormat),
		})
	}

	if len(rcd.runSpec.Env) > 0 {
		rcd.runSpec.Labels = append(rcd.runSpec.Labels, apiv1.ContainerLabel{
			Key: envLabel,
			Value: strings.Join(slices.Map[string](rcd.runSpec.Env, func(env commonapi.EnvVar) string {
				return env.Name
			}), "\n"),
		})
	}

	if len(rcd.runSpec.Ports) > 0 {
		rcd.runSpec.Labels = append(rcd.runSpec.Labels, apiv1.ContainerLabel{
			Key: portsLabel,
			Value: strings.Join(slices.Map[string](rcd.runSpec.Ports, func(port apiv1.ContainerPort) string {
				protocol := "tcp"
				if port.Protocol != "" {
					protocol = strings.ToLower(string(port.Protocol))
				}
				return fmt.Sprintf("%d/%s", port.ContainerPort, protocol)
			}), "\n"),
		})
	}

	if len(rcd.runSpec.VolumeMounts) > 0 {
		rcd.runSpec.Labels = append(rcd.runSpec.Labels, apiv1.ContainerLabel{
			Key: mountsLabel,
			Value: strings.Join(slices.Map[string](rcd.runSpec.VolumeMounts, func(mount apiv1.VolumeMount) string {
				return fmt.Sprintf("type=%s,src=%s", mount.Type, mount.Source)
			}), "\n"),
		})
	}

	if len(rcd.runSpec.CreateFiles) > 0 {
		rcd.runSpec.Labels = append(rcd.runSpec.Labels, apiv1.ContainerLabel{
			Key:   createFilesLabel,
			Value: fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%v", rcd.runSpec.CreateFiles)))),
		})
	}

	if rcd.runSpec.PemCertificates != nil {
		rcd.runSpec.Labels = append(rcd.runSpec.Labels, apiv1.ContainerLabel{
			Key:   pemCertificatesLabel,
			Value: fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%v", rcd.runSpec.PemCertificates)))),
		})
	}

	return lifecycleKey, nil
}

// applyContainerImageLayers builds a derived image when image layers are configured and returns the image to create.
func (r *ContainerReconciler) applyContainerImageLayers(ctx context.Context, rcd *runningContainerData, lifecycleKey string, log logr.Logger) (string, error) {
	effectiveImage := rcd.runSpec.Image
	if len(rcd.runSpec.ImageLayers) == 0 {
		return effectiveImage, nil
	}

	digests := make([]string, len(rcd.runSpec.ImageLayers))
	for i, layer := range rcd.runSpec.ImageLayers {
		digests[i] = layer.Digest
	}
	rcd.runSpec.Labels = append(rcd.runSpec.Labels, apiv1.ContainerLabel{
		Key:   imageLayersLabel,
		Value: fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(digests, "\n")))),
	})

	// When applying image layers, we need the base image locally before
	// constructing the derived image. Normally docker create --pull handles
	// pulling, but since we intercept before that, we must respect PullPolicy here.
	baseImageInspected, ensureErr := ensureBaseImageForLayers(
		ctx, r.orchestrator, rcd.runSpec.Image, containers.ImagePullPolicy(rcd.runSpec.PullPolicy), log,
	)
	if ensureErr != nil {
		log.Error(ensureErr, "Could not ensure base image is available for image layers")
		return "", ensureErr
	}

	// Derive a tag by replacing the base image's tag/digest with the lifecycle key.
	// The image ref may be name:tag or name@sha256:digest — we need just the name part.
	baseRepo := rcd.runSpec.Image
	if atidx := strings.Index(baseRepo, "@"); atidx != -1 {
		baseRepo = baseRepo[:atidx]
	} else if colonidx := strings.LastIndex(baseRepo, ":"); colonidx != -1 {
		// Only strip at colon if it's a tag separator, not part of a port/registry.
		// A tag separator colon comes after the last slash (or is the only colon).
		slashIdx := strings.LastIndex(baseRepo, "/")
		if colonidx > slashIdx {
			baseRepo = baseRepo[:colonidx]
		}
	}
	sanitizedKey := strings.ReplaceAll(lifecycleKey, ":", "-")
	derivedTag := fmt.Sprintf("%s:dcp-%s", baseRepo, sanitizedKey)
	applyLayersOptions := containers.ApplyImageLayersOptions{
		BaseImage: *baseImageInspected,
		Layers:    v1ImageLayersToContainerImageLayers(rcd.runSpec.ImageLayers),
		Tag:       derivedTag,
	}
	derivedImage, applyErr := r.orchestrator.ApplyImageLayers(ctx, applyLayersOptions)
	if applyErr != nil {
		log.Error(applyErr, "Could not apply image layers")
		return "", applyErr
	}

	log.V(1).Info("Applied image layers to create derived image", "DerivedImage", derivedImage)
	return derivedImage, nil
}

func (r *ContainerReconciler) acquirePersistentContainerResourceLease(
	ctx context.Context,
	container *apiv1.Container,
	log logr.Logger,
) error {
	if container.Spec.EffectiveMode() != apiv1.ContainerModePersistent {
		return nil
	}
	if r.config.StateStore == nil {
		return fmt.Errorf("state store is not configured")
	}

	lease, leaseErr := r.config.StateStore.AcquireResourceLease(
		ctx,
		container,
		r.config.ResourceLeaseOwner,
		resourceLeaseRevalidationInterval,
	)
	if errors.Is(leaseErr, statestore.ErrResourceLeaseHeld) {
		logResourceLeaseHeld(log, leaseErr, container.GetLeaseKey(), "Persistent container is being updated by another DCP instance, retrying")
	}
	if leaseErr != nil {
		return leaseErr
	}

	log.V(1).Info("Acquired resource lease", "ResourceKey", lease.ResourceKey)
	return nil
}

// containerPortResourceKey returns the lease key recorded on a persistent Container's port claims, or empty.
func containerPortResourceKey(container *apiv1.Container) string {
	if container.Spec.EffectiveMode() != apiv1.ContainerModePersistent {
		return ""
	}
	return container.GetLeaseKey()
}

func (r *ContainerReconciler) verifyPersistentContainerResourceLeaseHeld(ctx context.Context, container *apiv1.Container, log logr.Logger) error {
	if container.Spec.EffectiveMode() != apiv1.ContainerModePersistent {
		return nil
	}
	if r.config.StateStore == nil {
		return fmt.Errorf("state store is not configured")
	}

	leaseErr := r.config.StateStore.VerifyResourceLeaseHeld(ctx, container, r.config.ResourceLeaseOwner)
	if leaseErr != nil {
		log.Error(leaseErr, "Cannot continue persistent container startup because this DCP instance does not hold the resource lease")
		return leaseErr
	}

	return nil
}

func (r *ContainerReconciler) releasePersistentContainerResourceLease(
	ctx context.Context,
	container *apiv1.Container,
	log logr.Logger,
	suppressNotHeldLog bool,
) error {
	if container.Spec.EffectiveMode() != apiv1.ContainerModePersistent {
		return nil
	}
	if r.config.StateStore == nil {
		return fmt.Errorf("state store is not configured")
	}

	releaseErr := r.config.StateStore.ReleaseResourceLease(ctx, container, r.config.ResourceLeaseOwner)
	if releaseErr != nil {
		if errors.Is(releaseErr, statestore.ErrResourceLeaseNotHeld) {
			logResourceLeaseNotHeld(log, suppressNotHeldLog, container.GetLeaseKey(), "Persistent container resource lease was not held")
			return releaseErr
		}
		log.Error(releaseErr, "Could not release persistent container resource lease")
		return releaseErr
	}

	return nil
}

func (r *ContainerReconciler) upsertPersistentContainerRecord(
	ctx context.Context,
	container *apiv1.Container,
	rcd *runningContainerData,
	log logr.Logger,
) error {
	if r.config.WorkloadID == "" || container.Spec.EffectiveMode() != apiv1.ContainerModePersistent {
		return nil
	}
	if r.config.StateStore == nil {
		return fmt.Errorf("state store is not configured")
	}
	if rcd == nil || !rcd.hasValidContainerID() {
		return fmt.Errorf("cannot persist Container record without a valid container ID")
	}

	record := statestore.PersistentContainerRecord{
		ResourceKey:   container.GetLeaseKey(),
		ContainerID:   string(rcd.containerID),
		ContainerName: rcd.containerName,
		RuntimeName:   r.orchestrator.Name(),
		WorkloadID:    r.config.WorkloadID,
	}
	if record.ContainerName == "" {
		record.ContainerName = container.Spec.ContainerName
	}
	if persistErr := r.config.StateStore.UpsertPersistentContainer(ctx, record); persistErr != nil {
		log.Error(persistErr, "Could not persist Container workload record", "ResourceKey", record.ResourceKey)
		return persistErr
	}
	return nil
}

// copyContainerCreateFiles copies configured file entries into the created container before it starts.
func (r *ContainerReconciler) copyContainerCreateFiles(
	ctx context.Context,
	rcd *runningContainerData,
	inspected *containers.InspectedContainer,
	fileModTime time.Time,
	log logr.Logger,
) error {
	for _, createFileRequest := range rcd.runSpec.CreateFiles {
		umask := osutil.DefaultUmaskBitmask
		if createFileRequest.Umask != nil {
			umask = *createFileRequest.Umask
		}

		createFilesOptions := containers.CreateFilesOptions{
			Container:    inspected.Id,
			Entries:      v1FileSystemEntriesToContainerFileSystemEntries(createFileRequest.Entries),
			Destination:  createFileRequest.Destination,
			DefaultOwner: createFileRequest.DefaultOwner,
			DefaultGroup: createFileRequest.DefaultGroup,
			Umask:        umask,
			ModTime:      fileModTime,
		}

		copyErr := r.orchestrator.CreateFiles(ctx, createFilesOptions)
		if copyErr != nil {
			log.Error(copyErr, "Could not copy files to the container", "Destination", createFileRequest.Destination)
			return copyErr
		}

		log.V(1).Info("Files copied to the container", "Destination", createFileRequest.Destination)
	}

	return nil
}

// copyContainerPemCertificates installs configured PEM certificates and optional bundle overwrites into the container.
func (r *ContainerReconciler) copyContainerPemCertificates(
	ctx context.Context,
	rcd *runningContainerData,
	inspected *containers.InspectedContainer,
	fileModTime time.Time,
	log logr.Logger,
) error {
	if rcd.runSpec.PemCertificates == nil {
		return nil
	}

	fingerprints := []string{}
	certFiles := []containers.FileSystemEntry{}
	bundle := []string{}
	for _, cert := range rcd.runSpec.PemCertificates.Certificates {
		fingerprint, fingerprintErr := cert.OpenSSLFingerprint()
		if fingerprintErr != nil {
			if rcd.runSpec.PemCertificates.ContinueOnError {
				log.Info("Could not compute certificate fingerprint, skipping certificate", "Thumbprint", cert.Thumbprint, "Error", fingerprintErr.Error())
				continue
			}

			return fingerprintErr
		}

		collisions := 0
		for _, existingFingerprint := range fingerprints {
			if existingFingerprint == fingerprint {
				collisions++
			}
		}

		fingerprints = append(fingerprints, fingerprint)

		certFiles = append(
			certFiles,
			containers.FileSystemEntry{
				Name:            fmt.Sprintf("%s.pem", cert.Thumbprint),
				Contents:        cert.Contents,
				ContinueOnError: rcd.runSpec.PemCertificates.ContinueOnError,
			},
			containers.FileSystemEntry{
				Name:            fmt.Sprintf("%s.%d", fingerprint, collisions),
				Type:            containers.FileSystemEntryTypeSymlink,
				Target:          fmt.Sprintf("./%s.pem", cert.Thumbprint),
				ContinueOnError: rcd.runSpec.PemCertificates.ContinueOnError,
			})

		bundle = append(bundle, cert.Contents)
	}

	createFilesOptions := containers.CreateFilesOptions{
		Container:   inspected.Id,
		Destination: rcd.runSpec.PemCertificates.Destination,
		Entries: []containers.FileSystemEntry{
			{
				Name:     "cert.pem",
				Contents: strings.Join(bundle, "\n"),
			},
			{
				Name:    "certs",
				Type:    containers.FileSystemEntryTypeDir,
				Entries: certFiles,
			},
		},
		Umask:   osutil.DefaultUmaskBitmask,
		ModTime: fileModTime,
	}

	copyErr := r.orchestrator.CreateFiles(ctx, createFilesOptions)
	if copyErr != nil {
		log.Error(copyErr, "Could not copy certificates to the container", "Destination", createFilesOptions.Destination)
		return copyErr
	}

	overwritePaths := slices.GroupBy[[]string, string](rcd.runSpec.PemCertificates.OverwriteBundlePaths, func(bundlePath string) string {
		return path.Dir(bundlePath)
	})

	for bundleDir, files := range overwritePaths {
		bundleCreateFilesOptions := containers.CreateFilesOptions{
			Container:   inspected.Id,
			Destination: bundleDir,
			Entries: slices.Map[containers.FileSystemEntry](files, func(file string) containers.FileSystemEntry {
				return containers.FileSystemEntry{
					Name:            path.Base(file),
					Contents:        strings.Join(bundle, "\n"),
					ContinueOnError: rcd.runSpec.PemCertificates.ContinueOnError,
				}
			}),
			Umask:   osutil.DefaultUmaskBitmask,
			ModTime: fileModTime,
		}

		bundleCopyErr := r.orchestrator.CreateFiles(ctx, bundleCreateFilesOptions)
		if bundleCopyErr != nil {
			if rcd.runSpec.PemCertificates.ContinueOnError {
				log.Info("Could not overwrite certificate bundle in the container, continuing...", "Destination", bundleDir, "Error", bundleCopyErr.Error())
			} else {
				log.Error(bundleCopyErr, "Could not overwrite certificate bundle in the container", "Destination", bundleDir)
				return bundleCopyErr
			}
		}
	}

	log.V(1).Info("Certificates copied to the container", "Destination", createFilesOptions.Destination)
	return nil
}

// finishCreatedContainerStartup starts the container after creation.
func (r *ContainerReconciler) finishCreatedContainerStartup(
	ctx context.Context,
	container *apiv1.Container,
	containerName string,
	rcd *runningContainerData,
	streamOptions containers.StreamCommandOptions,
	startupStdoutWriter usvc_io.ParagraphWriter,
	startupStderrWriter usvc_io.ParagraphWriter,
	log logr.Logger,
) error {
	startedContainer, startErr := r.startContainerWithTimeout(ctx, containerName, rcd.containerID, streamOptions)
	rcd.startAttemptFinishedAt = metav1.NowMicro()
	startupTaskFinished(startupStdoutWriter, startupStderrWriter)
	if startErr != nil {
		log.Error(startErr, "Could not start the container")
		return startErr
	}

	if startedContainer.Status == containers.ContainerStatusRunning {
		log.V(1).Info("Container started")
		if attachErr := r.attachTerminalIfNeeded(container, rcd, log); attachErr != nil {
			return attachErr
		}
		rcd.containerState = apiv1.ContainerStateRunning
	} else {
		log.V(1).Info("Container started and exited shortly after", "ContainerStatus", startedContainer.Status)
		rcd.containerState = apiv1.ContainerStateExited
	}

	return nil
}

// Returns a function that stops the container resource by calling the container orchestrator.
// The method is called as part of the reconciliation loop, but the returned function is executed asynchronously.
// The passed runningContainerData should be a clone independent from what is stored in the runningContainers map.
func (r *ContainerReconciler) stopContainerFunc(container *apiv1.Container, rcd *runningContainerData, log logr.Logger) func(context.Context) {
	return func(stopCtx context.Context) {
		log.V(1).Info("Calling container orchestrator to stop the container...")
		inspected, err := r.stopContainerIfNecessary(stopCtx, rcd.containerID, nil, log)
		if err != nil {
			log.Error(err, "Could not stop the running container corresponding to Container object")
			rcd.containerState = apiv1.ContainerStateUnknown
		} else {
			// Capture the exit code (and other final state) from the inspected container
			if inspected != nil {
				rcd.updateFromInspectedContainer(inspected)
			}
			rcd.containerState = apiv1.ContainerStateExited
			releaseWorkloadPortReservations(stopCtx, container.UID, log)
		}

		rcMap := r.runningContainers
		r.runningContainers.QueueDeferredOp(container.NamespacedName(), func(containerObjectName types.NamespacedName, containerID containerID, _ *apiv1.Container) {
			rcMap.Update(containerObjectName, containerID, rcd)
		})
		r.ScheduleReconciliation(container.NamespacedName())
	}

}

func (r *ContainerReconciler) deleteContainer(ctx context.Context, container *apiv1.Container, rcd *runningContainerData, log logr.Logger) {
	// This method is called only when we never attempted to start the container,
	// or if the container has already finished starting/stopping and we know the outcome of either.

	defer rcd.deleteStartupLogFiles(log)
	defer rcd.closeTerminalResources(ctx, r.config.ProcessExecutor, log)

	if !container.Spec.EffectiveMode().ShouldDeleteContainer() {
		log.V(1).Info("Container is being deleted, leaving underlying resources")
		return
	}

	if !rcd.hasValidContainerID() {
		log.V(1).Info("Container resource was never created, nothing to remove...")
		return
	}

	// We want to stop the container first to give it a chance to clean up
	_ = r.removeExistingContainer(ctx, rcd.containerID, nil, log)
}

// Removes all resources associated with the Container object, both DCP-managed, as well as orchestrator-managed,
// including the running container.
func (r *ContainerReconciler) cleanupContainerResources(ctx context.Context, container *apiv1.Container, rcd *runningContainerData, log logr.Logger) {
	r.cleanupDcpContainerResources(ctx, container, log)
	// The finalizer is removed after cleanup, so claims are released even for retained or unremovable containers.
	releaseWorkloadPortReservations(ctx, container.UID, log)
	r.removeContainerNetworkConnections(ctx, container, log)
	r.deleteContainer(ctx, container, rcd, log)
	logger.ReleaseResourceLog(container.GetResourceId())
}

// Removes any resources that DCP is managing for the running container.
// Does not attempt to remove the actual running container, or any orchestrator-managed resource.
func (r *ContainerReconciler) cleanupDcpContainerResources(ctx context.Context, container *apiv1.Container, log logr.Logger) {
	r.disableEndpointsAndHealthProbes(ctx, container, nil, log)
	r.ReleaseContainerWatchForResource(container.UID, log)
}

func (r *ContainerReconciler) startContainerWithTimeout(
	parentCtx context.Context,
	containerName string,
	containerID containerID,
	streamOptions containers.StreamCommandOptions,
) (*containers.InspectedContainer, error) {
	startContainerCallCtx := parentCtx
	if r.config.ContainerStartupTimeoutOverride > 0 {
		var startContainerCallCtxCancel context.CancelFunc
		startContainerCallCtx, startContainerCallCtxCancel = context.WithTimeout(parentCtx, r.config.ContainerStartupTimeoutOverride)
		defer startContainerCallCtxCancel()
	}
	inspected, err := startContainer(startContainerCallCtx, r.orchestrator, containerName, string(containerID), streamOptions)
	return inspected, err
}

// attachTerminalIfNeeded sets up a terminal attach to the just-started container
// and stands up an HMP v1 ConnManager on the configured UDS path so external
// terminal clients can attach. The attach process and ConnManager are recorded
// on rcd and cleaned up by the container lifecycle (stop / exit / unknown /
// delete / shutdown).
//
// This method is a no-op when the container spec does not request a terminal.
// On any failure it stops the just-started container (best-effort) and closes
// the partially-allocated resources, then returns the error so the caller can
// transition the Container to FailedToStart.
//
// The attach process is started against r.LifetimeCtx (not the per-startup
// context) so it survives the startup goroutine returning; CreationFlagEnsureKillOnDispose
// ensures it is killed when DCP itself shuts down.
func (r *ContainerReconciler) attachTerminalIfNeeded(
	container *apiv1.Container,
	rcd *runningContainerData,
	log logr.Logger,
) error {
	terminalSpec := container.Spec.Terminal
	if terminalSpec == nil {
		return nil
	}

	if rcd.ptp != nil || rcd.connMgr != nil {
		log.V(1).Info("Container terminal attach already wired, skipping")
		return nil
	}

	socketMode := termpty.SocketModeListen
	if terminalSpec.SocketMode.Normalized() == apiv1.TerminalSocketModeConnect {
		socketMode = termpty.SocketModeConnect
	}

	initialCols, initialRows := termpty.NormalizeTerminalDimensions(terminalSpec.Cols, terminalSpec.Rows)
	connMgr, connMgrErr := termpty.NewConnManager(
		r.LifetimeCtx,
		nil,
		terminalSpec.UDSPath,
		socketMode,
		initialCols,
		initialRows,
		log,
	)
	if connMgrErr != nil {
		log.Error(connMgrErr, "Failed to create terminal connection manager; container cannot be started with terminal")
		// Best-effort: stop the running container so it does not linger without a terminal.
		if _, stopErr := r.stopContainerIfNecessary(r.LifetimeCtx, rcd.containerID, nil, log); stopErr != nil {
			log.Error(stopErr, "Failed to stop container after terminal connection manager creation failure")
		}
		return fmt.Errorf("failed to create terminal connection manager: %w", connMgrErr)
	}

	ptp, attachErr := r.orchestrator.AttachContainer(r.LifetimeCtx, containers.AttachContainerOptions{
		Container: string(rcd.containerID),
		Cols:      uint16(terminalSpec.Cols),
		Rows:      uint16(terminalSpec.Rows),
	})
	if attachErr != nil {
		log.Error(attachErr, "Failed to attach terminal to container")
		connMgr.Shutdown()
		if _, stopErr := r.stopContainerIfNecessary(r.LifetimeCtx, rcd.containerID, nil, log); stopErr != nil {
			log.Error(stopErr, "Failed to stop container after terminal attach failure")
		}
		return fmt.Errorf("failed to attach terminal to container: %w", attachErr)
	}

	attachMgrErr := connMgr.AttachProcess(ptp)
	if attachMgrErr != nil {
		log.Error(attachMgrErr, "Failed to attach process to terminal connection manager")
		cleanupCtx, cleanupCancel := process.WithDetachedStopTimeout(r.LifetimeCtx)
		defer cleanupCancel()
		if stopErr := ptp.Stop(cleanupCtx); stopErr != nil {
			log.Error(stopErr, "Failed to stop process after terminal connection manager creation failure")
		}
		if closeErr := ptp.PTY.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			log.Error(closeErr, "Failed to close PTY after terminal connection manager creation failure")
		}
		connMgr.Shutdown()
		if _, stopErr := r.stopContainerIfNecessary(r.LifetimeCtx, rcd.containerID, nil, log); stopErr != nil {
			log.Error(stopErr, "Failed to stop container after terminal connection manager creation failure")
		}
		return fmt.Errorf("failed to attach process to terminal connection manager: %w", attachMgrErr)
	}

	// Begin waiting for the attach process to exit so the ExitHandler fires
	// when it terminates. Without this, ConnManager.watchProcessExit would
	// only ever observe lifetime context cancellation, not the natural
	// process exit, and the terminal connection would not be torn down
	// when the container stops.
	if ptp.StartWaitForExit != nil {
		ptp.StartWaitForExit()
	}
	rcd.ptp = ptp
	rcd.connMgr = connMgr

	log.V(1).Info("Container terminal attached", "UDSPath", connMgr.SocketPath())
	return nil
}

func (r *ContainerReconciler) disableEndpointsAndHealthProbes(
	ctx context.Context,
	ctr *apiv1.Container,
	rcd *runningContainerData,
	log logr.Logger,
) {
	if len(ctr.Spec.HealthProbes) > 0 && (rcd == nil || pointers.TrueValue(rcd.healthProbesEnabled)) {
		log.V(1).Info("Disabling health probes for Container...")
		r.hpSet.DisableProbes(ctr)
		if rcd != nil {
			pointers.Make(&rcd.healthProbesEnabled, false)
		}
	}

	_ = removeEndpointsForWorkload(ctx, r, ctr, log)
}

func (r *ContainerReconciler) enableEndpointsAndHealthProbes(
	ctx context.Context,
	ctr *apiv1.Container,
	rcd *runningContainerData,
	inspected *containers.InspectedContainer,
	log logr.Logger,
) objectChange {
	if len(ctr.Spec.HealthProbes) > 0 && pointers.NotTrue(rcd.healthProbesEnabled) {
		log.V(1).Info("Enabling health probes for Container...")
		pointers.Make(&rcd.healthProbesEnabled, true)
		probeErr := r.hpSet.EnableProbes(ctr, ctr.Spec.HealthProbes)
		if probeErr != nil {
			// Should never happen (unless lifetime context is cancelled, but we should not be here in that case).
			log.Error(probeErr, "Could not enable health probes for Container")
		}
	}
	return ensureEndpointsForWorkload(ctx, r, ctr, nil, containerEndpointContext{
		inspected:      inspected,
		claimHostPorts: rcd.startupAttempted,
	}, log)
}

// containerEndpointContext carries runtime state used to create Container Endpoints.
type containerEndpointContext struct {
	inspected *containers.InspectedContainer
	// Whether this DCP instance created the container and is responsible for claiming its host ports.
	claimHostPorts bool
}

// NETWORKING SUPPORT METHODS

func (r *ContainerReconciler) runContainerLifecycleMonitor(rcd *runningContainerData, log logr.Logger) {
	if rcd == nil || rcd.runSpec == nil || !rcd.hasValidContainerID() {
		return
	}

	effectiveMode := rcd.runSpec.EffectiveMode()
	switch {
	case effectiveMode.ShouldDeleteContainer():
		if r.config.ProcessExecutor == nil {
			log.Error(fmt.Errorf("process executor is not configured"), "Could not start Container cleanup monitor")
			return
		}
		dcpproc.RunContainerWatcher(r.config.ProcessExecutor, string(rcd.containerID), log)

	case effectiveMode == apiv1.ContainerModePersistent:
		monitor, found, monitorErr := dcpproc.MonitorTargetFromFields(rcd.runSpec.MonitorPID, rcd.runSpec.MonitorTimestamp)
		if monitorErr != nil {
			log.Error(monitorErr, "Could not start persistent Container lifecycle monitor")
			return
		}
		if !found {
			return
		}
		if r.config.ProcessExecutor == nil {
			log.Error(fmt.Errorf("process executor is not configured"), "Could not start persistent Container lifecycle monitor")
			return
		}
		dcpproc.RunContainerWatcherForMonitorWithOptions(
			r.config.ProcessExecutor,
			monitor,
			string(rcd.containerID),
			dcpproc.ContainerWatcherOptions{StopOnly: true},
			log,
		)

	default:
		return
	}
}

// Connects the Container to networks as necessary, updating status.
// This method is executed as part of the reconciliation loop.
func (r *ContainerReconciler) handleContainerNetworkConnections(
	ctx context.Context,
	container *apiv1.Container,
	inspected *containers.InspectedContainer,
	rcd *runningContainerData,
	log logr.Logger,
) ([]string, objectChange) {
	connected, connectionErr := r.ensureContainerNetworkConnections(ctx, container, inspected, rcd, log)
	if connectionErr != nil {
		// The error was already logged by ensureContainerNetworkConnections()
		log.V(1).Info("An error occurred while managing container network connections, scheduling additional reconciliation...")
		return nil, additionalReconciliationNeeded
	}

	connectedNetworkNames := slices.Map[string](connected, func(n *apiv1.ContainerNetwork) string {
		return n.NamespacedName().String()
	})

	notConnected, newlyConnected := slices.Diff(container.Status.Networks, connectedNetworkNames)
	if len(notConnected) > 0 {
		log.V(1).Info("Container became disconnected from some networks, updating status...", "DisconnectedNetworks", notConnected)
	}
	if len(newlyConnected) > 0 {
		log.V(1).Info("Container became connected to new networks, updating status...", "ConnectedNetworks", newlyConnected)
	}

	if len(notConnected) > 0 || len(newlyConnected) > 0 {
		return connectedNetworkNames, statusChanged
	} else {
		return connectedNetworkNames, noChange
	}
}

func (r *ContainerReconciler) removeContainerNetworkConnections(
	ctx context.Context,
	container *apiv1.Container,
	log logr.Logger,
) {
	if !container.Spec.EffectiveMode().ShouldDeleteContainer() {
		return
	}

	var childNetworkConnections apiv1.ContainerNetworkConnectionList
	if err := r.List(ctx, &childNetworkConnections, ctrl_client.InNamespace(container.GetNamespace()), ctrl_client.MatchingFields{ownerKey: string(container.Name)}); err != nil {
		log.Error(err, "Failed to list child ContainerNetworkConnection objects")
		return
	}

	for i := range childNetworkConnections.Items {
		if err := r.Delete(ctx, &childNetworkConnections.Items[i], ctrl_client.PropagationPolicy(metav1.DeletePropagationBackground)); ctrl_client.IgnoreNotFound(err) != nil {
			log.Error(err, "Could not delete ContainerNetworkConnection object", "ContainerNetworkConnection", childNetworkConnections.Items[i].NamespacedName().String())
		}
	}
}

// This method compares the ContainerNetworkConnection objects for a container (indicating the ContainerNetworks a Container
// expects to be connected to) against the networks a container is actually connected to. It returns a list of ContainerNetworks
// the Container is connected to via a ContainerNetworkConnection. In addition, it creates or deletes ContainerNetworkConnection
// entries based on the networks property of the Container.
// The method is executed as part of the reconciliation loop.
func (r *ContainerReconciler) ensureContainerNetworkConnections(
	ctx context.Context,
	container *apiv1.Container,
	inspected *containers.InspectedContainer,
	rcd *runningContainerData,
	log logr.Logger,
) ([]*apiv1.ContainerNetwork, error) {
	var childNetworkConnections apiv1.ContainerNetworkConnectionList
	if err := r.List(ctx, &childNetworkConnections, ctrl_client.InNamespace(container.GetNamespace()), ctrl_client.MatchingFields{ownerKey: string(container.Name)}); err != nil {
		log.Error(err, "Failed to list child ContainerNetworkConnection objects")
		return []*apiv1.ContainerNetwork{}, err
	}

	if container.Spec.Networks == nil || container.Spec.Stop || !container.DeletionTimestamp.IsZero() || rcd.containerState == apiv1.ContainerStateFailedToStart {
		// Delete all connections if no networks are defined, stop has been requested, or the container is being deleted.
		//
		// We also delete all connections if the container fails to start, because the container orchestrator (Docker/Podman)
		// may not be able to attach a "dead" container to a network. Specifically, in dead state, inspecting the container
		// may result in NetworkSetting populated with desired network information, but inspecting the network will reveal
		// that the container is not connected to the network. Our ContainerNetwork controller is using network inspection
		// to determine if the container is connected to the network, so it will forever try to re-attach it, unsuccessfully,
		// if the ContainerNetworkConnection object is not deleted.
		var err error
		for i := range childNetworkConnections.Items {
			if deleteErr := r.Delete(ctx, &childNetworkConnections.Items[i], ctrl_client.PropagationPolicy(metav1.DeletePropagationBackground)); ctrl_client.IgnoreNotFound(deleteErr) != nil {
				err = errors.Join(err, deleteErr)
			}
		}

		if err != nil {
			// Report the failure so that the caller preserves the current network status and retries;
			// the connections still exist, so the container cannot be considered disconnected yet.
			log.Error(err, "Could not delete some child ContainerNetworkConnection objects")
			return []*apiv1.ContainerNetwork{}, err
		}

		return []*apiv1.ContainerNetwork{}, nil
	}

	var networks apiv1.ContainerNetworkList
	if err := r.List(ctx, &networks, ctrl_client.InNamespace(container.GetNamespace())); err != nil {
		log.Error(err, "Failed to list ContainerNetwork objects")
		return []*apiv1.ContainerNetwork{}, err
	}

	cID := rcd.containerID

	if inspected == nil {
		if cID == "" {
			err := fmt.Errorf("could not ensure ContainerNetworkConnections because the data about running container is missing")
			log.Error(err, "")
			return []*apiv1.ContainerNetwork{}, err
		}
		if i, err := inspectContainer(ctx, r.orchestrator, string(cID)); err != nil {
			log.Error(err, "Could not inspect the container")
			return []*apiv1.ContainerNetwork{}, err
		} else {
			inspected = i
		}
	}

	validConnectedNetworks := []*apiv1.ContainerNetwork{}
	expectedNetworks := []*apiv1.ContainerNetwork{}

	for i := range networks.Items {
		network := &networks.Items[i]

		index := slices.IndexFunc(childNetworkConnections.Items, func(cnc apiv1.ContainerNetworkConnection) bool {
			return commonapi.AsNamespacedName(cnc.Spec.ContainerNetworkName, container.GetNamespace()) == network.NamespacedName()
		})

		if index >= 0 {
			expectedNetworks = append(expectedNetworks, network)
		}
	}

	for i := range inspected.Networks {
		existingNetworkConnection := inspected.Networks[i]
		var containerNetwork *apiv1.ContainerNetwork
		found := slices.Any(expectedNetworks, func(network *apiv1.ContainerNetwork) bool {
			if network.Status.NetworkName == existingNetworkConnection.Name {
				containerNetwork = network
				return true
			}

			return false
		})

		if found {
			validConnectedNetworks = append(validConnectedNetworks, containerNetwork)
		}
	}

	// Remove any child ContainerNetworkConnections that don't correspond to an expected network
	for i := range childNetworkConnections.Items {
		connection := childNetworkConnections.Items[i]

		networkConnectionKey := containerNetworkConnectionKey{
			Container: container.NamespacedName(),
			Network:   commonapi.AsNamespacedName(connection.Name, container.Namespace),
		}

		found := slices.Any(*container.Spec.Networks, func(network apiv1.ContainerNetworkConnectionConfig) bool {
			return commonapi.AsNamespacedName(network.Name, container.GetNamespace()) == commonapi.AsNamespacedName(connection.Spec.ContainerNetworkName, container.GetNamespace())
		})

		if found {
			continue
		}

		if err := r.Delete(ctx, &connection, ctrl_client.PropagationPolicy(metav1.DeletePropagationBackground)); ctrl_client.IgnoreNotFound(err) != nil {
			log.Error(err, "Could not delete ContainerNetworkConnection object", "Network", connection.Spec.ContainerNetworkName)
		} else {
			log.Info("Removed a ContainerNetworkConnection connection", "Network", connection.Spec.ContainerNetworkName)
			delete(rcd.networkConnections, networkConnectionKey)
		}
	}

	// Create new ContainerNetworkConnections for any expected networks that don't have one
	for i := range *container.Spec.Networks {
		network := (*container.Spec.Networks)[i]

		namespacedNetworkName := commonapi.AsNamespacedName(network.Name, container.Namespace)

		networkConnectionKey := containerNetworkConnectionKey{
			Container: container.NamespacedName(),
			Network:   namespacedNetworkName,
		}

		_, found := rcd.networkConnections[networkConnectionKey]
		if found {
			// We should have already created a ContainerNetworkConnection object, wait for it to show up in a subsequent reconciliation
			continue
		}

		found = slices.Any(childNetworkConnections.Items, func(cnc apiv1.ContainerNetworkConnection) bool {
			namespacedConnection := commonapi.AsNamespacedName(cnc.Spec.ContainerNetworkName, container.Namespace)

			return namespacedConnection == namespacedNetworkName
		})

		if found {
			// Connection should exist
			continue
		}

		var containerNetwork *apiv1.ContainerNetwork
		for networkIndex := range networks.Items {
			if networks.Items[networkIndex].NamespacedName() == namespacedNetworkName {
				containerNetwork = &networks.Items[networkIndex]
				break
			}
		}

		uniqueName, _, err := MakeUniqueName(fmt.Sprint(container.Name, "-", namespacedNetworkName.Name))
		if err != nil {
			log.Error(err, "Could not generate unique name for ContainerNetworkConnection object")
			continue
		}

		// Otherwise, create a new ContainerNetworkConnection object.
		connection := &apiv1.ContainerNetworkConnection{
			ObjectMeta: metav1.ObjectMeta{
				Name:      uniqueName,
				Namespace: container.Namespace,
			},
			Spec: apiv1.ContainerNetworkConnectionSpec{
				ContainerNetworkName: namespacedNetworkName.String(),
				ContainerID:          string(cID),
				Aliases:              network.Aliases,
			},
		}

		if err = ctrl.SetControllerReference(container, connection, r.Scheme()); err != nil {
			log.Error(err, "Failed to set owner for network connection",
				"Network", namespacedNetworkName.String(),
			)
		}

		if err = r.Create(ctx, connection); err != nil {
			// Do not log an error if resource cleanup has started.
			if !apiv1.ResourceCreationProhibited.Load() {
				log.Error(err, "Could not persist ContainerNetworkConnection object",
					"Network", namespacedNetworkName.String(),
				)
			}
		} else {
			log.Info("Added new ContainerNetworkConnection", "Network", namespacedNetworkName.String())
			rcd.networkConnections[networkConnectionKey] = true
			if inspected != nil && containerNetwork != nil && inspectedContainerConnectedToNetwork(inspected, containerNetwork) &&
				!slices.Any(validConnectedNetworks, func(validNetwork *apiv1.ContainerNetwork) bool {
					return validNetwork.NamespacedName() == containerNetwork.NamespacedName()
				}) {
				validConnectedNetworks = append(validConnectedNetworks, containerNetwork)
			}
		}
	}

	return validConnectedNetworks, nil
}

func inspectedContainerConnectedToNetwork(inspected *containers.InspectedContainer, network *apiv1.ContainerNetwork) bool {
	if inspected == nil || network == nil || network.Status.NetworkName == "" {
		return false
	}

	return slices.Any(inspected.Networks, func(existingNetworkConnection containers.InspectedContainerNetwork) bool {
		return existingNetworkConnection.Name == network.Status.NetworkName
	})
}

func (r *ContainerReconciler) createEndpoints(
	ctx context.Context,
	owner ctrl_client.Object,
	serviceProducer commonapi.ServiceProducer,
	existingEndpoints []*apiv1.Endpoint,
	ecc containerEndpointContext,
	log logr.Logger,
) ([]*apiv1.Endpoint, error) {
	endpointName, _, err := MakeUniqueName(owner.GetName())
	if err != nil {
		log.Error(err, "Could not generate unique name for Endpoint object")
		return nil, err
	}

	bindAddress, hostPort, err := getHostBindAddressAndPortForPorts(
		v1PortsToCreateContainerPorts(owner.(*apiv1.Container).Spec.Ports), serviceProducer.Port, ecc.inspected, log)
	if err != nil {
		log.Error(err, "Could not determine host address and port for container port")
		return nil, err
	}
	hostAddress := normalizeHostAddress(bindAddress)
	if ecc.claimHostPorts {
		if bindAddress == "" {
			// Container orchestrators publish ports without a host IP on IPv4 loopback.
			bindAddress = networking.IPv4LocalhostDefaultAddress
		}
		// The container already publishes this binding, so a failed claim affects only coordination with other DCP instances.
		reservationErr := reserveServiceProducerEndpointPort(ctx, r, owner, serviceProducer, bindAddress, hostPort,
			containerPortResourceKey(owner.(*apiv1.Container)), log)
		if reservationErr != nil {
			log.Info("Could not reserve published Container host port", "Cause", reservationErr.Error())
		}
	}
	endpointExists := slices.Any(existingEndpoints, func(ep *apiv1.Endpoint) bool {
		return ep.Spec.ServiceName == serviceProducer.ServiceName &&
			ep.Spec.ServiceNamespace == owner.GetNamespace() &&
			ep.Spec.Address == hostAddress &&
			ep.Spec.Port == hostPort
	})
	if endpointExists {
		return nil, nil
	}

	// Otherwise, create a new Endpoint object.
	endpoint := &apiv1.Endpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      endpointName,
			Namespace: owner.GetNamespace(),
		},
		Spec: apiv1.EndpointSpec{
			ServiceNamespace: owner.GetNamespace(),
			ServiceName:      serviceProducer.ServiceName,
			Address:          hostAddress,
			Port:             hostPort,
		},
	}

	return []*apiv1.Endpoint{endpoint}, nil
}

func (r *ContainerReconciler) validateExistingEndpoints(
	ctx context.Context,
	owner ctrl_client.Object,
	serviceProducer commonapi.ServiceProducer,
	existingEndpoints []*apiv1.Endpoint,
	ecc containerEndpointContext,
	log logr.Logger,
) ([]*apiv1.Endpoint, []*apiv1.Endpoint, error) {
	hostAddress, hostPort, err := getHostAddressAndPortForContainerPort(owner.(*apiv1.Container).Spec, serviceProducer.Port, ecc.inspected, log)
	if err != nil {
		log.Error(err, "Could not determine host address and port for container port")
		return nil, nil, err
	}

	var valid, invalid []*apiv1.Endpoint
	for _, e := range existingEndpoints {
		if e.Spec.Address != hostAddress || e.Spec.Port != hostPort {
			invalid = append(invalid, e)
		} else {
			valid = append(valid, e)
		}
	}
	return valid, invalid, nil
}

// DOCKER/PODMAN CONTAINER MANAGEMENT METHODS

func (r *ContainerReconciler) processContainerEvent(em containers.EventMessage) {
	switch em.Action {
	// Any event that means the container has been started, stopped, or was removed, is interesting
	case containers.EventActionCreate, containers.EventActionDestroy, containers.EventActionDie, containers.EventActionDied, containers.EventActionKill, containers.EventActionOom, containers.EventActionStop, containers.EventActionRestart, containers.EventActionStart, containers.EventActionPrune, containers.EventActionExecDie, containers.EventActionHealthStatus:
		cID := containerID(em.Actor.ID)
		owner, rcd := r.runningContainers.BorrowByStateKey(cID)
		if rcd == nil {
			// We are not tracking this container
			return
		}

		if r.Log.V(1).Enabled() {
			r.Log.V(1).Info("Container event received, scheduling reconciliation", "ContainerID", GetShortId(string(cID)), "Event", em.String())
		}

		r.ScheduleReconciliation(owner)
	}
}

func (r *ContainerReconciler) processNetworkEvent(em containers.EventMessage) {
	switch em.Action {
	case containers.EventActionConnect, containers.EventActionDisconnect:
		val, found := em.Attributes["container"]
		if !found {
			// We could not identify the container this event applies to
			return
		}
		cID := containerID(val)

		owner, rcd := r.runningContainers.BorrowByStateKey(cID)
		if rcd == nil {
			// We are not tracking this container
			return
		}

		if r.Log.V(1).Enabled() {
			r.Log.V(1).Info("Network event received, scheduling reconciliation", "ContainerID", GetShortId(string(cID)), "Event", em.String())
		}

		r.ScheduleReconciliation(owner)
	}
}

// MISCELLANEOUS HELPER METHODS

func (r *ContainerReconciler) setContainerState(container *apiv1.Container, state apiv1.ContainerState) objectChange {
	change := noChange

	if container.Status.State != state {
		container.Status.State = state
		change = statusChanged
	}

	if container.Spec.EffectiveMode() == apiv1.ContainerModePersistent && persistentContainerLeaseReleaseState(state) {
		// Intentionally ignore errors: this is a defensive, idempotent release attempt for stable states.
		_ = r.releasePersistentContainerResourceLease(context.Background(), container, r.Log, true)
	}

	change |= updateContainerHealthStatus(container, state, r.Log)

	return change
}

func persistentContainerLeaseReleaseState(state apiv1.ContainerState) bool {
	switch state {
	case apiv1.ContainerStateRuntimeUnhealthy,
		apiv1.ContainerStateFailedToStart,
		apiv1.ContainerStateRunning,
		apiv1.ContainerStatePaused,
		apiv1.ContainerStateExited,
		apiv1.ContainerStateUnknown:
		return true
	default:
		return false
	}
}

func updateContainerHealthStatus(ctr *apiv1.Container, state apiv1.ContainerState, log logr.Logger) objectChange {
	var newHealthStatus apiv1.HealthStatus

	switch state {

	case apiv1.ContainerStateEmpty, apiv1.ContainerStatePending, apiv1.ContainerStateBuilding, apiv1.ContainerStateStarting, apiv1.ContainerStateNotFound, apiv1.ContainerStatePaused, apiv1.ContainerStateUnknown, apiv1.ContainerStateStopping:
		newHealthStatus = apiv1.HealthStatusCaution

	case apiv1.ContainerStateRunning:
		if len(ctr.Spec.HealthProbes) == 0 && len(ctr.Status.HealthProbeResults) == 0 {
			// The container has no configured health probes and no results (i.e. no configured healthcheck)
			newHealthStatus = apiv1.HealthStatusHealthy
		} else {
			newHealthStatus = health.HealthStatusFromProbeResults(ctr.Status.HealthProbeResults)
		}

	case apiv1.ContainerStateFailedToStart, apiv1.ContainerStateRuntimeUnhealthy:
		newHealthStatus = apiv1.HealthStatusUnhealthy

	case apiv1.ContainerStateExited:
		if ctr.Status.ExitCode == apiv1.UnknownExitCode || *ctr.Status.ExitCode == 0 {
			newHealthStatus = apiv1.HealthStatusCaution
		} else {
			newHealthStatus = apiv1.HealthStatusUnhealthy
		}

	default:
		// This should never happen and would indicate we failed to account for some Container state.
		// Report the status as unhealthy, but do not panic. This should be pretty visible for clients and cause a bug report.
		newHealthStatus = apiv1.HealthStatusUnhealthy
	}

	if ctr.Status.HealthStatus == newHealthStatus {
		return noChange
	}

	log.V(1).Info("Container health status changed",
		"NewHealthStatus", newHealthStatus,
		"OldHealthStatus", ctr.Status.HealthStatus,
	)
	ctr.Status.HealthStatus = newHealthStatus
	return statusChanged
}

func (r *ContainerReconciler) handleHealthProbeResults() {
	for {
		select {
		case <-r.LifetimeCtx.Done():
			return

		case report, isOpen := <-r.healthProbeCh.Out:
			if !isOpen {
				return
			}

			if report.Owner.Kind != containerKind {
				r.Log.Error(fmt.Errorf("container reconciler received health probe report for some other type of object"), "", "Kind", report.Owner.Kind)
				continue
			}

			containerName := report.Owner.NamespacedName
			cid, rcd := r.runningContainers.BorrowByNamespacedName(containerName)
			if rcd == nil {
				// Not tracking this Container anymore, most likely Container was deleted and we got a stale report.
				// We disable probes when the Container reaches final state AND just before removing the finalizer,
				// so it is very unlikely any Container health probes will go orphaned long-term.
				// See ExecutableReconciler.handleHealthProbeResults() for why calling DisableProbes(containerName) here
				// is not a good idea.

				continue
			}

			rcd.healthProbeResults[report.Probe.Name] = report.Result

			rcMap := r.runningContainers
			r.runningContainers.QueueDeferredOp(containerName, func(types.NamespacedName, containerID, *apiv1.Container) {
				// The run may have been deleted by the time we get here, so we do not care if Update() returns false.
				_ = rcMap.Update(containerName, cid, rcd)
			})

			r.ScheduleReconciliation(containerName)
		}
	}
}

func (r *ContainerReconciler) computeEffectiveEnvironment(
	ctx context.Context,
	ctr *apiv1.Container,
	acquiredRCD *runningContainerData,
	log logr.Logger,
) error {
	// Note: there is no value substitution by DCP for .env files, these are handled by container orchestrator directly.

	tmpl, err := templating.NewSpecValueTemplate(ctx, r, ctr, nil, nil, log)
	if err != nil {
		return err
	}

	for i, envVar := range acquiredRCD.runSpec.Env {
		substitutionCtx := fmt.Sprintf("environment variable %s", envVar.Name)
		effectiveValue, templateErr := templating.ExecuteTemplate(tmpl, ctr, envVar.Value, substitutionCtx, log)
		if templateErr != nil {
			return templateErr
		}

		acquiredRCD.runSpec.Env[i] = commonapi.EnvVar{Name: envVar.Name, Value: effectiveValue}
	}

	return nil
}

func (r *ContainerReconciler) computeEffectiveInvocationArgs(
	ctx context.Context,
	ctr *apiv1.Container,
	acquiredRCD *runningContainerData,
	log logr.Logger,
) error {
	tmpl, err := templating.NewSpecValueTemplate(ctx, r, ctr, nil, nil, log)
	if err != nil {
		return err
	}

	for i, arg := range acquiredRCD.runSpec.Args {
		substitutionCtx := fmt.Sprintf("argument %d", i)
		effectiveValue, templateErr := templating.ExecuteTemplate(tmpl, ctr, arg, substitutionCtx, log)
		if templateErr != nil {
			return templateErr
		}

		acquiredRCD.runSpec.Args[i] = effectiveValue
	}

	return nil
}

func (r *ContainerReconciler) onShutdown() {
	<-r.LifetimeCtx.Done()

	r.lock.Lock()
	defer r.lock.Unlock()
	r.cancelContainerWatch()

	r.runningContainers.Range(func(containerName types.NamespacedName, id containerID, rcd *runningContainerData) bool {
		rcd.deleteStartupLogFiles(r.Log)
		cleanupCtx, cleanupCancel := process.WithDetachedStopTimeout(r.LifetimeCtx)
		rcd.closeTerminalResources(cleanupCtx, r.config.ProcessExecutor, r.Log)
		cleanupCancel()
		_ = r.runningContainers.Update(containerName, id, rcd)
		return true
	})
	r.runningContainers.Clear()
}

func startupTaskFinished(writers ...usvc_io.ParagraphWriter) {
	for _, writer := range writers {
		if writer != nil {
			writer.NewParagraph()
		}
	}
}

func getStartupCommandOptions(startupStdoutWriter, startupStderrWriter usvc_io.ParagraphWriter) containers.StreamCommandOptions {
	return containers.StreamCommandOptions{
		// Do not allow the container orchestrator command to close startup log files--we might want to add to the log upon
		// command completion. The controller decides when the startup log is "done" and should be closed.
		StdOutStream: usvc_io.NopWriteCloser(startupStdoutWriter),
		StdErrStream: usvc_io.NopWriteCloser(startupStderrWriter),
	}
}
