/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package controllers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/launchenv"
	"github.com/microsoft/dcp/internal/version"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/logger"
	"github.com/microsoft/dcp/pkg/process"
)

const (
	projectContainerNetworkRefField = "spec.container.networks.networkRef"
	projectContainerOwnerUIDField   = ".metadata.projectContainerOwnerUID"
)

var projectContainerFinalizer = apiv2.GroupName + "/projectcontainer-reconciler"
var errMultipleProjectPhysicalResources = errors.New("multiple owned project physical resources")
var errProjectContainerMissing = errors.New("prepared Project container is missing")

type projectContainerDataHandlerFunc = stateInitializerFunc[
	apiv2.ProjectContainer, *apiv2.ProjectContainer, ProjectContainerReconciler, *ProjectContainerReconciler,
	projectState, projectContainerData, *projectContainerData,
]

var projectContainerDataHandlers = map[projectState]projectContainerDataHandlerFunc{
	projectStatePending:       handleProjectContainerPending,
	projectStateCreating:      handleProjectContainerCreating,
	projectStateAwaitingStart: handleProjectContainerAwaitingStart,
	projectStateReady:         handleProjectContainerReady,
	projectStateActive:        handleProjectContainerActive,
	projectStateRunning:       handleProjectContainerRunning,
	projectStateExited:        handleProjectContainerTerminal,
	projectStatePaused:        handleProjectContainerReady,
	projectStateStopping:      handleProjectContainerStopping,
	projectStateStopped:       handleProjectContainerTerminal,
	projectStateFailed:        handleProjectContainerTerminal,
	projectStateUnknown:       handleProjectContainerUnknown,
	0:                         handleInvalidProjectContainerState,
}

// ProjectContainerReconciler manages direct or adapter-controlled execution of user code in a container.
type ProjectContainerReconciler struct {
	*ReconcilerBase[apiv2.ProjectContainer, *apiv2.ProjectContainer]
	projects             *ObjectStateMap[types.UID, projectContainerData, *projectContainerData, *apiv2.ProjectContainer]
	processExecutor      process.Executor
	containerRuntimeName string
}

func NewProjectContainerReconciler(
	ctx context.Context, client ctrl_client.Client, reader ctrl_client.Reader, log logr.Logger,
	executor process.Executor, containerRuntimeName string,
) *ProjectContainerReconciler {
	return &ProjectContainerReconciler{
		ReconcilerBase:       NewReconcilerBase[apiv2.ProjectContainer](client, reader, log, ctx),
		projects:             NewObjectStateMap[types.UID, projectContainerData, *projectContainerData, *apiv2.ProjectContainer](),
		processExecutor:      executor,
		containerRuntimeName: containerRuntimeName,
	}
}

func (r *ProjectContainerReconciler) SetupWithManager(mgr ctrl.Manager, name string) error {
	indexErr := mgr.GetFieldIndexer().IndexField(r.LifetimeCtx, &apiv2.ProjectContainer{}, projectContainerNetworkRefField,
		func(obj ctrl_client.Object) []string {
			resource := obj.(*apiv2.ProjectContainer)
			references := make([]string, 0, len(resource.Spec.Container.Networks))
			for _, network := range resource.Spec.Container.Networks {
				references = append(references, commonapi.AsNamespacedName(network.NetworkRef, resource.Namespace).Name)
			}
			return references
		})
	if indexErr != nil {
		return fmt.Errorf("index container project %s: %w", projectContainerNetworkRefField, indexErr)
	}
	for _, physicalResource := range []ctrl_client.Object{&apiv2.PhysicalContainer{}, &apiv2.PhysicalContainerImage{}, &apiv2.ServiceEndpoint{}} {
		ownerIndexErr := mgr.GetFieldIndexer().IndexField(r.LifetimeCtx, physicalResource, projectContainerOwnerUIDField, func(obj ctrl_client.Object) []string {
			owner := metav1.GetControllerOf(obj)
			if owner == nil || owner.Kind != "ProjectContainer" {
				return nil
			}
			return []string{string(owner.UID)}
		})
		if ownerIndexErr != nil {
			return fmt.Errorf("index container project physical resource owner: %w", ownerIndexErr)
		}
	}
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: MaxConcurrentReconciles}).
		For(&apiv2.ProjectContainer{}).
		Owns(&apiv2.PhysicalContainer{}).Owns(&apiv2.PhysicalContainerImage{}).
		Owns(&apiv2.ServiceEndpoint{}, builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		Watches(&apiv2.LogicalContainerNetwork{}, handler.EnqueueRequestsFromMapFunc(r.mapNetworkReference)).
		Watches(&apiv2.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.mapNamespaceToReconcileRequests(&apiv2.ProjectContainerList{}))).
		WatchesRawSource(r.GetReconciliationEventSource()).Named(name).Complete(r)
}

func (r *ProjectContainerReconciler) mapNetworkReference(ctx context.Context, obj ctrl_client.Object) []ctrl.Request {
	var resources apiv2.ProjectContainerList
	listErr := r.List(ctx, &resources, ctrl_client.InNamespace(obj.GetNamespace()),
		ctrl_client.MatchingFields{projectContainerNetworkRefField: obj.GetName()})
	if listErr != nil {
		r.Log.Error(listErr, "Failed to list referencing ProjectContainers", "Resource", ctrl_client.ObjectKeyFromObject(obj))
		return nil
	}
	requests := make([]ctrl.Request, len(resources.Items))
	for i := range resources.Items {
		requests[i] = ctrl.Request{NamespacedName: resources.Items[i].NamespacedName()}
	}
	return requests
}

func (r *ProjectContainerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reader, log := r.StartReconciliation(req)
	if ctx.Err() != nil {
		return ctrl.Result{}, nil
	}

	var resource apiv2.ProjectContainer
	getErr := reader.Get(ctx, req.NamespacedName, &resource)
	if getErr != nil {
		if apierrors.IsNotFound(getErr) {
			uid, _ := r.projects.BorrowByNamespacedName(req.NamespacedName)
			r.projects.DeleteByNamespacedName(req.NamespacedName)
			logger.ReleaseResourceLog((&apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{UID: uid}}).GetResourceId())
			return ctrl.Result{}, nil
		}
		log.Error(getErr, "Failed to get ProjectContainer")
		return ctrl.Result{}, getErr
	}

	log = log.WithValues(logger.RESOURCE_LOG_STREAM_ID, resource.GetResourceId())
	if !resource.DeletionTimestamp.IsZero() && !hasFinalizer(&resource, projectContainerFinalizer) {
		r.projects.DeleteByNamespacedName(req.NamespacedName)
		logger.ReleaseResourceLog(resource.GetResourceId())
		return ctrl.Result{}, nil
	}
	stateKey, data := r.projects.BorrowByNamespacedName(req.NamespacedName)
	if data != nil && stateKey != resource.UID {
		logger.ReleaseResourceLog((&apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{UID: stateKey}}).GetResourceId())
		r.projects.DeleteByNamespacedName(req.NamespacedName)
		data = nil
	}

	patch := ctrl_client.MergeFromWithOptions(resource.DeepCopy(), ctrl_client.MergeFromWithOptimisticLock{})
	var change objectChange
	delay := StandardDelay

	if !resource.DeletionTimestamp.IsZero() {
		change, delay = r.handleDeletionRequest(ctx, &resource, data, log)
	} else {
		change = ensureFinalizer(&resource, projectContainerFinalizer, log)
		if change == noChange {
			change, delay = r.manageProject(ctx, &resource, data, log)
		}
	}

	return r.SaveChangesWithDelay(ctx, &resource, patch, change, delay, nil, log)
}

func (r *ProjectContainerReconciler) manageProject(
	ctx context.Context, resource *apiv2.ProjectContainer, data *projectContainerData, log logr.Logger,
) (objectChange, AdditionalReconciliationDelay) {
	if data == nil {
		if change, ready := checkProjectNamespace(ctx, r.Client, resource, log); !ready {
			return change, StandardDelay
		}
		data = &projectContainerData{projectData: projectData{state: projectStatePending}}
		r.projects.Store(resource.NamespacedName(), resource.UID, data.Clone())
	}

	change := noChange
	if resource.Spec.Stop {
		data.enterStopping()
	}
	stateHandler := getStateInitializer(projectContainerDataHandlers, data.state, log)
	change |= stateHandler(ctx, r, resource, data.state, data, log)
	_ = r.projects.Update(resource.NamespacedName(), resource.UID, data)
	projectionChange, delay, valid := data.applyTo(resource)
	if !valid {
		log.Error(fmt.Errorf("invalid ProjectContainer state %v", data.state), "ProjectContainer reached invalid reconciliation state")
	}
	return change | projectionChange, delay
}

func projectContainerPortRequests(resource *apiv2.ProjectContainer) []logicalPortRequest {
	var requests []logicalPortRequest
	for _, port := range resource.Spec.Container.Ports {
		requests = append(requests, logicalPortRequest{binding: port.LogicalServiceBinding, address: port.Address, port: port.ContainerPort})
	}
	return requests
}

func projectContainerAdapterPort(resource *apiv2.ProjectContainer) int32 {
	if resource.Spec.DebugAdapter == nil {
		return 0
	}
	return resource.Spec.DebugAdapter.GetTCPPort()
}

func (r *ProjectContainerReconciler) prepareProjectValues(
	ctx context.Context, resource *apiv2.ProjectContainer, data *projectContainerData, log logr.Logger,
) error {
	if data.inputsPrepared || resource.Spec.Stop {
		return nil
	}
	requests := projectContainerPortRequests(resource)
	checkAdapterPort := func(ports []logicalPortData) error {
		adapterPort := projectContainerAdapterPort(resource)
		for index, selected := range ports {
			if adapterPort != 0 && selected.protocol == commonapi.PortProtocolTCP && resource.Spec.Container.Ports[index].ContainerPort == adapterPort {
				data.reason, data.message = apiv2.ProjectReasonPreparationFailed, "The adapter port conflicts with a declared TCP application port."
				conflictErr := errors.New(data.message)
				log.Error(conflictErr, "Failed to prepare ProjectContainer adapter port")
				return fmt.Errorf("%w: %w", errLogicalValuePreparationFailed, conflictErr)
			}
		}
		return nil
	}
	ports, resolvedArgs, resolvedEnv, prepareErr := prepareProjectValues(ctx, r.Client, r.NoCacheClient, resource, &data.projectData,
		requests, resource.Spec.Container.Command, resource.Spec.Container.Env, false, checkAdapterPort, log)
	if prepareErr != nil {
		return prepareErr
	}
	data.effectiveArgs, data.effectiveEnv = resolvedArgs, resolvedEnv
	data.ports, data.inputsPrepared = logicalPortSelections(ports, requests), true
	return nil
}

func handleProjectContainerPending(
	ctx context.Context, reconciler *ProjectContainerReconciler, resource *apiv2.ProjectContainer,
	_ projectState, data *projectContainerData, log logr.Logger,
) objectChange {
	data.reason, data.message = "", ""
	physicalResource, getErr := reconciler.findProjectContainer(ctx, resource, data)
	if getErr != nil {
		log.Error(getErr, "Failed to resolve Project physical creation outcome")
		return additionalReconciliationNeeded
	}
	change := noChange
	if physicalResource == nil {
		if data.physicalUID != "" {
			data.message = "Waiting to observe the owned PhysicalContainer."
			return additionalReconciliationNeeded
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
		image, imageErr := reconciler.ensureProjectPhysicalContainerImage(ctx, resource, data)
		if imageErr != nil {
			log.Error(imageErr, "Failed to prepare Project image")
			if apierrors.IsAlreadyExists(imageErr) {
				data.state, data.reason, data.message = projectStateFailed, apiv2.ProjectReasonPreparationFailed, imageErr.Error()
				return noChange
			}
			return additionalReconciliationNeeded
		}
		change |= applyProjectContainerImageLogs(resource, image)
		if resource.Spec.Container.Image != nil && image == nil {
			data.message = "Waiting to observe the owned PhysicalContainerImage."
			return change | additionalReconciliationNeeded
		}
		networksReady, networks, networkMessage, networkErr := resolveLogicalContainerNetworks(ctx, reconciler.Client, resource.Namespace, resource.Spec.Container.Networks)
		if networkErr != nil {
			log.Error(networkErr, "Failed to resolve Project networks")
			data.reason, data.message = apiv2.ProjectReasonPreparing, networkErr.Error()
			if errors.Is(networkErr, errLogicalNetworkFailed) {
				data.state, data.reason = projectStateFailed, apiv2.ProjectReasonPreparationFailed
				return change
			}
			return change | additionalReconciliationNeeded
		}
		if !networksReady {
			data.reason, data.message = apiv2.ProjectReasonPreparing, networkMessage
			return change
		}
		spec := projectContainerSpec(resource, data)
		spec.Container.Networks = networks
		created, createErr := reconciler.createProjectPhysicalContainer(ctx, resource, data, spec)
		if createErr != nil {
			log.Error(createErr, "Failed to prepare Project physical resource")
			if apierrors.IsAlreadyExists(createErr) {
				data.state, data.reason, data.message = projectStateFailed, apiv2.ProjectReasonPreparationFailed, createErr.Error()
				return change
			}
			return change | additionalReconciliationNeeded
		}
		physicalResource = created
	}
	data.physicalUID, data.physicalName = physicalResource.UID, physicalResource.Name
	data.state = projectStateCreating
	return change | additionalReconciliationNeeded
}

func handleProjectContainerAwaitingStart(
	_ context.Context, _ *ProjectContainerReconciler, resource *apiv2.ProjectContainer,
	_ projectState, data *projectContainerData, _ logr.Logger,
) objectChange {
	if resource.Spec.ShouldStart() {
		data.state = projectStatePending
		return additionalReconciliationNeeded
	}
	return noChange
}

func (r *ProjectContainerReconciler) ensureProjectPhysicalContainerImage(ctx context.Context, resource *apiv2.ProjectContainer, data *projectContainerData) (*apiv2.PhysicalContainerImage, error) {
	if resource.Spec.Container.Image == nil {
		return nil, nil
	}
	image, getErr := r.findProjectImage(ctx, resource, data)
	if getErr != nil {
		return nil, fmt.Errorf("find project image: %w", getErr)
	}
	name := types.NamespacedName{Namespace: resource.Namespace, Name: projectContainerPhysicalName(resource)}
	if image == nil {
		if data.imageUID != "" {
			return nil, nil
		}
		image = &apiv2.PhysicalContainerImage{ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace},
			Spec: apiv2.PhysicalContainerImageSpec{Image: resource.Spec.Container.Image.DeepCopy()}}
		declared, createErr := createPhysicalResource(ctx, r.Client, r.NoCacheClient, resource, image, physicalContainerImageFinalizer,
			&data.imageUID, &data.unobservedChildren, func(existing *apiv2.PhysicalContainerImage) error {
				if !reflect.DeepEqual(existing.Spec, image.Spec) {
					return fmt.Errorf("physical image %q has a different spec", existing.NamespacedName())
				}
				return nil
			})
		if createErr != nil {
			return nil, createErr
		}
		image = declared
	}
	data.imageUID, data.imageName = image.UID, image.Name
	return image, nil
}

func (r *ProjectContainerReconciler) createProjectPhysicalContainer(
	ctx context.Context, resource *apiv2.ProjectContainer, data *projectContainerData, spec apiv2.PhysicalContainerSpec,
) (*apiv2.PhysicalContainer, error) {
	physicalResource := &apiv2.PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: projectContainerPhysicalName(resource), Namespace: resource.Namespace},
		Spec:       spec,
	}
	return createPhysicalResource(ctx, r.Client, r.NoCacheClient, resource, physicalResource, physicalContainerFinalizer,
		&data.physicalUID, &data.unobservedChildren, nil)
}

func handleProjectContainerCreating(
	ctx context.Context, reconciler *ProjectContainerReconciler, resource *apiv2.ProjectContainer,
	state projectState, data *projectContainerData, log logr.Logger,
) objectChange {
	physical, change, getErr := reconciler.observeProjectContainer(ctx, resource, data)
	if getErr != nil {
		log.Error(getErr, "Failed to observe Project container preparation")
		return change | additionalReconciliationNeeded
	}
	// Startup logs are refreshed before the lifecycle transition so a physical resource that leaves Creating still records them.
	image, imageErr := reconciler.findProjectImage(ctx, resource, data)
	if imageErr != nil {
		log.Error(imageErr, "Failed to observe Project startup image")
		return change | additionalReconciliationNeeded
	}
	change |= applyProjectContainerImageLogs(resource, image)
	data.updateLifecycleFromContainer(resource, physical)
	if data.state != state {
		return change | additionalReconciliationNeeded
	}
	return change
}

func handleProjectContainerReady(
	ctx context.Context, reconciler *ProjectContainerReconciler, resource *apiv2.ProjectContainer,
	_ projectState, data *projectContainerData, log logr.Logger,
) objectChange {
	observeProjectProcesses(reconciler.processExecutor, &resource.Status.ProjectCommonStatus, &data.projectData, log)
	physical, change, contextReady, observeErr := reconciler.observePreparedProject(ctx, resource, data, log)
	if observeErr != nil {
		return change | additionalReconciliationNeeded
	}
	if !contextReady {
		return change | reconciler.withdrawUnreadyProjectEndpoints(ctx, resource, data, log)
	}
	if resource.Spec.EffectiveLaunchMode() == apiv2.ProjectLaunchModeDirect {
		return change | reconciler.syncProjectEndpoints(ctx, resource, data, physical, log)
	}
	if failOnPrimaryAdapterFailure(resource, data) {
		return change | reconciler.syncProjectEndpoints(ctx, resource, data, nil, log) | additionalReconciliationNeeded
	}
	if projectDebugSessionsActive(&resource.Status.ProjectCommonStatus) {
		data.state = projectStateActive
		return change | additionalReconciliationNeeded
	}
	data.state, data.reason, data.message = projectStateReady, "", ""
	return change | reconciler.syncProjectEndpoints(ctx, resource, data, physical, log)
}

func handleProjectContainerActive(
	ctx context.Context, reconciler *ProjectContainerReconciler, resource *apiv2.ProjectContainer,
	_ projectState, data *projectContainerData, log logr.Logger,
) objectChange {
	observeProjectProcesses(reconciler.processExecutor, &resource.Status.ProjectCommonStatus, &data.projectData, log)
	physical, change, contextReady, observeErr := reconciler.observePreparedProject(ctx, resource, data, log)
	if observeErr != nil {
		return change | additionalReconciliationNeeded
	}
	if !contextReady {
		return change | reconciler.withdrawUnreadyProjectEndpoints(ctx, resource, data, log)
	}
	if resource.Spec.EffectiveLaunchMode() == apiv2.ProjectLaunchModeDirect {
		return change | reconciler.syncProjectEndpoints(ctx, resource, data, physical, log)
	}
	if failOnPrimaryAdapterFailure(resource, data) {
		return change | reconciler.syncProjectEndpoints(ctx, resource, data, nil, log) | additionalReconciliationNeeded
	}
	if !projectDebugSessionsActive(&resource.Status.ProjectCommonStatus) {
		data.state = projectStateReady
		return change | additionalReconciliationNeeded
	}
	data.message = "Project has active debug sessions."
	data.state, data.reason = projectStateActive, ""
	return change | reconciler.syncProjectEndpoints(ctx, resource, data, physical, log)
}

func handleProjectContainerRunning(
	ctx context.Context, reconciler *ProjectContainerReconciler, resource *apiv2.ProjectContainer,
	_ projectState, data *projectContainerData, log logr.Logger,
) objectChange {
	observeProjectProcesses(reconciler.processExecutor, &resource.Status.ProjectCommonStatus, &data.projectData, log)
	physical, change, ready, observeErr := reconciler.observePreparedProject(ctx, resource, data, log)
	if observeErr != nil {
		return change | additionalReconciliationNeeded
	}
	if !ready {
		return change | reconciler.withdrawUnreadyProjectEndpoints(ctx, resource, data, log)
	}
	return change | reconciler.syncProjectEndpoints(ctx, resource, data, physical, log)
}

// withdrawUnreadyProjectEndpoints withdraws endpoints of a paused or lost execution context. A paused context waits for
// the owned PhysicalContainer to change; other states are dispatched to their handlers.
func (r *ProjectContainerReconciler) withdrawUnreadyProjectEndpoints(
	ctx context.Context, resource *apiv2.ProjectContainer, data *projectContainerData, log logr.Logger,
) objectChange {
	change := r.syncProjectEndpoints(ctx, resource, data, nil, log)
	if data.state == projectStatePaused {
		return change
	}
	return change | additionalReconciliationNeeded
}

// failOnPrimaryAdapterFailure ends an adapter-mode run whose primary adapter failed. The container cannot start another
// primary adapter, so the failure is terminal and the terminal handler stops the container.
func failOnPrimaryAdapterFailure(resource *apiv2.ProjectContainer, data *projectContainerData) bool {
	if resource.Status.Debug == nil {
		return false
	}
	for _, execution := range resource.Status.Debug.Executions {
		if !execution.Primary || execution.Phase != apiv2.ProjectDebugPhaseFailed {
			continue
		}
		message := "The container's primary debug adapter failed."
		if ready := apimeta.FindStatusCondition(execution.Conditions, string(apiv2.ConditionReady)); ready != nil && ready.Message != "" {
			message = fmt.Sprintf("The container's primary debug adapter failed: %s", ready.Message)
		}
		data.state, data.reason, data.message = projectStateFailed, apiv2.ProjectReasonDebugAdapterFailed, message
		return true
	}
	return false
}

// observePreparedProject returns the observed container context when the prepared container is usable.
// observePreparedProject observes the owned physical resources of a prepared Project. It returns a non-nil error, leaving
// the Project state unchanged, when an observation is inconclusive; otherwise the returned bool reports whether the
// execution context is ready.
func (r *ProjectContainerReconciler) observePreparedProject(
	ctx context.Context, resource *apiv2.ProjectContainer, data *projectContainerData, log logr.Logger,
) (*apiv2.PhysicalContainer, objectChange, bool, error) {
	physical, change, getErr := r.observeProjectContainer(ctx, resource, data)
	if errors.Is(getErr, errProjectContainerMissing) {
		return nil, change, false, nil
	}
	if getErr != nil {
		log.Error(getErr, "Failed to observe prepared Project container")
		return nil, change, false, getErr
	}
	data.updateLifecycleFromContainer(resource, physical)
	if data.state != projectStateReady && data.state != projectStateActive && data.state != projectStateRunning {
		return nil, change, false, nil
	}
	image, imageErr := r.findProjectImage(ctx, resource, data)
	if imageErr != nil {
		log.Error(imageErr, "Failed to observe prepared Project startup image")
		return nil, change, false, imageErr
	}
	if image == nil && data.imageUID != "" {
		data.failMissing("The owned PhysicalContainerImage is no longer available.")
		return nil, change, false, nil
	}
	return physical, change | applyProjectContainerImageLogs(resource, image), true, nil
}

// syncProjectEndpoints publishes or withdraws service endpoints; physical supplies container port mappings when available.
func (r *ProjectContainerReconciler) syncProjectEndpoints(
	ctx context.Context, resource *apiv2.ProjectContainer, data *projectContainerData, physical *apiv2.PhysicalContainer, log logr.Logger,
) objectChange {
	var mappings []apiv2.PhysicalContainerPortMapping
	if physical != nil {
		mappings = physical.Status.PortMappings
	}
	return syncProjectEndpoints(ctx, r.Client, r.NoCacheClient, resource, &data.projectData, data, projectContainerPortRequests(resource),
		projectContainerOwnerUIDField, mappings, log)
}

// handleProjectContainerTerminal observes retained physical resources of an Exited, Stopped or Failed Project without changing its outcome.
func handleProjectContainerTerminal(
	ctx context.Context, reconciler *ProjectContainerReconciler, resource *apiv2.ProjectContainer,
	_ projectState, data *projectContainerData, log logr.Logger,
) objectChange {
	observeProjectProcesses(reconciler.processExecutor, &resource.Status.ProjectCommonStatus, &data.projectData, log)
	change := reconciler.syncProjectEndpoints(ctx, resource, data, nil, log)
	if data.physicalUID != "" {
		lookupData := data.Clone()
		physical, observationChange, getErr := reconciler.observeProjectContainer(ctx, resource, lookupData)
		change |= observationChange
		if getErr != nil {
			log.Error(getErr, "Failed to observe terminal Project container")
		} else {
			// Completion observed after failure is reported; the lookup copy keeps the failure diagnosis intact.
			data.finishedAt, data.exitCode = lookupData.finishedAt, lookupData.exitCode
			// A terminal Project never leaves its container running; stop failures are retried and only logged so
			// the outcome message is preserved.
			if stopErr := reconciler.requestPhysicalStop(ctx, physical, log); stopErr != nil {
				change |= additionalReconciliationNeeded
			}
		}
	}
	imageLookupData := data.Clone()
	image, imageErr := reconciler.findProjectImage(ctx, resource, imageLookupData)
	if imageErr != nil {
		log.Error(imageErr, "Failed to observe terminal Project startup image")
	} else {
		change |= applyProjectContainerImageLogs(resource, image)
	}
	return change
}

func handleProjectContainerUnknown(
	ctx context.Context, reconciler *ProjectContainerReconciler, resource *apiv2.ProjectContainer,
	_ projectState, data *projectContainerData, log logr.Logger,
) objectChange {
	observeProjectProcesses(reconciler.processExecutor, &resource.Status.ProjectCommonStatus, &data.projectData, log)
	physical, change, ready, observeErr := reconciler.observePreparedProject(ctx, resource, data, log)
	if observeErr != nil {
		return change | additionalReconciliationNeeded
	}
	if !ready {
		return change | reconciler.syncProjectEndpoints(ctx, resource, data, nil, log) | additionalReconciliationNeeded
	}
	if resource.Spec.EffectiveLaunchMode() == apiv2.ProjectLaunchModeDirect {
		return change | reconciler.syncProjectEndpoints(ctx, resource, data, physical, log)
	}
	data.state, data.reason, data.message = projectStateReady, "", ""
	if projectDebugSessionsActive(&resource.Status.ProjectCommonStatus) {
		data.state = projectStateActive
	}
	return change | reconciler.syncProjectEndpoints(ctx, resource, data, physical, log) | additionalReconciliationNeeded
}

func (r *ProjectContainerReconciler) observeProjectContainer(
	ctx context.Context, resource *apiv2.ProjectContainer, data *projectContainerData,
) (*apiv2.PhysicalContainer, objectChange, error) {
	physical, getErr := r.findProjectContainer(ctx, resource, data)
	if getErr != nil {
		return nil, noChange, getErr
	}
	if physical == nil {
		if data.state == projectStateCreating {
			data.message = "Waiting to observe the owned PhysicalContainer."
			return nil, noChange, fmt.Errorf("owned PhysicalContainer has not reached the cache")
		}
		data.failMissing(errProjectContainerMissing.Error())
		source := &apiv2.LogSource{Name: data.physicalName, UID: data.physicalUID, Complete: true}
		if !reflect.DeepEqual(resource.Status.RuntimeLogs, source) {
			resource.Status.RuntimeLogs = source
			return nil, statusChanged, errProjectContainerMissing
		}
		return nil, noChange, errProjectContainerMissing
	}
	return physical, r.applyProjectContainerPhysicalStatus(resource, data, physical), nil
}

// applyProjectContainerPhysicalStatus projects the observed owned container's status and log source onto the Project.
func (r *ProjectContainerReconciler) applyProjectContainerPhysicalStatus(
	resource *apiv2.ProjectContainer, data *projectContainerData, physical *apiv2.PhysicalContainer,
) objectChange {
	change := setValue(&resource.Status.ContainerID, physical.Status.ContainerID)
	change |= setValue(&resource.Status.ContainerRuntime, r.containerRuntimeName)
	change |= setValue(&resource.Status.ContainerName, physical.Status.ContainerName)
	change |= setValue(&resource.Status.Image, physical.Status.Image)
	change |= setTimestamp(&resource.Status.CreatedAt, physical.Status.CreatedAt)
	change |= setTimestamp(&resource.Status.StartedAt, physical.Status.StartedAt)
	data.finishedAt = physical.Status.FinishedAt
	data.exitCode = cloneInt32Pointer(physical.Status.ExitCode)
	if !reflect.DeepEqual(resource.Status.PortMappings, physical.Status.PortMappings) {
		resource.Status.PortMappings = slices.Clone(physical.Status.PortMappings)
		change |= statusChanged
	}
	data.adapterAddress = ""
	if resource.Spec.DebugAdapter != nil {
		port := resource.Spec.DebugAdapter.GetTCPPort()
		for _, mapping := range physical.Status.PortMappings {
			if port != 0 && mapping.ContainerPort == port && mapping.Protocol == commonapi.PortProtocolTCP &&
				mapping.HostIP == "127.0.0.1" && mapping.HostPort > 0 {
				data.adapterAddress = net.JoinHostPort(mapping.HostIP, strconv.Itoa(int(mapping.HostPort)))
				break
			}
		}
	}
	source := physical.GetLogSource()
	if !reflect.DeepEqual(resource.Status.RuntimeLogs, source) {
		resource.Status.RuntimeLogs = source
		change |= statusChanged
	}
	return change
}

func (r *ProjectContainerReconciler) findProjectContainer(ctx context.Context, resource *apiv2.ProjectContainer, data *projectContainerData) (*apiv2.PhysicalContainer, error) {
	var children apiv2.PhysicalContainerList
	listErr := r.List(ctx, &children, ctrl_client.InNamespace(resource.Namespace),
		ctrl_client.MatchingFields{projectContainerOwnerUIDField: string(resource.UID)})
	if listErr != nil {
		return nil, fmt.Errorf("list owned physical containers: %w", listErr)
	}
	if resolveErr := resolveUnobservedLogicalChildren(ctx, r.NoCacheClient, resource, data.unobservedChildren, &children.Items); resolveErr != nil {
		return nil, resolveErr
	}
	var owned *apiv2.PhysicalContainer
	for index := range children.Items {
		child := &children.Items[index]
		if !metav1.IsControlledBy(child, resource) {
			continue
		}
		if owned != nil {
			multipleErr := fmt.Errorf("%w: more than one PhysicalContainer belongs to %q",
				errMultipleProjectPhysicalResources, resource.NamespacedName())
			data.failMissing(multipleErr.Error())
			return nil, multipleErr
		}
		owned = child
	}
	if owned != nil {
		if (data.physicalUID != "" && owned.UID != data.physicalUID) || !hasFinalizer(owned, LogicalPhysicalHoldFinalizer) {
			identityErr := fmt.Errorf("physical container %q UID or logical hold changed", owned.NamespacedName())
			data.failMissing(identityErr.Error())
			return nil, identityErr
		}
		data.physicalUID, data.physicalName = owned.UID, owned.Name
	}
	return owned, nil
}

func (r *ProjectContainerReconciler) findProjectImage(ctx context.Context, resource *apiv2.ProjectContainer, data *projectContainerData) (*apiv2.PhysicalContainerImage, error) {
	if resource.Spec.Container.Image == nil {
		return nil, nil
	}
	var children apiv2.PhysicalContainerImageList
	listErr := r.List(ctx, &children, ctrl_client.InNamespace(resource.Namespace),
		ctrl_client.MatchingFields{projectContainerOwnerUIDField: string(resource.UID)})
	if listErr != nil {
		return nil, fmt.Errorf("list owned physical images: %w", listErr)
	}
	if resolveErr := resolveUnobservedLogicalChildren(ctx, r.NoCacheClient, resource, data.unobservedChildren, &children.Items); resolveErr != nil {
		return nil, resolveErr
	}
	var owned *apiv2.PhysicalContainerImage
	for index := range children.Items {
		child := &children.Items[index]
		if !metav1.IsControlledBy(child, resource) {
			continue
		}
		if owned != nil {
			multipleErr := fmt.Errorf("%w: more than one PhysicalContainerImage belongs to %q",
				errMultipleProjectPhysicalResources, resource.NamespacedName())
			data.failMissing(multipleErr.Error())
			return nil, multipleErr
		}
		owned = child
	}
	if owned != nil {
		if (data.imageUID != "" && owned.UID != data.imageUID) || !hasFinalizer(owned, LogicalPhysicalHoldFinalizer) {
			identityErr := fmt.Errorf("physical image %q UID or logical hold changed", owned.NamespacedName())
			data.failMissing(identityErr.Error())
			return nil, identityErr
		}
		data.imageUID, data.imageName = owned.UID, owned.Name
	}
	return owned, nil
}

func applyProjectContainerImageLogs(resource *apiv2.ProjectContainer, image *apiv2.PhysicalContainerImage) objectChange {
	if image == nil {
		return noChange
	}

	source := image.GetLogSource()

	if !reflect.DeepEqual(resource.Status.StartupLogs, source) {
		resource.Status.StartupLogs = source
		return statusChanged
	}

	return noChange
}

func (r *ProjectContainerReconciler) handleDeletionRequest(
	ctx context.Context, resource *apiv2.ProjectContainer, data *projectContainerData, log logr.Logger,
) (change objectChange, delay AdditionalReconciliationDelay) {
	delay = StandardDelay
	if data == nil {
		data = &projectContainerData{projectData: projectData{state: projectStatePending}}
		data.unobservedChildren.recordCreateAttempt(&apiv2.PhysicalContainer{ObjectMeta: metav1.ObjectMeta{Name: projectContainerPhysicalName(resource)}})
		if resource.Spec.Container.Image != nil {
			data.unobservedChildren.recordCreateAttempt(&apiv2.PhysicalContainerImage{ObjectMeta: metav1.ObjectMeta{Name: projectContainerPhysicalName(resource)}})
		}
		for _, request := range projectContainerPortRequests(resource) {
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
				log.Error(fmt.Errorf("invalid Project state %v", data.state), "Project reached invalid reconciliation state")
			}
		}
	}()

	// Endpoints are withdrawn before waiting for debug sessions so deletion stops routing immediately.
	endpointsDeleted, endpointDeleteErr := cleanupLogicalEndpoints(ctx, r.Client, r.NoCacheClient, resource, projectContainerOwnerUIDField, data.unobservedChildren)
	if endpointDeleteErr != nil {
		log.Error(endpointDeleteErr, "Failed to delete Project endpoints")
	}

	if projectDebugSessionsActive(&resource.Status.ProjectCommonStatus) {
		return additionalReconciliationNeeded, delay
	}

	observeProjectProcesses(r.processExecutor, &resource.Status.ProjectCommonStatus, &data.projectData, log)
	cleaned, cleanupChange, cleanupErr := r.cleanupProjectPhysicalResources(ctx, resource, data, log)
	if cleanupErr != nil {
		delay = LongDelay
		return cleanupChange | additionalReconciliationNeeded, delay
	}
	if !cleaned || !endpointsDeleted || endpointDeleteErr != nil {
		return cleanupChange | additionalReconciliationNeeded, delay
	}

	r.discardProjectData(resource.NamespacedName())
	data = nil
	return deleteFinalizer(resource, projectContainerFinalizer, log), delay
}

// discardProjectData removes controller state for a Project whose deletion has completed.
func (r *ProjectContainerReconciler) discardProjectData(name types.NamespacedName) {
	uid, data := r.projects.BorrowByNamespacedName(name)
	if data == nil {
		return
	}
	defer logger.ReleaseResourceLog((&apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{UID: uid}}).GetResourceId())
	r.projects.DeleteByNamespacedName(name)
}

func (r *ProjectContainerReconciler) cleanupProjectPhysicalResources(
	ctx context.Context, resource *apiv2.ProjectContainer, data *projectContainerData, log logr.Logger,
) (bool, objectChange, error) {
	options := []ctrl_client.ListOption{ctrl_client.InNamespace(resource.Namespace),
		ctrl_client.MatchingFields{projectContainerOwnerUIDField: string(resource.UID)}}

	var physicals apiv2.PhysicalContainerList
	if listErr := r.List(ctx, &physicals, options...); listErr != nil {
		log.Error(listErr, "Failed to list Project physical containers before deletion")
		return false, noChange, listErr
	}
	if resolveErr := resolveUnobservedLogicalChildren(ctx, r.NoCacheClient, resource, data.unobservedChildren, &physicals.Items); resolveErr != nil {
		log.Error(resolveErr, "Failed to resolve unobserved Project physical containers before deletion")
		return false, noChange, resolveErr
	}
	change := noChange
	if len(physicals.Items) != 0 {
		if len(physicals.Items) == 1 && data.physicalUID == "" {
			data.physicalUID, data.physicalName = physicals.Items[0].UID, physicals.Items[0].Name
		}
		waiting := false
		for i := range physicals.Items {
			physical := &physicals.Items[i]
			if physical.UID == data.physicalUID {
				change |= r.applyProjectContainerPhysicalStatus(resource, data, physical)
				if !data.terminal() {
					if physical.DeletionTimestamp.IsZero() {
						data.updateLifecycleFromContainer(resource, physical)
					} else if !hasFinalizer(physical, physicalContainerFinalizer) {
						data.state, data.reason, data.message = projectStateStopped, apiv2.ProjectReasonStopped,
							"DCP stopped the physical container for deletion."
					}
				}
			}
			if deleteErr := r.deleteProjectPhysicalResource(ctx, physical); deleteErr != nil {
				log.Error(deleteErr, "Failed to request Project physical container deletion", "PhysicalContainer", physical.NamespacedName())
				waiting = true
			}
			if physical.DeletionTimestamp.IsZero() || hasFinalizer(physical, physicalContainerFinalizer) {
				waiting = true
			}
		}
		if !waiting {
			for i := range physicals.Items {
				physical := &physicals.Items[i]
				releaseErr := ReleaseLogicalPhysicalHoldFinalizer(ctx, r.Client, physical)
				if releaseErr != nil && !apierrors.IsNotFound(releaseErr) {
					log.Error(releaseErr, "Failed to release Project physical container", "PhysicalContainer", physical.NamespacedName())
				}
			}
		}
		return false, change, nil
	}

	var images apiv2.PhysicalContainerImageList
	if listErr := r.List(ctx, &images, options...); listErr != nil {
		log.Error(listErr, "Failed to list Project physical images before deletion")
		return false, noChange, listErr
	}
	if resolveErr := resolveUnobservedLogicalChildren(ctx, r.NoCacheClient, resource, data.unobservedChildren, &images.Items); resolveErr != nil {
		log.Error(resolveErr, "Failed to resolve unobserved Project physical images before deletion")
		return false, noChange, resolveErr
	}
	if len(images.Items) != 0 {
		waiting := false
		for i := range images.Items {
			image := &images.Items[i]
			if deleteErr := r.deleteProjectPhysicalResource(ctx, image); deleteErr != nil {
				log.Error(deleteErr, "Failed to request Project physical image deletion", "PhysicalContainerImage", image.NamespacedName())
				waiting = true
			}
			if image.DeletionTimestamp.IsZero() || hasFinalizer(image, physicalContainerImageFinalizer) {
				waiting = true
			}
		}
		if !waiting {
			for i := range images.Items {
				image := &images.Items[i]
				releaseErr := ReleaseLogicalPhysicalHoldFinalizer(ctx, r.Client, image)
				if releaseErr != nil && !apierrors.IsNotFound(releaseErr) {
					log.Error(releaseErr, "Failed to release Project physical image", "PhysicalContainerImage", image.NamespacedName())
				}
			}
		}
		return false, change, nil
	}
	return true, change, nil
}

func (r *ProjectContainerReconciler) deleteProjectPhysicalResource(ctx context.Context, resource ctrl_client.Object) error {
	if resource.GetDeletionTimestamp().IsZero() {
		uid := resource.GetUID()
		deleteErr := r.Delete(ctx, resource, ctrl_client.Preconditions{UID: &uid})
		if deleteErr != nil && !apierrors.IsNotFound(deleteErr) {
			return fmt.Errorf("delete physical resource: %w", deleteErr)
		}
	}
	return nil
}

// handleProjectContainerStopping observes the stopped physical container; manageProject forwards the stop request.
func handleProjectContainerStopping(
	ctx context.Context, reconciler *ProjectContainerReconciler, resource *apiv2.ProjectContainer,
	_ projectState, data *projectContainerData, log logr.Logger,
) objectChange {
	data.reason, data.message = "", ""
	if endpointChange := reconciler.syncProjectEndpoints(ctx, resource, data, nil, log); endpointChange != noChange {
		return endpointChange
	}
	if projectDebugSessionsActive(&resource.Status.ProjectCommonStatus) {
		data.reason, data.message = apiv2.ProjectReasonStopping, "Waiting for debug sessions and adapter cleanup to finish."
		return additionalReconciliationNeeded
	}
	observeProjectProcesses(reconciler.processExecutor, &resource.Status.ProjectCommonStatus, &data.projectData, log)
	if data.physicalUID == "" {
		physical, getErr := reconciler.findProjectContainer(ctx, resource, data)
		if getErr != nil {
			log.Error(getErr, "Failed to observe stopping Project container")
			return additionalReconciliationNeeded
		}
		if physical == nil {
			data.state, data.message = projectStateStopped, "Stop was requested before a container was created."
			return additionalReconciliationNeeded
		}
	}
	physical, change, getErr := reconciler.observeProjectContainer(ctx, resource, data)
	if getErr != nil {
		log.Error(getErr, "Failed to observe stopping Project container")
		return change | additionalReconciliationNeeded
	}
	message := physicalStatusMessage("PhysicalContainer", physical.Status.Conditions)
	switch physical.Status.Phase {
	case apiv2.PhysicalContainerPhaseExited:
		data.state, data.message = projectStateStopped, message
		return change | additionalReconciliationNeeded
	case apiv2.PhysicalContainerPhaseFailed:
		data.failMissing(message)
		return change | additionalReconciliationNeeded
	}
	if stopErr := reconciler.requestPhysicalStop(ctx, physical, log); stopErr != nil {
		data.message = fmt.Sprintf("Failed to forward Project stop request: %v", stopErr)
	}
	return change | additionalReconciliationNeeded
}

// requestPhysicalStop writes stop to the owned physical container unless it was already requested.
func (r *ProjectContainerReconciler) requestPhysicalStop(ctx context.Context, physical *apiv2.PhysicalContainer, log logr.Logger) error {
	if physical.Spec.Stop {
		return nil
	}
	patch := ctrl_client.MergeFromWithOptions(physical.DeepCopy(), ctrl_client.MergeFromWithOptimisticLock{})
	update := physical.DeepCopy()
	update.Spec.Stop = true
	stopErr := r.Patch(ctx, update, patch)
	if stopErr != nil {
		log.Error(stopErr, "Failed to forward Project stop request")
	}
	return stopErr
}

// projectAdapterContainerEnv combines application and adapter variables for a container whose primary process is
// the adapter. Adapter values replace application values of the same name, and DCP-only variables are dropped.
func projectAdapterContainerEnv(application, adapter []commonapi.EnvVar) []commonapi.EnvVar {
	combined := slices.Clone(application)
	for _, entry := range adapter {
		if launchenv.IsSuppressedVar(entry.Name) {
			continue
		}
		combined = slices.DeleteFunc(combined, func(existing commonapi.EnvVar) bool { return existing.Name == entry.Name })
		combined = append(combined, entry)
	}
	return combined
}

func projectContainerPhysicalName(resource *apiv2.ProjectContainer) string {
	return "project-" + string(resource.UID)
}

func projectContainerImageRef(resource *apiv2.ProjectContainer) string {
	if resource.Spec.Container.ImageRef != "" {
		return commonapi.AsNamespacedName(resource.Spec.Container.ImageRef, resource.Namespace).Name
	}
	return projectContainerPhysicalName(resource)
}

func projectContainerSpec(resource *apiv2.ProjectContainer, data *projectContainerData) apiv2.PhysicalContainerSpec {
	desired := resource.Spec.Container.LogicalContainerConfig.DeepCopy()
	if data.inputsPrepared {
		desired.Command, desired.Env = slices.Clone(data.effectiveArgs), slices.Clone(data.effectiveEnv)
	}
	var physicalPorts []apiv2.ContainerPort
	for portIndex, port := range resource.Spec.Container.Ports {
		physicalPorts = append(physicalPorts, port.ToContainerPort(data.ports[portIndex].protocol))
	}
	if resource.Spec.DebugAdapter != nil {
		if port := resource.Spec.DebugAdapter.GetTCPPort(); port != 0 {
			physicalPorts = append(physicalPorts, apiv2.ContainerPort{
				ContainerPort: port, HostIP: "127.0.0.1", Protocol: commonapi.PortProtocolTCP,
			})
		}
	}
	imageRef := projectContainerImageRef(resource)
	if desired.Image != nil && data.imageName != "" {
		imageRef = data.imageName
	}
	labels := append(desired.Labels,
		commonapi.Label{Key: dcpBuildLabel, Value: version.ProductVersion},
		commonapi.Label{Key: groupVersionLabel, Value: apiv2.GroupVersion.String()},
		commonapi.Label{Key: nameLabel, Value: resource.Name},
	)
	var copyFiles []apiv2.ContainerCopyFileContext
	if resource.Spec.DebugAdapter != nil {
		copyFiles = append(copyFiles, apiv2.ContainerCopyFileContext{
			Directory:       resource.Spec.DebugAdapter.Directory,
			Destination:     resource.Spec.DebugAdapter.GetContainerDirectory(),
			ExecutableFiles: slices.Clone(resource.Spec.DebugAdapter.ExecutableFiles),
			DefaultOwner:    resource.Spec.DebugAdapter.DefaultOwner,
			DefaultGroup:    resource.Spec.DebugAdapter.DefaultGroup,
			Umask:           resource.Spec.DebugAdapter.Umask,
		})
	}
	entrypoint, command, env := desired.Entrypoint, desired.Command, desired.Env
	var start *bool
	openStdin, disableLogCapture := false, false
	if resource.Spec.EffectiveLaunchMode() == apiv2.ProjectLaunchModeAdapter {
		// The adapter is the container's primary process; the debug runtime starts the container attached to it.
		adapter := resource.Spec.DebugAdapter
		args := resource.GetDebugAdapterArgs()
		if port := adapter.GetTCPPort(); port != 0 {
			for index := range args {
				args[index] = strings.ReplaceAll(args[index], "{{port}}", strconv.Itoa(int(port)))
			}
		}
		entrypoint, command = args[0], args[1:]
		env = projectAdapterContainerEnv(env, adapter.Env)
		openStdin = adapter.EffectiveMode() == apiv2.DebugAdapterModeStdio
		disableLogCapture = !adapter.CaptureOutput
		start = new(bool)
	}
	volumeMounts := desired.VolumeMounts
	if source := resource.Spec.Source; source != nil && source.Bind {
		volumeMounts = append(slices.Clone(volumeMounts), apiv2.VolumeMount{
			Type: apiv2.BindMount, Source: resource.Spec.RootDirectory, Target: source.ContainerDirectory, ReadOnly: source.ReadOnly,
		})
	}
	return apiv2.PhysicalContainerSpec{Start: start, Stop: resource.Spec.Stop, Container: &apiv2.PhysicalContainerConfig{
		ContainerName: projectContainerPhysicalName(resource), ImageRef: imageRef,
		Entrypoint: entrypoint, Command: command, RunArgs: desired.RunArgs, Env: env,
		Ports: physicalPorts, VolumeMounts: volumeMounts,
		CreateFiles: desired.CreateFiles, CopyFiles: copyFiles, Labels: labels, OpenStdin: openStdin,
		DisableLogCapture: disableLogCapture,
	}}
}

func handleInvalidProjectContainerState(
	_ context.Context, _ *ProjectContainerReconciler, _ *apiv2.ProjectContainer, _ projectState, data *projectContainerData, log logr.Logger,
) objectChange {
	return handleInvalidProjectState(&data.projectData, log)
}
