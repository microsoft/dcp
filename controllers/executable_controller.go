/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package controllers

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/joho/godotenv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"
	controller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	apiv1 "github.com/microsoft/dcp/api/v1"
	"github.com/microsoft/dcp/internal/dcp"
	"github.com/microsoft/dcp/internal/health"
	"github.com/microsoft/dcp/internal/logs"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/internal/statestore"
	"github.com/microsoft/dcp/internal/templating"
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

type executableStateInitializerFunc = stateInitializerFunc[
	apiv1.Executable, *apiv1.Executable,
	ExecutableReconciler, *ExecutableReconciler,
	apiv1.ExecutableState,
	ExecutableRunInfo, *ExecutableRunInfo,
]

var executableStateInitializers = map[apiv1.ExecutableState]executableStateInitializerFunc{
	apiv1.ExecutableStateEmpty:         handleNewExecutable,
	apiv1.ExecutableStateStarting:      handleNewExecutable,
	apiv1.ExecutableStateRunning:       ensureExecutableRunningState,
	apiv1.ExecutableStateNotFound:      handleNewExecutable,
	apiv1.ExecutableStateStopping:      ensureExecutableStoppingState,
	apiv1.ExecutableStateTerminated:    ensureExecutableFinalState,
	apiv1.ExecutableStateFailedToStart: ensureExecutableFinalState,
	apiv1.ExecutableStateFinished:      ensureExecutableFinalState,
	apiv1.ExecutableStateUnknown:       ensureExecutableFinalState,
}

type runStateMap = ObjectStateMap[RunID, ExecutableRunInfo, *ExecutableRunInfo, *apiv1.Executable]

type ExecutableReconcilerConfig struct {
	StateStore         *statestore.Store
	ResourceLeaseOwner process.ProcessHandle
	WorkloadID         commonapi.WorkloadID
}

// ExecutableReconciler reconciles a Executable object
type ExecutableReconciler struct {
	*ReconcilerBase[apiv1.Executable, *apiv1.Executable]

	ExecutableRunners map[apiv1.ExecutionType]ExecutableRunner

	// A map that stores information about running Executables,
	// searchable by Executable name (first key), or run ID (second key).
	runs *runStateMap

	// Health probe set used to execute health probes.
	hpSet *health.HealthProbeSet

	// Channel used to receive health probe results.
	healthProbeCh *concurrency.UnboundedChan[health.HealthProbeReport]

	// A WorkQueue for operations related to stopping Executables (which might take a while).
	stopQueue *resiliency.WorkQueue

	config ExecutableReconcilerConfig
}

var (
	executableFinalizer string = fmt.Sprintf("%s/executable-reconciler", apiv1.GroupVersion.Group)
	executableKind             = apiv1.GroupVersion.WithKind(reflect.TypeOf(apiv1.Executable{}).Name())
)

const (
	// The maximum number of Executable stop operations that can be executed in parallel.
	// Since it mostly involves sending signals and waiting for the process to exit,
	// we take the maximum level of concurrency allowed by WorkQueue.
	maxParallelExecutableStops = math.MaxUint8
)

func NewExecutableReconciler(
	lifetimeCtx context.Context,
	client ctrl_client.Client,
	noCacheClient ctrl_client.Reader,
	log logr.Logger,
	executableRunners map[apiv1.ExecutionType]ExecutableRunner,
	healthProbeSet *health.HealthProbeSet,
) *ExecutableReconciler {
	return NewExecutableReconcilerWithConfig(
		lifetimeCtx,
		client,
		noCacheClient,
		log,
		executableRunners,
		healthProbeSet,
		ExecutableReconcilerConfig{},
	)
}

func NewExecutableReconcilerWithConfig(
	lifetimeCtx context.Context,
	client ctrl_client.Client,
	noCacheClient ctrl_client.Reader,
	log logr.Logger,
	executableRunners map[apiv1.ExecutionType]ExecutableRunner,
	healthProbeSet *health.HealthProbeSet,
	config ExecutableReconcilerConfig,
) *ExecutableReconciler {
	base := NewReconcilerBase[apiv1.Executable](client, noCacheClient, log, lifetimeCtx)

	r := ExecutableReconciler{
		ReconcilerBase:    base,
		ExecutableRunners: executableRunners,
		runs:              NewObjectStateMap[RunID, ExecutableRunInfo, *ExecutableRunInfo, *apiv1.Executable](),
		hpSet:             healthProbeSet,
		healthProbeCh:     concurrency.NewUnboundedChan[health.HealthProbeReport](lifetimeCtx),
		stopQueue:         resiliency.NewWorkQueue(lifetimeCtx, maxParallelExecutableStops),
		config:            config,
	}

	go r.handleHealthProbeResults()
	_, subscriptionErr := r.hpSet.Subscribe(r.healthProbeCh.In, executableKind)
	if subscriptionErr != nil {
		// Should never happen
		log.Error(subscriptionErr, "Could not subscribe to health probe results, the health of Executables will never be correctly reported")
	}

	return &r
}

func (r *ExecutableReconciler) SetupWithManager(mgr ctrl.Manager, name string) error {
	if indexErr := setupServiceProducerIndex(mgr, &apiv1.Executable{}); indexErr != nil {
		r.Log.Error(indexErr, "Failed to create index for Executable", "IndexField", serviceProducerServicesKey)
		return indexErr
	}

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: MaxConcurrentReconciles}).
		For(&apiv1.Executable{}).
		Owns(&apiv1.Endpoint{}).
		Watches(&apiv1.Service{}, handler.EnqueueRequestsFromMapFunc(requestServiceProducers(r.Client, &apiv1.ExecutableList{}, r.Log)),
			builder.WithPredicates(serviceCreated)).
		WatchesRawSource(r.GetReconciliationEventSource()).
		Named(name).
		Complete(r)
}

/*
The main reconciler function of the Executable controller.

Notes:
Updating the Executable path/working directory/arguments/environment will not effect an Executable run once it started.
Status will be updated based on the status of the corresponding run and the run will be terminated if
the Executable is deleted.
*/
func (r *ExecutableReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reader, log := r.StartReconciliation(req)

	// Check to see if the request context has already expired
	if ctx.Err() != nil {
		log.V(1).Info("Request context expired, nothing to do...")
		return ctrl.Result{}, nil
	}

	// Retrieve the Executable object
	exe := apiv1.Executable{}
	if err := reader.Get(ctx, req.NamespacedName, &exe); err != nil {
		if apierrors.IsNotFound(err) {
			// Ensure the cache of Executable to run ID is cleared
			r.runs.DeleteByNamespacedName(req.NamespacedName)
			log.V(1).Info("Executable not found, nothing to do...")
			getNotFoundCounter.Add(ctx, 1)
			return ctrl.Result{}, nil
		} else {
			log.Error(err, "Failed to Get() the Executable", "Exe", exe)
			getFailedCounter.Add(ctx, 1)
			return ctrl.Result{}, err
		}
	} else {
		getSucceededCounter.Add(ctx, 1)
	}

	// Route logs to the resource sink
	log = log.WithValues(logger.RESOURCE_LOG_STREAM_ID, exe.GetResourceId())

	var change objectChange
	patch := ctrl_client.MergeFromWithOptions(exe.DeepCopy(), ctrl_client.MergeFromWithOptimisticLock{})

	r.runs.RunDeferredOps(req.NamespacedName, &exe)

	if exe.DeletionTimestamp != nil && !exe.DeletionTimestamp.IsZero() {
		change = r.handleDeletionRequest(ctx, &exe, log)
	} else if change = ensureFinalizer(&exe, executableFinalizer, log); change != noChange {
		// If we added a finalizer, we'll do the additional reconciliation next call
	} else {
		change = r.manageExecutable(ctx, &exe, log)
	}

	delay := StandardDelay
	if _, runInfo := r.runs.BorrowByNamespacedName(req.NamespacedName); runInfo != nil && time.Now().Before(runInfo.portReservationRetryAfter) {
		delay = LongDelay
	}
	result, err := r.SaveChangesWithDelay(ctx, &exe, patch, change, delay, nil, log)
	if exe.Done() {
		log.V(1).Info("Executable reached done state")
	}
	return result, err
}

func (r *ExecutableReconciler) handleDeletionRequest(ctx context.Context, exe *apiv1.Executable, log logr.Logger) objectChange {
	_, runInfo := r.runs.BorrowByNamespacedName(exe.NamespacedName())
	effectiveMode := exe.Spec.EffectiveMode()

	if !effectiveMode.ShouldStopProcessOnDelete() {
		// Don't bother cleaning up the persistent resource record as it's either still running or a future run will detect it's stale and clean it up
		if runInfo != nil {
			runner, runnerErr := r.getExecutableRunner(exe, runInfo.startupStage)
			if runnerErr != nil {
				log.Error(runnerErr, "Could not release persistent Executable runner tracking", "RunID", runInfo.RunID)
			} else if releaseErr := runner.ReleaseRun(ctx, runInfo.RunID, log); releaseErr != nil {
				log.Error(releaseErr, "Could not release persistent Executable runner tracking", "RunID", runInfo.RunID)
			}
		}

		r.releaseExecutableControllerResources(ctx, exe, log)
		return deleteFinalizer(exe, executableFinalizer, log)
	}

	switch {
	case runInfo == nil:
		if effectiveMode == apiv1.ExecutableModeCleanup && exe.Status.State != apiv1.ExecutableStateNotFound {
			log.V(1).Info("Executable is being deleted, resolving cleanup target before deleting finalizer")
			return handleNewExecutable(ctx, r, exe, apiv1.ExecutableStateEmpty, nil, log) | additionalReconciliationNeeded
		}

		log.V(1).Info("Executable is being deleted (deleting finalizer only)...")
		releaseWorkloadPortReservations(ctx, exe.UID, log)
		return deleteFinalizer(exe, executableFinalizer, log)

	case runInfo.ExeState == apiv1.ExecutableStateStopping || runInfo.ExeState == apiv1.ExecutableStateStarting:
		log.V(1).Info("Executable is being deleted, waiting for it to exit transient state...",
			"CurrentState", runInfo.ExeState)
		return r.manageExecutable(ctx, exe, log)

	case runInfo.ExeState == apiv1.ExecutableStateRunning:
		log.V(1).Info("Executable is being deleted, but it needs to be stopped first...")
		runInfo.ExeState = apiv1.ExecutableStateStopping
		stoppingInitializer := getStateInitializer(executableStateInitializers, apiv1.ExecutableStateStopping, log)
		change := stoppingInitializer(ctx, r, exe, apiv1.ExecutableStateStopping, runInfo, log)
		r.runs.Update(exe.NamespacedName(), runInfo.RunID, runInfo)
		return change

	default:
		log.V(1).Info("Executable is being deleted (in final state; releasing resources and deleting finalizer)...",
			"CurrentState", runInfo.ExeState)
		r.releaseExecutableResources(ctx, exe, runInfo, log)
		r.runs.DeleteByNamespacedName(exe.NamespacedName())
		return deleteFinalizer(exe, executableFinalizer, log)
	}
}

func (r *ExecutableReconciler) manageExecutable(ctx context.Context, exe *apiv1.Executable, log logr.Logger) objectChange {
	targetExecutableState := exe.Status.State
	_, runInfo := r.runs.BorrowByNamespacedName(exe.NamespacedName())
	if runInfo != nil {
		// In-memory run info is not subject to issues related to caching
		// and failure to update Executable Status due to conflict, so it takes precedence.
		targetExecutableState = runInfo.ExeState
	}

	// Even if Executable.State == targetExecutableState, we still want to run the initializer
	// to ensure that Executable.Status is up to date and that the real-world resources
	// associated with Executable object are up to date.
	runInitializer := func(ctx context.Context) objectChange {
		initializer := getStateInitializer(executableStateInitializers, targetExecutableState, log)
		return initializer(ctx, r, exe, targetExecutableState, runInfo, log)
	}

	change := runInitializer(ctx)

	if runInfo != nil {
		r.runs.Update(exe.NamespacedName(), runInfo.RunID, runInfo)
	}

	return change
}

func handleNewExecutable(
	ctx context.Context,
	r *ExecutableReconciler,
	exe *apiv1.Executable,
	_ apiv1.ExecutableState,
	runInfo *ExecutableRunInfo,
	log logr.Logger,
) objectChange {
	effectiveMode := exe.Spec.EffectiveMode()
	reuseExisting := effectiveMode.ShouldReuseExisting()
	createIfMissing := effectiveMode.ShouldCreateIfMissing()

	// Run data created by this pass is not stored until startup begins, so values it evaluates do not survive a retry.
	unsavedRunInfo := runInfo == nil
	if unsavedRunInfo {
		runInfo = NewRunInfo(exe)
		runInfo.ExeState = apiv1.ExecutableStateStarting
		runInfo.RunID = getStartingRunID(exe.NamespacedName())
	}

	var persistentLease *statestore.ResourceLease
	defer func() {
		if persistentLease != nil {
			_ = persistentLease.Release(context.WithoutCancel(ctx))
		}
	}()

	if reuseExisting {
		var leaseErr error
		var record *statestore.PersistentProcessRecord
		persistentLease, record, leaseErr = r.acquirePersistentExecutableResourceLeaseAndRecord(ctx, exe, log)
		if errors.Is(leaseErr, statestore.ErrResourceLeaseHeld) {
			return additionalReconciliationNeeded
		}
		if leaseErr != nil {
			log.Error(leaseErr, "Could not acquire persistent Executable resource lease")
			return r.setExecutableState(exe, apiv1.ExecutableStateFailedToStart)
		}

		if record != nil {
			persistentRunner, persistentRunnerErr := r.getPersistentExecutableRunner(exe)
			if persistentRunnerErr != nil {
				log.Error(persistentRunnerErr, "The persistent Executable runner is not available")
				return r.setExecutableState(exe, apiv1.ExecutableStateFailedToStart)
			}

			findErr := persistentRunner.CheckProcessRunning(record.ProcessHandle())
			if exe.Spec.Stop {
				stopChange := noChange
				if findErr == nil {
					cleanupCtx, cleanupCancel := withDetachedExecutableStopTimeout(ctx)
					stopErr := persistentRunner.StopPersistentProcess(cleanupCtx, exe, record, log)
					cleanupCancel()
					if stopErr != nil {
						log.Error(stopErr, "Could not stop persistent Executable process", "PID", record.PID)
						return r.setExecutableState(exe, apiv1.ExecutableStateFailedToStart)
					}
				} else {
					log.Info("Persistent Executable process record is no longer running",
						"PID", record.PID,
						"Error", findErr.Error())
				}

				if exe.Status.ExecutionID != "" {
					exe.Status.ExecutionID = ""
					stopChange |= statusChanged
				}
				if exe.Status.PID != apiv1.UnknownPID {
					exe.Status.PID = apiv1.UnknownPID
					stopChange |= statusChanged
				}
				stopChange |= r.setExecutableState(exe, apiv1.ExecutableStateFinished)

				if deleteErr := record.Delete(ctx); deleteErr != nil {
					log.Error(deleteErr, "Could not delete persistent Executable process record", "ResourceKey", record.ResourceKey)
				}
				releaseReplacedPortReservations(ctx, exe.GetLeaseKey(), log)
				return stopChange
			}

			if findErr != nil {
				log.Info("Persistent Executable process record is stale; process is no longer running",
					"PID", record.PID,
					"Error", findErr.Error())
				if deleteErr := record.Delete(ctx); deleteErr != nil {
					log.Error(deleteErr, "Could not delete stale persistent Executable process record", "ResourceKey", record.ResourceKey)
					return r.setExecutableState(exe, apiv1.ExecutableStateFailedToStart)
				}
				releaseReplacedPortReservations(ctx, exe.GetLeaseKey(), log)
			} else {
				computed, environmentChange := r.computeExecutableEnvironment(ctx, exe, log, runInfo, false)
				if !computed {
					if unsavedRunInfo {
						// The next pass evaluates the templates again, so ports allocated by this pass would only accumulate.
						releaseWorkloadPortReservations(ctx, exe.UID, log)
					}
					return environmentChange
				}

				lifecycleKey, hasDefaultLifecycleKey, lifecycleKeyErr := exe.GetLifecycleKey()
				if lifecycleKeyErr != nil {
					log.Error(lifecycleKeyErr, "Could not calculate Executable lifecycle key")
					return r.setExecutableState(exe, apiv1.ExecutableStateFailedToStart)
				}

				if record.LifecycleKey != lifecycleKey {
					if hasDefaultLifecycleKey {
						args, env, other := calculatePersistentExecutableChanges(exe, record.LifecycleMetadata)
						log.Info("Found existing persistent Executable process record, but calculated lifecycle key does not match",
							"OldLifecycleKey", record.LifecycleKey,
							"NewLifecycleKey", lifecycleKey,
							"ArgChanges", args,
							"EnvChanges", env,
							"OtherChanges", other)
					} else {
						log.Info("Found existing persistent Executable process record, but custom lifecycle key does not match",
							"OldLifecycleKey", record.LifecycleKey,
							"NewLifecycleKey", lifecycleKey)
					}
					cleanupCtx, cleanupCancel := withDetachedExecutableStopTimeout(ctx)
					stopErr := persistentRunner.StopPersistentProcess(cleanupCtx, exe, record, log)
					cleanupCancel()
					if stopErr != nil {
						log.Error(stopErr, "Could not stop persistent Executable process with stale lifecycle key", "PID", record.PID)
						return environmentChange | r.setExecutableState(exe, apiv1.ExecutableStateFailedToStart)
					}
					if deleteErr := record.Delete(ctx); deleteErr != nil {
						log.Error(deleteErr, "Could not delete stale persistent Executable process record", "ResourceKey", record.ResourceKey)
						return environmentChange | r.setExecutableState(exe, apiv1.ExecutableStateFailedToStart)
					}
					releaseReplacedPortReservations(ctx, exe.GetLeaseKey(), log)
					if environmentChange != noChange {
						if unsavedRunInfo {
							releaseWorkloadPortReservations(ctx, exe.UID, log)
						}
						return environmentChange
					}
				} else {
					adopted, adoptionChange := r.adoptPersistentExecutableRecord(ctx, exe, runInfo, record, persistentRunner, log)
					if adopted {
						// Ports allocated while evaluating the lifecycle key are not used by the adopted process.
						releaseWorkloadPortReservations(ctx, exe.UID, log)
					}
					if adopted || adoptionChange != noChange {
						return environmentChange | adoptionChange
					}
				}
			}
		}
	}

	if !createIfMissing {
		releaseWorkloadPortReservations(ctx, exe.UID, log)
		return r.setExecutableState(exe, apiv1.ExecutableStateNotFound) | additionalReconciliationNeeded
	}

	if exe.Spec.Stop && runInfo.startupStage == StartupStageInitial && len(runInfo.startResults) == 0 {
		log.V(1).Info("No Executable process was found to stop")
		return r.setExecutableState(exe, apiv1.ExecutableStateFailedToStart)
	}

	if !exe.ShouldStart() {
		// We should wait to create an executable until the user clears Start = false
		log.V(1).Info("Waiting for the executable to be started")
		return noChange
	}

	change := r.startExecutable(ctx, exe, runInfo, log)
	return change
}

func ensureExecutableRunningState(
	ctx context.Context,
	r *ExecutableReconciler,
	exe *apiv1.Executable,
	_ apiv1.ExecutableState,
	runInfo *ExecutableRunInfo,
	log logr.Logger,
) objectChange {
	change := r.setExecutableState(exe, apiv1.ExecutableStateRunning)

	if runInfo == nil {
		// Might happen if the Executable is being deleted and the run was already terminated
		// (we are seeing stale Executable data due to Kubernetes container-runtime caching).
		return change
	}

	if exe.Spec.Stop {
		runInfo.ExeState = apiv1.ExecutableStateStopping
		change |= r.setExecutableState(exe, apiv1.ExecutableStateStopping)
		return change
	}

	// Ensure the status matches the current state.
	change |= runInfo.ApplyTo(exe, log)
	change |= r.enableEndpointsAndHealthProbes(ctx, exe, runInfo, log)
	return change
}

func ensureExecutableStoppingState(
	ctx context.Context,
	r *ExecutableReconciler,
	exe *apiv1.Executable,
	_ apiv1.ExecutableState,
	runInfo *ExecutableRunInfo,
	log logr.Logger,
) objectChange {
	change := r.setExecutableState(exe, apiv1.ExecutableStateStopping)

	if runInfo == nil {
		return change // See ensureExecutableRunningState() for explanation
	}

	if !runInfo.stopAttemptInitiated {
		log.V(1).Info("Attempting to stop the Executable...", "RunID", runInfo.RunID)
		var persistentLease *statestore.ResourceLease
		if exe.Spec.EffectiveMode().ShouldReuseExisting() {
			var leaseErr error
			persistentLease, _, leaseErr = r.acquirePersistentExecutableResourceLeaseAndRecord(ctx, exe, log)
			if errors.Is(leaseErr, statestore.ErrResourceLeaseHeld) {
				return change | additionalReconciliationNeeded
			}
			if leaseErr != nil {
				log.Error(leaseErr, "Could not acquire persistent Executable resource lease before stopping")
				return change | additionalReconciliationNeeded
			}
		}

		runInfo.stopAttemptInitiated = true
		runInfo.ExeState = apiv1.ExecutableStateStopping
		runInfoCopy := runInfo.Clone()
		err := r.stopQueue.Enqueue(r.stopExecutableFunc(exe, runInfoCopy, persistentLease, log))
		if err != nil {
			if persistentLease != nil {
				_ = persistentLease.Release(ctx)
			}
			log.Error(err, "Could not enqueue Executable stop operation")
			change |= ensureExecutableFinalState(ctx, r, exe, apiv1.ExecutableStateUnknown, runInfo, log)
			return change
		}
	}

	change |= runInfo.ApplyTo(exe, log)
	r.disableEndpointsAndHealthProbes(ctx, exe, runInfo, log)
	return change
}

func ensureExecutableFinalState(
	ctx context.Context,
	r *ExecutableReconciler,
	exe *apiv1.Executable,
	desiredState apiv1.ExecutableState,
	runInfo *ExecutableRunInfo,
	log logr.Logger,
) objectChange {
	change := r.setExecutableState(exe, desiredState)
	// Claims express intended use, so a final state releases them even when process cleanup was not confirmed.
	defer releaseWorkloadPortReservations(ctx, exe.UID, log)
	if runInfo == nil {
		return change // See ensureExecutableRunningState() for explanation
	}

	change |= runInfo.ApplyTo(exe, log) // Ensure the status matches the current state.
	r.disableEndpointsAndHealthProbes(ctx, exe, runInfo, log)
	return change
}

// Performs an attempt to start an Executable run.
// Main runner is tried first (Spec.ExecutionType), and if that fails and fallback runners are allowed (Spec.FallbackExecutionTypes),
// they are in the order specified, one at a time.
// This function is called from the reconciliation loop.
func (r *ExecutableReconciler) startExecutable(
	ctx context.Context,
	exe *apiv1.Executable,
	ri *ExecutableRunInfo,
	log logr.Logger,
) objectChange {
	if leaseErr := r.verifyPersistentExecutableResourceLeaseHeld(ctx, exe, log); leaseErr != nil {
		ri.ExeState = apiv1.ExecutableStateFailedToStart
		r.runs.Update(exe.NamespacedName(), ri.RunID, ri.Clone())
		return r.setExecutableState(exe, apiv1.ExecutableStateFailedToStart)
	}

	if ri.startupStage == StartupStageInitial && len(ri.startResults) == 0 {
		log.V(1).Info("Starting Executable...")
		r.runs.Store(exe.NamespacedName(), ri.RunID, ri.Clone())
	}

	environmentChanged := noChange

	if ri.startupStage == StartupStageInitial {
		if exe.Spec.PemCertificates != nil {
			prepareCertErr := r.prepareCertificateFiles(exe, log)
			if prepareCertErr != nil {
				// Error already logged in prepareCertificateFiles()
				ri.ExeState = apiv1.ExecutableStateFailedToStart
				r.runs.Update(exe.NamespacedName(), ri.RunID, ri.Clone())
				r.setExecutableState(exe, apiv1.ExecutableStateFailedToStart)
				return statusChanged
			}
		}
		ri.startupStage = StartupStageDataInitialized
		r.runs.Update(exe.NamespacedName(), ri.RunID, ri.Clone())
	}

	if len(ri.startResults) == 0 {
		computed, startupDataChanged := r.computeExecutableEnvironment(ctx, exe, log, ri, true)
		environmentChanged |= startupDataChanged
		if !computed {
			// Environment is not ready, or an error occurred; report it and let the next reconciliation try again.
			return environmentChanged
		}
	}

	if ri.startupStage >= StartupStageDefaultRunner && len(ri.startResults) == 0 { // Should never happen
		log.Error(errors.New("inconsistent Executable startup state"), "No startup results found despite startup stage indicating that a startup attempt was made")
		r.setExecutableState(exe, apiv1.ExecutableStateUnknown)
		return statusChanged | environmentChanged
	}

	var startResult *ExecutableStartResult = nil
	if len(ri.startResults) > 0 {
		startResult = ri.startResults[len(ri.startResults)-1]
	}

	if ri.startupStage >= StartupStageDefaultRunner && startResult != nil && startResult.ExeState == apiv1.ExecutableStateStarting {
		// Run attempt in progress, just make sure the Executable status is up to date.
		// When the attempt finishes, OnStartupCompleted() will schedule another reconciliation.
		return ri.ApplyTo(exe, log) | environmentChanged
	}

	// Helper function to update Executable status when the start attempt was successful.
	handleSuccessfulStart := func(res *ExecutableStartResult) objectChange {
		if exe.Spec.EffectiveMode().ShouldReuseExisting() {
			persistErr := r.upsertPersistentProcessRecord(ctx, exe, res)
			if persistErr != nil {
				log.Error(persistErr, "Could not persist Executable process record")
				r.cleanUpPersistentStartAfterRecordFailure(ctx, exe, ri.startupStage, res, log)
				releaseWorkloadPortReservations(ctx, exe.UID, log)

				now := metav1.NowMicro()
				ri.ExeState = apiv1.ExecutableStateFailedToStart
				ri.Pid = apiv1.UnknownPID
				ri.RunID = UnknownRunID
				ri.StartupTimestamp = now
				ri.FinishTimestamp = now
				change := ri.ApplyTo(exe, log)
				exe.Status.ExecutionID = ""
				exe.Status.PID = apiv1.UnknownPID
				r.runs.DeleteByNamespacedName(exe.NamespacedName())
				return change | r.setExecutableState(exe, apiv1.ExecutableStateFailedToStart)
			}
		}

		startingRunID := ri.RunID // Might be the temporary starting run ID. We need that to update the runs map.
		res.applyTo(ri)
		ri.ApplyTo(exe, log)
		r.setExecutableState(exe, ri.ExeState)
		r.runs.UpdateChangingStateKey(exe.NamespacedName(), startingRunID, res.RunID, ri.Clone())

		if res.ExeState == apiv1.ExecutableStateRunning && res.StartWaitForRunCompletion != nil {
			res.StartWaitForRunCompletion()
		}
		return statusChanged
	}

	var unknownStartupFailureErr error = errors.New("the reason for the Executable startup failure is unknown")

	// We got here either because this is the first attempt to start the Executable,
	// or because the previous, asynchronous attempt has completed (successfully or not).
	// So first we need to check the result of the previous startup attempt (if any).
	if startResult.IsSuccessfullyCompleted() {
		return handleSuccessfulStart(startResult) | environmentChanged
	} else if startResult != nil {
		runErr := startResult.StartupError
		if runErr == nil {
			runErr = unknownStartupFailureErr
		}
		log.Error(runErr, "An attempt to start the Executable failed")
		r.cleanUpFailedStartResources(ctx, exe, log)
	}

	// Try to start the Executable using available runner(s)
	for {
		uncertainStart := startResult != nil && errors.Is(startResult.StartupError, process.ErrProcessStartUncertain)
		if uncertainStart || allRunnersAttempted(ri.startupStage, exe) {
			if uncertainStart {
				log.Error(startResult.StartupError, "Process cleanup is unconfirmed; fallback execution will not be attempted")
			} else {
				log.Error(errors.New("all available Executable runners have been tried and failed"), "The Executable failed to start")
			}
			ri.ApplyTo(exe, log)
			exe.Status.ExecutionID = "" // Clear the starting execution ID
			r.setExecutableState(exe, apiv1.ExecutableStateFailedToStart)
			if startResult != nil {
				exe.Status.StartupTimestamp = startResult.CompletionTimestamp
			} else {
				exe.Status.StartupTimestamp = metav1.NowMicro()
			}
			exe.Status.FinishTimestamp = exe.Status.StartupTimestamp
			releaseWorkloadPortReservations(ctx, exe.UID, log)
			r.runs.DeleteByNamespacedName(exe.NamespacedName())
			return statusChanged | environmentChanged
		}

		computed, startupDataChanged := r.computeExecutableEnvironment(ctx, exe, log, ri, true)
		environmentChanged |= startupDataChanged
		if !computed {
			// Environment is not ready, or an error occurred; report it and let the next reconciliation try again.
			return environmentChanged
		}

		ri.startupStage++
		ri.startResults = append(ri.startResults, NewExecutableStartResult())
		r.runs.Update(exe.NamespacedName(), ri.RunID, ri.Clone())

		runner, runnerNotFoundErr := r.getExecutableRunner(exe, ri.startupStage)
		if runnerNotFoundErr != nil {
			log.Error(runnerNotFoundErr, "The Executable runner is not available", "StartupStage", ri.startupStage)
			continue
		}

		startResult = runner.StartRun(ctx, exe, r, log)
		if startResult == nil {
			// Should never happen
			log.Error(errors.New("the Executable runner returned nil result from StartRun() method"), "An attempt to start the Executable failed")
			r.cleanUpFailedStartResources(ctx, exe, log)
			continue
		}
		if startResult.ExeState == apiv1.ExecutableStateFailedToStart {
			runErr := startResult.StartupError
			if runErr == nil {
				runErr = unknownStartupFailureErr
			}
			log.Error(runErr, "An attempt to start the Executable failed")
			r.cleanUpFailedStartResources(ctx, exe, log)
			continue
		}

		if startResult.IsSuccessfullyCompleted() {
			return handleSuccessfulStart(startResult) | environmentChanged
		}

		// Asynchronous start in progress, wait for OnStartupCompleted() to be called
		return additionalReconciliationNeeded | environmentChanged
	}
}

func (r *ExecutableReconciler) cleanUpPersistentStartAfterRecordFailure(
	ctx context.Context,
	exe *apiv1.Executable,
	startupStage ExecutableStartuptStage,
	res *ExecutableStartResult,
	log logr.Logger,
) {
	if res == nil {
		return
	}

	cleanupCtx, cleanupCancel := withDetachedExecutableStopTimeout(ctx)
	defer cleanupCancel()

	if res.RunID != UnknownRunID {
		runner, runnerNotFoundErr := r.getExecutableRunner(exe, startupStage)
		if runnerNotFoundErr != nil {
			log.Error(runnerNotFoundErr, "The persistent Executable cannot be stopped after process record update failed")
		} else if stopErr := runner.StopRun(cleanupCtx, res.RunID, log); stopErr != nil {
			log.Error(stopErr, "Could not stop persistent Executable after process record update failed", "RunID", res.RunID)
		} else {
			releaseWorkloadPortReservations(cleanupCtx, exe.UID, log)
		}
	}

	removeOutputFile := func(path string, stream string) {
		if path == "" || osutil.EnvVarSwitchEnabled(usvc_io.DCP_PRESERVE_EXECUTABLE_LOGS) {
			return
		}
		if removeErr := logs.RemoveWithRetry(cleanupCtx, path); removeErr != nil {
			log.Error(removeErr, "Could not remove persistent Executable output file after process record update failed", "Path", path, "Stream", stream)
		}
	}

	removeOutputFile(res.StdOutFile, "stdout")
	removeOutputFile(res.StdErrFile, "stderr")
}

func (r *ExecutableReconciler) OnMainProcessChanged(runID RunID, pid process.Pid_t) {
	r.processRunChangeNotification("Run process changed", runID, pid, apiv1.UnknownExitCode, nil, func(ri *ExecutableRunInfo) {
		ri.ExeState = apiv1.ExecutableStateRunning
	})
}

func (r *ExecutableReconciler) OnRunCompleted(runID RunID, exitCode *int32, err error) {
	r.processRunChangeNotification("Run completed", runID, process.UnknownPID, exitCode, err, func(ri *ExecutableRunInfo) {
		ri.ExeState = apiv1.ExecutableStateFinished
		ri.FinishTimestamp = metav1.NowMicro()
	})
}

// Handle notification about main process change or run completion for an Executable run.
// This function runs outside of the reconciliation loop, so we just memorize the PID and process exit code
// (if available) in the run status map, and not attempt to modify any Executable object data.
func (r *ExecutableReconciler) processRunChangeNotification(
	runChangeDescription string,
	runID RunID,
	pid process.Pid_t,
	exitCode *int32,
	err error,
	updateExeState func(*ExecutableRunInfo),
) {
	name, runInfo := r.runs.BorrowByStateKey(runID)

	// It's possible we receive a notification about a run we are not tracking, but that means we
	// no longer care about its status, so we can just ignore it.
	if runInfo == nil {
		return
	}

	updateExeState(runInfo)

	log := r.Log.WithValues(
		logger.RESOURCE_LOG_STREAM_ID, runInfo.GetResourceId(),
		"Executable", name.String(),
		"RunID", runID,
		"LastState", runInfo.ExeState,
		"RunChange", runChangeDescription,
	)

	var effectiveExitCode *int32
	if err != nil {
		log.Info("Executable run could not be tracked",
			"Error", err.Error(),
		)
		effectiveExitCode = apiv1.UnknownExitCode
	} else {
		log.V(1).Info("Queue Executable run change",
			"PID", pid,
			"ExitCode", exitCode,
			"ExecutableState", runInfo.ExeState,
		)
		effectiveExitCode = exitCode
	}

	// Memorize PID and (if applicable) exit code
	runInfo.ExitCode = effectiveExitCode
	if pid > 0 {
		pointers.SetValue(&runInfo.Pid, int64(pid))
	}

	runMap := r.runs
	runIsTerminal := runInfo.ExeState.IsTerminal()
	r.runs.QueueDeferredOp(name, func(_ types.NamespacedName, _ RunID, exe *apiv1.Executable) {
		// The run may have been deleted by the time we get here, so we do not care if Update() returns false.
		_ = runMap.Update(name, runID, runInfo)
		if runIsTerminal && exe != nil && exe.Spec.EffectiveMode().ShouldReuseExisting() {
			ctx := context.Background()
			persistentLease, record, leaseErr := r.acquirePersistentExecutableResourceLeaseAndRecord(ctx, exe, log)
			if leaseErr != nil {
				if !errors.Is(leaseErr, statestore.ErrResourceLeaseHeld) {
					log.Error(leaseErr, "Could not acquire persistent Executable resource lease", "ResourceKey", exe.GetLeaseKey())
				}
			} else {
				defer func() {
					_ = persistentLease.Release(ctx)
				}()
				if record != nil {
					if deleteErr := record.Delete(ctx); deleteErr != nil {
						log.Error(deleteErr, "Could not delete persistent Executable process record", "Executable", exe.NamespacedName().String())
					}
				}
			}
		}
	})

	r.ScheduleReconciliation(name)
}

// Handle setting up process tracking once an Executable has transitioned from newly created or starting to a stable state such as running or finished.
func (r *ExecutableReconciler) OnStartupCompleted(
	exeName types.NamespacedName,
	startResult *ExecutableStartResult,
) {
	// OnStartingCompleted might be invoked asynchronously. To avoid race conditions,
	// we always queue updates to the runs map and run them as part of reconciliation function.

	if startResult == nil {
		// Should never happen
		r.Log.Error(
			errors.New("nil ExecutableStartResult received in OnStartupCompleted"),
			"Executable start result could not be processed",
			"Executable", exeName,
		)
		return
	}

	runMap := r.runs
	r.runs.QueueDeferredOp(exeName, func(_ types.NamespacedName, _ RunID, exe *apiv1.Executable) {
		log := r.Log.WithValues(
			logger.RESOURCE_LOG_STREAM_ID, exe.GetResourceId(),
			"Executable", exe.NamespacedName(),
			"Outcome", startResult.ExeState,
		)
		_, ri := r.runs.BorrowByNamespacedName(exeName)
		if ri == nil {
			// Should never happen
			log.Error(
				errors.New("could not find starting run data after Executable start attempt"),
				"No valid Executable run info could be found",
			)
			return
		}

		if ri.ExeState != apiv1.ExecutableStateStarting {
			// Startup attempt completed synchronously, this will be handled by the state initializer function
			// that is part of the reconciliation loop (startExecutable). Nothing to do here.
			return
		}

		log.V(1).Info("Executable completed startup attempt", "RunID", startResult.RunID)

		// Just store the result and let the reconciliation loop handle the rest.
		previousRunID := ri.RunID

		if len(ri.startResults) == 0 {
			// Should never happen
			log.Error(
				errors.New("inconsistent Executable startup state"),
				"No startup results found despite startup stage indicating that a startup attempt was made",
			)
			ri.ExeState = apiv1.ExecutableStateUnknown
		} else {
			current := ri.startResults[len(ri.startResults)-1]
			_ = current.UpdateFrom(startResult)
		}

		_ = runMap.UpdateChangingStateKey(exeName, previousRunID, ri.RunID, ri)

	})

	r.ScheduleReconciliation(exeName)
}

// Handles run message notifications from the Executable runner.
func (r *ExecutableReconciler) OnRunMessage(runID RunID, level RunMessageLevel, message string) {
	name, runInfo := r.runs.BorrowByStateKey(runID)
	if runInfo == nil {
		// Not tracking this run anymore (or it is not our run at all).
		return
	}

	log := r.Log.WithValues(
		logger.RESOURCE_LOG_STREAM_ID, runInfo.GetResourceId(),
		"Executable", name.String(),
		"RunID", runID,
	)

	switch level {

	case RunMessageLevelInfo:
		log.Info(message)

	case RunMessageLevelDebug:
		log.V(1).Info(message)

	case RunMessageLevelError:
		log.Error(fmt.Errorf("Executable run encountered an error"), message)

	default:
		// Should never happen
		log.V(1).Info("Executable runner emitted a message with unrecognized level", "Level", level, "Message", message)
	}
}

// Stops the underlying Executable run, if any.
// The Executable data update related to stopped run is handled by the caller.
// The passed runInfo is a copy that the method can modify
func (r *ExecutableReconciler) stopExecutableFunc(exe *apiv1.Executable, runInfo *ExecutableRunInfo, persistentLease *statestore.ResourceLease, log logr.Logger) func(context.Context) {
	return func(stopCtx context.Context) {
		cleanupCtx, cleanupCancel := withDetachedExecutableStopTimeout(stopCtx)
		defer cleanupCancel()

		if persistentLease != nil {
			defer func() {
				if releaseErr := persistentLease.Release(context.WithoutCancel(stopCtx)); releaseErr != nil {
					log.Error(releaseErr, "Could not release persistent Executable resource lease after stopping", "RunID", runInfo.RunID)
				}
			}()
		}

		runner, runnerNotFoundErr := r.getExecutableRunner(exe, runInfo.startupStage)
		if runnerNotFoundErr != nil {
			// Should never happen
			log.Error(runnerNotFoundErr, "The Executable cannot be stopped")
			return
		}

		stopErr := runner.StopRun(cleanupCtx, runInfo.RunID, log)
		if stopErr == nil {
			releaseWorkloadPortReservations(cleanupCtx, exe.UID, log)
		}

		// If the stop fails, we are not sure if the Executable is still running or not,
		// so we queue the transition to the unknown state. But if the stop succeeds,
		// OnRunCompleted() will be called and the transition to the final state will be handled there.

		if stopErr != nil {
			log.Error(stopErr, "Could not stop the Executable",
				"RunID", runInfo.RunID)
			runInfo.ExeState = apiv1.ExecutableStateUnknown
			exeName := exe.NamespacedName()

			runID := runInfo.RunID
			runMap := r.runs
			r.runs.QueueDeferredOp(exeName, func(types.NamespacedName, RunID, *apiv1.Executable) {
				// The run may have been deleted by the time we get here, so we do not care if Update() returns false.
				_ = runMap.Update(exeName, runID, runInfo)
			})

			r.ScheduleReconciliation(exeName)
		}
	}
}

func withDetachedExecutableStopTimeout(parent context.Context) (context.Context, context.CancelFunc) {
	if osutil.IsWindows() {
		return process.WithDetachedMonitoredProcessStopTimeout(parent)
	}
	return process.WithDetachedStopTimeout(parent)
}

func (r *ExecutableReconciler) getExecutableRunner(exe *apiv1.Executable, startupStage ExecutableStartuptStage) (ExecutableRunner, error) {
	var executionType apiv1.ExecutionType

	if startupStage <= StartupStageDefaultRunner {
		// Note, the runner might be necessary for stopping the run even if we haven't reached the default runner stage yet.
		executionType = exe.Spec.ExecutionType
		if executionType == "" {
			executionType = apiv1.ExecutionTypeProcess
		}
	} else {
		fallbackIndex := int(startupStage - 1)
		if len(exe.Spec.FallbackExecutionTypes) <= fallbackIndex {
			return nil, errors.New("startup progressed beyond available fallback execution types")
		}
		executionType = exe.Spec.FallbackExecutionTypes[fallbackIndex]
	}

	runner, found := r.ExecutableRunners[executionType]
	if !found {
		return nil, fmt.Errorf("no runner found for execution type '%s'", executionType)
	}

	return runner, nil
}

func allRunnersAttempted(currentStage ExecutableStartuptStage, exe *apiv1.Executable) bool {
	return int(currentStage) == len(exe.Spec.FallbackExecutionTypes)
}

func (r *ExecutableReconciler) releaseExecutableResources(
	ctx context.Context,
	exe *apiv1.Executable,
	runInfo *ExecutableRunInfo,
	log logr.Logger,
) {
	r.releaseExecutableControllerResources(ctx, exe, log)
	if !r.runnerOwnsOutputDeletion(ctx, exe, runInfo, log) {
		r.deleteOutputFiles(exe, log)
	}
	r.deleteCertificateFiles(exe, log)
}

func (r *ExecutableReconciler) runnerOwnsOutputDeletion(
	ctx context.Context,
	exe *apiv1.Executable,
	runInfo *ExecutableRunInfo,
	log logr.Logger,
) bool {
	if runInfo == nil ||
		runInfo.ExeState != apiv1.ExecutableStateUnknown ||
		osutil.EnvVarSwitchEnabled(usvc_io.DCP_PRESERVE_EXECUTABLE_LOGS) ||
		(exe.Status.StdOutFile == "" && exe.Status.StdErrFile == "") {
		return false
	}

	runner, runnerErr := r.getExecutableRunner(exe, runInfo.startupStage)
	if runnerErr != nil {
		log.Error(runnerErr, "Could not coordinate Executable output deletion with its runner", "RunID", runInfo.RunID)
		return false
	}
	outputCleanupRunner, supported := runner.(ExecutableOutputCleanupRunner)
	if !supported {
		return false
	}

	deleteErr := outputCleanupRunner.DeleteRunOutput(
		context.WithoutCancel(ctx),
		runInfo.RunID,
		exe.Status.StdOutFile,
		exe.Status.StdErrFile,
	)
	if deleteErr != nil {
		log.Error(deleteErr, "Could not coordinate Executable output deletion with its runner", "RunID", runInfo.RunID)
		return false
	}
	return true
}

// releaseExecutableControllerResources releases what the controller holds for an Executable whose finalizer is being removed,
// including port claims, which a retained persistent process does not keep.
func (r *ExecutableReconciler) releaseExecutableControllerResources(ctx context.Context, exe *apiv1.Executable, log logr.Logger) {
	r.disableEndpointsAndHealthProbes(ctx, exe, nil, log)
	releaseWorkloadPortReservations(ctx, exe.UID, log)
	logger.ReleaseResourceLog(exe.GetResourceId())
}

func (r *ExecutableReconciler) cleanUpFailedStartResources(ctx context.Context, exe *apiv1.Executable, log logr.Logger) {
	r.disableEndpointsAndHealthProbes(ctx, exe, nil, log)
	r.deleteOutputFiles(exe, log)
}

func (r *ExecutableReconciler) enableEndpointsAndHealthProbes(
	ctx context.Context,
	exe *apiv1.Executable,
	runInfo *ExecutableRunInfo,
	log logr.Logger,
) objectChange {
	// Only runs launched by this DCP instance have start results; adopted processes own their existing bindings.
	change := ensureEndpointsForWorkload(ctx, r, exe, runInfo.ReservedPorts, executableEndpointContext{
		claimProducerPorts: len(runInfo.startResults) > 0,
	}, log)

	if len(exe.Spec.HealthProbes) > 0 && pointers.NotTrue(runInfo.healthProbesEnabled) {
		log.V(1).Info("Enabling health probes for Executable...")

		// healthProbesEnabled is used to avoid enabling health probes multiple times for the same Executable
		// Enablement only fails if the lifetime context is cancelled, or under "should never happen" conditions,
		// so we set it unconditionally to avoid repeated attempts.
		pointers.Make(&runInfo.healthProbesEnabled, true)

		probeErr := r.hpSet.EnableProbes(exe, exe.Spec.HealthProbes)
		if probeErr != nil {
			log.Error(probeErr, "Could not enable health probes for Executable")
		}
	}
	return change
}

// executableEndpointContext carries Executable run state used to create Endpoints.
type executableEndpointContext struct {
	// Whether this DCP instance launched the run and is responsible for claiming its producer ports.
	claimProducerPorts bool
}

func (r *ExecutableReconciler) disableEndpointsAndHealthProbes(
	ctx context.Context,
	exe *apiv1.Executable,
	runInfo *ExecutableRunInfo,
	log logr.Logger,
) {
	if len(exe.Spec.HealthProbes) > 0 && (runInfo == nil || pointers.TrueValue(runInfo.healthProbesEnabled)) {
		log.V(1).Info("Disabling health probes for Executable...")
		r.hpSet.DisableProbes(exe)
		if runInfo != nil {
			pointers.Make(&runInfo.healthProbesEnabled, false)
		}
	}

	_ = removeEndpointsForWorkload(ctx, r, exe, log)
}

func (r *ExecutableReconciler) deleteOutputFiles(exe *apiv1.Executable, log logr.Logger) {
	// Do not bother updating the Executable object--this method is called when the object is being deleted.

	if osutil.EnvVarSwitchEnabled(usvc_io.DCP_PRESERVE_EXECUTABLE_LOGS) {
		return
	}

	if exe.Status.StdOutFile != "" {
		path := exe.Status.StdOutFile
		_ = r.stopQueue.Enqueue(func(opCtx context.Context) { // Only errors if lifetimeCtx is done
			if err := logs.RemoveWithRetry(opCtx, path); err != nil {
				log.Error(err, "Could not remove process's standard output file",
					"Path", path)
			}
		})
	}

	if exe.Status.StdErrFile != "" {
		path := exe.Status.StdErrFile
		_ = r.stopQueue.Enqueue(func(opCtx context.Context) {
			if err := logs.RemoveWithRetry(opCtx, path); err != nil {
				log.Error(err, "Could not remove process's standard error file",
					"Path", path)
			}
		})
	}
}

func (r *ExecutableReconciler) deleteCertificateFiles(exe *apiv1.Executable, log logr.Logger) {
	// Do not bother updating the Executable object--this method is called when the object is being deleted.

	if osutil.EnvVarSwitchEnabled(usvc_io.DCP_PRESERVE_EXECUTABLE_LOGS) {
		return
	}

	if exe.Spec.PemCertificates != nil {
		certsPath := filepath.Join(usvc_io.DcpTempDir(), exe.Name)
		removeErr := os.RemoveAll(certsPath)
		if removeErr != nil {
			log.Error(removeErr, "Could not remove temporary folder for PEM certificates", "Path", certsPath)
		}
	}
}

func (r *ExecutableReconciler) createEndpoints(
	ctx context.Context,
	owner ctrl_client.Object,
	serviceProducer commonapi.ServiceProducer,
	existingEndpoints []*apiv1.Endpoint,
	ecc executableEndpointContext,
	log logr.Logger,
) ([]*apiv1.Endpoint, error) {
	endpointName, _, err := MakeUniqueName(owner.GetName())
	if err != nil {
		log.Error(err, "Could not generate unique name for Endpoint object")
		return nil, err
	}

	if !networking.IsValidPort(int(serviceProducer.Port)) {
		return nil, fmt.Errorf("information about the port to expose the service is missing; service-producer annotation is invalid")
	}

	if ecc.claimProducerPorts {
		// The producer is already running, so a failed claim affects only coordination with other DCP instances.
		reservationErr := reserveServiceProducerEndpointPort(ctx, r, owner, serviceProducer, serviceProducer.Address, serviceProducer.Port,
			executablePortResourceKey(owner.(*apiv1.Executable)), log)
		if reservationErr != nil {
			log.Info("Could not reserve running Executable producer port", "Cause", reservationErr.Error())
		}
	}

	address := serviceProducer.Address
	switch address {
	case "":
		address = networking.Localhost
	case networking.IPv4AllInterfaceAddress:
		// The client/proxy cannot really reach the Executable through this address (it is "use all available interfaces" address),
		// but we can choose whatever available address we want, IPv4 localhost in particular.
		address = networking.IPv4LocalhostDefaultAddress
	case networking.IPv6AllInterfaceAddress:
		// Similar to the IPv4 case, we choose the IPv6 localhost address.
		address = networking.IPv6LocalhostDefaultAddress
	}

	endpointExists := slices.Any(existingEndpoints, func(ep *apiv1.Endpoint) bool {
		return ep.Spec.ServiceName == serviceProducer.ServiceName &&
			ep.Spec.ServiceNamespace == owner.GetNamespace() &&
			ep.Spec.Address == address &&
			ep.Spec.Port == serviceProducer.Port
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
			Address:          address,
			Port:             serviceProducer.Port,
		},
	}

	return []*apiv1.Endpoint{endpoint}, nil
}

func (r *ExecutableReconciler) validateExistingEndpoints(
	ctx context.Context,
	owner ctrl_client.Object,
	serviceProducer commonapi.ServiceProducer,
	existing []*apiv1.Endpoint,
	_ executableEndpointContext,
	log logr.Logger,
) ([]*apiv1.Endpoint, []*apiv1.Endpoint, error) {
	// Currently we do not support any scenario when Executable replicas change the ports they listen on
	// at run time, so once an Endpoint is created, it will always be "valid".
	return existing, nil, nil
}

// Computes the effective set of environment variables for the Executable run and stores it in Status.EffectiveEnv.
func (r *ExecutableReconciler) computeEffectiveEnvironment(
	ctx context.Context,
	exe *apiv1.Executable,
	reservedServicePorts map[types.NamespacedName]int32,
	reservations *networking.PortReservationSet,
	log logr.Logger,
) error {
	// Start with ambient environment.
	var envMap maps.StringKeyMap[string]
	if osutil.IsWindows() {
		envMap = maps.NewStringKeyMap[string](maps.StringMapModeCaseInsensitive)
	} else {
		envMap = maps.NewStringKeyMap[string](maps.StringMapModeCaseSensitive)
	}

	switch exe.Spec.AmbientEnvironment.Behavior {
	case "", apiv1.EnvironmentBehaviorInherit:
		envMap.Apply(maps.SliceToMap(os.Environ(), func(envStr string) (string, string) {
			parts := strings.SplitN(envStr, "=", 2)
			return parts[0], parts[1]
		}))
	case apiv1.EnvironmentBehaviorDoNotInherit:
		// Noop
	default:
		return fmt.Errorf("unknown environment behavior: %s", exe.Spec.AmbientEnvironment.Behavior)
	}

	// Add environment variables from .env files.
	if len(exe.Spec.EnvFiles) > 0 {
		if additionalEnv, err := godotenv.Read(exe.Spec.EnvFiles...); err != nil {
			log.Error(err, "Environment settings from .env file(s) were not applied.",
				"EnvFiles", exe.Spec.EnvFiles)
		} else {
			envMap.Apply(additionalEnv)
		}
	}

	// Add environment variables from the Spec.
	for _, envVar := range exe.Spec.Env {
		envMap.Override(envVar.Name, envVar.Value)
	}

	// Apply variable substitutions.

	tmpl, err := templating.NewSpecValueTemplate(ctx, r, exe, reservedServicePorts, reservations, log)
	if err != nil {
		return err
	}

	for key, value := range envMap.Data() {
		substitutionCtx := fmt.Sprintf("environment variable %s", key)
		effectiveValue, templateErr := templating.ExecuteTemplate(tmpl, exe, value, substitutionCtx, log)
		if templateErr != nil {
			return templateErr
		}
		envMap.Set(key, effectiveValue)
	}

	for _, prefix := range dcp.SuppressedEnvVarPrefixes {
		envMap.DeletePrefix(prefix)
	}

	exe.Status.EffectiveEnv = maps.MapToSlice[apiv1.EnvVar](envMap.Data(), func(key string, value string) apiv1.EnvVar {
		return apiv1.EnvVar{Name: key, Value: value}
	})

	return nil
}

// Computes effective invocation arguments for the Executable run and stores them in Status.EffectiveArgs.
func (r *ExecutableReconciler) computeEffectiveInvocationArgs(
	ctx context.Context,
	exe *apiv1.Executable,
	reservedServicePorts map[types.NamespacedName]int32,
	reservations *networking.PortReservationSet,
	log logr.Logger,
) error {
	tmpl, err := templating.NewSpecValueTemplate(ctx, r, exe, reservedServicePorts, reservations, log)
	if err != nil {
		return err
	}

	effectiveArgs := make([]string, len(exe.Spec.Args))
	for i, arg := range exe.Spec.Args {
		substitutionCtx := fmt.Sprintf("argument %s", arg)
		effectiveArg, templateErr := templating.ExecuteTemplate(tmpl, exe, arg, substitutionCtx, log)
		if templateErr != nil {
			return templateErr
		}
		effectiveArgs[i] = effectiveArg
	}

	exe.Status.EffectiveArgs = effectiveArgs
	return nil
}

// executablePortResourceKey returns the lease key recorded on a persistent Executable's port claims, or empty.
func executablePortResourceKey(exe *apiv1.Executable) string {
	if !exe.Spec.EffectiveMode().ShouldReuseExisting() {
		return ""
	}
	return exe.GetLeaseKey()
}

// Computes effective environment and invocation arguments for the Executable.
// Fixed producer ports are claimed only when the caller will launch a process; adoption candidates own existing bindings.
// Returned value indicates whether the method was successful or not, together with objectChange that indicates
// whether the Executable status was changed and whether another reconciliation iteration is needed.
// This method is called from the reconciliation loop.
func (r *ExecutableReconciler) computeExecutableEnvironment(
	ctx context.Context, exe *apiv1.Executable, log logr.Logger, ri *ExecutableRunInfo, claimFixedProducerPorts bool,
) (bool, objectChange) {
	// Ports reserved for services that the Executable implements without specifying the desired port to use (via service-producer annotation).
	reservedServicePorts := ri.ReservedPorts
	if reservedServicePorts == nil {
		reservedServicePorts = make(map[types.NamespacedName]int32)
	}
	ri.ReservedPorts = reservedServicePorts
	reservations, _ := workloadPortReservations.LoadOrStore(exe.UID, &networking.PortReservationSet{})
	defer func() {
		r.runs.Update(exe.NamespacedName(), ri.RunID, ri.Clone())
	}()

	markExecutableFailed := func() {
		ri.ExeState = apiv1.ExecutableStateFailedToStart
		r.setExecutableState(exe, apiv1.ExecutableStateFailedToStart)
		releaseWorkloadPortReservations(ctx, exe.UID, log)
	}

	producers, producersErr := commonapi.GetServiceProducersForObject(exe, log)
	if producersErr != nil {
		markExecutableFailed()
		return false, statusChanged
	}
	deleting := exe.DeletionTimestamp != nil && !exe.DeletionTimestamp.IsZero()
	if claimFixedProducerPorts && time.Now().Before(ri.portReservationRetryAfter) {
		if deleting {
			markExecutableFailed()
			return false, statusChanged
		}
		return false, additionalReconciliationNeeded
	}
	if claimFixedProducerPorts {
		var fixedBindings []ports.Binding
		for _, producer := range producers {
			if producer.Port == 0 {
				continue
			}
			producerBindings, bindingsErr := serviceProducerPortBindings(ctx, r.NoCacheClient, producer, producer.Address, producer.Port)
			if bindingsErr != nil {
				log.Error(bindingsErr, "Could not determine fixed Executable producer port bindings before startup")
				markExecutableFailed()
				return false, statusChanged
			}
			// A missing Service must not prevent startup; its protocol is reserved once available.
			if len(producerBindings) == 0 {
				log.V(1).Info("Deferring producer port reservation until its Service is available",
					"Service", producer.ServiceNamespacedName().String())
			}
			fixedBindings = append(fixedBindings, producerBindings...)
		}
		reserveErr := reservations.Reserve(ctx, log, executablePortResourceKey(exe), fixedBindings...)
		if errors.Is(reserveErr, statestore.ErrPortReservationHeld) && !deleting {
			log.Info("Fixed Executable producer port is reserved by another DCP instance, retrying startup", "Cause", reserveErr.Error())
			// Another instance usually holds the port for a while, so retry no sooner than the long reconciliation delay.
			ri.portReservationRetryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
			return false, r.setExecutableState(exe, apiv1.ExecutableStateStarting) | additionalReconciliationNeeded
		}
		if reserveErr != nil {
			log.Error(reserveErr, "Could not reserve fixed Executable producer ports before startup")
			markExecutableFailed()
			return false, statusChanged
		}
	}

	err := r.computeEffectiveEnvironment(ctx, exe, reservedServicePorts, reservations, log)
	if templating.IsTransientTemplateError(err) {
		if exe.DeletionTimestamp != nil && !exe.DeletionTimestamp.IsZero() {
			log.Info("Executable is being deleted while waiting to compute effective environment, aborting startup",
				"Cause", err.Error())
			markExecutableFailed()
			return false, statusChanged
		} else {
			log.Info("Could not compute effective environment for the Executable, retrying startup...",
				"Cause", err.Error())
			return false, r.setExecutableState(exe, apiv1.ExecutableStateStarting) | additionalReconciliationNeeded
		}
	} else if err != nil {
		log.Error(err, "Could not compute effective environment for the Executable")
		markExecutableFailed()
		return false, statusChanged
	}

	err = r.computeEffectiveInvocationArgs(ctx, exe, reservedServicePorts, reservations, log)
	if templating.IsTransientTemplateError(err) {
		if exe.DeletionTimestamp != nil && !exe.DeletionTimestamp.IsZero() {
			log.Info("Executable is being deleted while waiting to compute effective invocation arguments, aborting startup",
				"Cause", err.Error())
			markExecutableFailed()
			return false, statusChanged
		} else {
			log.Info("Could not compute effective invocation arguments for the Executable, retrying startup...",
				"Cause", err.Error())
			return false, r.setExecutableState(exe, apiv1.ExecutableStateStarting) | additionalReconciliationNeeded
		}
	} else if err != nil {
		log.Error(err, "Could not compute effective invocation arguments for the Executable")
		markExecutableFailed()
		return false, statusChanged
	}

	if len(reservedServicePorts) > 0 {
		log.V(1).Info("Reserving service ports...",
			"Services", maps.Keys(reservedServicePorts),
			"Ports", maps.Values(reservedServicePorts),
		)
	}
	return true, statusChanged // Status.EffectiveEnv and Status.EffectiveArgs were changed
}

func (r *ExecutableReconciler) prepareCertificateFiles(
	exe *apiv1.Executable,
	log logr.Logger,
) error {
	certsTempFolder, certsTempFolderErr := usvc_io.CreateTempFolder(filepath.Join(exe.Name, "certs"), osutil.PermissionOnlyOwnerReadWriteTraverse)
	if certsTempFolderErr != nil {
		if !errors.Is(certsTempFolderErr, os.ErrExist) {
			if exe.Spec.PemCertificates.ContinueOnError {
				log.Info("Could not create temporary folder for processing PEM certificates, continuing...", "Error", certsTempFolderErr.Error())
			} else {
				log.Error(certsTempFolderErr, "Could not create temporary folder for processing PEM certificates")
				return certsTempFolderErr
			}
		}

		return nil
	}

	bundle := []string{}
	fingerprints := []string{}
	for _, cert := range exe.Spec.PemCertificates.Certificates {
		fingerprint, fingerprintErr := cert.OpenSSLFingerprint()
		if fingerprintErr != nil {
			if exe.Spec.PemCertificates.ContinueOnError {
				log.Info("Could not compute certificate fingerprint, skipping certificate", "Thumbprint", cert.Thumbprint, "Error", fingerprintErr.Error())
				continue
			}
			log.Error(fingerprintErr, "Could not compute certificate fingerprint", "Thumbprint", cert.Thumbprint)
			return fingerprintErr
		}

		certFilepath := filepath.Join(certsTempFolder, fmt.Sprintf("%s.pem", cert.Thumbprint))
		certWriteErr := usvc_io.WriteFile(certFilepath, []byte(cert.Contents), osutil.PermissionOnlyOwnerReadWrite)
		if certWriteErr != nil {
			if exe.Spec.PemCertificates.ContinueOnError {
				log.Info("Could not write certificate to temporary folder, skipping certificate...", "Thumbprint", cert.Thumbprint, "Error", certWriteErr.Error())
				continue
			}

			log.Error(certWriteErr, "Could not write certificate to temporary folder", "Thumbprint", cert.Thumbprint)
			return certWriteErr
		}

		collisions := 0
		for _, existingFingerprint := range fingerprints {
			if existingFingerprint == fingerprint {
				collisions++
			}
		}

		if runtime.GOOS == "windows" {
			certWriteErr = usvc_io.WriteFile(filepath.Join(certsTempFolder, fmt.Sprintf("%s.%d", fingerprint, collisions)), []byte(cert.Contents), osutil.PermissionOnlyOwnerReadWrite)
		} else {
			// Create an OpenSSL style symlink for the certificate
			certWriteErr = os.Symlink(certFilepath, filepath.Join(certsTempFolder, fmt.Sprintf("%s.%d", fingerprint, collisions)))
		}

		if certWriteErr != nil {
			if exe.Spec.PemCertificates.ContinueOnError {
				log.Info("Could not create fingerprint symlink for certificate, skipping certificate...", "Thumbprint", cert.Thumbprint, "Error", certWriteErr.Error())
				continue
			}

			log.Error(certWriteErr, "Could not create fingerprint symlink for certificate", "Thumbprint", cert.Thumbprint)
			return certWriteErr
		} else {
			fingerprints = append(fingerprints, fingerprint)
		}

		bundle = append(bundle, cert.Contents)
	}

	bundleWriteErr := usvc_io.WriteFile(filepath.Join(usvc_io.DcpTempDir(), exe.Name, "cert.pem"), []byte(strings.Join(bundle, "\n")), osutil.PermissionOnlyOwnerReadWrite)
	if bundleWriteErr != nil {
		if exe.Spec.PemCertificates.ContinueOnError {
			log.Info("Could not write certificate bundle to temporary folder, continuing...", "Error", bundleWriteErr.Error())
		} else {
			log.Error(bundleWriteErr, "Could not write certificate bundle to temporary folder")
			return bundleWriteErr
		}
	}

	return nil
}

func (r *ExecutableReconciler) handleHealthProbeResults() {
	for {
		select {
		case <-r.LifetimeCtx.Done():
			return

		case report, isOpen := <-r.healthProbeCh.Out:
			if !isOpen {
				return
			}

			if report.Owner.Kind != executableKind {
				r.Log.Error(
					fmt.Errorf("executable reconciler received health probe report for some other type of object"),
					"Invalid health probe report",
					"Kind", report.Owner.Kind)
				continue
			}

			exeName := report.Owner.NamespacedName
			runID, runInfo := r.runs.BorrowByNamespacedName(exeName)
			if runInfo == nil {
				// Not tracking this Executable anymore, most likely Executable was deleted and we got a stale report.
				// We disable probes when the Executable reaches final state AND just before removing the finalizer,
				// so it is very unlikely any Executable health probes will go orphaned long-term.
				// It might look like it would be a good idea to call DisableProbes(exeName) here "just in case"
				// (DisableProbes() is idempotent), but it is not, for two reasons:
				// 1. handleHealthProbeResults() runs asynchronously compared to the main reconciliation loop,
				//    and calling DisableProbes() here might put us in a race condition with an Executable
				//    that is deleted and quickly re-created, a common .NET Aspire scenario.
				// 2. We cannot use deferred ops to avoid the race because we do not have a valid runInfo at this point.

				continue
			}

			runInfo.healthProbeResults[report.Probe.Name] = report.Result

			runMap := r.runs
			r.runs.QueueDeferredOp(exeName, func(types.NamespacedName, RunID, *apiv1.Executable) {
				// The run may have been deleted by the time we get here, so we do not care if Update() returns false.
				_ = runMap.Update(exeName, runID, runInfo)
			})

			r.ScheduleReconciliation(exeName)
		}
	}
}

func getStartingRunID(exeName types.NamespacedName) RunID {
	return RunID("__starting-" + exeName.String())
}

func (r *ExecutableReconciler) setExecutableState(exe *apiv1.Executable, state apiv1.ExecutableState) objectChange {
	change := noChange

	if exe.Status.State != state {
		exe.Status.State = state
		change = statusChanged

		if state.IsTerminal() && state != apiv1.ExecutableStateUnknown && exe.Status.FinishTimestamp.IsZero() {
			exe.Status.FinishTimestamp = metav1.NowMicro()
		}
	}

	if exe.Spec.EffectiveMode().ShouldReuseExisting() && persistentExecutableLeaseReleaseState(state) {
		// Intentionally ignore errors: this is a defensive, idempotent release attempt for stable states.
		_ = r.releasePersistentExecutableResourceLease(context.Background(), exe, r.Log, true)
	}

	change |= updateExecutableHealthStatus(exe, state, r.Log)

	return change
}

func persistentExecutableLeaseReleaseState(state apiv1.ExecutableState) bool {
	switch state {
	case apiv1.ExecutableStateRunning,
		apiv1.ExecutableStateTerminated,
		apiv1.ExecutableStateFailedToStart,
		apiv1.ExecutableStateFinished,
		apiv1.ExecutableStateUnknown:
		return true
	default:
		return false
	}
}

func updateExecutableHealthStatus(exe *apiv1.Executable, state apiv1.ExecutableState, log logr.Logger) objectChange {
	var newHealthStatus apiv1.HealthStatus

	switch state {
	case apiv1.ExecutableStateEmpty, apiv1.ExecutableStateStarting, apiv1.ExecutableStateNotFound, apiv1.ExecutableStateStopping, apiv1.ExecutableStateTerminated, apiv1.ExecutableStateUnknown:
		newHealthStatus = apiv1.HealthStatusCaution

	case apiv1.ExecutableStateRunning:
		if len(exe.Spec.HealthProbes) == 0 && len(exe.Status.HealthProbeResults) == 0 {
			newHealthStatus = apiv1.HealthStatusHealthy
		} else {
			newHealthStatus = health.HealthStatusFromProbeResults(exe.Status.HealthProbeResults)
		}

	case apiv1.ExecutableStateFailedToStart:
		newHealthStatus = apiv1.HealthStatusUnhealthy

	case apiv1.ExecutableStateFinished:
		if exe.Status.ExitCode == apiv1.UnknownExitCode || *exe.Status.ExitCode == 0 {
			newHealthStatus = apiv1.HealthStatusCaution
		} else {
			newHealthStatus = apiv1.HealthStatusUnhealthy
		}

	default:
		// This should never happen and would indicate we failed to account for some Executable state.
		// Report the status as unhealthy, but do not panic. This should be pretty visible for clients and cause a bug report.
		newHealthStatus = apiv1.HealthStatusUnhealthy
	}

	if exe.Status.HealthStatus == newHealthStatus {
		return noChange
	}

	log.V(1).Info("Executable health status changed",
		"NewHealthStatus", newHealthStatus,
		"OldHealthStatus", exe.Status.HealthStatus,
	)
	exe.Status.HealthStatus = newHealthStatus
	return statusChanged
}

var _ RunChangeHandler = (*ExecutableReconciler)(nil)
