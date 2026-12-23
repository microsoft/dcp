/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package controllers

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"path"
	std_slices "slices"
	"strconv"
	"strings"
	"sync"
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
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/dcpproc"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/pkg/commonapi"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/logger"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/ports"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/resiliency"
	"github.com/microsoft/dcp/pkg/slices"
)

const (
	physicalContainerImageRefField   = ".spec.imageRef"
	physicalContainerVolumeRefField  = ".spec.volumeMounts.volumeRef"
	physicalContainerNetworkRefField = ".spec.networks.networkRef"
)

var (
	errPhysicalContainerDependencyFailed = errors.New("container dependency failed")

	physicalContainerFinalizer string = fmt.Sprintf("%s/physicalcontainer-reconciler", apiv2.GroupVersion.Group)

	physicalContainerDataInitializers = map[physicalContainerState]physicalContainerDataInitializerFunc{
		physicalContainerStateResolve:                handlePhysicalContainerResolve,
		physicalContainerStateResolveRetry:           handlePhysicalContainerResolve,
		physicalContainerStateDependencies:           handlePhysicalContainerPrepare,
		physicalContainerStateDependencyFailed:       handlePhysicalContainerPrepare,
		physicalContainerStateDependencyLookupFailed: handlePhysicalContainerPrepare,
		physicalContainerStatePortReservationRetry:   handlePhysicalContainerPrepare,
		physicalContainerStateCreate:                 handlePhysicalContainerCreating,
		physicalContainerStateCreated:                handlePhysicalContainerCreated,
		physicalContainerStateCreateRetry:            handlePhysicalContainerRecoverableCreateFailed,
		physicalContainerStateCreateFailed:           handlePhysicalContainerCreateFailed,
		physicalContainerStateCreationSkipped:        handlePhysicalContainerTerminal,
		physicalContainerStateReplaceRetry:           handlePhysicalContainerRecoverableCreateFailed,
		physicalContainerStateCopyFiles:              handlePhysicalContainerOperationInProgress,
		physicalContainerStateFilesCopied:            handlePhysicalContainerFilesCreated,
		physicalContainerStateFileCopyFailed:         handlePhysicalContainerOperationFailed,
		physicalContainerStateAwaitingStart:          handlePhysicalContainerAwaitingStart,
		physicalContainerStateStart:                  handlePhysicalContainerOperationInProgress,
		physicalContainerStateStarted:                handlePhysicalContainerStarting,
		physicalContainerStateStartFailed:            handlePhysicalContainerOperationFailed,
		physicalContainerStateCleanupRetry:           handlePhysicalContainerRecoverableCreateFailed,
		physicalContainerStateCleanupFailed:          handlePhysicalContainerCreateFailed,
		physicalContainerStateRunning:                handlePhysicalContainerRunning,
		physicalContainerStatePaused:                 handlePhysicalContainerRunning,
		physicalContainerStateRestarting:             handlePhysicalContainerStarting,
		physicalContainerStateNotStarted:             handlePhysicalContainerStarting,
		physicalContainerStateRemoving:               handlePhysicalContainerRemoving,
		physicalContainerStateExited:                 handlePhysicalContainerTerminal,
		physicalContainerStateDead:                   handlePhysicalContainerTerminal,
		physicalContainerStateRuntimeStopped:         handlePhysicalContainerTerminal,
		physicalContainerStateUnknown:                handlePhysicalContainerUnknown,
		physicalContainerStateMissing:                handlePhysicalContainerMissing,
		physicalContainerStateInspectFailed:          handlePhysicalContainerUnknown,
		physicalContainerStateStopped:                handlePhysicalContainerTerminal,
		physicalContainerStateStopping:               handlePhysicalContainerStopping,
		physicalContainerStateStopRetry:              handlePhysicalContainerStopping,
		physicalContainerStateRemoveRetry:            handlePhysicalContainerRemoving,
		physicalContainerStateInvalid:                handlePhysicalContainerTerminal,
		0:                                            handleUnknownPhysicalContainerDataReason,
	}
)

type physicalContainerDataInitializerFunc = stateInitializerFunc[
	apiv2.PhysicalContainer, *apiv2.PhysicalContainer,
	PhysicalContainerReconciler, *PhysicalContainerReconciler,
	physicalContainerState,
	physicalContainerData, *physicalContainerData,
]

type PhysicalContainerReconciler struct {
	*ReconcilerBase[apiv2.PhysicalContainer, *apiv2.PhysicalContainer]
	*ContainerWatcher[apiv2.PhysicalContainer]

	orchestrator    containers.ContainerOrchestrator
	processExecutor process.Executor
	containerData   *ObjectStateMap[physicalContainerDataStateKey, physicalContainerData, *physicalContainerData, *apiv2.PhysicalContainer]
	operationQueue  *resiliency.WorkQueue
}

func NewPhysicalContainerReconciler(
	lifetimeCtx context.Context,
	client ctrl_client.Client,
	noCacheClient ctrl_client.Reader,
	log logr.Logger,
	orchestrator containers.ContainerOrchestrator,
	processExecutor process.Executor,
) *PhysicalContainerReconciler {
	lock := &sync.Mutex{}
	reconciler := PhysicalContainerReconciler{
		ReconcilerBase:   NewReconcilerBase[apiv2.PhysicalContainer](client, noCacheClient, log, lifetimeCtx),
		ContainerWatcher: NewContainerWatcher[apiv2.PhysicalContainer](orchestrator, lock, lifetimeCtx),
		orchestrator:     orchestrator,
		processExecutor:  processExecutor,
		containerData:    NewObjectStateMap[physicalContainerDataStateKey, physicalContainerData, *physicalContainerData, *apiv2.PhysicalContainer](),
		operationQueue:   resiliency.NewWorkQueue(lifetimeCtx, MaxConcurrentReconciles),
	}
	reconciler.ContainerWatcher.ProcessContainerEvent = reconciler.processContainerEvent
	return &reconciler
}

func (r *PhysicalContainerReconciler) SetupWithManager(mgr ctrl.Manager, name string) error {
	indexer := mgr.GetFieldIndexer()
	if err := indexer.IndexField(context.Background(), &apiv2.PhysicalContainer{}, physicalContainerImageRefField, func(rawObj ctrl_client.Object) []string {
		container := rawObj.(*apiv2.PhysicalContainer)
		if container.Spec.Container == nil || container.Spec.Container.ImageRef == "" {
			return nil
		}

		imageName := commonapi.AsNamespacedName(container.Spec.Container.ImageRef, container.Namespace)
		return []string{imageName.Name}
	}); err != nil {
		r.Log.Error(err, "Failed to create imageRef index for PhysicalContainer", "IndexField", physicalContainerImageRefField)
		return err
	}

	if err := indexer.IndexField(context.Background(), &apiv2.PhysicalContainer{}, physicalContainerNetworkRefField, func(rawObj ctrl_client.Object) []string {
		container := rawObj.(*apiv2.PhysicalContainer)
		if container.Spec.Container == nil || len(container.Spec.Container.Networks) == 0 {
			return nil
		}

		networkNames := make([]string, 0, len(container.Spec.Container.Networks))
		for i := range container.Spec.Container.Networks {
			if container.Spec.Container.Networks[i].NetworkRef != "" {
				networkName := commonapi.AsNamespacedName(container.Spec.Container.Networks[i].NetworkRef, container.Namespace)
				networkNames = append(networkNames, networkName.Name)
			}
		}
		return networkNames
	}); err != nil {
		r.Log.Error(err, "Failed to create network reference index for PhysicalContainer", "IndexField", physicalContainerNetworkRefField)
		return err
	}

	if err := indexer.IndexField(context.Background(), &apiv2.PhysicalContainer{}, physicalContainerVolumeRefField, func(rawObj ctrl_client.Object) []string {
		container := rawObj.(*apiv2.PhysicalContainer)
		if container.Spec.Container == nil || len(container.Spec.Container.VolumeMounts) == 0 {
			return nil
		}

		volumeNames := make([]string, 0, len(container.Spec.Container.VolumeMounts))
		for i := range container.Spec.Container.VolumeMounts {
			mount := &container.Spec.Container.VolumeMounts[i]
			if mount.Type == apiv2.NamedVolumeMount && mount.VolumeRef != "" {
				volumeName := commonapi.AsNamespacedName(mount.VolumeRef, container.Namespace)
				volumeNames = append(volumeNames, volumeName.Name)
			}
		}
		return volumeNames
	}); err != nil {
		r.Log.Error(err, "Failed to create volumeRef index for PhysicalContainer", "IndexField", physicalContainerVolumeRefField)
		return err
	}

	if err := indexer.IndexField(context.Background(), &apiv2.PhysicalContainerNetworkConnection{}, ownerKey, func(rawObj ctrl_client.Object) []string {
		connection := rawObj.(*apiv2.PhysicalContainerNetworkConnection)
		owner := metav1.GetControllerOf(connection)
		if owner == nil || owner.APIVersion != apiv2.GroupVersion.String() || owner.Kind != "PhysicalContainer" {
			return nil
		}
		return []string{owner.Name}
	}); err != nil {
		r.Log.Error(err, "Failed to create owner index for PhysicalContainerNetworkConnection", "IndexField", ownerKey)
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: MaxConcurrentReconciles}).
		For(&apiv2.PhysicalContainer{}).
		Owns(&apiv2.PhysicalContainerNetworkConnection{}).
		Watches(&apiv2.PhysicalContainerImage{}, handler.EnqueueRequestsFromMapFunc(r.requestReconcileForImage), builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		Watches(&apiv2.PhysicalContainerVolume{}, handler.EnqueueRequestsFromMapFunc(r.requestReconcileForVolume), builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		Watches(&apiv2.PhysicalContainerNetwork{}, handler.EnqueueRequestsFromMapFunc(r.requestReconcileForNetwork), builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		Watches(&apiv2.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.mapNamespaceToReconcileRequests(&apiv2.PhysicalContainerList{})), builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		WatchesRawSource(r.GetReconciliationEventSource()).
		Named(name).
		Complete(r)
}

func (r *PhysicalContainerReconciler) requestReconcileForVolume(ctx context.Context, obj ctrl_client.Object) []reconcile.Request {
	volume := obj.(*apiv2.PhysicalContainerVolume)
	var containerList apiv2.PhysicalContainerList
	listErr := r.List(ctx, &containerList, ctrl_client.InNamespace(volume.Namespace), ctrl_client.MatchingFields{physicalContainerVolumeRefField: volume.Name})
	if listErr != nil {
		r.Log.Error(listErr, "Failed to list PhysicalContainers referencing PhysicalContainerVolume", "Volume", volume.NamespacedName())
		return nil
	}

	requests := make([]reconcile.Request, 0, len(containerList.Items))
	for i := range containerList.Items {
		requests = append(requests, reconcile.Request{NamespacedName: containerList.Items[i].NamespacedName()})
	}

	r.Log.V(1).Info("PhysicalContainerVolume updated, requesting PhysicalContainer reconciliation", "Volume", volume.NamespacedName(), "Containers", len(requests))
	return requests
}

func (r *PhysicalContainerReconciler) requestReconcileForNetwork(ctx context.Context, obj ctrl_client.Object) []reconcile.Request {
	network := obj.(*apiv2.PhysicalContainerNetwork)
	var containerList apiv2.PhysicalContainerList
	listErr := r.List(ctx, &containerList, ctrl_client.InNamespace(network.Namespace), ctrl_client.MatchingFields{physicalContainerNetworkRefField: network.Name})
	if listErr != nil {
		r.Log.Error(listErr, "Failed to list PhysicalContainers referencing PhysicalContainerNetwork", "Network", network.NamespacedName())
		return nil
	}

	requests := make([]reconcile.Request, 0, len(containerList.Items))
	for i := range containerList.Items {
		requests = append(requests, reconcile.Request{NamespacedName: containerList.Items[i].NamespacedName()})
	}
	return requests
}

func (r *PhysicalContainerReconciler) requestReconcileForImage(ctx context.Context, obj ctrl_client.Object) []reconcile.Request {
	image := obj.(*apiv2.PhysicalContainerImage)
	var containerList apiv2.PhysicalContainerList
	listErr := r.List(ctx, &containerList, ctrl_client.InNamespace(image.Namespace), ctrl_client.MatchingFields{physicalContainerImageRefField: image.Name})
	if listErr != nil {
		r.Log.Error(listErr, "Failed to list PhysicalContainers referencing PhysicalContainerImage", "Image", image.NamespacedName())
		return nil
	}

	requests := make([]reconcile.Request, 0, len(containerList.Items))
	for i := range containerList.Items {
		container := containerList.Items[i]
		requests = append(requests, reconcile.Request{NamespacedName: container.NamespacedName()})
	}

	r.Log.V(1).Info("PhysicalContainerImage updated, requesting PhysicalContainer reconciliation", "Image", image.NamespacedName(), "Containers", len(requests))
	return requests
}

func (r *PhysicalContainerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reader, log := r.StartReconciliation(req)

	if ctx.Err() != nil {
		log.V(1).Info("Request context expired, nothing to do...")
		return ctrl.Result{}, nil
	}

	container := apiv2.PhysicalContainer{}
	getErr := reader.Get(ctx, req.NamespacedName, &container)
	if getErr != nil {
		if apierrors.IsNotFound(getErr) {
			log.V(1).Info("PhysicalContainer not found, nothing to do...")
			_, missingData := r.containerData.BorrowByNamespacedName(req.NamespacedName)
			if missingData != nil {
				releasePhysicalContainerHostPorts(ctx, missingData.resourceUID, log)
				missing := &apiv2.PhysicalContainer{ObjectMeta: metav1.ObjectMeta{UID: missingData.resourceUID}}
				defer logger.ReleaseResourceLog(missing.GetResourceId())
			}
			r.discardPhysicalContainerData(req.NamespacedName, "", nil, log)
			getNotFoundCounter.Add(ctx, 1)
			return ctrl.Result{}, nil
		}

		log.Error(getErr, "Failed to Get() the PhysicalContainer")
		getFailedCounter.Add(ctx, 1)
		return ctrl.Result{}, getErr
	}
	getSucceededCounter.Add(ctx, 1)
	log = log.WithValues(logger.RESOURCE_LOG_STREAM_ID, container.GetResourceId())
	log = withOwnerResourceLog(log, &container, r.Scheme())

	r.containerData.RunDeferredOps(req.NamespacedName, &container)
	_, data := r.containerData.BorrowByNamespacedName(container.NamespacedName())

	var change objectChange
	reconciliationDelay := StandardDelay
	patch := ctrl_client.MergeFromWithOptions(container.DeepCopy(), ctrl_client.MergeFromWithOptimisticLock{})

	if !container.DeletionTimestamp.IsZero() && !data.operationInProgress() {
		change, reconciliationDelay = r.handleDeletionRequest(ctx, &container, data, log)
	} else {
		change = ensureFinalizer(&container, physicalContainerFinalizer, log)
		if change == noChange {
			change, reconciliationDelay = r.managePhysicalContainer(ctx, &container, data, log)
		}
	}
	return r.SaveChangesWithDelay(ctx, &container, patch, change, reconciliationDelay, nil, log)
}

func (r *PhysicalContainerReconciler) managePhysicalContainer(
	ctx context.Context,
	container *apiv2.PhysicalContainer,
	data *physicalContainerData,
	log logr.Logger,
) (objectChange, AdditionalReconciliationDelay) {
	if data == nil {
		namespaceReady, namespaceReason, namespaceErr := checkNamespaceReadiness(ctx, r.Client, container.Namespace)
		if !namespaceReady {
			namespaceChange := noChange
			namespacePhase := apiv2.PhysicalContainerPhasePending
			namespaceMessage := namespaceReadinessMessage(container.Namespace, namespaceReason)
			if namespaceErr != nil {
				log.Error(namespaceErr, "Failed to get namespace", "Namespace", container.Namespace)
				namespacePhase = apiv2.PhysicalContainerPhaseUnknown
				namespaceMessage = fmt.Sprintf("Failed to get namespace: %v", namespaceErr)
				namespaceChange |= additionalReconciliationNeeded
			}
			namespaceChange |= setValue(&container.Status.Phase, namespacePhase)
			namespaceChange |= setCondition(&container.Status.Conditions, apiv2.ConditionReady,
				container.Generation, metav1.ConditionFalse, namespaceReason, namespaceMessage)
			return namespaceChange, StandardDelay
		}
		data = &physicalContainerData{
			resourceUID: container.UID, state: physicalContainerStateResolve,
		}
		r.containerData.Store(container.NamespacedName(), physicalContainerDataKey(container), data.Clone())
	}
	initializer := getStateInitializer(physicalContainerDataInitializers, data.state, log)
	change := initializer(ctx, r, container, data.state, data, log)
	if projection, valid := physicalContainerProjections.project(data.state); valid &&
		(projection.phase == apiv2.PhysicalContainerPhaseExited || projection.phase == apiv2.PhysicalContainerPhaseFailed) {
		// Claims express intended use, so a settled outcome releases them even when cleanup was not confirmed.
		releasePhysicalContainerHostPorts(ctx, container.UID, log)
	}
	stateKey, _ := r.containerData.BorrowByNamespacedName(container.NamespacedName())
	_ = r.containerData.Update(container.NamespacedName(), stateKey, data)
	dataChange, delay, valid := data.applyTo(container)
	if !valid {
		log.Error(fmt.Errorf("invalid physical container state %v", data.state),
			"PhysicalContainer reached invalid reconciliation state")
	}
	return change | dataChange, delay
}

func handlePhysicalContainerResolve(
	ctx context.Context,
	reconciler *PhysicalContainerReconciler,
	container *apiv2.PhysicalContainer,
	_ physicalContainerState,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {
	// An earlier attempt lost the race for the runtime container, so wait before claiming it again.
	if data.state == physicalContainerStateResolveRetry {
		if time.Now().Before(data.retryAfter) {
			return additionalReconciliationNeeded
		}
		data.state = physicalContainerStateResolve
		data.containerID, data.containerName = "", ""
		data.failureMessage = ""
		data.retryAfter = time.Time{}
	}

	containerID := container.Spec.ContainerID
	if containerID == "" {
		containerID = data.containerID
	}
	if containerID == "" && container.Spec.Stop && container.Spec.Container != nil && container.Spec.Container.ReplaceExisting {
		existing, inspectErr := reconciler.inspectPhysicalContainer(ctx, container.Spec.Container.ContainerName)
		if errors.Is(inspectErr, containers.ErrNotFound) {
			data.state = physicalContainerStateCreationSkipped
			data.failureMessage = ""
			data.retryAfter = time.Time{}
			return noChange
		}
		if inspectErr == nil && (existing == nil || existing.Id == "") {
			inspectErr = errors.New("container inspection returned no runtime identity")
		}
		if inspectErr != nil {
			log.Error(inspectErr, "Failed to inspect replacement target for stop")
			data.state = physicalContainerStateInspectFailed
			data.failureMessage = fmt.Sprintf("Failed to inspect replacement target for stop: %v", inspectErr)
			return additionalReconciliationNeeded
		}
		containerID = existing.Id
	}
	if containerID == "" {
		data.state = physicalContainerStateDependencies
		return additionalReconciliationNeeded
	}

	if data.containerID == "" {
		owner, stored := storeStartedPhysicalContainerData(
			reconciler.containerData,
			container,
			physicalContainerDataKey(container),
			containerID,
			data,
		)
		if !stored {
			if owner == (types.NamespacedName{}) {
				return additionalReconciliationNeeded
			}
			data.state = physicalContainerStateResolveRetry
			data.containerID = containerID
			data.failureMessage = fmt.Sprintf("Runtime container is already tracked by PhysicalContainer %q.", owner.String())
			data.retryAfter = time.Now().Add(reconciler.ReconciliationDelay(LongDelay))
			return additionalReconciliationNeeded
		}
		return additionalReconciliationNeeded
	}

	data.state = physicalContainerStateStarted
	return additionalReconciliationNeeded
}

func handlePhysicalContainerPrepare(
	ctx context.Context,
	reconciler *PhysicalContainerReconciler,
	container *apiv2.PhysicalContainer,
	_ physicalContainerState,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {
	if data.state == physicalContainerStateDependencyFailed {
		return noChange
	}
	if data.state == physicalContainerStatePortReservationRetry && !container.Spec.Stop {
		if time.Now().Before(data.retryAfter) {
			return noChange
		}
		data.retryAfter = time.Time{}
	}
	if container.Spec.Stop && container.Spec.Container.ReplaceExisting {
		data.state = physicalContainerStateResolve
		return additionalReconciliationNeeded
	}
	if container.Spec.Stop {
		data.state = physicalContainerStateCreationSkipped
		data.failureMessage = ""
		data.retryAfter = time.Time{}
		return noChange
	}

	// Claim fixed host ports before waiting on dependencies, which can take long enough for automatic allocation
	// to hand the ports to another workload.
	if reserveErr := reconciler.reservePhysicalContainerHostPorts(ctx, container, log); reserveErr != nil {
		log.Info("Could not reserve fixed host ports for the physical container, retrying", "Cause", reserveErr.Error())
		data.state = physicalContainerStatePortReservationRetry
		data.failureMessage = fmt.Sprintf("Waiting to reserve fixed host ports: %v", reserveErr)
		data.retryAfter = time.Now().Add(reconciler.ReconciliationDelay(LongDelay))
		return noChange
	}

	imageReady, image, imageMessage, imageErr := reconciler.resolvePhysicalContainerImage(ctx, container, log)
	volumesReady, volumeMounts, volumeMessage, volumeErr := reconciler.resolvePhysicalContainerVolumes(ctx, container, log)
	networksReady, networks, networkMessage, networkErr := reconciler.resolvePhysicalContainerNetworks(ctx, container, log)

	if imageReady {
		data.image = image
	}
	if dependencyErr := errors.Join(imageErr, volumeErr, networkErr); dependencyErr != nil {
		data.failureMessage = dependencyErr.Error()
		data.state = physicalContainerStateDependencyLookupFailed
		if errors.Is(dependencyErr, errPhysicalContainerDependencyFailed) {
			data.state = physicalContainerStateDependencyFailed
		}
		return noChange
	}
	data.state = physicalContainerStateDependencies
	if !imageReady {
		data.failureMessage = imageMessage
		return noChange
	}
	if !volumesReady {
		data.failureMessage = volumeMessage
		return noChange
	}
	if !networksReady {
		data.failureMessage = networkMessage
		return noChange
	}

	return reconciler.schedulePhysicalContainerCreate(container, data, volumeMounts, networks, log)
}

func handlePhysicalContainerRunning(
	ctx context.Context,
	reconciler *PhysicalContainerReconciler,
	container *apiv2.PhysicalContainer,
	_ physicalContainerState,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {
	containerID := data.containerID
	if containerID == "" {
		data.state = physicalContainerStateResolve
		return additionalReconciliationNeeded
	}

	reconciler.ensurePhysicalContainerWatch(container, log)
	data.portMappingFailureMessage = ""
	inspectedContainer, inspectErr := reconciler.inspectPhysicalContainer(ctx, containerID)
	if errors.Is(inspectErr, containers.ErrNotFound) {
		data.state = physicalContainerStateMissing
		data.failureMessage = ""
		if container.Spec.Stop {
			data.state = physicalContainerStateStopped
		}
		return additionalReconciliationNeeded
	}
	if inspectErr != nil {
		if ctx.Err() != nil {
			return noChange
		}
		// Like V1 container monitoring, a transient failure keeps the observed outcome; runtime events and the
		// Running monitoring requeue retry the inspection.
		log.Info("Failed to inspect runtime container, retrying later", "ContainerID", containerID, "Error", inspectErr.Error())
		return noChange
	}

	reconciler.applyInspectedPhysicalContainerStatus(data, inspectedContainer, log)
	if data.state != physicalContainerStateRunning && data.state != physicalContainerStatePaused {
		return additionalReconciliationNeeded
	}
	if container.Spec.Stop {
		data.state = physicalContainerStateStopping
		return additionalReconciliationNeeded
	}
	connectionChange, connectionErr := reconciler.ensurePhysicalContainerNetworkConnections(ctx, container, false, log)
	if connectionErr != nil {
		log.Error(connectionErr, "Failed to ensure PhysicalContainerNetworkConnections")
		connectionChange |= additionalReconciliationNeeded
	}
	return connectionChange
}

func handlePhysicalContainerStopping(
	ctx context.Context,
	r *PhysicalContainerReconciler,
	container *apiv2.PhysicalContainer,
	_ physicalContainerState,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {
	connectionChange, connectionErr := r.ensurePhysicalContainerNetworkConnections(ctx, container, true, log)
	if connectionErr != nil {
		log.Error(connectionErr, "Failed to remove PhysicalContainerNetworkConnections while stopping")
		connectionChange |= additionalReconciliationNeeded
	}
	data.stopStarted = true
	containerID := data.containerID
	inspectedContainer, inspectErr := r.inspectPhysicalContainer(ctx, containerID)
	if errors.Is(inspectErr, containers.ErrNotFound) {
		data.state, data.failureMessage, data.portMappingFailureMessage = physicalContainerStateStopped, "", ""
		return connectionChange | additionalReconciliationNeeded
	}
	if inspectErr != nil {
		log.Error(inspectErr, "Failed to inspect stopping runtime container", "ContainerID", containerID)
		data.state, data.failureMessage = physicalContainerStateStopRetry, inspectErr.Error()
		return connectionChange | additionalReconciliationNeeded
	}
	stoppedContainer, stopErr := r.stopPhysicalContainerIfNecessary(ctx, containerID, inspectedContainer)
	if errors.Is(stopErr, containers.ErrNotFound) {
		data.state = physicalContainerStateStopped
		data.failureMessage, data.portMappingFailureMessage = "", ""
		return connectionChange | additionalReconciliationNeeded
	}
	if stopErr != nil {
		log.Error(stopErr, "Failed to stop runtime container", "ContainerID", containerID)
		data.state = physicalContainerStateStopRetry
		data.failureMessage = fmt.Sprintf("Failed to stop runtime container: %v", stopErr)
		data.recordInspectedDetails(inspectedContainer)
		return connectionChange | additionalReconciliationNeeded
	}

	r.applyInspectedPhysicalContainerStatus(data, stoppedContainer, log)
	switch data.state {
	case physicalContainerStateNotStarted:
		data.state = physicalContainerStateStopped
	case physicalContainerStateExited:
		// A container that exits once stopping began is attributed to the stop, even if it was already exiting on its own.
		data.state = physicalContainerStateRuntimeStopped
	}
	return connectionChange | additionalReconciliationNeeded
}

func handlePhysicalContainerStarting(
	ctx context.Context, reconciler *PhysicalContainerReconciler, container *apiv2.PhysicalContainer,
	_ physicalContainerState, data *physicalContainerData, log logr.Logger,
) objectChange {
	if data.containerID == "" {
		data.state = physicalContainerStateResolve
		return additionalReconciliationNeeded
	}
	reconciler.ensurePhysicalContainerWatch(container, log)
	inspected, inspectErr := reconciler.inspectPhysicalContainer(ctx, data.containerID)
	if errors.Is(inspectErr, containers.ErrNotFound) {
		data.state, data.failureMessage, data.portMappingFailureMessage = physicalContainerStateMissing, "", ""
		if container.Spec.Stop {
			data.state = physicalContainerStateStopped
		}
		return additionalReconciliationNeeded
	}
	if inspectErr != nil {
		log.Error(inspectErr, "Failed to inspect starting runtime container", "ContainerID", data.containerID)
		data.state, data.failureMessage = physicalContainerStateInspectFailed, inspectErr.Error()
		return additionalReconciliationNeeded
	}
	reconciler.applyInspectedPhysicalContainerStatus(data, inspected, log)
	switch data.state {
	case physicalContainerStateExited, physicalContainerStateDead:
		return additionalReconciliationNeeded
	}
	if container.Spec.Stop {
		data.state = physicalContainerStateStopping
	}
	return additionalReconciliationNeeded
}

func handlePhysicalContainerUnknown(
	ctx context.Context, reconciler *PhysicalContainerReconciler, container *apiv2.PhysicalContainer,
	_ physicalContainerState, data *physicalContainerData, log logr.Logger,
) objectChange {
	if data.containerID == "" {
		data.state = physicalContainerStateResolve
		return additionalReconciliationNeeded
	}
	reconciler.ensurePhysicalContainerWatch(container, log)
	inspected, inspectErr := reconciler.inspectPhysicalContainer(ctx, data.containerID)
	if errors.Is(inspectErr, containers.ErrNotFound) {
		data.state, data.failureMessage, data.portMappingFailureMessage = physicalContainerStateMissing, "", ""
		if container.Spec.Stop {
			data.state = physicalContainerStateStopped
		}
		return additionalReconciliationNeeded
	}
	if inspectErr != nil {
		log.Error(inspectErr, "Failed to inspect runtime container", "ContainerID", data.containerID)
		data.state = physicalContainerStateInspectFailed
		data.failureMessage = fmt.Sprintf("Failed to inspect runtime container: %v", inspectErr)
		return noChange
	}
	reconciler.applyInspectedPhysicalContainerStatus(data, inspected, log)
	return additionalReconciliationNeeded
}

func handlePhysicalContainerRemoving(
	ctx context.Context, reconciler *PhysicalContainerReconciler, container *apiv2.PhysicalContainer,
	_ physicalContainerState, data *physicalContainerData, log logr.Logger,
) objectChange {
	inspected, inspectErr := reconciler.inspectPhysicalContainer(ctx, data.containerID)
	if errors.Is(inspectErr, containers.ErrNotFound) {
		data.state, data.failureMessage, data.portMappingFailureMessage = physicalContainerStateMissing, "", ""
		if container.Spec.Stop {
			data.state = physicalContainerStateStopped
		}
		return additionalReconciliationNeeded
	}
	if inspectErr != nil {
		log.Error(inspectErr, "Failed to inspect removing runtime container", "ContainerID", data.containerID)
		data.state, data.failureMessage = physicalContainerStateRemoveRetry, inspectErr.Error()
		return noChange
	}
	reconciler.applyInspectedPhysicalContainerStatus(data, inspected, log)
	return additionalReconciliationNeeded
}

func handlePhysicalContainerMissing(
	ctx context.Context, reconciler *PhysicalContainerReconciler, container *apiv2.PhysicalContainer,
	_ physicalContainerState, _ *physicalContainerData, log logr.Logger,
) objectChange {
	change, connectionErr := reconciler.ensurePhysicalContainerNetworkConnections(ctx, container, true, log)
	if connectionErr != nil {
		log.Error(connectionErr, "Failed to remove PhysicalContainerNetworkConnections for missing runtime container")
		change |= additionalReconciliationNeeded
	}
	return change
}

func handlePhysicalContainerCreating(
	_ context.Context,
	_ *PhysicalContainerReconciler,
	_ *apiv2.PhysicalContainer,
	_ physicalContainerState,
	_ *physicalContainerData,
	log logr.Logger,
) objectChange {
	log.V(1).Info("Physical container creation is still in progress")
	return noChange
}

func handlePhysicalContainerCreated(
	ctx context.Context,
	reconciler *PhysicalContainerReconciler,
	container *apiv2.PhysicalContainer,
	_ physicalContainerState,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {
	reconciler.ensurePhysicalContainerWatch(container, log)
	if container.Spec.Stop {
		data.state = physicalContainerStateStopping
		return additionalReconciliationNeeded
	}
	if len(container.Spec.Container.CreateFiles) > 0 || len(container.Spec.Container.CopyFiles) > 0 {
		return reconciler.schedulePhysicalContainerCreateFiles(container, data, log)
	}
	if !container.Spec.ShouldStart() {
		data.state = physicalContainerStateAwaitingStart
		return additionalReconciliationNeeded
	}
	return reconciler.schedulePhysicalContainerStart(container, data, log)
}

func handlePhysicalContainerOperationInProgress(
	_ context.Context,
	_ *PhysicalContainerReconciler,
	_ *apiv2.PhysicalContainer,
	_ physicalContainerState,
	_ *physicalContainerData,
	_ logr.Logger,
) objectChange {
	return noChange
}

func handlePhysicalContainerFilesCreated(
	ctx context.Context,
	reconciler *PhysicalContainerReconciler,
	container *apiv2.PhysicalContainer,
	_ physicalContainerState,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {
	reconciler.ensurePhysicalContainerWatch(container, log)
	if container.Spec.Stop {
		data.state = physicalContainerStateStopping
		return additionalReconciliationNeeded
	}
	if !container.Spec.ShouldStart() {
		data.state = physicalContainerStateAwaitingStart
		return additionalReconciliationNeeded
	}
	return reconciler.schedulePhysicalContainerStart(container, data, log)
}

// Waits for a prepared container whose start is deferred, adopting a runtime start performed by another component.
func handlePhysicalContainerAwaitingStart(
	ctx context.Context,
	reconciler *PhysicalContainerReconciler,
	container *apiv2.PhysicalContainer,
	_ physicalContainerState,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {
	if data.containerID == "" {
		data.state = physicalContainerStateResolve
		return additionalReconciliationNeeded
	}
	reconciler.ensurePhysicalContainerWatch(container, log)
	if container.Spec.Stop {
		data.state = physicalContainerStateStopping
		return additionalReconciliationNeeded
	}
	if container.Spec.ShouldStart() {
		return reconciler.schedulePhysicalContainerStart(container, data, log)
	}

	inspected, inspectErr := reconciler.inspectPhysicalContainer(ctx, data.containerID)
	if errors.Is(inspectErr, containers.ErrNotFound) {
		data.state, data.failureMessage, data.portMappingFailureMessage = physicalContainerStateMissing, "", ""
		return additionalReconciliationNeeded
	}
	if inspectErr != nil {
		// Remain awaiting start so that a later start request is still honored.
		log.Error(inspectErr, "Failed to inspect runtime container awaiting start", "ContainerID", data.containerID)
		data.failureMessage = fmt.Sprintf("Failed to inspect runtime container: %v", inspectErr)
		return noChange
	}
	reconciler.applyInspectedPhysicalContainerStatus(data, inspected, log)
	if data.state == physicalContainerStateNotStarted {
		data.state = physicalContainerStateAwaitingStart
		return noChange
	}
	return additionalReconciliationNeeded
}

func handlePhysicalContainerOperationFailed(
	ctx context.Context,
	reconciler *PhysicalContainerReconciler,
	container *apiv2.PhysicalContainer,
	_ physicalContainerState,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {
	log.V(1).Info("Physical container operation failed; saving container status", "Message", data.failureMessage)
	connectionChange, connectionErr := reconciler.ensurePhysicalContainerNetworkConnections(ctx, container, true, log)
	if connectionErr != nil {
		log.Error(connectionErr, "Failed to remove PhysicalContainerNetworkConnections after container operation failure")
		return connectionChange | additionalReconciliationNeeded
	}
	// The failure is terminal: spec is immutable, so no further reconciliation can make progress.
	return connectionChange
}

func handlePhysicalContainerCreateFailed(
	ctx context.Context,
	reconciler *PhysicalContainerReconciler,
	_ *apiv2.PhysicalContainer,
	_ physicalContainerState,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {
	if time.Now().Before(data.retryAfter) {
		return additionalReconciliationNeeded
	}

	if !reconciler.removePartiallyCreatedPhysicalContainer(ctx, data, log) {
		return additionalReconciliationNeeded
	}

	log.V(1).Info("Physical container creation failed; saving container status", "Message", data.failureMessage)
	return noChange
}

func handlePhysicalContainerRecoverableCreateFailed(
	ctx context.Context,
	reconciler *PhysicalContainerReconciler,
	container *apiv2.PhysicalContainer,
	_ physicalContainerState,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {
	if time.Now().Before(data.retryAfter) {
		return additionalReconciliationNeeded
	}

	if !reconciler.removePartiallyCreatedPhysicalContainer(ctx, data, log) {
		return additionalReconciliationNeeded
	}

	log.V(1).Info("Retrying physical container creation", "ContainerName", container.Spec.Container.ContainerName)
	data.state = physicalContainerStateDependencies
	return additionalReconciliationNeeded
}

func (r *PhysicalContainerReconciler) removePartiallyCreatedPhysicalContainer(
	ctx context.Context,
	data *physicalContainerData,
	log logr.Logger,
) bool {
	if data.containerID == "" {
		return true
	}

	partialContainerID := data.containerID
	retryCreation := data.state == physicalContainerStateCreateRetry ||
		data.state == physicalContainerStateReplaceRetry || data.state == physicalContainerStateCleanupRetry
	_, removeErr := r.orchestrator.RemoveContainers(ctx, containers.RemoveContainersOptions{
		Containers: []string{partialContainerID},
		Force:      true,
	})
	if removeErr != nil && !errors.Is(removeErr, containers.ErrNotFound) {
		log.Error(removeErr, "Failed to remove partially created runtime container", "ContainerID", partialContainerID)
		data.state = physicalContainerStateCleanupFailed
		if retryCreation {
			data.state = physicalContainerStateCleanupRetry
		}
		data.cleanupMessage = fmt.Sprintf("Failed to remove partially created runtime container: %v", removeErr)
		data.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
		return false
	}

	data.state = physicalContainerStateCreateFailed
	if retryCreation {
		data.state = physicalContainerStateCreateRetry
	}
	data.containerID, data.containerName = "", ""
	data.cleanupMessage = ""
	data.retryAfter = time.Time{}

	log.V(1).Info("Removed partially created runtime container", "ContainerID", partialContainerID)
	return true
}

func handleUnknownPhysicalContainerDataReason(
	_ context.Context,
	_ *PhysicalContainerReconciler,
	_ *apiv2.PhysicalContainer,
	state physicalContainerState,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {

	data.state = physicalContainerStateInvalid
	data.workInProgress = false
	data.failureMessage = fmt.Sprintf("Physical container reached invalid reconciliation state %v.", state)
	data.cleanupMessage = ""
	log.Error(fmt.Errorf("invalid physical container state %v", state), "Physical container reached invalid reconciliation state")
	return noChange
}

func handlePhysicalContainerTerminal(
	ctx context.Context,
	reconciler *PhysicalContainerReconciler,
	container *apiv2.PhysicalContainer,
	_ physicalContainerState,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {
	change, connectionErr := reconciler.ensurePhysicalContainerNetworkConnections(ctx, container, true, log)
	if connectionErr != nil {
		log.Error(connectionErr, "Failed to remove PhysicalContainerNetworkConnections for terminal container")
		change |= additionalReconciliationNeeded
	}
	if data.containerID != "" {
		inspected, inspectErr := reconciler.inspectPhysicalContainer(ctx, data.containerID)
		if inspectErr != nil {
			if !errors.Is(inspectErr, containers.ErrNotFound) {
				log.Error(inspectErr, "Failed to refresh terminal runtime container", "ContainerID", data.containerID)
			}
			return change
		}
		data.recordInspectedDetails(inspected)
	}
	return change
}

func (r *PhysicalContainerReconciler) resolvePhysicalContainerImage(
	ctx context.Context,
	container *apiv2.PhysicalContainer,
	log logr.Logger,
) (bool, string, string, error) {
	image := apiv2.PhysicalContainerImage{}
	imageRef := container.Spec.Container.ImageRef
	imageName := commonapi.AsNamespacedName(imageRef, container.Namespace)
	getErr := r.Client.Get(ctx, imageName, &image)
	if apierrors.IsNotFound(getErr) {
		return false, "", fmt.Sprintf("PhysicalContainerImage %q does not exist.", imageRef), nil
	}
	if getErr != nil {
		log.Error(getErr, "Failed to get PhysicalContainerImage", "ImageRef", imageRef)
		return false, "", "", fmt.Errorf("get PhysicalContainerImage %q: %w", imageRef, getErr)
	}
	if image.Status.Phase == apiv2.PhysicalContainerImagePhaseFailed {
		message := fmt.Sprintf("PhysicalContainerImage %q failed.", imageRef)
		if ready := apimeta.FindStatusCondition(image.Status.Conditions, string(apiv2.ConditionReady)); ready != nil {
			message = fmt.Sprintf("PhysicalContainerImage %q failed: %s: %s", imageRef, ready.Reason, ready.Message)
		}
		return false, "", "", fmt.Errorf("%w: %s", errPhysicalContainerDependencyFailed, message)
	}
	if image.DeletionTimestamp != nil && !image.DeletionTimestamp.IsZero() &&
		!hasFinalizer(&image, LogicalPhysicalHoldFinalizer) {
		return false, "", fmt.Sprintf("PhysicalContainerImage %q is terminating.", imageRef), nil
	}
	if image.Status.Phase != apiv2.PhysicalContainerImagePhaseReady || image.Status.ImageID == "" {
		return false, "", fmt.Sprintf("PhysicalContainerImage %q is not ready.", imageRef), nil
	}

	return true, image.Status.ImageID, "", nil
}

func (r *PhysicalContainerReconciler) resolvePhysicalContainerVolumes(
	ctx context.Context,
	container *apiv2.PhysicalContainer,
	log logr.Logger,
) (bool, []containers.CreateContainerVolumeMount, string, error) {
	containerConfig := container.Spec.Container
	volumeMounts := make([]containers.CreateContainerVolumeMount, 0, len(containerConfig.VolumeMounts))
	var pendingMessage string
	var dependencyErr error
	for i := range containerConfig.VolumeMounts {
		mount := &containerConfig.VolumeMounts[i]
		source := mount.Source
		if mount.Type == apiv2.NamedVolumeMount {
			volume := apiv2.PhysicalContainerVolume{}
			volumeName := commonapi.AsNamespacedName(mount.VolumeRef, container.Namespace)
			getErr := r.Client.Get(ctx, volumeName, &volume)
			if apierrors.IsNotFound(getErr) {
				if pendingMessage == "" {
					pendingMessage = fmt.Sprintf("PhysicalContainerVolume %q does not exist.", mount.VolumeRef)
				}
				continue
			}
			if getErr != nil {
				log.Error(getErr, "Failed to get PhysicalContainerVolume", "VolumeRef", mount.VolumeRef)
				dependencyErr = errors.Join(dependencyErr, fmt.Errorf("get PhysicalContainerVolume %q: %w", mount.VolumeRef, getErr))
				continue
			}
			if volume.Status.Phase == apiv2.PhysicalContainerVolumePhaseFailed {
				message := fmt.Sprintf("PhysicalContainerVolume %q failed.", mount.VolumeRef)
				if ready := apimeta.FindStatusCondition(volume.Status.Conditions, string(apiv2.ConditionReady)); ready != nil {
					message = fmt.Sprintf("PhysicalContainerVolume %q failed: %s: %s", mount.VolumeRef, ready.Reason, ready.Message)
				}
				dependencyErr = errors.Join(dependencyErr, fmt.Errorf("%w: %s", errPhysicalContainerDependencyFailed, message))
				continue
			}
			if volume.DeletionTimestamp != nil && !volume.DeletionTimestamp.IsZero() {
				if pendingMessage == "" {
					pendingMessage = fmt.Sprintf("PhysicalContainerVolume %q is terminating.", mount.VolumeRef)
				}
				continue
			}
			if volume.Status.Phase != apiv2.PhysicalContainerVolumePhaseReady || volume.Status.VolumeID == "" {
				if pendingMessage == "" {
					pendingMessage = fmt.Sprintf("PhysicalContainerVolume %q is not ready.", mount.VolumeRef)
				}
				continue
			}
			source = volume.Status.VolumeID
		}

		volumeMounts = append(volumeMounts, containers.CreateContainerVolumeMount{
			Type:     containers.VolumeMountType(mount.Type),
			Source:   source,
			Target:   mount.Target,
			ReadOnly: mount.ReadOnly,
		})
	}

	if dependencyErr != nil {
		return false, nil, "", dependencyErr
	}
	if pendingMessage != "" {
		return false, nil, pendingMessage, nil
	}
	return true, volumeMounts, "", nil
}

func (r *PhysicalContainerReconciler) resolvePhysicalContainerNetworks(
	ctx context.Context,
	container *apiv2.PhysicalContainer,
	log logr.Logger,
) (bool, []containers.CreateContainerNetworkOptions, string, error) {
	containerConfig := container.Spec.Container
	networks := make([]containers.CreateContainerNetworkOptions, 0, len(containerConfig.Networks))
	var pendingMessage string
	var dependencyErr error
	for i := range containerConfig.Networks {
		networkConfig := &containerConfig.Networks[i]
		network := apiv2.PhysicalContainerNetwork{}
		networkName := commonapi.AsNamespacedName(networkConfig.NetworkRef, container.Namespace)
		getErr := r.Client.Get(ctx, networkName, &network)
		if apierrors.IsNotFound(getErr) {
			if pendingMessage == "" {
				pendingMessage = fmt.Sprintf("PhysicalContainerNetwork %q does not exist.", networkConfig.NetworkRef)
			}
			continue
		}
		if getErr != nil {
			log.Error(getErr, "Failed to get PhysicalContainerNetwork", "NetworkRef", networkConfig.NetworkRef)
			dependencyErr = errors.Join(dependencyErr, fmt.Errorf("get PhysicalContainerNetwork %q: %w", networkConfig.NetworkRef, getErr))
			continue
		}
		if network.Status.Phase == apiv2.PhysicalContainerNetworkPhaseFailed {
			message := fmt.Sprintf("PhysicalContainerNetwork %q failed.", networkConfig.NetworkRef)
			if ready := apimeta.FindStatusCondition(network.Status.Conditions, string(apiv2.ConditionReady)); ready != nil {
				message = fmt.Sprintf("PhysicalContainerNetwork %q failed: %s: %s", networkConfig.NetworkRef, ready.Reason, ready.Message)
			}
			dependencyErr = errors.Join(dependencyErr, fmt.Errorf("%w: %s", errPhysicalContainerDependencyFailed, message))
			continue
		}
		if network.DeletionTimestamp != nil && !network.DeletionTimestamp.IsZero() {
			if pendingMessage == "" {
				pendingMessage = fmt.Sprintf("PhysicalContainerNetwork %q is terminating.", networkConfig.NetworkRef)
			}
			continue
		}
		if network.Status.Phase != apiv2.PhysicalContainerNetworkPhaseReady || network.Status.NetworkID == "" {
			if pendingMessage == "" {
				pendingMessage = fmt.Sprintf("PhysicalContainerNetwork %q is not ready.", networkConfig.NetworkRef)
			}
			continue
		}

		networks = append(networks, containers.CreateContainerNetworkOptions{
			Name:    network.Status.NetworkID,
			Aliases: append([]string{}, networkConfig.Aliases...),
		})
	}

	if dependencyErr != nil {
		return false, nil, "", dependencyErr
	}
	if pendingMessage != "" {
		return false, nil, pendingMessage, nil
	}
	return true, networks, "", nil
}

func (r *PhysicalContainerReconciler) schedulePhysicalContainerCreate(
	container *apiv2.PhysicalContainer,
	currentData *physicalContainerData,
	volumeMounts []containers.CreateContainerVolumeMount,
	networks []containers.CreateContainerNetworkOptions,
	log logr.Logger,
) objectChange {
	stateKey := physicalContainerDataKey(container)
	data := currentData.Clone()
	data.state = physicalContainerStateCreate
	data.workInProgress = true
	data.containerID, data.containerName = "", ""
	data.failureMessage = ""
	data.cleanupMessage = ""
	data.retryAfter = time.Time{}
	if !r.containerData.Update(container.NamespacedName(), stateKey, data) {
		return additionalReconciliationNeeded
	}
	currentData.UpdateFrom(data)
	containerSnapshot := container.DeepCopy()
	dataSnapshot := data.Clone()
	containerConfig := containerSnapshot.Spec.Container
	createOptions := containers.CreateContainerOptions{
		Name:         containerConfig.ContainerName,
		Image:        dataSnapshot.image,
		Entrypoint:   containerConfig.Entrypoint,
		Command:      containerConfig.Command,
		RunArgs:      containerConfig.RunArgs,
		VolumeMounts: volumeMounts,
		Ports:        physicalPortsToCreateContainerPorts(containerConfig.Ports),
		Networks:     networks,
		Env:          containerConfig.Env,
		Labels:       physicalContainerCreationLabels(containerSnapshot, log),
		OpenStdin:    containerConfig.OpenStdin,
	}
	enqueueErr := r.operationQueue.Enqueue(func(operationCtx context.Context) {
		r.createPhysicalContainer(operationCtx, containerSnapshot, stateKey, dataSnapshot, createOptions, log)
	})
	if enqueueErr != nil {
		log.Error(enqueueErr, "Failed to queue PhysicalContainer create")
		data.state = physicalContainerStateCreateFailed
		data.workInProgress = false
		data.failureMessage = fmt.Sprintf("Failed to queue physical container create: %v", enqueueErr)
		currentData.UpdateFrom(data)
		return noChange
	}

	log.V(1).Info("Queued PhysicalContainer create")
	return noChange
}

func (r *PhysicalContainerReconciler) createPhysicalContainer(
	ctx context.Context,
	container *apiv2.PhysicalContainer,
	stateKey physicalContainerDataStateKey,
	data *physicalContainerData,
	createOptions containers.CreateContainerOptions,
	log logr.Logger,
) {
	containerConfig := container.Spec.Container
	if containerConfig.ReplaceExisting {
		replaceErr := r.removePhysicalContainerForReplacement(ctx, containerConfig.ContainerName, log)
		if replaceErr != nil {
			log.Error(replaceErr, "Failed to replace existing physical container")
			data.state = physicalContainerStateReplaceRetry
			data.failureMessage = fmt.Sprintf("Failed to replace existing physical container: %v", replaceErr)
			data.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
			r.queuePhysicalContainerDataResult(container, stateKey, data)
			return
		}
		if resourceKey := physicalContainerPortResourceKey(container); resourceKey != "" {
			releaseReplacedPortReservations(ctx, resourceKey, log)
		}
	}

	containerID, createErr := r.orchestrator.CreateContainer(ctx, createOptions)
	if createErr != nil {
		log.Error(createErr, "Failed to create physical container")
		data.containerID = containerID
		data.failureMessage = fmt.Sprintf("Failed to create physical container: %v", createErr)
		if (errors.Is(createErr, containers.ErrAlreadyExists) && !containerConfig.ReplaceExisting) ||
			errors.Is(createErr, containers.ErrCouldNotAllocate) {

			data.state = physicalContainerStateCreateFailed
			data.retryAfter = time.Time{}
		} else {

			data.state = physicalContainerStateCreateRetry
			data.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
		}
	} else if containerID == "" {
		missingContainerIDErr := errors.New("physical container create succeeded without returning a runtime container ID")
		log.Error(missingContainerIDErr, "Physical container create succeeded without returning a runtime container ID")

		data.state = physicalContainerStateCreateFailed
		data.failureMessage = "Physical container create succeeded without returning a runtime container ID."
		data.retryAfter = time.Time{}
	} else {
		data.containerID = containerID

		data.state = physicalContainerStateCreated
		data.failureMessage = ""
		data.retryAfter = time.Time{}
		r.runPhysicalContainerCleanupMonitor(container, containerID, log)
		if !container.Spec.ShouldStart() {
			// Another component may start the container, so the retained lifecycle monitor must cover it from creation.
			data.retainedMonitorStarted = r.runRetainedPhysicalContainerLifecycleMonitor(container, containerID, log)
		}
	}

	r.queuePhysicalContainerDataResult(container, stateKey, data)
}

// Starts a monitor that removes a non-retained runtime container if DCP exits.
// Failures are logged but not surfaced, because the monitor is a best-effort reliability enhancement;
// the container harvester reclaims orphaned containers in a later session.
func (r *PhysicalContainerReconciler) runPhysicalContainerCleanupMonitor(container *apiv2.PhysicalContainer, containerID string, log logr.Logger) {
	containerConfig := container.Spec.Container
	if containerConfig == nil || containerConfig.RetainRuntimeContainer || containerID == "" {
		return
	}

	if r.processExecutor == nil {
		log.Error(errors.New("process executor is not configured"), "Could not start PhysicalContainer cleanup monitor")
		return
	}
	dcpproc.RunContainerWatcher(r.processExecutor, containerID, log)
}

// Starts a stop-only monitor for a retained runtime container and reports whether the monitor was launched.
// Failures are logged but not surfaced, because the monitor is a best-effort reliability enhancement.
func (r *PhysicalContainerReconciler) runRetainedPhysicalContainerLifecycleMonitor(
	container *apiv2.PhysicalContainer,
	containerID string,
	log logr.Logger,
) bool {
	containerConfig := container.Spec.Container
	if containerConfig == nil || !containerConfig.RetainRuntimeContainer || containerID == "" {
		return false
	}
	monitor, found, monitorErr := dcpproc.MonitorTargetFromFields(containerConfig.MonitorPID, containerConfig.MonitorTimestamp)
	if monitorErr != nil {
		log.Error(monitorErr, "Could not start retained PhysicalContainer lifecycle monitor")
		return false
	}
	if !found {
		return false
	}
	if r.processExecutor == nil {
		log.Error(errors.New("process executor is not configured"), "Could not start retained PhysicalContainer lifecycle monitor")
		return false
	}
	dcpproc.RunContainerWatcherForMonitorWithOptions(
		r.processExecutor,
		monitor,
		containerID,
		dcpproc.ContainerWatcherOptions{StopOnly: true},
		log,
	)
	return true
}

func (r *PhysicalContainerReconciler) removePhysicalContainerForReplacement(ctx context.Context, containerName string, log logr.Logger) error {
	inspectedContainer, inspectErr := r.inspectPhysicalContainer(ctx, containerName)
	if errors.Is(inspectErr, containers.ErrNotFound) {
		return nil
	}
	if inspectErr != nil {
		return fmt.Errorf("inspect runtime container %q: %w", containerName, inspectErr)
	}
	if inspectedContainer.Id == "" {
		return fmt.Errorf("inspect runtime container %q returned an empty ID", containerName)
	}

	_, removeErr := r.orchestrator.RemoveContainers(ctx, containers.RemoveContainersOptions{
		Containers: []string{inspectedContainer.Id},
		Force:      true,
	})
	if removeErr != nil && !errors.Is(removeErr, containers.ErrNotFound) {
		return fmt.Errorf("remove runtime container %q: %w", inspectedContainer.Id, removeErr)
	}

	log.V(1).Info("Removed existing runtime container before replacement", "ContainerID", inspectedContainer.Id, "ContainerName", containerName)
	return nil
}

func (r *PhysicalContainerReconciler) schedulePhysicalContainerCreateFiles(
	container *apiv2.PhysicalContainer,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {
	stateKey := physicalContainerDataContainerIDKey(data.containerID)
	scheduledData := data.Clone()
	scheduledData.state = physicalContainerStateCopyFiles
	scheduledData.workInProgress = true
	scheduledData.failureMessage = ""
	if !r.containerData.Update(container.NamespacedName(), stateKey, scheduledData) {
		return additionalReconciliationNeeded
	}
	data.UpdateFrom(scheduledData)

	containerSnapshot := container.DeepCopy()
	dataSnapshot := scheduledData.Clone()
	fileModTime := time.Now()
	enqueueErr := r.operationQueue.Enqueue(func(operationCtx context.Context) {
		r.copyPhysicalContainerCreateFiles(operationCtx, containerSnapshot, stateKey, dataSnapshot, fileModTime, log)
	})
	if enqueueErr != nil {
		data.state = physicalContainerStateFileCopyFailed
		data.workInProgress = false
		data.failureMessage = fmt.Sprintf("Failed to queue physical container file copy: %v", enqueueErr)
		log.Error(enqueueErr, "Failed to queue PhysicalContainer file copy", "ContainerID", data.containerID)
		return noChange
	}

	log.V(1).Info("Queued PhysicalContainer file copy", "ContainerID", data.containerID)
	return noChange
}

func (r *PhysicalContainerReconciler) copyPhysicalContainerCreateFiles(
	ctx context.Context,
	container *apiv2.PhysicalContainer,
	stateKey physicalContainerDataStateKey,
	data *physicalContainerData,
	fileModTime time.Time,
	log logr.Logger,
) {
	defer r.queuePhysicalContainerDataResult(container, stateKey, data)
	for _, createFileRequest := range container.Spec.Container.CreateFiles {
		umask := osutil.DefaultUmaskBitmask
		if createFileRequest.Umask != nil {
			umask = *createFileRequest.Umask
		}

		createFilesOptions := containers.CreateFilesOptions{
			Container:    data.containerID,
			Entries:      v2FileSystemEntriesToContainerFileSystemEntries(createFileRequest.Entries),
			Destination:  createFileRequest.Destination,
			DefaultOwner: createFileRequest.DefaultOwner,
			DefaultGroup: createFileRequest.DefaultGroup,
			Umask:        umask,
			ModTime:      fileModTime,
		}

		createFilesErr := r.orchestrator.CreateFiles(ctx, createFilesOptions)
		if createFilesErr != nil {
			log.Error(createFilesErr, "Failed to copy files to physical container", "ContainerID", data.containerID, "Destination", createFileRequest.Destination)

			data.state = physicalContainerStateFileCopyFailed
			data.failureMessage = fmt.Sprintf("Failed to copy files to physical container: %v", createFilesErr)
			return
		}
		log.V(1).Info("Files copied to the physical container", "ContainerID", data.containerID, "Destination", createFileRequest.Destination)
	}
	for _, copyContext := range container.Spec.Container.CopyFiles {
		destination := copyContext.Destination
		if destination == "" {
			destination = "/"
		}
		var archive io.ReadCloser
		var archiveErr error
		if copyContext.Directory != "" {
			umask := osutil.DefaultUmaskBitmask
			if copyContext.Umask != nil {
				umask = *copyContext.Umask
			}
			archive = usvc_io.OpenDirectoryTar(ctx, copyContext.Directory, strings.TrimPrefix(path.Clean(destination), "/"),
				copyContext.DefaultOwner, copyContext.DefaultGroup, copyContext.ExecutableFiles, umask)
			destination = "/"
		} else if copyContext.Source != "" {
			opened, openErr := usvc_io.OpenSHA256VerifiedFile(ctx, copyContext.Source, copyContext.SHA256)
			archive, archiveErr = opened, openErr
		} else {
			contents, decodeErr := base64.StdEncoding.DecodeString(copyContext.RawContents)
			archiveErr = decodeErr
			if decodeErr == nil {
				archive = io.NopCloser(bytes.NewReader(contents))
			}
		}
		if archiveErr != nil {
			data.state = physicalContainerStateFileCopyFailed
			data.failureMessage = fmt.Sprintf("Failed to open container copy archive: %v", archiveErr)
			log.Error(archiveErr, "Failed to open container copy archive")
			return
		}
		copyArchiveErr := r.orchestrator.CopyFiles(ctx, containers.CopyFilesOptions{
			Container: data.containerID, Destination: destination, Archive: archive,
		})
		if copyArchiveErr != nil {
			data.state = physicalContainerStateFileCopyFailed
			data.failureMessage = fmt.Sprintf("Failed to copy container archive: %v", copyArchiveErr)
			log.Error(copyArchiveErr, "Failed to copy container archive")
			return
		}
	}

	data.state = physicalContainerStateFilesCopied
	data.failureMessage = ""
}

func (r *PhysicalContainerReconciler) schedulePhysicalContainerStart(
	container *apiv2.PhysicalContainer,
	data *physicalContainerData,
	log logr.Logger,
) objectChange {
	stateKey := physicalContainerDataContainerIDKey(data.containerID)
	scheduledData := data.Clone()
	scheduledData.state = physicalContainerStateStart
	scheduledData.workInProgress = true
	scheduledData.failureMessage = ""
	if !r.containerData.Update(container.NamespacedName(), stateKey, scheduledData) {
		return additionalReconciliationNeeded
	}
	data.UpdateFrom(scheduledData)

	containerSnapshot := container.DeepCopy()
	dataSnapshot := scheduledData.Clone()
	enqueueErr := r.operationQueue.Enqueue(func(operationCtx context.Context) {
		r.startPhysicalContainer(operationCtx, containerSnapshot, stateKey, dataSnapshot, log)
	})
	if enqueueErr != nil {
		data.state = physicalContainerStateStartFailed
		data.workInProgress = false
		data.failureMessage = fmt.Sprintf("Failed to queue physical container start: %v", enqueueErr)
		log.Error(enqueueErr, "Failed to queue PhysicalContainer start", "ContainerID", data.containerID)
		return noChange
	}

	log.V(1).Info("Queued PhysicalContainer start", "ContainerID", data.containerID)
	return noChange
}

func (r *PhysicalContainerReconciler) startPhysicalContainer(
	ctx context.Context,
	container *apiv2.PhysicalContainer,
	stateKey physicalContainerDataStateKey,
	data *physicalContainerData,
	log logr.Logger,
) {
	_, startErr := r.orchestrator.StartContainers(ctx, containers.StartContainersOptions{
		Containers: []string{data.containerID},
	})
	if startErr != nil {
		log.Error(startErr, "Failed to start physical container", "ContainerID", data.containerID)

		data.state = physicalContainerStateStartFailed
		data.failureMessage = fmt.Sprintf("Failed to start physical container: %v", startErr)
	} else {

		data.state = physicalContainerStateStarted
		data.failureMessage = ""
		if !data.retainedMonitorStarted {
			data.retainedMonitorStarted = r.runRetainedPhysicalContainerLifecycleMonitor(container, data.containerID, log)
		}
	}

	r.queuePhysicalContainerDataResult(container, stateKey, data)
}

func (r *PhysicalContainerReconciler) queuePhysicalContainerDataResult(
	container *apiv2.PhysicalContainer,
	stateKey physicalContainerDataStateKey,
	result *physicalContainerData,
) {
	result.workInProgress = false

	queued := r.containerData.QueueDeferredOpForStateKey(container.NamespacedName(), stateKey, func(name types.NamespacedName, currentStateKey physicalContainerDataStateKey, _ *apiv2.PhysicalContainer) {
		newStateKey := currentStateKey
		if result.state == physicalContainerStateCreated &&
			result.containerID != "" {
			newStateKey = physicalContainerDataContainerIDKey(result.containerID)
		}
		if newStateKey != currentStateKey {
			owner, updated := r.containerData.UpdateChangingStateKeyIfUnclaimed(name, currentStateKey, newStateKey, result)
			if !updated && owner != (types.NamespacedName{}) && owner != name {
				conflictedResult := result.Clone()
				conflictedResult.state = physicalContainerStateResolveRetry
				conflictedResult.failureMessage = fmt.Sprintf("Runtime container is already tracked by PhysicalContainer %q.", owner.String())
				conflictedResult.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
				_ = r.containerData.Update(name, currentStateKey, conflictedResult)
			}
		} else {
			_ = r.containerData.Update(name, currentStateKey, result)
		}
	})
	if queued {
		r.ScheduleReconciliation(container.NamespacedName())
	}
}

func (r *PhysicalContainerReconciler) inspectPhysicalContainer(ctx context.Context, containerID string) (*containers.InspectedContainer, error) {
	inspectedContainers, inspectErr := r.orchestrator.InspectContainers(ctx, containers.InspectContainersOptions{
		Containers: []string{containerID},
	})
	if inspectErr != nil {
		return nil, inspectErr
	}
	if len(inspectedContainers) == 0 {
		return nil, containers.ErrNotFound
	}

	return &inspectedContainers[0], nil
}

func (r *PhysicalContainerReconciler) stopPhysicalContainerIfNecessary(
	ctx context.Context,
	containerID string,
	inspectedContainer *containers.InspectedContainer,
) (*containers.InspectedContainer, error) {
	if !physicalContainerNeedsStopping(inspectedContainer) {
		return inspectedContainer, nil
	}

	_, stopErr := r.orchestrator.StopContainers(ctx, containers.StopContainersOptions{
		Containers:    []string{containerID},
		SecondsToKill: stopContainerTimeoutSeconds,
	})
	if stopErr != nil {
		return inspectedContainer, stopErr
	}

	return r.inspectPhysicalContainer(ctx, containerID)
}

func physicalContainerNeedsStopping(inspectedContainer *containers.InspectedContainer) bool {
	return inspectedContainer.Status == containers.ContainerStatusRunning ||
		inspectedContainer.Status == containers.ContainerStatusPaused ||
		inspectedContainer.Status == containers.ContainerStatusRestarting
}

func physicalContainerNetworkConnectionName(container *apiv2.PhysicalContainer, networkIndex int) string {
	return fmt.Sprintf("pcnc-%s-%d", container.UID, networkIndex)
}

func (r *PhysicalContainerReconciler) ensurePhysicalContainerNetworkConnections(
	ctx context.Context,
	container *apiv2.PhysicalContainer,
	removeAll bool,
	log logr.Logger,
) (objectChange, error) {
	if container.UID == "" {
		return noChange, errors.New("physical container UID is missing")
	}

	connections := apiv2.PhysicalContainerNetworkConnectionList{}
	listErr := r.List(
		ctx,
		&connections,
		ctrl_client.InNamespace(container.Namespace),
		ctrl_client.MatchingFields{ownerKey: container.Name},
	)
	if listErr != nil {
		return noChange, fmt.Errorf("list child PhysicalContainerNetworkConnections: %w", listErr)
	}

	desiredConnections := make(map[string]apiv2.PhysicalContainerNetworkConnectionSpec)
	if !removeAll && container.Spec.Container != nil {
		desiredConnections = make(map[string]apiv2.PhysicalContainerNetworkConnectionSpec, len(container.Spec.Container.Networks))
		for i := range container.Spec.Container.Networks {
			network := &container.Spec.Container.Networks[i]
			networkName := commonapi.AsNamespacedName(network.NetworkRef, container.Namespace)
			desiredConnections[physicalContainerNetworkConnectionName(container, i)] = apiv2.PhysicalContainerNetworkConnectionSpec{
				ContainerRef: container.Name,
				NetworkRef:   networkName.Name,
				Aliases:      append([]string{}, network.Aliases...),
			}
		}
	}

	change := noChange
	var resultErr error
	existingNames := make(map[string]struct{}, len(connections.Items))
	for i := range connections.Items {
		connection := &connections.Items[i]
		desired, expected := desiredConnections[connection.Name]
		if !metav1.IsControlledBy(connection, container) {
			if expected {
				resultErr = errors.Join(resultErr, fmt.Errorf("physical container network connection %q has a different owner", connection.NamespacedName()))
			}
			continue
		}
		if expected {
			existingNames[connection.Name] = struct{}{}
			if !connection.Spec.Equal(desired) || !connection.DeletionTimestamp.IsZero() {
				resultErr = errors.Join(resultErr, fmt.Errorf("physical container network connection %q has a different spec or is terminating", connection.NamespacedName()))
			}
			continue
		}

		deleteErr := r.Delete(ctx, connection, ctrl_client.PropagationPolicy(metav1.DeletePropagationBackground))
		if ctrl_client.IgnoreNotFound(deleteErr) != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("delete PhysicalContainerNetworkConnection %q: %w", connection.NamespacedName(), deleteErr))
			continue
		}
		log.Info("Removed a PhysicalContainerNetworkConnection", "PhysicalContainerNetworkConnection", connection.NamespacedName())
		change |= additionalReconciliationNeeded
	}

	for connectionName, connectionSpec := range desiredConnections {
		if _, exists := existingNames[connectionName]; exists {
			continue
		}

		connection := apiv2.PhysicalContainerNetworkConnection{
			ObjectMeta: metav1.ObjectMeta{
				Name:      connectionName,
				Namespace: container.Namespace,
			},
			Spec: connectionSpec,
		}
		ownerErr := ctrl.SetControllerReference(container, &connection, r.Scheme())
		if ownerErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("set PhysicalContainerNetworkConnection %q owner: %w", connection.NamespacedName(), ownerErr))
			continue
		}

		createErr := r.Create(ctx, &connection)
		if apierrors.IsAlreadyExists(createErr) {
			existingConnection := apiv2.PhysicalContainerNetworkConnection{}
			getErr := r.NoCacheClient.Get(ctx, connection.NamespacedName(), &existingConnection)
			if getErr != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("get existing PhysicalContainerNetworkConnection %q: %w", connection.NamespacedName(), getErr))
				continue
			}
			if !metav1.IsControlledBy(&existingConnection, container) ||
				!existingConnection.Spec.Equal(connection.Spec) || !existingConnection.DeletionTimestamp.IsZero() {
				resultErr = errors.Join(resultErr, fmt.Errorf("physical container network connection %q already exists with a different owner or spec", connection.NamespacedName()))
			}
			continue
		}
		if createErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("create PhysicalContainerNetworkConnection %q: %w", connection.NamespacedName(), createErr))
			continue
		}
		log.Info("Added a PhysicalContainerNetworkConnection", "PhysicalContainerNetworkConnection", connection.NamespacedName())
		change |= additionalReconciliationNeeded
	}

	return change, resultErr
}

func (r *PhysicalContainerReconciler) handleDeletionRequest(
	ctx context.Context,
	container *apiv2.PhysicalContainer,
	data *physicalContainerData,
	log logr.Logger,
) (change objectChange, delay AdditionalReconciliationDelay) {
	delay = StandardDelay
	if data == nil {
		defer logger.ReleaseResourceLog(container.GetResourceId())
		return deleteFinalizer(container, physicalContainerFinalizer, log), delay
	}
	defer func() {
		if data != nil {
			stateKey, _ := r.containerData.BorrowByNamespacedName(container.NamespacedName())
			_ = r.containerData.Update(container.NamespacedName(), stateKey, data)
			dataChange, projectionDelay, valid := data.applyTo(container)
			change |= dataChange
			delay = projectionDelay
			if !valid {
				log.Error(fmt.Errorf("invalid physical container state %v", data.state),
					"PhysicalContainer reached invalid reconciliation state")
			}
		}
	}()
	connectionChange, connectionErr := r.ensurePhysicalContainerNetworkConnections(ctx, container, true, log)
	if connectionErr != nil {
		log.Error(connectionErr, "Failed to remove PhysicalContainerNetworkConnections")
		return connectionChange | additionalReconciliationNeeded, delay
	}

	if container.Spec.Container != nil &&
		(data.state == physicalContainerStateCreateFailed || data.state == physicalContainerStateCreateRetry ||
			data.state == physicalContainerStateReplaceRetry || data.state == physicalContainerStateCleanupFailed ||
			data.state == physicalContainerStateCleanupRetry) {
		if !r.removePartiallyCreatedPhysicalContainer(ctx, data, log) {
			return connectionChange | additionalReconciliationNeeded, delay
		}
	}

	containerID := data.containerID
	if containerID == "" {
		containerID = container.Spec.ContainerID
	}

	if container.Spec.Container != nil && !container.Spec.Container.RetainRuntimeContainer && containerID != "" &&
		!data.runtimeContainerRemoved && data.state != physicalContainerStateMissing && data.removalOutcome == 0 {
		if outcomeErr := r.selectPhysicalContainerRemovalOutcome(ctx, data, containerID, log); outcomeErr != nil {
			log.Error(outcomeErr, "Failed to inspect runtime container before removal", "ContainerID", containerID)
			data.state = physicalContainerStateRemoveRetry
			data.containerID = containerID
			data.failureMessage = fmt.Sprintf("Failed to inspect runtime container before removal: %v", outcomeErr)
			return connectionChange | additionalReconciliationNeeded, delay
		}
	}

	if container.Spec.Container != nil && !container.Spec.Container.RetainRuntimeContainer && containerID != "" &&
		!data.runtimeContainerRemoved && data.state != physicalContainerStateMissing {
		_, removeErr := r.orchestrator.RemoveContainers(ctx, containers.RemoveContainersOptions{
			Containers: []string{containerID},
			Force:      true,
		})
		if removeErr != nil && !errors.Is(removeErr, containers.ErrNotFound) {
			log.Error(removeErr, "Failed to remove runtime container", "ContainerID", containerID)
			data.state = physicalContainerStateRemoveRetry
			data.containerID = containerID
			data.failureMessage = fmt.Sprintf("Failed to remove runtime container: %v", removeErr)
			return connectionChange | additionalReconciliationNeeded, delay
		}
		data.state, data.runtimeContainerRemoved = data.removalOutcome, true
		data.failureMessage, data.cleanupMessage, data.portMappingFailureMessage = data.removalOutcomeMessage, "", ""
	}

	dataChange, _, valid := data.applyTo(container)
	if !valid || dataChange&statusChanged != 0 {
		return connectionChange | dataChange | additionalReconciliationNeeded, delay
	}

	releasePhysicalContainerHostPorts(ctx, container.UID, log)
	r.discardPhysicalContainerData(container.NamespacedName(), container.UID, data, log)
	data = nil
	defer logger.ReleaseResourceLog(container.GetResourceId())
	return connectionChange | deleteFinalizer(container, physicalContainerFinalizer, log), delay
}

// selectPhysicalContainerRemovalOutcome records the lifecycle outcome reported once deletion removes the runtime container.
// A container that already reached an outcome keeps it, with its message. Otherwise the runtime container is inspected,
// so an exit that was not yet observed keeps its outcome too, unless DCP had begun stopping the container, which is then
// credited with the exit as when stopping observes it. Removal ends a container that started and has not exited, so DCP
// is credited with stopping it, and a container that never started reports that it was not started. A runtime container
// that is already gone is reported missing and needs no removal.
func (r *PhysicalContainerReconciler) selectPhysicalContainerRemovalOutcome(
	ctx context.Context,
	data *physicalContainerData,
	containerID string,
	log logr.Logger,
) error {
	if projection, valid := physicalContainerProjections.project(data.state); valid &&
		(projection.phase == apiv2.PhysicalContainerPhaseExited || projection.phase == apiv2.PhysicalContainerPhaseFailed) {
		data.removalOutcome, data.removalOutcomeMessage = data.state, data.failureMessage
		return nil
	}
	inspected, inspectErr := r.inspectPhysicalContainer(ctx, containerID)
	if errors.Is(inspectErr, containers.ErrNotFound) {
		data.state, data.failureMessage, data.portMappingFailureMessage = physicalContainerStateMissing, "", ""
		return nil
	}
	if inspectErr != nil {
		return inspectErr
	}
	r.applyInspectedPhysicalContainerStatus(data, inspected, log)
	switch {
	case data.state == physicalContainerStateExited && data.stopStarted:
		data.removalOutcome = physicalContainerStateRuntimeStopped
	case data.state == physicalContainerStateExited || data.state == physicalContainerStateDead:
		data.removalOutcome = data.state
	case data.state == physicalContainerStateNotStarted || data.startedAt.IsZero():
		data.removalOutcome = physicalContainerStateStopped
	default:
		data.removalOutcome = physicalContainerStateRuntimeStopped
	}
	data.removalOutcomeMessage = ""
	return nil
}

func (r *PhysicalContainerReconciler) processContainerEvent(em containers.EventMessage) {
	switch em.Action {
	case containers.EventActionCreate, containers.EventActionDestroy, containers.EventActionDie, containers.EventActionDied,
		containers.EventActionKill, containers.EventActionOom, containers.EventActionPause, containers.EventActionRestart,
		containers.EventActionStart, containers.EventActionStop, containers.EventActionUnpause, containers.EventActionUpdate,
		containers.EventActionPrune, containers.EventActionExecDie, containers.EventActionHealthStatus:
		if em.Actor.ID == "" {
			return
		}

		owner, data := r.containerData.BorrowByStateKey(physicalContainerDataContainerIDKey(em.Actor.ID))
		if data == nil {
			return
		}

		if r.Log.V(1).Enabled() {
			r.Log.V(1).Info("Physical container event received, scheduling reconciliation", "ContainerID", GetShortId(em.Actor.ID), "Event", em.String())
		}

		r.ScheduleReconciliation(owner)
	}
}

func (r *PhysicalContainerReconciler) ensurePhysicalContainerWatch(container *apiv2.PhysicalContainer, log logr.Logger) {
	if r.ContainerWatcher == nil || container.UID == "" {
		return
	}

	r.EnsureContainerWatchForResource(container.UID, log)
}

// Removes in-memory state and releases the runtime event watch for a PhysicalContainer.
func (r *PhysicalContainerReconciler) discardPhysicalContainerData(
	name types.NamespacedName,
	resourceUID types.UID,
	data *physicalContainerData,
	log logr.Logger,
) {
	if data == nil {
		_, data = r.containerData.BorrowByNamespacedName(name)
	}
	if data != nil && data.resourceUID != "" {
		resourceUID = data.resourceUID
	}

	r.containerData.DeleteByNamespacedName(name)
	if r.ContainerWatcher != nil && resourceUID != "" {
		r.ReleaseContainerWatchForResource(resourceUID, log)
	}
}

// reservePhysicalContainerHostPorts claims every fixed host port the runtime container will publish, together or not at all.
// The claims are retained under the PhysicalContainer UID until releasePhysicalContainerHostPorts.
func (r *PhysicalContainerReconciler) reservePhysicalContainerHostPorts(
	ctx context.Context, container *apiv2.PhysicalContainer, log logr.Logger,
) error {
	var bindings []ports.Binding
	for _, port := range physicalPortsToCreateContainerPorts(container.Spec.Container.Ports) {
		if port.HostPort == 0 {
			continue
		}
		address := port.HostIP
		if address == "" {
			// Container orchestrators publish ports without a host IP on IPv4 loopback.
			address = networking.IPv4LocalhostDefaultAddress
		}
		portBindings, bindingsErr := portReservationBindings(commonapi.PortProtocol(port.Protocol), address, port.HostPort)
		if bindingsErr != nil {
			return bindingsErr
		}
		bindings = append(bindings, portBindings...)
	}
	if len(bindings) == 0 {
		return nil
	}
	reservations, _ := workloadPortReservations.LoadOrStore(container.UID, &networking.PortReservationSet{})
	return reservations.Reserve(ctx, log, physicalContainerPortResourceKey(container), bindings...)
}

// physicalContainerPortResourceKey returns the lease key of the persistent LogicalContainer whose runtime container
// a retained PhysicalContainer runs, or empty. That LogicalContainer holds the lease while the PhysicalContainer starts.
func physicalContainerPortResourceKey(container *apiv2.PhysicalContainer) string {
	if container.Spec.Container == nil || !container.Spec.Container.RetainRuntimeContainer {
		return ""
	}
	logicalContainer := apiv2.LogicalContainer{Spec: apiv2.LogicalContainerSpec{ContainerName: container.Spec.Container.ContainerName}}
	return logicalContainer.GetLeaseKey()
}

// releasePhysicalContainerHostPorts releases the fixed host ports claimed for a PhysicalContainer.
func releasePhysicalContainerHostPorts(ctx context.Context, uid types.UID, log logr.Logger) {
	if reservations, found := workloadPortReservations.LoadAndDelete(uid); found {
		reservations.Release(ctx, log)
	}
}

// physicalPortsToCreateContainerPorts expands each V2 container port range into one orchestrator
// port per concrete container port.
func physicalPortsToCreateContainerPorts(ports []apiv2.ContainerPort) []containers.CreateContainerPort {
	retval := make([]containers.CreateContainerPort, 0, len(ports))
	for _, port := range ports {
		for portOffset := int32(0); portOffset < port.EffectiveRangeSize(); portOffset++ {
			containerPort := port.ContainerPort + portOffset
			hostPort := port.HostPort
			if hostPort != 0 {
				hostPort += portOffset
			}
			retval = append(retval, containers.CreateContainerPort{
				HostPort:      hostPort,
				ContainerPort: containerPort,
				Protocol:      string(port.Protocol),
				HostIP:        port.HostIP,
			})
		}
	}
	return retval
}

func physicalContainerCreationLabels(container *apiv2.PhysicalContainer, log logr.Logger) map[string]string {
	creationLabels := physicalResourceCreationLabels(
		container.Spec.Container.Labels,
		container.Spec.Container.RetainRuntimeContainer,
		container.UID,
		log,
	)
	return v2LabelsToMap(creationLabels)
}

func (r *PhysicalContainerReconciler) applyInspectedPhysicalContainerStatus(
	data *physicalContainerData,
	inspectedContainer *containers.InspectedContainer,
	log logr.Logger,
) {
	data.recordInspectedDetails(inspectedContainer)
	data.failureMessage = ""
	data.state = physicalContainerRuntimeState(inspectedContainer.Status)
	if data.state == physicalContainerStateUnknown {
		data.failureMessage = fmt.Sprintf("Runtime container returned unrecognized status %q.", inspectedContainer.Status)
	}

	if data.state != physicalContainerStateRunning && data.state != physicalContainerStatePaused {
		data.portMappingFailureMessage = ""
		data.portMappings = nil
		return
	}

	portMappings, portMappingErr := physicalContainerPortMappingsFromInspected(inspectedContainer.Ports)
	if portMappingErr != nil {
		log.Error(portMappingErr, "Failed to resolve physical container port mappings", "ContainerID", inspectedContainer.Id)
		data.portMappingFailureMessage = fmt.Sprintf("Failed to resolve physical container port mappings: %v", portMappingErr)
	} else {
		data.portMappings = portMappings
		data.portMappingFailureMessage = ""
	}
}

func physicalContainerPortMappingsFromInspected(ports containers.InspectedContainerPortMapping) ([]apiv2.PhysicalContainerPortMapping, error) {
	portMappings := make([]apiv2.PhysicalContainerPortMapping, 0, len(ports))
	for portKey, hostPortConfigs := range ports {
		containerPort, protocol, parseErr := parseInspectedContainerPortKey(portKey)
		if parseErr != nil {
			return nil, parseErr
		}

		hostPortMappingFound := false
		for _, hostPortConfig := range hostPortConfigs {
			if hostPortConfig.HostPort == "" {
				continue
			}
			hostPort, hostPortErr := strconv.ParseInt(hostPortConfig.HostPort, 10, 32)
			if hostPortErr != nil {
				return nil, fmt.Errorf("parse host port %q for container port %q: %w", hostPortConfig.HostPort, portKey, hostPortErr)
			}
			if hostPort <= 0 {
				return nil, fmt.Errorf("parse host port %q for container port %q: host port must be greater than zero", hostPortConfig.HostPort, portKey)
			}
			portMappings = append(portMappings, apiv2.PhysicalContainerPortMapping{
				ContainerPort: containerPort,
				Protocol:      protocol,
				HostIP:        hostPortConfig.HostIp,
				HostPort:      int32(hostPort),
			})
			hostPortMappingFound = true
		}
		if !hostPortMappingFound {
			portMappings = append(portMappings, apiv2.PhysicalContainerPortMapping{
				ContainerPort: containerPort,
				Protocol:      protocol,
			})
		}
	}

	std_slices.SortFunc(portMappings, func(left, right apiv2.PhysicalContainerPortMapping) int {
		if left.ContainerPort != right.ContainerPort {
			return cmp.Compare(left.ContainerPort, right.ContainerPort)
		}
		if protocolComparison := strings.Compare(string(left.Protocol), string(right.Protocol)); protocolComparison != 0 {
			return protocolComparison
		}
		if hostIPComparison := strings.Compare(left.HostIP, right.HostIP); hostIPComparison != 0 {
			return hostIPComparison
		}
		return cmp.Compare(left.HostPort, right.HostPort)
	})
	return portMappings, nil
}

func parseInspectedContainerPortKey(portKey string) (int32, commonapi.PortProtocol, error) {
	portParts := strings.Split(portKey, "/")
	if portParts[0] == "" {
		return 0, "", fmt.Errorf("parse container port key %q: container port is missing", portKey)
	}

	containerPort, portErr := strconv.ParseInt(portParts[0], 10, 32)
	if portErr != nil {
		return 0, "", fmt.Errorf("parse container port key %q: %w", portKey, portErr)
	}
	if containerPort <= 0 {
		return 0, "", fmt.Errorf("parse container port key %q: container port must be greater than zero", portKey)
	}

	protocol := commonapi.PortProtocolTCP
	if len(portParts) > 1 && portParts[1] != "" {
		protocol = commonapi.PortProtocol(strings.ToUpper(portParts[1]))
	}
	return int32(containerPort), protocol, nil
}

func setPhysicalContainerPortMappings(container *apiv2.PhysicalContainer, portMappings []apiv2.PhysicalContainerPortMapping) objectChange {
	if std_slices.EqualFunc(container.Status.PortMappings, portMappings, physicalContainerPortMappingEqual) {
		return noChange
	}

	container.Status.PortMappings = std_slices.Clone(portMappings)
	return statusChanged
}

func physicalContainerPortMappingEqual(left, right apiv2.PhysicalContainerPortMapping) bool {
	return left.ContainerPort == right.ContainerPort &&
		left.Protocol == right.Protocol &&
		left.HostIP == right.HostIP &&
		left.HostPort == right.HostPort
}

func v2FileSystemEntriesToContainerFileSystemEntries(entries []apiv2.FileSystemEntry) []containers.FileSystemEntry {
	return slices.Map[containers.FileSystemEntry](entries, func(entry apiv2.FileSystemEntry) containers.FileSystemEntry {
		return containers.FileSystemEntry{
			Type:            containers.FileSystemEntryType(entry.Type),
			Name:            entry.Name,
			Owner:           entry.Owner,
			Group:           entry.Group,
			Mode:            entry.Mode,
			Source:          entry.Source,
			Contents:        entry.Contents,
			RawContents:     entry.RawContents,
			ContinueOnError: entry.ContinueOnError,
			Entries:         v2FileSystemEntriesToContainerFileSystemEntries(entry.Entries),
		}
	})
}
