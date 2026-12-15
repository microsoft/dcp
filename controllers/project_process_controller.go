/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package controllers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/logger"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/resiliency"
)

const projectProcessOwnerUIDField = ".metadata.projectProcessOwnerUID"

var projectProcessFinalizer = apiv2.GroupName + "/projectprocess-reconciler"

type projectProcessDataHandlerFunc = stateInitializerFunc[
	apiv2.ProjectProcess, *apiv2.ProjectProcess, ProjectProcessReconciler, *ProjectProcessReconciler,
	projectState, projectProcessData, *projectProcessData,
]

var projectProcessDataHandlers = map[projectState]projectProcessDataHandlerFunc{
	projectStatePending:       handleProjectProcessPending,
	projectStateAwaitingStart: handleProjectProcessAwaitingStart,
	projectStateCreating:      handleProjectProcessPhysical,
	projectStateReady:         handleProjectProcessReady,
	projectStateActive:        handleProjectProcessReady,
	projectStateRunning:       handleProjectProcessPhysical,
	projectStateExited:        handleProjectProcessTerminal,
	projectStateUnknown:       handleProjectProcessPhysical,
	projectStateStopping:      handleProjectProcessStopping,
	projectStateStopped:       handleProjectProcessTerminal,
	projectStateFailed:        handleProjectProcessTerminal,
	// Processes cannot pause; the state exists for ProjectContainer in the shared projection table.
	projectStatePaused: handleInvalidProjectProcessState,
	0:                  handleInvalidProjectProcessState,
}

// ProjectProcessReconciler manages direct or adapter-controlled execution of user code.
type ProjectProcessReconciler struct {
	*ReconcilerBase[apiv2.ProjectProcess, *apiv2.ProjectProcess]
	projects        *ObjectStateMap[types.UID, projectProcessData, *projectProcessData, *apiv2.ProjectProcess]
	processExecutor process.Executor
	// operationQueue runs blocking debug adapter terminations outside reconciliation.
	operationQueue *resiliency.WorkQueue
}

func NewProjectProcessReconciler(
	ctx context.Context, client ctrl_client.Client, reader ctrl_client.Reader, log logr.Logger, executor process.Executor,
) *ProjectProcessReconciler {
	return &ProjectProcessReconciler{
		ReconcilerBase:  NewReconcilerBase[apiv2.ProjectProcess](client, reader, log, ctx),
		projects:        NewObjectStateMap[types.UID, projectProcessData, *projectProcessData, *apiv2.ProjectProcess](),
		processExecutor: executor,
		operationQueue:  resiliency.NewWorkQueue(ctx, MaxConcurrentReconciles),
	}
}

func (r *ProjectProcessReconciler) SetupWithManager(mgr ctrl.Manager, name string) error {
	for _, physicalResource := range []ctrl_client.Object{&apiv2.PhysicalProcess{}, &apiv2.ServiceEndpoint{}} {
		indexErr := mgr.GetFieldIndexer().IndexField(r.LifetimeCtx, physicalResource, projectProcessOwnerUIDField, func(obj ctrl_client.Object) []string {
			owner := metav1.GetControllerOf(obj)
			if owner == nil || owner.Kind != "ProjectProcess" {
				return nil
			}
			return []string{string(owner.UID)}
		})
		if indexErr != nil {
			return fmt.Errorf("index process project physical resource owner: %w", indexErr)
		}
	}
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: MaxConcurrentReconciles}).
		For(&apiv2.ProjectProcess{}).
		Owns(&apiv2.PhysicalProcess{}).
		Owns(&apiv2.ServiceEndpoint{}, builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		Watches(&apiv2.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.mapNamespaceToReconcileRequests(&apiv2.ProjectProcessList{}))).
		WatchesRawSource(r.GetReconciliationEventSource()).
		Named(name).Complete(r)
}

func (r *ProjectProcessReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reader, log := r.StartReconciliation(req)
	if ctx.Err() != nil {
		return ctrl.Result{}, nil
	}

	var resource apiv2.ProjectProcess
	getErr := reader.Get(ctx, req.NamespacedName, &resource)
	if getErr != nil {
		if apierrors.IsNotFound(getErr) {
			uid, _ := r.projects.BorrowByNamespacedName(req.NamespacedName)
			r.projects.DeleteByNamespacedName(req.NamespacedName)
			logger.ReleaseResourceLog((&apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{UID: uid}}).GetResourceId())
			return ctrl.Result{}, nil
		}
		log.Error(getErr, "Failed to get ProjectProcess")
		return ctrl.Result{}, getErr
	}

	log = log.WithValues(logger.RESOURCE_LOG_STREAM_ID, resource.GetResourceId())
	r.projects.RunDeferredOps(req.NamespacedName, &resource)
	if !resource.DeletionTimestamp.IsZero() && !hasFinalizer(&resource, projectProcessFinalizer) {
		r.projects.DeleteByNamespacedName(req.NamespacedName)
		logger.ReleaseResourceLog(resource.GetResourceId())
		return ctrl.Result{}, nil
	}
	stateKey, data := r.projects.BorrowByNamespacedName(req.NamespacedName)
	if data != nil && stateKey != resource.UID {
		logger.ReleaseResourceLog((&apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{UID: stateKey}}).GetResourceId())
		r.projects.DeleteByNamespacedName(req.NamespacedName)
		data = nil
	}

	patch := ctrl_client.MergeFromWithOptions(resource.DeepCopy(), ctrl_client.MergeFromWithOptimisticLock{})
	var change objectChange
	delay := StandardDelay

	if !resource.DeletionTimestamp.IsZero() {
		change, delay = r.handleDeletionRequest(ctx, &resource, data, log)
	} else {
		change = ensureFinalizer(&resource, projectProcessFinalizer, log)
		if change == noChange {
			change, delay = r.manageProject(ctx, &resource, data, log)
		}
	}

	return r.SaveChangesWithDelay(ctx, &resource, patch, change, delay, nil, log)
}

func (r *ProjectProcessReconciler) manageProject(
	ctx context.Context, resource *apiv2.ProjectProcess, data *projectProcessData, log logr.Logger,
) (objectChange, AdditionalReconciliationDelay) {
	if data == nil {
		if change, ready := checkProjectNamespace(ctx, r.Client, resource, log); !ready {
			return change, StandardDelay
		}
		data = &projectProcessData{projectData: projectData{state: projectStatePending}}
		r.projects.Store(resource.NamespacedName(), resource.UID, data.Clone())
	}

	activeTargets := observeProjectProcesses(r.processExecutor, &resource.Status.ProjectCommonStatus, data, log)
	change := noChange
	if resource.Spec.Stop && (data.state == projectStatePending || data.state == projectStateAwaitingStart) {
		data.enterStopping()
	}
	stateHandler := getStateInitializer(projectProcessDataHandlers, data.state, log)
	change |= stateHandler(ctx, r, resource, data.state, data, log)
	if resource.Spec.Stop && !data.terminal() && data.state != projectStateStopping {
		data.enterStopping()
		change |= additionalReconciliationNeeded
	}
	_ = r.projects.Update(resource.NamespacedName(), resource.UID, data)
	projectionChange, delay, valid := data.applyTo(resource)
	if !valid {
		log.Error(fmt.Errorf("invalid ProjectProcess state %v", data.state), "ProjectProcess reached invalid reconciliation state")
	}
	combined := change | projectionChange
	if activeTargets && combined&additionalReconciliationNeeded == 0 {
		combined |= additionalReconciliationNeeded
		delay = MonitoringDelay
	}
	if combined&additionalReconciliationNeeded != 0 && data.adapterRetryPending() {
		delay = LongDelay
	}
	return combined, delay
}

func projectProcessPortRequests(resource *apiv2.ProjectProcess) []logicalPortRequest {
	var requests []logicalPortRequest
	for _, port := range resource.Spec.Process.Ports {
		requests = append(requests, logicalPortRequest{binding: port.LogicalServiceBinding, address: port.Address, port: port.Port})
	}
	return requests
}

func (r *ProjectProcessReconciler) prepareProjectValues(
	ctx context.Context, resource *apiv2.ProjectProcess, data *projectProcessData, log logr.Logger,
) error {
	if data.inputsPrepared || resource.Spec.Stop {
		return nil
	}
	requests := projectProcessPortRequests(resource)
	ports, resolvedArgs, resolvedEnv, prepareErr := prepareProjectValues(ctx, r.Client, r.NoCacheClient, resource, &data.projectData,
		requests, resource.Spec.Process.Args, resource.Spec.Process.Env, true, nil, log)
	if prepareErr != nil {
		return prepareErr
	}
	resolvedEnv = processLaunchEnvironment(resource.Spec.Process.AmbientEnvironment, resolvedEnv)
	data.effectiveArgs, data.effectiveEnv = resolvedArgs, resolvedEnv
	data.ports, data.inputsPrepared = logicalPortSelections(ports, requests), true
	return nil
}

func (r *ProjectProcessReconciler) syncProjectEndpoints(
	ctx context.Context, resource *apiv2.ProjectProcess, data *projectProcessData, log logr.Logger,
) objectChange {
	return syncProjectEndpoints(ctx, r.Client, r.NoCacheClient, resource, &data.projectData, data, projectProcessPortRequests(resource),
		projectProcessOwnerUIDField, nil, log)
}

func projectProcessPhysicalName(resource *apiv2.ProjectProcess) string {
	return "project-" + string(resource.UID)
}

func projectProcessPhysicalSpec(resource *apiv2.ProjectProcess, data *projectProcessData) apiv2.PhysicalProcessSpec {
	config := resource.Spec.Process.LogicalProcessConfig
	return apiv2.PhysicalProcessSpec{Process: &apiv2.PhysicalProcessConfig{
		ExecutablePath: config.ExecutablePath, WorkingDirectory: config.WorkingDirectory,
		Args: append([]string(nil), data.effectiveArgs...), Env: append([]commonapi.EnvVar(nil), data.effectiveEnv...),
		AmbientEnvironment: apiv2.AmbientEnvironment{Behavior: apiv2.EnvironmentBehaviorDoNotInherit},
	}}
}

func (r *ProjectProcessReconciler) findProjectProcess(
	ctx context.Context, resource *apiv2.ProjectProcess, data *projectProcessData,
) (*apiv2.PhysicalProcess, error) {
	name := types.NamespacedName{Namespace: resource.Namespace, Name: projectProcessPhysicalName(resource)}
	var children apiv2.PhysicalProcessList
	listErr := r.List(ctx, &children, ctrl_client.InNamespace(resource.Namespace),
		ctrl_client.MatchingFields{projectProcessOwnerUIDField: string(resource.UID)})
	if listErr != nil {
		return nil, fmt.Errorf("list Project physical processes: %w", listErr)
	}
	var physical *apiv2.PhysicalProcess
	for index := range children.Items {
		child := &children.Items[index]
		if !metav1.IsControlledBy(child, resource) {
			continue
		}
		if physical != nil || child.Name != name.Name {
			identityErr := fmt.Errorf("ProjectProcess has unexpected or multiple PhysicalProcess physical resources")
			data.failMissing(identityErr.Error())
			return nil, identityErr
		}
		physical = child
		data.unobservedChildren.observeCached(child)
	}
	if physical == nil {
		physical = &apiv2.PhysicalProcess{}
		getErr := r.NoCacheClient.Get(ctx, name, physical)
		if apierrors.IsNotFound(getErr) {
			if data.physicalUID != "" {
				data.failMissing("The owned PhysicalProcess no longer exists.")
				data.runtimeLogs = &apiv2.LogSource{Name: data.physicalName, UID: data.physicalUID, Complete: true}
				return nil, getErr
			}
			return nil, nil
		}
		if getErr != nil {
			return nil, fmt.Errorf("get Project physical process: %w", getErr)
		}
	}
	// A held physical resource that is being deleted is still ours; its controller reports the teardown through its lifecycle.
	if !metav1.IsControlledBy(physical, resource) || (data.physicalUID != "" && physical.UID != data.physicalUID) ||
		!hasFinalizer(physical, LogicalPhysicalHoldFinalizer) {
		identityErr := fmt.Errorf("physical process %q has a different owner, UID, or logical hold", physical.NamespacedName())
		data.failMissing(identityErr.Error())
		return nil, identityErr
	}
	data.physicalUID, data.physicalName = physical.UID, physical.Name
	return physical, nil
}

func (r *ProjectProcessReconciler) createProjectProcess(
	ctx context.Context, resource *apiv2.ProjectProcess, data *projectProcessData,
) (*apiv2.PhysicalProcess, error) {
	physical := &apiv2.PhysicalProcess{
		ObjectMeta: metav1.ObjectMeta{Name: projectProcessPhysicalName(resource), Namespace: resource.Namespace},
		Spec:       projectProcessPhysicalSpec(resource, data),
	}
	declared, declarationErr := createPhysicalResource(ctx, r.Client, r.NoCacheClient, resource, physical,
		&data.physicalUID, &data.unobservedChildren, nil)
	if declarationErr == nil && declared != physical {
		data.adoptPreparedProcess(declared)
	}
	return declared, declarationErr
}

// adoptPreparedProcess takes the launch values an earlier preparation recorded on the owned physical process.
func (data *projectProcessData) adoptPreparedProcess(physical *apiv2.PhysicalProcess) {
	if physical.Spec.Process == nil {
		return
	}
	data.effectiveArgs = slices.Clone(physical.Spec.Process.Args)
	data.effectiveEnv = slices.Clone(physical.Spec.Process.Env)
	data.inputsPrepared = true
}

func (data *projectProcessData) observePhysical(physical *apiv2.PhysicalProcess) {
	data.physicalStatus = physical.Status.DeepCopy()
	data.runtimeLogs = physical.GetLogSource()
	data.finishedAt = physical.Status.FinishedAt
	data.exitCode = cloneInt32Pointer(physical.Status.ExitCode)
}

func (data *projectProcessData) updateLifecycleFromProcess(physical *apiv2.PhysicalProcess) {
	message := physicalStatusMessage("PhysicalProcess", physical.Status.Conditions)
	switch logicalProcessPhysicalState(physical) {
	case logicalProcessStateRunning:
		data.prepared = true
		data.state, data.reason, data.message = projectStateRunning, "", ""
	case logicalProcessStateExited:
		data.prepared = true
		data.state, data.reason, data.message = projectStateExited, apiv2.ProjectReasonCompleted, message
	case logicalProcessStateMissing, logicalProcessStateRuntimeFailed:
		data.failMissing(message)
	case logicalProcessStateCreating, logicalProcessStateStopping, logicalProcessStateUnknown:
		data.state, data.reason, data.message = projectStateCreating, apiv2.ProjectReasonPreparing, message
		if data.prepared {
			data.state, data.reason = projectStateUnknown, apiv2.ProjectReasonLookupFailed
		}
	default:
		data.state, data.reason, data.message = projectStateFailed, apiv2.PhysicalResourceReasonOperationStateInvalid,
			fmt.Sprintf("Unrecognized physical process phase %q.", physical.Status.Phase)
	}
}

func (r *ProjectProcessReconciler) cleanupProjectProcesses(
	ctx context.Context, resource *apiv2.ProjectProcess, data *projectProcessData, log logr.Logger,
) (bool, error) {
	var children apiv2.PhysicalProcessList
	listErr := r.List(ctx, &children, ctrl_client.InNamespace(resource.Namespace),
		ctrl_client.MatchingFields{projectProcessOwnerUIDField: string(resource.UID)})
	if listErr != nil {
		log.Error(listErr, "Failed to list Project physical processes")
		return false, listErr
	}
	data.unobservedChildren.recordCreateAttempt(&apiv2.PhysicalProcess{ObjectMeta: metav1.ObjectMeta{Name: projectProcessPhysicalName(resource)}})
	resolveErr := resolveUnobservedLogicalChildren(ctx, r.NoCacheClient, resource, data.unobservedChildren, &children.Items)
	if resolveErr != nil {
		log.Error(resolveErr, "Failed to resolve Project physical processes")
		return false, resolveErr
	}
	var cleanupErr error
	found := false
	for index := range children.Items {
		physical := &children.Items[index]
		if !metav1.IsControlledBy(physical, resource) {
			continue
		}
		found = true
		if physical.Name == projectProcessPhysicalName(resource) && (data.physicalUID == "" || data.physicalUID == physical.UID) {
			data.physicalUID, data.physicalName = physical.UID, physical.Name
			data.observePhysical(physical)
			if !data.terminal() {
				data.updateLifecycleFromProcess(physical)
				if data.state == projectStateExited && !physical.DeletionTimestamp.IsZero() {
					data.reason = apiv2.ProjectReasonStopped
				}
			}
		}
		if physical.DeletionTimestamp.IsZero() {
			uid := physical.UID
			deleteErr := r.Delete(ctx, physical, ctrl_client.Preconditions{UID: &uid})
			if deleteErr != nil && !apierrors.IsNotFound(deleteErr) {
				log.Error(deleteErr, "Failed to delete Project physical process")
				cleanupErr = errors.Join(cleanupErr, deleteErr)
			}
			continue
		}
		if hasFinalizer(physical, physicalProcessFinalizer) {
			continue
		}
		releaseErr := ReleaseLogicalPhysicalHoldFinalizer(ctx, r.Client, physical)
		if releaseErr != nil && !apierrors.IsNotFound(releaseErr) {
			log.Error(releaseErr, "Failed to release Project physical process")
			cleanupErr = errors.Join(cleanupErr, releaseErr)
		}
	}
	return !found, cleanupErr
}

func handleProjectProcessPending(
	ctx context.Context, reconciler *ProjectProcessReconciler, resource *apiv2.ProjectProcess,
	_ projectState, data *projectProcessData, log logr.Logger,
) objectChange {
	data.reason, data.message = "", ""
	if resource.Spec.EffectiveLaunchMode() == apiv2.ProjectLaunchModeDirect {
		physical, lookupErr := reconciler.findProjectProcess(ctx, resource, data)
		if lookupErr != nil {
			log.Error(lookupErr, "Failed to discover Project physical process")
			return additionalReconciliationNeeded
		}
		if physical != nil {
			data.adoptPreparedProcess(physical)
			data.state = projectStateCreating
			return additionalReconciliationNeeded
		}
	}
	if preparationErr := reconciler.prepareProjectValues(ctx, resource, data, log); preparationErr != nil {
		if errors.Is(preparationErr, errLogicalValuePreparationFailed) {
			data.state = projectStateFailed
			return noChange
		}
		return additionalReconciliationNeeded
	}
	if !resource.Spec.ShouldStart() {
		data.state = projectStateAwaitingStart
		return additionalReconciliationNeeded
	}
	if resource.Spec.EffectiveLaunchMode() == apiv2.ProjectLaunchModeDirect {
		physical, createErr := reconciler.createProjectProcess(ctx, resource, data)
		if createErr != nil {
			log.Error(createErr, "Failed to create Project physical process")
			if apierrors.IsAlreadyExists(createErr) {
				data.state, data.reason, data.message = projectStateFailed, apiv2.ProjectReasonPreparationFailed, createErr.Error()
				return noChange
			}
			return additionalReconciliationNeeded
		}
		data.physicalUID, data.physicalName = physical.UID, physical.Name
		data.state = projectStateCreating
		return additionalReconciliationNeeded
	}
	data.state, data.prepared = projectStateReady, true
	return additionalReconciliationNeeded
}

func handleProjectProcessAwaitingStart(
	_ context.Context, _ *ProjectProcessReconciler, resource *apiv2.ProjectProcess,
	_ projectState, data *projectProcessData, _ logr.Logger,
) objectChange {
	if resource.Spec.ShouldStart() {
		data.state = projectStatePending
		return additionalReconciliationNeeded
	}
	return noChange
}

func handleProjectProcessPhysical(
	ctx context.Context, reconciler *ProjectProcessReconciler, resource *apiv2.ProjectProcess,
	state projectState, data *projectProcessData, log logr.Logger,
) objectChange {
	if !data.inputsPrepared {
		if state == projectStateUnknown {
			return reconciler.syncProjectEndpoints(ctx, resource, data, log)
		}
		data.state = projectStatePending
		return additionalReconciliationNeeded
	}
	physical, lookupErr := reconciler.findProjectProcess(ctx, resource, data)
	if lookupErr != nil && data.state == projectStateFailed {
		log.Error(lookupErr, "Owned Project physical process is no longer available")
		return reconciler.syncProjectEndpoints(ctx, resource, data, log) | additionalReconciliationNeeded
	}
	if lookupErr != nil || physical == nil {
		// An inconclusive observation keeps the established lifecycle and endpoints until the next observation.
		if lookupErr != nil {
			log.Error(lookupErr, "Failed to observe Project physical process")
		} else {
			data.message = "Waiting to observe the owned PhysicalProcess."
		}
		return additionalReconciliationNeeded
	}
	data.observePhysical(physical)
	data.updateLifecycleFromProcess(physical)
	return reconciler.syncProjectEndpoints(ctx, resource, data, log)
}

// handleProjectProcessReady tracks debug session activity; a prepared process context has no physical resource to observe.
func handleProjectProcessReady(
	ctx context.Context, reconciler *ProjectProcessReconciler, resource *apiv2.ProjectProcess,
	_ projectState, data *projectProcessData, log logr.Logger,
) objectChange {
	// The main session is the default client session group. Like the primary adapter of a container Project, its end ends
	// an adapter-mode run; sessions that name a client session group do not end the run. A stop requested before the run
	// ended reports Stopped however its streams ended, while an ended run is not rewritten by a later stop.
	if mainSession := resource.Status.Debug.ClientSession(""); mainSession != nil &&
		mainSession.Phase != apiv2.ProjectDebugPhaseRunning && !resource.Spec.Stop {
		data.state, data.reason, data.message = projectStateExited, apiv2.ProjectReasonCompleted, "The main debug session has ended."
		data.finishedAt = mainSession.FinishedAt
		return reconciler.syncProjectEndpoints(ctx, resource, data, log)
	}
	data.state, data.reason, data.message = projectStateReady, "", ""
	if projectDebugSessionsActive(&resource.Status.ProjectCommonStatus) {
		data.state, data.message = projectStateActive, "Project has active debug sessions."
	}
	return reconciler.syncProjectEndpoints(ctx, resource, data, log)
}

// handleProjectProcessStopping waits for active debug sessions to end, then terminates the recorded debug adapters and
// forwards stop to any owned physical process.
func handleProjectProcessStopping(
	ctx context.Context, reconciler *ProjectProcessReconciler, resource *apiv2.ProjectProcess,
	_ projectState, data *projectProcessData, log logr.Logger,
) objectChange {
	data.reason, data.message = "", ""
	change := reconciler.syncProjectEndpoints(ctx, resource, data, log)
	if projectDebugSessionsActive(&resource.Status.ProjectCommonStatus) {
		data.reason, data.message = apiv2.ProjectReasonStopping, "Waiting for debug sessions and adapter cleanup to finish."
		return change | additionalReconciliationNeeded
	}
	adaptersTerminated, adapterMessage := reconciler.terminateProjectAdapters(resource, data, log)
	if !adaptersTerminated {
		data.reason, data.message = apiv2.ProjectReasonStopping, adapterMessage
	}
	if resource.Spec.EffectiveLaunchMode() == apiv2.ProjectLaunchModeAdapter {
		if !adaptersTerminated {
			return change | additionalReconciliationNeeded
		}
		message := "Stop was requested before a debug session started."
		if debug := resource.Status.Debug; debug != nil && len(debug.Sessions) > 0 {
			message = "Debug sessions ended after stop was requested."
		} else if debug != nil && (len(debug.ClientSessions) > 0 || len(debug.Executions) > 0) {
			// Finished sessions are pruned, but no history is recorded once stop is requested, so a session started before stop.
			message = "Stop was requested after a debug session started."
		}
		if mainSession := resource.Status.Debug.ClientSession(""); mainSession != nil && !mainSession.FinishedAt.IsZero() {
			data.finishedAt = mainSession.FinishedAt
		}
		data.state, data.message = projectStateStopped, message
		return change | additionalReconciliationNeeded
	}
	physical, lookupErr := reconciler.findProjectProcess(ctx, resource, data)
	if lookupErr != nil {
		log.Error(lookupErr, "Failed to observe stopping Project process")
		return change | additionalReconciliationNeeded
	}
	if physical == nil {
		if adaptersTerminated {
			data.state, data.message = projectStateStopped, "Stop was requested before a process was created."
		}
		return change | additionalReconciliationNeeded
	}
	data.observePhysical(physical)
	message := physicalStatusMessage("PhysicalProcess", physical.Status.Conditions)
	switch logicalProcessPhysicalState(physical) {
	case logicalProcessStateExited:
		if adaptersTerminated {
			data.state, data.message = projectStateStopped, message
		}
	case logicalProcessStateMissing, logicalProcessStateRuntimeFailed:
		data.failMissing(message)
	default:
		if stopErr := requestPhysicalStop(ctx, reconciler.Client, physical, log); stopErr != nil {
			data.message = fmt.Sprintf("Failed to forward Project stop request: %v", stopErr)
		}
	}
	return change | additionalReconciliationNeeded
}

func handleProjectProcessTerminal(
	ctx context.Context, reconciler *ProjectProcessReconciler, resource *apiv2.ProjectProcess,
	_ projectState, data *projectProcessData, log logr.Logger,
) objectChange {
	change := reconciler.syncProjectEndpoints(ctx, resource, data, log)
	// A run that ended keeps its idle debug adapters until stop is requested. Termination failures are only logged here,
	// so the run's outcome message is preserved.
	if resource.Spec.Stop {
		if projectDebugSessionsActive(&resource.Status.ProjectCommonStatus) {
			change |= additionalReconciliationNeeded
		} else if adaptersTerminated, _ := reconciler.terminateProjectAdapters(resource, data, log); !adaptersTerminated {
			change |= additionalReconciliationNeeded
		}
	}
	if data.physicalUID != "" {
		// The lookup copy keeps lookup failures from replacing the terminal outcome.
		lookupData := data.Clone()
		if physical, lookupErr := reconciler.findProjectProcess(ctx, resource, lookupData); lookupErr == nil && physical != nil {
			data.observePhysical(physical)
			// A terminal Project never leaves its process running; stop failures are retried and only logged so
			// the outcome message is preserved.
			if stopErr := requestPhysicalStop(ctx, reconciler.Client, physical, log); stopErr != nil {
				change |= additionalReconciliationNeeded
			}
		} else if lookupErr != nil {
			log.Error(lookupErr, "Failed to observe terminal Project physical process")
			if apierrors.IsNotFound(lookupErr) {
				// Confirmed absence completes the original capture, as for LogicalProcess.
				data.runtimeLogs = lookupData.runtimeLogs
			}
		}
	}
	return change
}

func handleInvalidProjectProcessState(
	_ context.Context, _ *ProjectProcessReconciler, _ *apiv2.ProjectProcess, _ projectState, data *projectProcessData, log logr.Logger,
) objectChange {
	return handleInvalidProjectState(&data.projectData, log)
}

func (r *ProjectProcessReconciler) handleDeletionRequest(
	ctx context.Context, resource *apiv2.ProjectProcess, data *projectProcessData, log logr.Logger,
) (change objectChange, delay AdditionalReconciliationDelay) {
	delay = StandardDelay
	if data == nil {
		data = &projectProcessData{projectData: projectData{state: projectStatePending}}
		data.unobservedChildren.recordCreateAttempt(&apiv2.PhysicalProcess{ObjectMeta: metav1.ObjectMeta{Name: projectProcessPhysicalName(resource)}})
		for _, request := range projectProcessPortRequests(resource) {
			data.unobservedChildren.recordCreateAttempt(&apiv2.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: logicalPortResourceName(resource, request.binding.Name)}})
		}
		r.projects.Store(resource.NamespacedName(), resource.UID, data.Clone())
	}
	defer func() {
		if data != nil {
			_ = r.projects.Update(resource.NamespacedName(), resource.UID, data)
			projectionChange, _, valid := data.applyTo(resource)
			change |= projectionChange
			if !valid {
				log.Error(fmt.Errorf("invalid ProjectProcess state %v", data.state), "ProjectProcess reached invalid reconciliation state")
			}
		}
	}()
	// Endpoints are withdrawn before waiting for debug sessions so deletion stops routing immediately.
	endpointsDeleted, endpointDeleteErr := cleanupLogicalEndpoints(ctx, r.Client, r.NoCacheClient, resource, projectProcessOwnerUIDField, data.unobservedChildren)
	if endpointDeleteErr != nil {
		log.Error(endpointDeleteErr, "Failed to delete ProjectProcess endpoints")
	}
	if projectDebugSessionsActive(&resource.Status.ProjectCommonStatus) {
		return additionalReconciliationNeeded, delay
	}
	_ = observeProjectProcesses(r.processExecutor, &resource.Status.ProjectCommonStatus, data, log)
	adaptersTerminated, _ := r.terminateProjectAdapters(resource, data, log)
	cleaned, cleanupErr := r.cleanupProjectProcesses(ctx, resource, data, log)
	if !adaptersTerminated || !cleaned || cleanupErr != nil || !endpointsDeleted || endpointDeleteErr != nil {
		if data.adapterRetryPending() {
			delay = LongDelay
		}
		return additionalReconciliationNeeded, delay
	}
	r.discardProjectData(resource.NamespacedName())
	data = nil
	return deleteFinalizer(resource, projectProcessFinalizer, log), delay
}

// discardProjectData removes controller state for a Project whose deletion has completed.
func (r *ProjectProcessReconciler) discardProjectData(name types.NamespacedName) {
	uid, data := r.projects.BorrowByNamespacedName(name)
	if data == nil {
		return
	}
	defer logger.ReleaseResourceLog((&apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{UID: uid}}).GetResourceId())
	r.projects.DeleteByNamespacedName(name)
}

type projectProcessData struct {
	projectData
	physicalUID    types.UID
	physicalName   string
	physicalStatus *apiv2.PhysicalProcessStatus
	runtimeLogs    *apiv2.LogSource
	processes      map[process.ProcessHandle]apiv2.ProjectDebugProcessObservation
	// adapters records the termination of recorded host debug adapter processes on stop or deletion.
	adapters map[process.ProcessHandle]projectAdapterTermination
}

func (data *projectProcessData) Clone() *projectProcessData {
	cloned := *data
	cloned.projectData = data.cloneProjectData()
	cloned.physicalStatus = data.physicalStatus.DeepCopy()
	cloned.runtimeLogs = data.runtimeLogs.DeepCopy()
	cloned.processes = maps.Clone(data.processes)
	cloned.adapters = maps.Clone(data.adapters)
	return &cloned
}

func (data *projectProcessData) UpdateFrom(other *projectProcessData) bool {
	if other == nil || reflect.DeepEqual(data, other) {
		return false
	}
	*data = *other.Clone()
	return true
}

func (data *projectProcessData) portData(resource *apiv2.ProjectProcess) []logicalPortData {
	return data.portDataFor(resource, projectProcessPortRequests(resource))
}

func (data *projectProcessData) applyTo(resource *apiv2.ProjectProcess) (objectChange, AdditionalReconciliationDelay, bool) {
	change := projectProcessObservations(&resource.Status.ProjectCommonStatus, data.processes)
	physicalRef := ""
	if data.physicalUID != "" {
		physicalRef = data.physicalName
	}
	change |= setValue(&resource.Status.PhysicalProcessRef, physicalRef)
	if data.physicalStatus != nil {
		if !reflect.DeepEqual(resource.Status.PID, data.physicalStatus.PID) {
			resource.Status.PID = data.physicalStatus.DeepCopy().PID
			change |= statusChanged
		}
		change |= setTimestamp(&resource.Status.IdentityTimestamp, data.physicalStatus.IdentityTimestamp)
	}
	source := data.runtimeLogs
	if !reflect.DeepEqual(resource.Status.RuntimeLogs, source) {
		resource.Status.RuntimeLogs = source.DeepCopy()
		change |= statusChanged
	}
	commonChange, delay, valid := data.applyCommonTo(resource, projectProcessPortRequests(resource))
	return change | commonChange, delay, valid
}
