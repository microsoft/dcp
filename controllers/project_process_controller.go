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
	"github.com/microsoft/dcp/pkg/logger"
	"github.com/microsoft/dcp/pkg/process"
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
	projectStateReady:         handleProjectProcessReady,
	projectStateActive:        handleProjectProcessReady,
	projectStateExited:        handleProjectProcessTerminal,
	projectStateStopping:      handleProjectProcessStopping,
	projectStateStopped:       handleProjectProcessTerminal,
	projectStateFailed:        handleProjectProcessTerminal,
	// A ProjectProcess owns no physical resource to create, observe, or pause; these states exist for ProjectContainer
	// in the shared projection table.
	projectStateCreating: handleInvalidProjectProcessState,
	projectStateUnknown:  handleInvalidProjectProcessState,
	projectStatePaused:   handleInvalidProjectProcessState,
	0:                    handleInvalidProjectProcessState,
}

// ProjectProcessReconciler prepares user code for adapter-controlled host execution.
type ProjectProcessReconciler struct {
	*ReconcilerBase[apiv2.ProjectProcess, *apiv2.ProjectProcess]
	projects        *ObjectStateMap[types.UID, projectProcessData, *projectProcessData, *apiv2.ProjectProcess]
	processExecutor process.Executor
}

func NewProjectProcessReconciler(
	ctx context.Context, client ctrl_client.Client, reader ctrl_client.Reader, log logr.Logger, executor process.Executor,
) *ProjectProcessReconciler {
	return &ProjectProcessReconciler{
		ReconcilerBase:  NewReconcilerBase[apiv2.ProjectProcess](client, reader, log, ctx),
		projects:        NewObjectStateMap[types.UID, projectProcessData, *projectProcessData, *apiv2.ProjectProcess](),
		processExecutor: executor,
	}
}

func (r *ProjectProcessReconciler) SetupWithManager(mgr ctrl.Manager, name string) error {
	for _, owned := range []ctrl_client.Object{&apiv2.PhysicalProcess{}, &apiv2.ServiceEndpoint{}} {
		indexErr := mgr.GetFieldIndexer().IndexField(r.LifetimeCtx, owned, projectProcessOwnerUIDField, func(obj ctrl_client.Object) []string {
			owner := metav1.GetControllerOf(obj)
			if owner == nil || owner.Kind != "ProjectProcess" {
				return nil
			}
			return []string{string(owner.UID)}
		})
		if indexErr != nil {
			return fmt.Errorf("index process project owned resource owner: %w", indexErr)
		}
	}
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: MaxConcurrentReconciles}).
		For(&apiv2.ProjectProcess{}).
		Owns(&apiv2.PhysicalProcess{}, builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		Owns(&apiv2.ServiceEndpoint{}, builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		Watches(&apiv2.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.mapNamespaceToReconcileRequests(&apiv2.ProjectProcessList{}))).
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
			uid, data := r.projects.BorrowByNamespacedName(req.NamespacedName)
			if data != nil {
				releaseLogicalPortReservations(ctx, data.ports, log)
			}
			r.projects.DeleteByNamespacedName(req.NamespacedName)
			logger.ReleaseResourceLog((&apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{UID: uid}}).GetResourceId())
			return ctrl.Result{}, nil
		}
		log.Error(getErr, "Failed to get ProjectProcess")
		return ctrl.Result{}, getErr
	}

	log = log.WithValues(logger.RESOURCE_LOG_STREAM_ID, resource.GetResourceId())
	if !resource.DeletionTimestamp.IsZero() && !hasFinalizer(&resource, projectProcessFinalizer) {
		if _, retained := r.projects.BorrowByNamespacedName(req.NamespacedName); retained != nil {
			releaseLogicalPortReservations(ctx, retained.ports, log)
		}
		r.projects.DeleteByNamespacedName(req.NamespacedName)
		logger.ReleaseResourceLog(resource.GetResourceId())
		return ctrl.Result{}, nil
	}
	stateKey, data := r.projects.BorrowByNamespacedName(req.NamespacedName)
	if data != nil && stateKey != resource.UID {
		releaseLogicalPortReservations(ctx, data.ports, log)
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
	data.releaseSettledPorts(ctx, log)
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

func handleProjectProcessPending(
	ctx context.Context, reconciler *ProjectProcessReconciler, resource *apiv2.ProjectProcess,
	_ projectState, data *projectProcessData, log logr.Logger,
) objectChange {
	data.reason, data.message = "", ""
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
	data.state = projectStateReady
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

// handleProjectProcessReady tracks debug session activity; a prepared process context has no physical resource to observe.
func handleProjectProcessReady(
	ctx context.Context, reconciler *ProjectProcessReconciler, resource *apiv2.ProjectProcess,
	_ projectState, data *projectProcessData, log logr.Logger,
) objectChange {
	change := noChange
	if _, _, trackErr := reconciler.trackProjectAdapters(ctx, resource, data, false, log); trackErr != nil {
		log.Error(trackErr, "Failed to track debug adapter processes")
		change = additionalReconciliationNeeded
	}
	// The main session is the default client session group. Like the primary adapter of a container Project, its end ends
	// the run; sessions that name a client session group do not end the run. A stop requested before the run
	// ended reports Stopped however its streams ended, while an ended run is not rewritten by a later stop.
	if mainSession := resource.Status.Debug.ClientSession(""); mainSession != nil &&
		mainSession.Phase != apiv2.ProjectDebugPhaseRunning && !resource.Spec.Stop {
		data.state, data.reason, data.message = projectStateExited, apiv2.ProjectReasonCompleted, "The main debug session has ended."
		data.finishedAt = mainSession.FinishedAt
		return change | reconciler.syncProjectEndpoints(ctx, resource, data, log)
	}
	data.state, data.reason, data.message = projectStateReady, "", ""
	if projectDebugSessionsActive(&resource.Status.ProjectCommonStatus) {
		data.state, data.message = projectStateActive, "Project has active debug sessions."
	}
	return change | reconciler.syncProjectEndpoints(ctx, resource, data, log)
}

// handleProjectProcessStopping waits for active debug sessions to end, then stops the tracked debug adapters before
// reporting Stopped.
func handleProjectProcessStopping(
	ctx context.Context, reconciler *ProjectProcessReconciler, resource *apiv2.ProjectProcess,
	_ projectState, data *projectProcessData, log logr.Logger,
) objectChange {
	data.reason, data.message = "", ""
	change := reconciler.syncProjectEndpoints(ctx, resource, data, log)
	sessionsActive := projectDebugSessionsActive(&resource.Status.ProjectCommonStatus)
	adaptersStopped, adapterMessage, trackErr := reconciler.trackProjectAdapters(ctx, resource, data, !sessionsActive, log)
	if trackErr != nil {
		log.Error(trackErr, "Failed to stop debug adapter processes")
		change |= additionalReconciliationNeeded
	}
	if sessionsActive {
		data.reason, data.message = apiv2.ProjectReasonStopping, "Waiting for debug sessions and adapter cleanup to finish."
		return change | additionalReconciliationNeeded
	}
	if !adaptersStopped {
		data.reason, data.message = apiv2.ProjectReasonStopping, adapterMessage
		if data.message == "" {
			data.message = "Waiting for debug adapters to stop."
		}
		return change
	}
	if mainSession := resource.Status.Debug.ClientSession(""); mainSession != nil && !mainSession.FinishedAt.IsZero() {
		data.finishedAt = mainSession.FinishedAt
	}
	data.state, data.message = projectStateStopped, "Stop was requested."
	return change | additionalReconciliationNeeded
}

func handleProjectProcessTerminal(
	ctx context.Context, reconciler *ProjectProcessReconciler, resource *apiv2.ProjectProcess,
	_ projectState, data *projectProcessData, log logr.Logger,
) objectChange {
	change := reconciler.syncProjectEndpoints(ctx, resource, data, log)
	// A run that ended keeps its idle debug adapters until stop is requested, and keeps its outcome while they stop;
	// unconfirmed adapter cleanup is appended to the outcome message.
	sessionsActive := projectDebugSessionsActive(&resource.Status.ProjectCommonStatus)
	if _, _, trackErr := reconciler.trackProjectAdapters(ctx, resource, data, resource.Spec.Stop && !sessionsActive, log); trackErr != nil {
		log.Error(trackErr, "Failed to track debug adapter processes")
		change |= additionalReconciliationNeeded
	}
	if resource.Spec.Stop && sessionsActive {
		change |= additionalReconciliationNeeded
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
		for _, request := range projectProcessPortRequests(resource) {
			data.unobservedChildren.recordCreateAttempt(&apiv2.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: logicalPortResourceName(resource, request.binding.Name)}})
		}
		r.projects.Store(resource.NamespacedName(), resource.UID, data.Clone())
	}
	defer func() {
		if data != nil {
			data.releaseSettledPorts(ctx, log)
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
	sessionsActive := projectDebugSessionsActive(&resource.Status.ProjectCommonStatus)
	adaptersStopped, _, trackErr := r.trackProjectAdapters(ctx, resource, data, !sessionsActive, log)
	if trackErr != nil {
		log.Error(trackErr, "Failed to stop debug adapter processes")
	}
	if sessionsActive {
		return additionalReconciliationNeeded, delay
	}
	_ = observeProjectProcesses(r.processExecutor, &resource.Status.ProjectCommonStatus, data, log)
	if !adaptersStopped || trackErr != nil || !endpointsDeleted || endpointDeleteErr != nil {
		return additionalReconciliationNeeded, delay
	}
	r.discardProjectData(ctx, resource.NamespacedName())
	data = nil
	return deleteFinalizer(resource, projectProcessFinalizer, log), delay
}

// discardProjectData removes controller state for a Project whose deletion has completed.
func (r *ProjectProcessReconciler) discardProjectData(ctx context.Context, name types.NamespacedName) {
	uid, data := r.projects.BorrowByNamespacedName(name)
	if data == nil {
		return
	}
	releaseLogicalPortReservations(ctx, data.ports, r.Log)
	defer logger.ReleaseResourceLog((&apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{UID: uid}}).GetResourceId())
	r.projects.DeleteByNamespacedName(name)
}

type projectProcessData struct {
	projectData
	processes map[process.ProcessHandle]apiv2.ProjectDebugProcessObservation
	// adapters records, by debug execution ID, the PhysicalProcesses that track registered host debug adapters.
	adapters map[string]projectAdapterTracker
}

func (data *projectProcessData) Clone() *projectProcessData {
	cloned := *data
	cloned.projectData = data.cloneProjectData()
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
	projected := data.projectData
	projected.message = data.withAdapterWarnings(data.message)
	commonChange, delay, valid := projected.applyCommonTo(resource, projectProcessPortRequests(resource))
	return change | commonChange, delay, valid
}
