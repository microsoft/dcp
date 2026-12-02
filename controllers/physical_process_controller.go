/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package controllers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"
	controller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/dcpproc"
	"github.com/microsoft/dcp/internal/launchenv"
	"github.com/microsoft/dcp/internal/logs"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/logger"
	"github.com/microsoft/dcp/pkg/maps"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/resiliency"
)

var (
	physicalProcessFinalizer = fmt.Sprintf("%s/physicalprocess-reconciler", apiv2.GroupVersion.Group)

	physicalProcessDataHandlers = map[physicalProcessState]physicalProcessDataHandlerFunc{
		physicalProcessStateResolve:       handlePhysicalProcessResolve,
		physicalProcessStateResolveRetry:  handlePhysicalProcessResolve,
		physicalProcessStateResolveFailed: handlePhysicalProcessTerminal,
		physicalProcessStateLaunch:        handlePhysicalProcessLaunchState,
		physicalProcessStateLaunchRetry:   handlePhysicalProcessLaunchState,
		physicalProcessStateLaunchFailed:  handlePhysicalProcessTerminal,
		physicalProcessStateLaunchSkipped: handlePhysicalProcessTerminal,
		physicalProcessStateRunning:       handlePhysicalProcessRunning,
		physicalProcessStateMissing:       handlePhysicalProcessTerminal,
		physicalProcessStateExited:        handlePhysicalProcessTerminal,
		physicalProcessStateInspectFailed: handlePhysicalProcessInspectFailed,
		physicalProcessStateStop:          handlePhysicalProcessStopState,
		physicalProcessStateStopRetry:     handlePhysicalProcessStopState,
		physicalProcessStateInvalid:       handlePhysicalProcessTerminal,
		0:                                 handleUnknownPhysicalProcessState,
	}
)

const descendantCleanupUnconfirmedMessage = "The root process is no longer running, but cleanup of all descendant processes could not be confirmed."

type physicalProcessDataHandlerFunc = stateInitializerFunc[
	apiv2.PhysicalProcess, *apiv2.PhysicalProcess,
	PhysicalProcessReconciler, *PhysicalProcessReconciler,
	physicalProcessState,
	physicalProcessData, *physicalProcessData,
]

type PhysicalProcessReconciler struct {
	*ReconcilerBase[apiv2.PhysicalProcess, *apiv2.PhysicalProcess]

	processExecutor    process.Executor
	processData        *ObjectStateMap[physicalProcessDataStateKey, physicalProcessData, *physicalProcessData, *apiv2.PhysicalProcess]
	operationQueue     *resiliency.WorkQueue
	outputCleanupQueue *resiliency.WorkQueue
}

func NewPhysicalProcessReconciler(
	lifetimeCtx context.Context,
	client ctrl_client.Client,
	noCacheClient ctrl_client.Reader,
	log logr.Logger,
	processExecutor process.Executor,
	outputCleanupQueue *resiliency.WorkQueue,
) *PhysicalProcessReconciler {
	return &PhysicalProcessReconciler{
		ReconcilerBase:     NewReconcilerBase[apiv2.PhysicalProcess](client, noCacheClient, log, lifetimeCtx),
		processExecutor:    processExecutor,
		processData:        NewObjectStateMap[physicalProcessDataStateKey, physicalProcessData, *physicalProcessData, *apiv2.PhysicalProcess](),
		operationQueue:     resiliency.NewWorkQueue(lifetimeCtx, MaxConcurrentReconciles),
		outputCleanupQueue: outputCleanupQueue,
	}
}

func (r *PhysicalProcessReconciler) SetupWithManager(mgr ctrl.Manager, name string) error {
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: MaxConcurrentReconciles}).
		For(&apiv2.PhysicalProcess{}).
		Watches(&apiv2.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.mapNamespaceToReconcileRequests(&apiv2.PhysicalProcessList{})), builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		WatchesRawSource(r.GetReconciliationEventSource()).
		Named(name).
		Complete(r)
}

func (r *PhysicalProcessReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reader, log := r.StartReconciliation(req)
	if ctx.Err() != nil {
		return ctrl.Result{}, nil
	}

	physicalProcess := apiv2.PhysicalProcess{}
	getErr := reader.Get(ctx, req.NamespacedName, &physicalProcess)
	if getErr != nil {
		if apierrors.IsNotFound(getErr) {
			_, missingData := r.processData.BorrowByNamespacedName(req.NamespacedName)
			if missingData != nil {
				if missingData.exitWatch != nil {
					missingData.exitWatch.cancel()
				}
				missingProcess := &apiv2.PhysicalProcess{ObjectMeta: metav1.ObjectMeta{UID: missingData.resourceUID}}
				defer logger.ReleaseResourceLog(missingProcess.GetResourceId())
				if !missingData.operationInProgress() {
					_ = missingData.closeOutputLogs(logs.CaptureFileCloseDefault, log)
					missingData.enqueueOutputCleanup(r.outputCleanupQueue,
						r.Log.WithValues("PhysicalProcess", req.NamespacedName, "ResourceUID", missingData.resourceUID))
				}
			}
			r.processData.DeleteByNamespacedName(req.NamespacedName)
			getNotFoundCounter.Add(ctx, 1)
			return ctrl.Result{}, nil
		}
		log.Error(getErr, "Failed to Get() the PhysicalProcess")
		getFailedCounter.Add(ctx, 1)
		return ctrl.Result{}, getErr
	}
	getSucceededCounter.Add(ctx, 1)
	log = log.WithValues(logger.RESOURCE_LOG_STREAM_ID, physicalProcess.GetResourceId())
	if owner := metav1.GetControllerOf(&physicalProcess); owner != nil &&
		owner.APIVersion == apiv2.GroupVersion.String() && (owner.Kind == "LogicalProcess" || owner.Kind == "ProjectProcess") && owner.UID != "" {
		logicalOwner := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{UID: owner.UID}}
		ownerStream := logicalOwner.GetResourceId()
		if owner.Kind == "ProjectProcess" {
			ownerStream = (&apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{UID: owner.UID}}).GetResourceId()
		}
		forwardedLog, forwardErr := logger.WithAdditionalResourceStream(log, ownerStream)
		if forwardErr != nil {
			log.Error(forwardErr, "Failed to attach owner system log stream")
		} else {
			log = forwardedLog
		}
	}

	r.processData.RunDeferredOps(req.NamespacedName, &physicalProcess)
	_, data := r.processData.BorrowByNamespacedName(physicalProcess.NamespacedName())
	patch := ctrl_client.MergeFromWithOptions(physicalProcess.DeepCopy(), ctrl_client.MergeFromWithOptimisticLock{})

	var change objectChange
	reconciliationDelay := StandardDelay
	if !physicalProcess.DeletionTimestamp.IsZero() && !data.operationInProgress() {
		change, reconciliationDelay = r.handleDeletionRequest(ctx, &physicalProcess, data, log)
	} else {
		change = ensureFinalizer(&physicalProcess, physicalProcessFinalizer, log)
		if change == noChange {
			change, reconciliationDelay = r.managePhysicalProcess(ctx, &physicalProcess, data, log)
		}
	}
	if !hasFinalizer(&physicalProcess, physicalProcessFinalizer) {
		defer logger.ReleaseResourceLog(physicalProcess.GetResourceId())
	}
	return r.SaveChangesWithDelay(
		ctx,
		&physicalProcess,
		patch,
		change,
		reconciliationDelay,
		nil,
		log,
	)
}

func (r *PhysicalProcessReconciler) managePhysicalProcess(
	ctx context.Context,
	physicalProcess *apiv2.PhysicalProcess,
	data *physicalProcessData,
	log logr.Logger,
) (objectChange, AdditionalReconciliationDelay) {
	if data == nil {
		namespaceReady, namespaceReason, namespaceErr := checkNamespaceReadiness(ctx, r.Client, physicalProcess.Namespace)
		if !namespaceReady {
			namespaceChange := noChange
			namespacePhase := apiv2.PhysicalProcessPhasePending
			namespaceMessage := namespaceReadinessMessage(physicalProcess.Namespace, namespaceReason)
			if namespaceErr != nil {
				log.Error(namespaceErr, "Failed to get namespace", "Namespace", physicalProcess.Namespace)
				namespacePhase = apiv2.PhysicalProcessPhaseUnknown
				namespaceMessage = fmt.Sprintf("Failed to get namespace: %v", namespaceErr)
				namespaceChange |= additionalReconciliationNeeded
			}
			namespaceChange |= setValue(&physicalProcess.Status.Phase, namespacePhase)
			namespaceChange |= setCondition(&physicalProcess.Status.Conditions, apiv2.ConditionReady,
				physicalProcess.Generation, metav1.ConditionFalse, namespaceReason, namespaceMessage)
			return namespaceChange, StandardDelay
		}
		data = &physicalProcessData{
			resourceUID: physicalProcess.UID, state: physicalProcessStateResolve,
		}
		r.processData.Store(physicalProcess.NamespacedName(), physicalProcessDataKey(physicalProcess), data.Clone())
	}
	handler := getStateInitializer(physicalProcessDataHandlers, data.state, log)
	change := handler(ctx, r, physicalProcess, data.state, data, log)
	if physicalProcess.Spec.PID != nil && data.state == physicalProcessStateRunning && data.exitWatch == nil {
		r.watchAdoptedPhysicalProcess(physicalProcess, data, log)
	}
	if data.exitWatch != nil && (data.state == physicalProcessStateExited || data.state == physicalProcessStateMissing ||
		data.state == physicalProcessStateInvalid || data.state == physicalProcessStateResolveFailed) {
		data.exitWatch.cancel()
		data.exitWatch = nil
	}
	stateKey, _ := r.processData.BorrowByNamespacedName(physicalProcess.NamespacedName())
	_ = r.processData.Update(physicalProcess.NamespacedName(), stateKey, data)
	dataChange, delay, valid := data.applyTo(physicalProcess)
	if !valid {
		log.Error(fmt.Errorf("invalid physical process state %v", data.state),
			"Physical process reached invalid reconciliation state")
	}
	return change | dataChange, delay
}

func (r *PhysicalProcessReconciler) watchAdoptedPhysicalProcess(resource *apiv2.PhysicalProcess, data *physicalProcessData, log logr.Logger) {
	watchCtx, cancelWatch := context.WithCancel(r.LifetimeCtx)
	watcher := &physicalProcessExitWatch{cancel: cancelWatch}
	data.exitWatch = watcher
	name, uid, handle := resource.NamespacedName(), resource.UID, data.handle
	go func() {
		defer cancelWatch()
		waitErr := r.processExecutor.WaitForProcessExit(watchCtx, handle)
		if watchCtx.Err() != nil {
			return
		}
		if waitErr != nil {
			log.Error(waitErr, "Failed to watch adopted physical process", "PID", handle.Pid)
		}
		queued := r.processData.QueueDeferredOp(name, func(currentName types.NamespacedName, _ physicalProcessDataStateKey, currentResource *apiv2.PhysicalProcess) {
			key, current := r.processData.BorrowByNamespacedName(currentName)
			if currentResource.UID != uid || current == nil || current.resourceUID != uid || current.handle != handle || current.exitWatch != watcher {
				return
			}
			current.exitWatch = nil
			if waitErr != nil && !current.operationInProgress() {
				current.state = physicalProcessStateInspectFailed
				current.failureReason = apiv2.PhysicalProcessReasonRuntimeProcessInspectFailed
				current.failureMessage = fmt.Sprintf("Failed to observe adopted process exit: %v", waitErr)
				current.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
			}
			_ = r.processData.Update(currentName, key, current)
		})
		if queued {
			r.ScheduleReconciliation(name)
		}
	}()
}

func handlePhysicalProcessResolve(
	_ context.Context,
	reconciler *PhysicalProcessReconciler,
	physicalProcess *apiv2.PhysicalProcess,
	_ physicalProcessState,
	data *physicalProcessData,
	log logr.Logger,
) objectChange {
	if data.state == physicalProcessStateResolveFailed {
		return noChange
	}
	if data.state == physicalProcessStateResolveRetry &&
		time.Now().Before(data.retryAfter) {
		return additionalReconciliationNeeded
	}
	return reconciler.establishPhysicalProcessTracking(physicalProcess, data, log)
}

func handlePhysicalProcessLaunchState(
	ctx context.Context,
	reconciler *PhysicalProcessReconciler,
	physicalProcess *apiv2.PhysicalProcess,
	_ physicalProcessState,
	data *physicalProcessData,
	log logr.Logger,
) objectChange {
	if data.state == physicalProcessStateLaunch {
		return noChange
	}
	if data.state == physicalProcessStateLaunchSkipped {
		return noChange
	}
	if data.state == physicalProcessStateLaunchFailed {
		return noChange
	}
	if data.state != physicalProcessStateLaunchRetry {
		return handleUnknownPhysicalProcessState(ctx, reconciler, physicalProcess, data.state, data, log)
	}
	change, _ := reconciler.handlePhysicalProcessLaunchFailed(physicalProcess, data, log)
	return change
}

func handlePhysicalProcessRunning(
	ctx context.Context,
	reconciler *PhysicalProcessReconciler,
	physicalProcess *apiv2.PhysicalProcess,
	_ physicalProcessState,
	data *physicalProcessData,
	log logr.Logger,
) objectChange {
	runningErr := reconciler.processExecutor.CheckProcessRunning(data.handle)
	if process.IsProcessGoneErr(runningErr) {
		data.state = physicalProcessStateExited
		data.finishedAt = time.Now()
		if data.cleanupUnconfirmed {
			markDescendantCleanupUnconfirmed(data, descendantCleanupUnconfirmedMessage)
		} else {
			data.failureReason = ""
			data.failureMessage = ""
		}
		return noChange
	}
	if runningErr != nil {
		log.Error(runningErr, "Failed to inspect runtime process", "PID", data.handle.Pid)
		data.state = physicalProcessStateInspectFailed
		data.failureReason = apiv2.PhysicalProcessReasonRuntimeProcessInspectFailed
		data.failureMessage = fmt.Sprintf("Failed to inspect runtime process: %v", runningErr)
		data.retryAfter = time.Now().Add(reconciler.ReconciliationDelay(LongDelay))
		return noChange
	}

	if physicalProcess.Spec.Stop {
		data.state = physicalProcessStateStop
		return additionalReconciliationNeeded
	}
	data.state = physicalProcessStateRunning
	if !data.cleanupUnconfirmed {
		data.failureReason = ""
		data.failureMessage = ""
	}
	return noChange
}

func handlePhysicalProcessInspectFailed(
	ctx context.Context,
	reconciler *PhysicalProcessReconciler,
	_ *apiv2.PhysicalProcess,
	_ physicalProcessState,
	data *physicalProcessData,
	log logr.Logger,
) objectChange {
	if time.Now().Before(data.retryAfter) {
		return additionalReconciliationNeeded
	}
	runningErr := reconciler.processExecutor.CheckProcessRunning(data.handle)
	if process.IsProcessGoneErr(runningErr) {
		data.state, data.finishedAt = physicalProcessStateExited, time.Now()
		if data.cleanupUnconfirmed {
			markDescendantCleanupUnconfirmed(data, descendantCleanupUnconfirmedMessage)
		} else {
			data.failureReason, data.failureMessage = "", ""
		}
		return additionalReconciliationNeeded
	}
	if runningErr != nil {
		log.Error(runningErr, "Failed to inspect runtime process", "PID", data.handle.Pid)
		data.failureReason = apiv2.PhysicalProcessReasonRuntimeProcessInspectFailed
		data.failureMessage = fmt.Sprintf("Failed to inspect runtime process: %v", runningErr)
		data.retryAfter = time.Now().Add(reconciler.ReconciliationDelay(LongDelay))
		return noChange
	}
	data.state, data.retryAfter = physicalProcessStateRunning, time.Time{}
	if !data.cleanupUnconfirmed {
		data.failureReason, data.failureMessage = "", ""
	}
	return additionalReconciliationNeeded
}

func handlePhysicalProcessStopState(
	ctx context.Context,
	reconciler *PhysicalProcessReconciler,
	physicalProcess *apiv2.PhysicalProcess,
	state physicalProcessState,
	data *physicalProcessData,
	log logr.Logger,
) objectChange {
	if data.workInProgress {
		return noChange
	}
	if data.state != physicalProcessStateStop && data.state != physicalProcessStateStopRetry {
		return handleUnknownPhysicalProcessState(ctx, reconciler, physicalProcess, state, data, log)
	}
	change, _ := reconciler.schedulePhysicalProcessStop(physicalProcess, data, log)
	return change
}

func handlePhysicalProcessTerminal(
	_ context.Context,
	_ *PhysicalProcessReconciler,
	_ *apiv2.PhysicalProcess,
	_ physicalProcessState,
	_ *physicalProcessData,
	_ logr.Logger,
) objectChange {
	return noChange
}

func handleUnknownPhysicalProcessState(
	_ context.Context,
	reconciler *PhysicalProcessReconciler,
	physicalProcess *apiv2.PhysicalProcess,
	_ physicalProcessState,
	data *physicalProcessData,
	log logr.Logger,
) objectChange {
	invalidState := data.state

	data.state = physicalProcessStateInvalid
	data.workInProgress = false
	data.failureReason = ""
	data.failureMessage = fmt.Sprintf("Physical process reached invalid reconciliation state %v.", invalidState)
	log.Error(
		fmt.Errorf("invalid physical process state %v", invalidState),
		"Physical process reached invalid reconciliation state",
	)
	return noChange
}

// establishPhysicalProcessTracking claims a process and updates data with the resulting
// tracking state.
func (r *PhysicalProcessReconciler) establishPhysicalProcessTracking(
	physicalProcess *apiv2.PhysicalProcess,
	data *physicalProcessData,
	log logr.Logger,
) objectChange {
	if data.handle.Pid > 0 && !data.handle.IdentityTime.IsZero() {
		return r.claimPhysicalProcessTracking(physicalProcess, data, data.handle)
	}
	if physicalProcess.Spec.PID == nil {
		if physicalProcess.Spec.Stop {

			data.state = physicalProcessStateLaunchSkipped
			data.failureMessage = ""
			return noChange
		}
		change, _ := r.schedulePhysicalProcessLaunch(physicalProcess, data, log)
		return change
	}

	pid, pidErr := process.Int64_ToPidT(*physicalProcess.Spec.PID)
	if pidErr != nil {
		data.state = physicalProcessStateResolveFailed
		data.failureMessage = fmt.Sprintf("Invalid process ID: %v", pidErr)
		return noChange
	}
	probedHandle, probeErr := r.processExecutor.FindProcessHandle(pid)
	if process.IsProcessGoneErr(probeErr) {
		cleanupUnconfirmed := data.cleanupUnconfirmed
		*data = physicalProcessData{
			resourceUID: physicalProcess.UID,
			state:       physicalProcessStateMissing,

			handle:     process.NewHandle(pid, time.Time{}),
			finishedAt: time.Now(),
		}
		if cleanupUnconfirmed {
			markDescendantCleanupUnconfirmed(data, descendantCleanupUnconfirmedMessage)
		}
		// The process identity was never claimed, so the state stays keyed by the resource UID.
		return noChange
	}
	if probeErr != nil {
		log.Error(probeErr, "Failed to inspect runtime process", "PID", pid)
		data.state = physicalProcessStateResolveRetry
		data.failureReason = apiv2.PhysicalProcessReasonRuntimeProcessInspectFailed
		data.failureMessage = fmt.Sprintf("Failed to inspect runtime process: %v", probeErr)
		data.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
		return noChange
	}
	if probedHandle.IdentityTime.IsZero() {
		data.state = physicalProcessStateResolveRetry
		data.failureReason = apiv2.PhysicalProcessReasonRuntimeProcessInspectFailed
		data.failureMessage = "Failed to determine the runtime process identity timestamp."
		data.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
		return noChange
	}
	if !physicalProcess.Spec.IdentityTimestamp.IsZero() &&
		!osutil.Within(physicalProcess.Spec.IdentityTimestamp.Time, probedHandle.IdentityTime, process.ProcessIdentityTimeMaximumDifference) {
		data.state = physicalProcessStateMissing
		data.finishedAt = time.Now()
		data.failureReason = apiv2.PhysicalProcessReasonRuntimeProcessMissing
		data.failureMessage = "The process identity no longer matches the referenced PID."
		return noChange
	}
	return r.claimPhysicalProcessTracking(physicalProcess, data, probedHandle)
}

// Claims the process identity for this resource, recording a retry when another
// PhysicalProcess already owns it.
func (r *PhysicalProcessReconciler) claimPhysicalProcessTracking(
	physicalProcess *apiv2.PhysicalProcess,
	data *physicalProcessData,
	handle process.ProcessHandle,
) objectChange {
	oldStateKey := physicalProcessDataKey(physicalProcess)
	claimedData := &physicalProcessData{
		resourceUID: physicalProcess.UID,
		state:       physicalProcessStateRunning,

		handle: handle,
	}
	if data.handle == handle && data.cleanupUnconfirmed {
		markDescendantCleanupUnconfirmed(claimedData, data.failureMessage)
	}
	if data.handle == handle {
		claimedData.exitWatch = data.exitWatch
	}
	newStateKey := physicalProcessHandleDataKey(handle)
	owner, updated := r.processData.UpdateChangingStateKeyIfUnclaimed(
		physicalProcess.NamespacedName(),
		oldStateKey,
		newStateKey,
		claimedData,
	)
	if !updated {
		if owner == (types.NamespacedName{}) {
			return additionalReconciliationNeeded
		}
		data.state = physicalProcessStateResolveRetry
		data.handle = handle
		data.failureReason = apiv2.PhysicalProcessReasonRuntimeProcessAlreadyTracked
		data.failureMessage = fmt.Sprintf("Runtime process is already tracked by PhysicalProcess %q.", owner.String())
		data.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
		return noChange
	}
	*data = *claimedData.Clone()
	return noChange
}

func (r *PhysicalProcessReconciler) handlePhysicalProcessLaunchFailed(
	physicalProcess *apiv2.PhysicalProcess,
	data *physicalProcessData,
	log logr.Logger,
) (objectChange, AdditionalReconciliationDelay) {
	if physicalProcess.Spec.Stop {

		data.state = physicalProcessStateLaunchSkipped
		data.handle = process.ProcessHandle{}
		data.failureMessage = ""
		data.retryAfter = time.Time{}
		return noChange, StandardDelay
	}
	if time.Now().Before(data.retryAfter) {
		return additionalReconciliationNeeded, LongDelay
	}
	return r.schedulePhysicalProcessLaunch(physicalProcess, data, log)
}

func (r *PhysicalProcessReconciler) schedulePhysicalProcessLaunch(
	physicalProcess *apiv2.PhysicalProcess,
	currentData *physicalProcessData,
	log logr.Logger,
) (objectChange, AdditionalReconciliationDelay) {
	stateKey := physicalProcessDataKey(physicalProcess)
	data := &physicalProcessData{
		resourceUID: physicalProcess.UID,
		state:       physicalProcessStateLaunch, workInProgress: true,
		stdout: currentData.stdout, stderr: currentData.stderr,
	}
	if !r.processData.Update(physicalProcess.NamespacedName(), stateKey, data) {
		return additionalReconciliationNeeded, StandardDelay
	}
	currentData.UpdateFrom(data)

	processSnapshot := physicalProcess.DeepCopy()
	enqueueErr := r.operationQueue.Enqueue(func(operationCtx context.Context) {
		r.launchPhysicalProcess(operationCtx, processSnapshot, stateKey, data.Clone(), log)
	})
	if enqueueErr != nil {
		failedData := data.Clone()
		failedData.state = physicalProcessStateLaunchRetry
		failedData.workInProgress = false
		failedData.failureMessage = fmt.Sprintf("Failed to queue physical process launch: %v", enqueueErr)
		failedData.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
		currentData.UpdateFrom(failedData)
		return noChange, StandardDelay
	}
	return noChange, StandardDelay
}

func (r *PhysicalProcessReconciler) launchPhysicalProcess(
	operationCtx context.Context,
	physicalProcess *apiv2.PhysicalProcess,
	stateKey physicalProcessDataStateKey,
	data *physicalProcessData,
	log logr.Logger,
) {
	processConfig := physicalProcess.Spec.Process
	if operationErr := operationCtx.Err(); operationErr != nil {
		_ = data.closeOutputLogs(logs.CaptureFileCloseDefault, log)
		data.state = physicalProcessStateLaunchRetry
		data.failureMessage = fmt.Sprintf("Physical process launch canceled before starting: %v", operationErr)
		data.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
		r.queuePhysicalProcessDataResult(physicalProcess, stateKey, data)
		return
	}

	captureErr := data.ensureOutputLogs(physicalProcess)
	if captureErr != nil {
		log.Error(captureErr, "Failed to prepare process output capture")
		data.state = physicalProcessStateLaunchFailed
		data.failureMessage = captureErr.Error()
		r.queuePhysicalProcessDataResult(physicalProcess, stateKey, data)
		return
	}
	cmd := exec.Command(processConfig.ExecutablePath, processConfig.Args...)
	cmd.Dir = processConfig.WorkingDirectory
	cmd.Env = physicalProcessEnvironment(processConfig)
	if osutil.IsWindows() {
		process.ForkFromParent(cmd)
	}
	if processConfig.RetainRuntimeProcess {
		cmd.Stdout, cmd.Stderr = data.stdout.DirectFile, data.stderr.DirectFile
	} else {
		cmd.Stdout, cmd.Stderr = data.stdout.Writer, data.stderr.Writer
		cmd.WaitDelay = 2 * time.Second
	}

	processCtx := operationCtx
	var creationFlags process.ProcessCreationFlag = process.CreationFlagEnsureKillOnDispose
	if processConfig.RetainRuntimeProcess {
		processCtx = context.WithoutCancel(operationCtx)
		creationFlags = process.CreationFlagsNone
	}

	// The executor may invoke the exit handler before StartProcess() returns, for example when the
	// process context is already done, so the launched process identity is published atomically.
	// Exits reported before the identity is published, or for a launch that is being abandoned,
	// belong to no tracked process and are dropped.
	var launchedHandle atomic.Pointer[process.ProcessHandle]
	exitHandler := process.ProcessExitHandlerFunc(func(pid process.Pid_t, exitCode int32, exitErr error) {
		_ = data.closeOutputLogs(logs.CaptureFileCloseDefault, log)
		expectedHandle := launchedHandle.Load()
		if expectedHandle == nil {
			return
		}
		r.processExited(physicalProcess.NamespacedName(), physicalProcess.UID, *expectedHandle, pid, exitCode, exitErr)
	})
	handle, startWaitForExit, startErr := r.processExecutor.StartProcess(processCtx, cmd, exitHandler, creationFlags, nil)
	if processConfig.RetainRuntimeProcess || startErr != nil {
		// Retained children inherit their own file handles; no DCP pipe or open descriptor is needed.
		_ = data.closeOutputLogs(logs.CaptureFileCloseDefault, log)
	}
	if startErr != nil {
		data.state = physicalProcessStateLaunchFailed
		data.failureMessage = fmt.Sprintf("Failed to launch physical process: %v", startErr)
		data.retryAfter = time.Time{}
		log.Error(startErr, "Failed to launch physical process")
		if errors.Is(startErr, process.ErrProcessStartUncertain) {
			log.Error(startErr, "Process cleanup is unconfirmed; launch will not be retried")
		}
		r.queuePhysicalProcessDataResult(physicalProcess, stateKey, data)
		return
	}
	if handleErr := handle.Validate(); handleErr != nil {
		_ = data.closeOutputLogs(logs.CaptureFileCloseDefault, log)
		data.state = physicalProcessStateLaunchFailed
		data.handle = process.ProcessHandle{}
		data.retryAfter = time.Time{}
		data.failureMessage = fmt.Sprintf("Physical process launch returned an invalid identity for PID %d; the process cannot be stopped safely and launch will not be retried: %v", handle.Pid, handleErr)
		log.Error(handleErr, "Process executor returned an invalid identity; refusing PID-only cleanup")
		r.queuePhysicalProcessDataResult(physicalProcess, stateKey, data)
		if startWaitForExit != nil {
			startWaitForExit()
		}
		return
	}

	publishedHandle := handle
	launchedHandle.Store(&publishedHandle)
	data.handle = handle
	data.state = physicalProcessStateRunning
	data.failureMessage = ""
	data.retryAfter = time.Time{}
	r.runPhysicalProcessLifecycleMonitor(processConfig, handle, log)
	r.queuePhysicalProcessDataResult(physicalProcess, stateKey, data)
	if startWaitForExit != nil {
		startWaitForExit()
	}
	log.V(1).Info("Physical process launched", "PID", handle.Pid, "ExecutablePath", processConfig.ExecutablePath)
}

func (r *PhysicalProcessReconciler) runPhysicalProcessLifecycleMonitor(
	processConfig *apiv2.PhysicalProcessConfig,
	handle process.ProcessHandle,
	log logr.Logger,
) {
	if !processConfig.RetainRuntimeProcess {
		dcpproc.RunProcessWatcher(r.processExecutor, handle, log)
		return
	}

	monitor, found, monitorErr := dcpproc.MonitorTargetFromFields(processConfig.MonitorPID, processConfig.MonitorTimestamp)
	if monitorErr != nil {
		log.Error(monitorErr, "Could not start retained PhysicalProcess lifecycle monitor")
		return
	}
	if !found {
		return
	}
	dcpproc.RunProcessWatcherForMonitor(r.processExecutor, monitor, handle, log)
}

func (r *PhysicalProcessReconciler) queuePhysicalProcessDataResult(
	physicalProcess *apiv2.PhysicalProcess,
	stateKey physicalProcessDataStateKey,
	result *physicalProcessData,
) {
	result.workInProgress = false

	queued := r.processData.QueueDeferredOpForStateKey(physicalProcess.NamespacedName(), stateKey, func(name types.NamespacedName, currentStateKey physicalProcessDataStateKey, _ *apiv2.PhysicalProcess) {
		resultToStore := result
		_, currentData := r.processData.BorrowByNamespacedName(name)
		preserveExitInfo := currentData != nil && currentData.handle == result.handle &&
			(result.state == physicalProcessStateStop || result.state == physicalProcessStateStopRetry ||
				result.state == physicalProcessStateExited || result.state == physicalProcessStateMissing)
		preserveExitCode := preserveExitInfo && result.exitCode == nil && currentData.exitCode != nil
		preserveFinishedAt := preserveExitInfo && !currentData.finishedAt.IsZero() &&
			(result.finishedAt.IsZero() || currentData.finishedAt.Before(result.finishedAt))
		preserveObservedExit := preserveExitInfo &&
			result.state == physicalProcessStateMissing &&
			!currentData.finishedAt.IsZero()
		preserveCleanupUnconfirmed := currentData != nil &&
			currentData.handle == result.handle &&
			currentData.cleanupUnconfirmed &&
			!result.cleanupUnconfirmed
		preserveOutputCompletion := currentData != nil && currentData.handle == result.handle &&
			currentData.outputComplete && !result.outputComplete
		preserveExitWatch := currentData != nil && currentData.handle == result.handle && currentData.exitWatch != result.exitWatch
		if preserveExitCode || preserveFinishedAt || preserveObservedExit || preserveCleanupUnconfirmed || preserveOutputCompletion || preserveExitWatch {
			// Root exit notifications can arrive while a tree stop is still producing its result.
			resultToStore = result.Clone()
			if preserveExitWatch {
				resultToStore.exitWatch = currentData.exitWatch
			}
			if preserveOutputCompletion {
				resultToStore.outputComplete = true
			}
			if preserveExitCode {
				resultToStore.exitCode = cloneInt32Pointer(currentData.exitCode)
			}
			if preserveFinishedAt {
				resultToStore.finishedAt = currentData.finishedAt
			}
			if preserveObservedExit {
				resultToStore.state = physicalProcessStateExited
			}
			if preserveCleanupUnconfirmed {
				if resultToStore.state == physicalProcessStateExited || resultToStore.state == physicalProcessStateMissing {
					markDescendantCleanupUnconfirmed(resultToStore, descendantCleanupUnconfirmedMessage)
				} else {
					resultToStore.cleanupUnconfirmed = true
				}
			}
		}
		newStateKey := currentStateKey
		if resultToStore.handle.Pid > 0 {
			newStateKey = physicalProcessHandleDataKey(resultToStore.handle)
		}
		if newStateKey != currentStateKey &&
			resultToStore.state == physicalProcessStateRunning {
			owner, updated := r.processData.UpdateChangingStateKeyIfUnclaimed(name, currentStateKey, newStateKey, resultToStore)
			if !updated && owner != (types.NamespacedName{}) && owner != name {
				conflictedResult := resultToStore.Clone()
				conflictedResult.state = physicalProcessStateResolveRetry
				conflictedResult.failureReason = apiv2.PhysicalProcessReasonRuntimeProcessAlreadyTracked
				conflictedResult.failureMessage = fmt.Sprintf("Runtime process is already tracked by PhysicalProcess %q.", owner.String())
				conflictedResult.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
				_ = r.processData.Update(name, currentStateKey, conflictedResult)
			}
		} else {
			_ = r.processData.Update(name, currentStateKey, resultToStore)
		}
	})
	if queued {
		r.ScheduleReconciliation(physicalProcess.NamespacedName())
	}
}

func (r *PhysicalProcessReconciler) processExited(
	name types.NamespacedName,
	resourceUID types.UID,
	expectedHandle process.ProcessHandle,
	pid process.Pid_t,
	exitCode int32,
	exitErr error,
) {
	queued := r.processData.QueueDeferredOp(name, func(currentName types.NamespacedName, stateKey physicalProcessDataStateKey, _ *apiv2.PhysicalProcess) {
		currentStateKey, currentData := r.processData.BorrowByNamespacedName(currentName)
		if currentData == nil || currentData.resourceUID != resourceUID ||
			currentData.handle != expectedHandle || expectedHandle.Pid != pid {
			return
		}
		if !currentData.operationInProgress() {
			currentData.state = physicalProcessStateExited
			if currentData.cleanupUnconfirmed {
				markDescendantCleanupUnconfirmed(currentData, descendantCleanupUnconfirmedMessage)
			} else {
				currentData.failureReason = ""
				currentData.failureMessage = ""
			}
		}
		currentData.finishedAt = time.Now()
		currentData.outputComplete = true
		if exitErr == nil && exitCode != process.UnknownExitCode {
			currentData.exitCode = &exitCode
		}
		_ = r.processData.Update(currentName, currentStateKey, currentData)
	})
	if queued {
		r.ScheduleReconciliation(name)
	}
}

func (r *PhysicalProcessReconciler) schedulePhysicalProcessStop(
	physicalProcess *apiv2.PhysicalProcess,
	data *physicalProcessData,
	log logr.Logger,
) (objectChange, AdditionalReconciliationDelay) {
	stateKey := physicalProcessHandleDataKey(data.handle)
	if data.state == physicalProcessStateStopRetry &&
		time.Now().Before(data.retryAfter) {
		return additionalReconciliationNeeded, LongDelay
	}

	stoppingData := data.Clone()
	stoppingData.state = physicalProcessStateStop
	stoppingData.workInProgress = true
	stoppingData.failureReason = ""
	stoppingData.failureMessage = ""
	if !r.processData.Update(physicalProcess.NamespacedName(), stateKey, stoppingData) {
		return additionalReconciliationNeeded, StandardDelay
	}
	data.UpdateFrom(stoppingData)

	processSnapshot := physicalProcess.DeepCopy()
	enqueueErr := r.operationQueue.Enqueue(func(operationCtx context.Context) {
		r.stopPhysicalProcess(operationCtx, processSnapshot, stateKey, stoppingData.Clone(), log)
	})
	if enqueueErr != nil {
		stoppingData.state = physicalProcessStateStopRetry
		stoppingData.workInProgress = false
		stoppingData.failureReason = apiv2.PhysicalProcessReasonStopFailed
		stoppingData.failureMessage = fmt.Sprintf("Failed to queue physical process termination: %v", enqueueErr)
		stoppingData.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
		data.UpdateFrom(stoppingData)
		return noChange, StandardDelay
	}
	return noChange, StandardDelay
}

func (r *PhysicalProcessReconciler) stopPhysicalProcess(
	ctx context.Context,
	physicalProcess *apiv2.PhysicalProcess,
	stateKey physicalProcessDataStateKey,
	data *physicalProcessData,
	log logr.Logger,
) {
	var stopErr error
	if osutil.IsWindows() {
		// Windows stops through an out-of-process monitor so it can attach to the target console.
		cleanupCtx, cleanupCancel := process.WithDetachedMonitoredProcessStopTimeout(ctx)
		defer cleanupCancel()
		stopErr = dcpproc.StopProcessTree(cleanupCtx, r.processExecutor, data.handle, log)
	} else {
		cleanupCtx, cleanupCancel := process.WithDetachedStopTimeout(ctx)
		defer cleanupCancel()
		stopErr = r.processExecutor.StopProcess(cleanupCtx, data.handle)
	}
	if errors.Is(stopErr, process.ErrIncompleteProcessTree) {
		rootRunningErr := r.processExecutor.CheckProcessRunning(data.handle)
		if process.IsProcessGoneErr(rootRunningErr) {
			finalizePhysicalProcessWithUnconfirmedDescendants(
				data,
				fmt.Sprintf("Physical process root exited, but descendant cleanup could not be confirmed: %v", stopErr),
			)
			r.queuePhysicalProcessDataResult(physicalProcess, stateKey, data)
			return
		}

		data.state = physicalProcessStateStopRetry
		data.cleanupUnconfirmed = true
		data.failureReason = apiv2.PhysicalProcessReasonStopFailed
		data.failureMessage = fmt.Sprintf("Failed to stop physical process after incomplete process-tree cleanup: %v", stopErr)
		if rootRunningErr != nil {
			data.failureMessage = fmt.Sprintf(
				"Failed to stop physical process and could not confirm whether the root is still running: %v",
				errors.Join(stopErr, rootRunningErr),
			)
		}
		data.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
		r.queuePhysicalProcessDataResult(physicalProcess, stateKey, data)
		return
	}
	if stopErr != nil && !process.IsProcessGoneErr(stopErr) {

		data.state = physicalProcessStateStopRetry
		data.cleanupUnconfirmed = true
		data.failureReason = apiv2.PhysicalProcessReasonStopFailed
		data.failureMessage = fmt.Sprintf("Failed to stop physical process: %v", stopErr)
		data.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
		r.queuePhysicalProcessDataResult(physicalProcess, stateKey, data)
		return
	}
	if data.cleanupUnconfirmed {
		if stopErr == nil && data.finishedAt.IsZero() {
			data.finishedAt = time.Now()
		}
		finalizePhysicalProcessWithUnconfirmedDescendants(data, descendantCleanupUnconfirmedMessage)
		r.queuePhysicalProcessDataResult(physicalProcess, stateKey, data)
		log.Info("Physical process root cleanup finished, but descendant cleanup remains unconfirmed", "PID", data.handle.Pid)
		return
	}

	data.state = physicalProcessStateExited
	data.finishedAt = time.Now()
	data.failureReason = ""
	data.failureMessage = ""
	data.retryAfter = time.Time{}
	r.queuePhysicalProcessDataResult(physicalProcess, stateKey, data)
	log.V(1).Info("Physical process stopped", "PID", data.handle.Pid)
}

func (r *PhysicalProcessReconciler) handleDeletionRequest(
	ctx context.Context,
	physicalProcess *apiv2.PhysicalProcess,
	data *physicalProcessData,
	log logr.Logger,
) (change objectChange, delay AdditionalReconciliationDelay) {
	defer func() {
		if data != nil {
			stateKey, _ := r.processData.BorrowByNamespacedName(physicalProcess.NamespacedName())
			_ = r.processData.Update(physicalProcess.NamespacedName(), stateKey, data)
			dataChange, projectionDelay, valid := data.applyTo(physicalProcess)
			change |= dataChange
			delay = projectionDelay
			if !valid {
				log.Error(fmt.Errorf("invalid physical process state %v", data.state),
					"Physical process reached invalid reconciliation state")
			}
		}
	}()
	retain := physicalProcess.Spec.Process == nil || physicalProcess.Spec.Process.RetainRuntimeProcess
	if data != nil && data.cleanupUnconfirmed {
		cleanupFinished := data.state == physicalProcessStateExited ||
			data.state == physicalProcessStateMissing
		if !retain && !cleanupFinished && data.handle.Pid > 0 && !data.handle.IdentityTime.IsZero() {
			return r.schedulePhysicalProcessStop(physicalProcess, data, log)
		}
		if cleanupFinished && !physicalProcessReportsDescendantCleanupUnconfirmed(physicalProcess) {
			log.Info("Publishing unconfirmed descendant cleanup warning before deleting PhysicalProcess finalizer")
			return noChange, StandardDelay
		}
		if cleanupFinished {
			log.Info("Deleting PhysicalProcess after root exit with unconfirmed descendant cleanup")
		} else if data.handle.Pid <= 0 || data.handle.IdentityTime.IsZero() {
			log.Info("Deleting PhysicalProcess with unconfirmed descendant cleanup because no captured process identity is available")
		}
	}

	// A resource that never took ownership of a running process has nothing to stop, so deletion
	// only needs to drop the finalizer.
	if data == nil || data.handle.Pid <= 0 || retain ||
		data.state == physicalProcessStateExited ||
		data.state == physicalProcessStateMissing {
		if data != nil && data.handle.Pid > 0 && data.stdout != nil &&
			data.stdout.DirectFile == nil && !data.outputComplete {
			return additionalReconciliationNeeded, StandardDelay
		}
		option := logs.CaptureFileDisposeOnClose
		if retain && data != nil && data.handle.Pid > 0 &&
			data.state != physicalProcessStateExited && data.state != physicalProcessStateMissing {
			option = logs.CaptureFileCloseDefault
		}
		if data != nil {
			// Output removal is best effort; a reader must not keep the process resource alive.
			_ = data.closeOutputLogs(logs.CaptureFileCloseDefault, log)
			if option == logs.CaptureFileDisposeOnClose {
				data.enqueueOutputCleanup(r.outputCleanupQueue,
					r.Log.WithValues("PhysicalProcess", physicalProcess.NamespacedName(), "ResourceUID", physicalProcess.UID))
			}
		}
		if physicalProcess.Spec.PID != nil && data != nil &&
			(data.state == physicalProcessStateExited || data.state == physicalProcessStateMissing) {
			enqueueProcessOutputCleanup(r.outputCleanupQueue,
				r.Log.WithValues("PhysicalProcess", physicalProcess.NamespacedName(), "ResourceUID", physicalProcess.UID),
				physicalProcess.Spec.StdoutFile, physicalProcess.Spec.StderrFile)
		}
		if data != nil {
			dataChange, _, valid := data.applyTo(physicalProcess)
			if !valid || dataChange&statusChanged != 0 {
				return dataChange | additionalReconciliationNeeded, StandardDelay
			}
		}
		if data != nil && data.exitWatch != nil {
			data.exitWatch.cancel()
		}
		r.processData.DeleteByNamespacedName(physicalProcess.NamespacedName())
		data = nil
		return deleteFinalizer(physicalProcess, physicalProcessFinalizer, log), StandardDelay
	}

	return r.schedulePhysicalProcessStop(physicalProcess, data, log)
}

func markDescendantCleanupUnconfirmed(data *physicalProcessData, message string) {
	data.cleanupUnconfirmed = true
	data.failureReason = apiv2.PhysicalProcessReasonDescendantCleanupUnconfirmed
	if message == "" {
		message = descendantCleanupUnconfirmedMessage
	}
	data.failureMessage = message
}

func finalizePhysicalProcessWithUnconfirmedDescendants(data *physicalProcessData, message string) {
	if data.finishedAt.IsZero() {
		data.state = physicalProcessStateMissing
		data.finishedAt = time.Now()
	} else {
		data.state = physicalProcessStateExited
	}
	data.retryAfter = time.Time{}
	markDescendantCleanupUnconfirmed(data, message)
}

func physicalProcessReportsDescendantCleanupUnconfirmed(physicalProcess *apiv2.PhysicalProcess) bool {
	readyCondition := apimeta.FindStatusCondition(
		physicalProcess.Status.Conditions,
		string(apiv2.ConditionReady),
	)
	return readyCondition != nil &&
		readyCondition.Reason == string(apiv2.PhysicalProcessReasonDescendantCleanupUnconfirmed)
}

func handlePIDString(handle process.ProcessHandle) string {
	return strconv.FormatInt(int64(handle.Pid), 10)
}

func physicalProcessEnvironment(processConfig *apiv2.PhysicalProcessConfig) []string {
	values := processLaunchEnvironment(processConfig.AmbientEnvironment, processConfig.Env)
	environment := make([]string, len(values))
	for index, variable := range values {
		environment[index] = variable.Name + "=" + variable.Value
	}
	return environment
}

func processLaunchEnvironment(ambient apiv2.AmbientEnvironment, declared []commonapi.EnvVar) []commonapi.EnvVar {
	mode := maps.StringMapModeCaseSensitive
	if osutil.IsWindows() {
		mode = maps.StringMapModeCaseInsensitive
	}
	merged := maps.NewStringKeyMap[string](mode)
	if ambient.EffectiveBehavior() == apiv2.EnvironmentBehaviorInherit {
		for _, entry := range os.Environ() {
			start := 0
			// Windows drive-directory entries have names beginning with '='.
			if strings.HasPrefix(entry, "=") {
				start = 1
			}
			if separator := strings.IndexByte(entry[start:], '='); separator >= 0 {
				separator += start
				merged.Override(entry[:separator], entry[separator+1:])
			}
		}
	}
	for _, envVar := range declared {
		merged.Override(envVar.Name, envVar.Value)
	}
	for _, prefix := range launchenv.SuppressedVarPrefixes {
		merged.DeletePrefix(prefix)
	}
	var environment []commonapi.EnvVar
	for name, value := range merged.Data() {
		environment = append(environment, commonapi.EnvVar{Name: name, Value: value})
	}
	slices.SortFunc(environment, func(left, right commonapi.EnvVar) int { return strings.Compare(left.Name, right.Name) })
	return environment
}
