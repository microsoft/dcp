/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	stdio "io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"
	controller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/logs"
	"github.com/microsoft/dcp/internal/statestore"
	"github.com/microsoft/dcp/pkg/commonapi"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/logger"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/resiliency"
	dcpslices "github.com/microsoft/dcp/pkg/slices"
)

var (
	physicalContainerImageFinalizer    string = fmt.Sprintf("%s/physicalcontainerimage-reconciler", apiv2.GroupVersion.Group)
	errPhysicalContainerImageIDMissing        = errors.New("image ID file is empty")

	physicalContainerImageDataHandlers = map[physicalContainerImageState]physicalContainerImageDataHandlerFunc{
		physicalContainerImageStateResolve:              handlePhysicalContainerImageResolve,
		physicalContainerImageStatePull:                 handlePhysicalContainerImageOperation,
		physicalContainerImageStatePulled:               handlePhysicalContainerImageOperation,
		physicalContainerImageStatePullRetry:            handlePhysicalContainerImageOperation,
		physicalContainerImageStateBuild:                handlePhysicalContainerImageOperation,
		physicalContainerImageStateBuilt:                handlePhysicalContainerImageOperation,
		physicalContainerImageStateAcquisitionCancelled: handlePhysicalContainerImageTerminal,
		physicalContainerImageStatePullFailed:           handlePhysicalContainerImageTerminal,
		physicalContainerImageStateBuildFailed:          handlePhysicalContainerImageTerminal,
		physicalContainerImageStateBuildResultMissing:   handlePhysicalContainerImageTerminal,
		physicalContainerImageStateReady:                handlePhysicalContainerImageReady,
		physicalContainerImageStateMissing:              handlePhysicalContainerImageUnknown,
		physicalContainerImageStateInspectFailed:        handlePhysicalContainerImageUnknown,
		physicalContainerImageStateUnavailable:          handlePhysicalContainerImageTerminal,
		physicalContainerImageStateInvalid:              handlePhysicalContainerImageTerminal,
		0:                                               handleUnknownPhysicalContainerImageState,
	}
)

type physicalContainerImageDataHandlerFunc = stateInitializerFunc[
	apiv2.PhysicalContainerImage, *apiv2.PhysicalContainerImage,
	PhysicalContainerImageReconciler, *PhysicalContainerImageReconciler,
	physicalContainerImageState,
	physicalContainerImageData, *physicalContainerImageData,
]

const (
	// Image pulls retry with exponential backoff to absorb transient registry and network failures.
	// The budget is deliberately small so an unreachable or misspelled image still reports failure promptly.
	imagePullRetryInitialInterval = 1 * time.Second
	imagePullRetryMaxInterval     = 5 * time.Second
	imagePullRetryMaxElapsedTime  = 15 * time.Second

	// Number of pull retries used when the image does not specify PullRetryLimit.
	defaultImagePullRetryLimit   int32 = 3
	imageInspectionRetryLimit          = 3
	imageInspectionRetryInterval       = time.Second

	physicalContainerImageBuildInputsLabel = "com.microsoft.developer.usvc-dev.buildInputs"
)

type physicalContainerImageBaseImageIdentity struct {
	Image    string `json:"image"`
	Identity string `json:"identity"`
}

type physicalContainerImageEnvironmentInputIdentity struct {
	Name    string `json:"name"`
	Present bool   `json:"present"`
	Digest  string `json:"digest,omitempty"`
}

type physicalContainerImageFileInputIdentity struct {
	Path   string `json:"path"`
	Digest string `json:"digest"`
}

type physicalContainerImageBuildInputs struct {
	ContextDigest      string                                           `json:"contextDigest,omitempty"`
	Dockerfile         string                                           `json:"dockerfile,omitempty"`
	Tags               []string                                         `json:"tags,omitempty"`
	Args               []commonapi.EnvVar                               `json:"args,omitempty"`
	InheritedArgs      []physicalContainerImageEnvironmentInputIdentity `json:"inheritedArgs,omitempty"`
	Secrets            []apiv2.ContainerBuildSecret                     `json:"secrets,omitempty"`
	EnvironmentSecrets []physicalContainerImageEnvironmentInputIdentity `json:"environmentSecrets,omitempty"`
	FileSecrets        []physicalContainerImageFileInputIdentity        `json:"fileSecrets,omitempty"`
	Stage              string                                           `json:"stage,omitempty"`
	Labels             []commonapi.Label                                `json:"labels,omitempty"`
	Platform           string                                           `json:"platform,omitempty"`
	BaseImages         []physicalContainerImageBaseImageIdentity        `json:"baseImages,omitempty"`
}

// Builds the retry policy for pulling the given image. A PullRetryLimit of zero disables
// retries entirely, so the pull fails as soon as the first attempt does.
func imagePullBackoff(image *apiv2.PhysicalContainerImage) backoff.BackOff {
	retryLimit := defaultImagePullRetryLimit
	if image.Spec.Image.PullRetryLimit != nil {
		retryLimit = *image.Spec.Image.PullRetryLimit
	}
	if retryLimit <= 0 {
		return &backoff.StopBackOff{}
	}

	return backoff.WithMaxRetries(
		backoff.NewExponentialBackOff(
			backoff.WithInitialInterval(imagePullRetryInitialInterval),
			backoff.WithMaxInterval(imagePullRetryMaxInterval),
			backoff.WithMaxElapsedTime(imagePullRetryMaxElapsedTime),
		),
		uint64(retryLimit),
	)
}

type PhysicalContainerImageReconciler struct {
	*ReconcilerBase[apiv2.PhysicalContainerImage, *apiv2.PhysicalContainerImage]

	orchestrator       containers.ImageOrchestrator
	imageData          *ObjectStateMap[physicalContainerImageDataStateKey, physicalContainerImageData, *physicalContainerImageData, *apiv2.PhysicalContainerImage]
	operationQueue     *resiliency.WorkQueue
	outputCleanupQueue *resiliency.WorkQueue
	config             PhysicalContainerImageReconcilerConfig
}

type PhysicalContainerImageReconcilerConfig struct {
	StateStore         *statestore.Store
	ResourceLeaseOwner process.ProcessHandle
}

func NewPhysicalContainerImageReconciler(
	lifetimeCtx context.Context,
	client ctrl_client.Client,
	noCacheClient ctrl_client.Reader,
	log logr.Logger,
	orchestrator containers.ImageOrchestrator,
	outputCleanupQueue *resiliency.WorkQueue,
	config PhysicalContainerImageReconcilerConfig,
) *PhysicalContainerImageReconciler {
	return &PhysicalContainerImageReconciler{
		ReconcilerBase:     NewReconcilerBase[apiv2.PhysicalContainerImage](client, noCacheClient, log, lifetimeCtx),
		orchestrator:       orchestrator,
		imageData:          NewObjectStateMap[physicalContainerImageDataStateKey, physicalContainerImageData, *physicalContainerImageData, *apiv2.PhysicalContainerImage](),
		operationQueue:     resiliency.NewWorkQueue(lifetimeCtx, MaxConcurrentReconciles),
		outputCleanupQueue: outputCleanupQueue,
		config:             config,
	}
}

func (r *PhysicalContainerImageReconciler) SetupWithManager(mgr ctrl.Manager, name string) error {
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: MaxConcurrentReconciles}).
		For(&apiv2.PhysicalContainerImage{}).
		Watches(&apiv2.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.mapNamespaceToReconcileRequests(&apiv2.PhysicalContainerImageList{})), builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		WatchesRawSource(r.GetReconciliationEventSource()).
		Named(name).
		Complete(r)
}

func (r *PhysicalContainerImageReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reader, log := r.StartReconciliation(req)

	if ctx.Err() != nil {
		log.V(1).Info("Request context expired, nothing to do...")
		return ctrl.Result{}, nil
	}

	image := apiv2.PhysicalContainerImage{}
	getErr := reader.Get(ctx, req.NamespacedName, &image)
	if getErr != nil {
		if apierrors.IsNotFound(getErr) {
			log.V(1).Info("PhysicalContainerImage not found, nothing to do...")
			// The finalizer normally guarantees the deletion is observed, but drop any lingering
			// state in case the object disappeared without it (for example a forced deletion).
			missingKey, missingData := r.imageData.BorrowByNamespacedName(req.NamespacedName)
			if missingData != nil {
				missing := &apiv2.PhysicalContainerImage{ObjectMeta: metav1.ObjectMeta{UID: types.UID(missingKey)}}
				defer logger.ReleaseResourceLog(missing.GetResourceId())
				r.discardPhysicalContainerImageData(req.NamespacedName, missingData, log)
			}
			getNotFoundCounter.Add(ctx, 1)
			return ctrl.Result{}, nil
		}

		log.Error(getErr, "Failed to Get() the PhysicalContainerImage")
		getFailedCounter.Add(ctx, 1)
		return ctrl.Result{}, getErr
	}
	getSucceededCounter.Add(ctx, 1)
	log = log.WithValues(logger.RESOURCE_LOG_STREAM_ID, image.GetResourceId())
	if owner := metav1.GetControllerOf(&image); owner != nil &&
		owner.APIVersion == apiv2.GroupVersion.String() && (owner.Kind == "LogicalContainer" || owner.Kind == "ProjectContainer") && owner.UID != "" {
		logicalOwner := &apiv2.LogicalContainer{ObjectMeta: metav1.ObjectMeta{UID: owner.UID}}
		ownerStream := logicalOwner.GetResourceId()
		if owner.Kind == "ProjectContainer" {
			ownerStream = (&apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{UID: owner.UID}}).GetResourceId()
		}
		forwardedLog, forwardErr := logger.WithAdditionalResourceStream(log, ownerStream)
		if forwardErr != nil {
			log.Error(forwardErr, "Failed to attach owner system log stream")
		} else {
			log = forwardedLog
		}
	}

	r.imageData.RunDeferredOps(req.NamespacedName, &image)
	stateKey, data := r.imageData.BorrowByNamespacedName(image.NamespacedName())
	if data != nil && stateKey != physicalContainerImageDataKey(&image) {
		// The state belongs to a same-name image that disappeared without deletion processing.
		r.discardPhysicalContainerImageData(image.NamespacedName(), data, log)
		deleted := &apiv2.PhysicalContainerImage{ObjectMeta: metav1.ObjectMeta{UID: types.UID(stateKey)}}
		logger.ReleaseResourceLog(deleted.GetResourceId())
		data = nil
	}
	if !image.DeletionTimestamp.IsZero() && data != nil && data.operation != nil {
		data.operation.cancel()
	}

	var change objectChange
	reconciliationDelay := StandardDelay
	patch := ctrl_client.MergeFromWithOptions(image.DeepCopy(), ctrl_client.MergeFromWithOptimisticLock{})

	if !image.DeletionTimestamp.IsZero() && !data.operationInProgress() {
		// Owners that still hold the image observe a terminal outcome when it was never resolved. Missing in-memory
		// state means deletion work already finished, as for other physical resources, so nothing is reported.
		if data != nil {
			data.cancelUnresolvedAcquisition()
			_ = r.imageData.Update(image.NamespacedName(), physicalContainerImageDataKey(&image), data)
			dataChange, _, valid := data.applyTo(&image)
			change |= dataChange
			if !valid {
				log.Error(fmt.Errorf("invalid physical container image state %v", data.state),
					"PhysicalContainerImage reached invalid reconciliation state")
			}
			if data.startupStdout != nil {
				data.startupStdout.CloseAndLog(logs.CaptureFileCloseDefault, log)
				data.startupStderr.CloseAndLog(logs.CaptureFileCloseDefault, log)
			}
		}
		change |= setValue(&image.Status.LogsComplete, true)
		if change&statusChanged == 0 {
			change = deleteFinalizer(&image, physicalContainerImageFinalizer, log)
			if !hasFinalizer(&image, LogicalPhysicalHoldFinalizer) {
				r.discardPhysicalContainerImageData(image.NamespacedName(), data, log)
				defer logger.ReleaseResourceLog(image.GetResourceId())
			}
		}
		if change != noChange {
			change |= additionalReconciliationNeeded
		}
	} else {
		change = ensureFinalizer(&image, physicalContainerImageFinalizer, log)
		if change == noChange {
			change, reconciliationDelay = r.managePhysicalContainerImage(ctx, &image, data, log)
		}
	}

	return r.SaveChangesWithDelay(ctx, &image, patch, change, reconciliationDelay, nil, log)
}

// Removes in-memory state for the image, cancelling the pull or build operation if one may still be running.
func (r *PhysicalContainerImageReconciler) discardPhysicalContainerImageData(
	name types.NamespacedName,
	data *physicalContainerImageData,
	log logr.Logger,
) {
	if data == nil {
		_, data = r.imageData.BorrowByNamespacedName(name)
		if data == nil {
			return
		}
	}

	inProgress := data.operationInProgress()
	if inProgress && data.operation != nil {
		log.V(1).Info("Cancelling in-flight PhysicalContainerImage operation", "State", data.state)
		data.operation.cancel()
	}

	r.imageData.DeleteByNamespacedName(name)
	// An in-flight pull or build may still be writing startup output; it releases the captures when its result
	// can no longer be stored.
	if !inProgress && data.startupStdout != nil {
		enqueueCaptureFileCleanup(r.outputCleanupQueue,
			r.Log.WithValues("PhysicalContainerImage", name), data.startupStdout, data.startupStderr)
	}
}

func (r *PhysicalContainerImageReconciler) managePhysicalContainerImage(
	ctx context.Context,
	image *apiv2.PhysicalContainerImage,
	data *physicalContainerImageData,
	log logr.Logger,
) (objectChange, AdditionalReconciliationDelay) {
	if data == nil {
		namespaceReady, namespaceReason, namespaceErr := checkNamespaceReadiness(ctx, r.Client, image.Namespace)
		if !namespaceReady {
			namespaceChange := noChange
			namespacePhase := apiv2.PhysicalContainerImagePhasePending
			namespaceMessage := namespaceReadinessMessage(image.Namespace, namespaceReason)
			if namespaceErr != nil {
				log.Error(namespaceErr, "Failed to get namespace", "Namespace", image.Namespace)
				namespacePhase = apiv2.PhysicalContainerImagePhaseUnknown
				namespaceMessage = fmt.Sprintf("Failed to get namespace: %v", namespaceErr)
				namespaceChange |= additionalReconciliationNeeded
			}
			namespaceChange |= setValue(&image.Status.Phase, namespacePhase)
			namespaceChange |= setCondition(&image.Status.Conditions, apiv2.ConditionReady,
				image.Generation, metav1.ConditionFalse, namespaceReason, namespaceMessage)
			return namespaceChange, StandardDelay
		}
		data = &physicalContainerImageData{state: physicalContainerImageStateResolve}
		r.imageData.Store(image.NamespacedName(), physicalContainerImageDataKey(image), data.Clone())
	}
	handler := getStateInitializer(physicalContainerImageDataHandlers, data.state, log)
	change := handler(ctx, r, image, data.state, data, log)
	_ = r.imageData.Update(image.NamespacedName(), physicalContainerImageDataKey(image), data)
	dataChange, delay, valid := data.applyTo(image)
	if !valid {
		log.Error(fmt.Errorf("invalid physical container image state %v", data.state),
			"PhysicalContainerImage reached invalid reconciliation state")
	}
	if data.logsComplete() && data.startupStdout != nil {
		data.startupStdout.CloseAndLog(logs.CaptureFileCloseDefault, log)
		data.startupStderr.CloseAndLog(logs.CaptureFileCloseDefault, log)
	}
	return change | dataChange, delay
}

func handlePhysicalContainerImageResolve(
	ctx context.Context,
	reconciler *PhysicalContainerImageReconciler,
	image *apiv2.PhysicalContainerImage,
	_ physicalContainerImageState,
	data *physicalContainerImageData,
	log logr.Logger,
) objectChange {

	runtimeStatus := reconciler.orchestrator.CheckStatus(ctx, containers.CachedRuntimeStatusAllowed)
	if !runtimeStatus.IsHealthy() {
		log.V(1).Info("Container runtime is not healthy, retrying PhysicalContainerImage reconciliation later")
		setPhysicalContainerImageRuntimeUnhealthy(data)
		return noChange
	}
	if data.imageID != "" {
		return reconciler.inspectPhysicalContainerImageOperationResult(ctx, data, log)
	}

	data.state = physicalContainerImageStateResolve
	data.failureMessage = ""
	if image.Spec.ImageID != "" {
		change, _ := reconciler.ensureExistingImage(ctx, image, data, log)
		return change
	}
	if image.Spec.Image.Build != nil {
		change, _ := reconciler.ensureBuiltImage(ctx, image, data, log)
		return change
	}
	change, _ := reconciler.ensurePulledImage(ctx, image, data, log)
	return change
}

func handlePhysicalContainerImageOperation(
	ctx context.Context,
	reconciler *PhysicalContainerImageReconciler,
	image *apiv2.PhysicalContainerImage,
	state physicalContainerImageState,
	data *physicalContainerImageData,
	log logr.Logger,
) objectChange {
	if data.operationInProgress() {
		return noChange
	}
	if data.state == physicalContainerImageStatePullRetry ||
		data.state == physicalContainerImageStatePull || data.state == physicalContainerImageStateBuild {
		if time.Now().Before(data.retryAfter) {
			return additionalReconciliationNeeded
		}
		data.state = physicalContainerImageStateResolve
		return additionalReconciliationNeeded
	}
	if (data.state != physicalContainerImageStateBuilt && data.state != physicalContainerImageStatePulled) || data.imageID == "" {
		return handleUnknownPhysicalContainerImageState(ctx, reconciler, image, state, data, log)
	}

	return reconciler.inspectPhysicalContainerImageOperationResult(ctx, data, log)
}

func handlePhysicalContainerImageReady(
	ctx context.Context,
	reconciler *PhysicalContainerImageReconciler,
	image *apiv2.PhysicalContainerImage,
	_ physicalContainerImageState,
	data *physicalContainerImageData,
	log logr.Logger,
) objectChange {
	if data.imageID != "" {
		return reconciler.inspectPhysicalContainerImageOperationResult(ctx, data, log)
	}

	data.state = physicalContainerImageStateResolve
	return additionalReconciliationNeeded
}

func handlePhysicalContainerImageUnknown(
	ctx context.Context, reconciler *PhysicalContainerImageReconciler, _ *apiv2.PhysicalContainerImage,
	_ physicalContainerImageState, data *physicalContainerImageData, log logr.Logger,
) objectChange {
	if time.Now().Before(data.retryAfter) {
		return additionalReconciliationNeeded
	}
	if data.imageID == "" {
		data.state = physicalContainerImageStateResolve
		return additionalReconciliationNeeded
	}
	return reconciler.inspectPhysicalContainerImageOperationResult(ctx, data, log)
}

func (r *PhysicalContainerImageReconciler) inspectPhysicalContainerImageOperationResult(
	ctx context.Context,
	data *physicalContainerImageData,
	log logr.Logger,
) objectChange {
	inspectedImage, inspectErr := inspectContainerImage(ctx, r.orchestrator, data.imageID)
	if inspectErr != nil && ctx.Err() == nil && !errors.Is(inspectErr, containers.ErrRuntimeNotHealthy) &&
		!(data.imageIDVerified && errors.Is(inspectErr, containers.ErrNotFound)) {
		data.inspectionFailureReason = apiv2.PhysicalContainerImageReasonRuntimeImageInspectFailed
		if errors.Is(inspectErr, containers.ErrNotFound) {
			data.inspectionFailureReason = apiv2.PhysicalContainerImageReasonLocalImageNotFound
		}
		inspectErr = fmt.Errorf("inspect image %q: %w",
			data.imageID, errors.Join(errPhysicalContainerImageInspectionExhausted, inspectErr))
	}
	if ctx.Err() != nil {
		return noChange
	}
	if errors.Is(inspectErr, containers.ErrRuntimeNotHealthy) {
		log.V(1).Info("Container runtime is unhealthy while observing PhysicalContainerImage, retrying later", "ImageID", data.imageID)
		setPhysicalContainerImageRuntimeUnhealthy(data)
		return noChange
	}
	if errors.Is(inspectErr, errPhysicalContainerImageInspectionExhausted) {
		log.Error(inspectErr, "PhysicalContainerImage inspection retries exhausted", "ImageID", data.imageID)
		data.state = physicalContainerImageStateUnavailable
		data.failureMessage = inspectErr.Error()
		return noChange
	}
	if errors.Is(inspectErr, containers.ErrNotFound) {
		wasVerified := data.imageIDVerified
		data.retryAfter = time.Time{}
		data.state = physicalContainerImageStateMissing
		if wasVerified {
			data.failureMessage = fmt.Sprintf("Runtime image %q is no longer available.", data.imageID)
		} else {
			data.failureMessage = fmt.Sprintf("Image %q is not available after the runtime operation completed.", data.imageID)
		}
		return noChange
	}
	if inspectErr != nil {
		log.Error(inspectErr, "Failed to inspect completed PhysicalContainerImage operation", "ImageID", data.imageID)
		data.state = physicalContainerImageStateInspectFailed
		data.failureMessage = fmt.Sprintf("Failed to inspect image: %v", inspectErr)
		return noChange
	}

	data.inspectionFailures, data.inspectionFailureReason = 0, ""
	data.state = physicalContainerImageStateReady
	if !data.imageIDVerified {
		data.imageID = inspectedImage.Id
	}
	data.imageIDVerified = true
	data.retryAfter = time.Time{}
	data.digest = inspectedImage.Digest
	data.tags = slices.Clone(inspectedImage.Tags)
	data.failureMessage = ""
	log.V(1).Info("PhysicalContainerImage operation completed; saving image status", "ImageID", data.imageID)
	return noChange
}

func handlePhysicalContainerImageTerminal(
	ctx context.Context,
	reconciler *PhysicalContainerImageReconciler,
	image *apiv2.PhysicalContainerImage,
	_ physicalContainerImageState,
	data *physicalContainerImageData,
	log logr.Logger,
) objectChange {
	return noChange
}

func handleUnknownPhysicalContainerImageState(
	ctx context.Context,
	reconciler *PhysicalContainerImageReconciler,
	image *apiv2.PhysicalContainerImage,
	state physicalContainerImageState,
	data *physicalContainerImageData,
	log logr.Logger,
) objectChange {

	data.state = physicalContainerImageStateInvalid
	data.workInProgress = false
	data.failureMessage = fmt.Sprintf("PhysicalContainerImage reached invalid reconciliation state %v.", state)
	log.Error(fmt.Errorf("invalid PhysicalContainerImage state %v", state), "PhysicalContainerImage reached invalid reconciliation state")
	return noChange
}

func (r *PhysicalContainerImageReconciler) ensurePulledImage(
	ctx context.Context,
	image *apiv2.PhysicalContainerImage,
	data *physicalContainerImageData,
	log logr.Logger,
) (objectChange, AdditionalReconciliationDelay) {
	imageConfig := image.Spec.Image
	if imageConfig.PullPolicy != apiv2.PullPolicyNever {
		return r.schedulePhysicalContainerImagePull(image, data, imageConfig.Image, log)
	}

	inspectedImage, inspectErr := r.inspectSourceImage(ctx, data, imageConfig.Image, true, log)
	if errors.Is(inspectErr, errPhysicalContainerImageInspectionExhausted) {
		log.Error(inspectErr, "PhysicalContainerImage source inspection retries exhausted", "Image", imageConfig.Image)
		data.state = physicalContainerImageStateUnavailable
		data.failureMessage = inspectErr.Error()
		return noChange, StandardDelay
	}
	if inspectErr == nil {
		data.state = physicalContainerImageStateReady
		data.imageID = inspectedImage.Id
		data.imageIDVerified = true
		data.digest = inspectedImage.Digest
		data.tags = slices.Clone(inspectedImage.Tags)
		data.failureMessage = ""
		return noChange, StandardDelay
	}
	if inspectErr != nil && !errors.Is(inspectErr, containers.ErrNotFound) {
		if errors.Is(inspectErr, containers.ErrRuntimeNotHealthy) {
			log.V(1).Info("Container runtime became unhealthy while inspecting PhysicalContainerImage source image, retrying reconciliation later", "Image", imageConfig.Image, "Error", inspectErr)
			setPhysicalContainerImageRuntimeUnhealthy(data)
			return noChange, LongDelay
		}
		log.Error(inspectErr, "Failed to inspect PhysicalContainerImage source image", "Image", imageConfig.Image)
		data.state = physicalContainerImageStateInspectFailed
		data.failureMessage = fmt.Sprintf("Failed to inspect image: %v", inspectErr)
		return noChange, LongDelay
	}
	if imageConfig.PullPolicy == apiv2.PullPolicyNever {
		data.state = physicalContainerImageStateUnavailable
		data.failureMessage = fmt.Sprintf("Image %q is not available locally.", imageConfig.Image)
		return noChange, StandardDelay
	}

	return r.schedulePhysicalContainerImagePull(image, data, imageConfig.Image, log)
}

func (r *PhysicalContainerImageReconciler) ensureBuiltImage(
	_ context.Context,
	image *apiv2.PhysicalContainerImage,
	data *physicalContainerImageData,
	log logr.Logger,
) (objectChange, AdditionalReconciliationDelay) {
	imageConfig := image.Spec.Image
	outputImage := physicalContainerImageOutputTag(image)

	buildContext := *imageConfig.Build
	buildContext.Tags = append([]string{}, buildContext.Tags...)
	buildContext.Args = append([]commonapi.EnvVar{}, buildContext.Args...)
	buildContext.Secrets = append([]apiv2.ContainerBuildSecret{}, buildContext.Secrets...)
	buildContext.BaseImages = append([]string{}, buildContext.BaseImages...)
	buildContext.Labels = physicalResourceCreationLabels(buildContext.Labels, true, image.UID, log)
	buildContext.Tags = physicalContainerImageBuildTags(buildContext.Tags, outputImage)

	return r.schedulePhysicalContainerImageBuild(image, data, outputImage, &buildContext, log)
}

func (r *PhysicalContainerImageReconciler) ensureExistingImage(
	ctx context.Context,
	image *apiv2.PhysicalContainerImage,
	data *physicalContainerImageData,
	log logr.Logger,
) (objectChange, AdditionalReconciliationDelay) {
	data.imageID = image.Spec.ImageID
	return r.inspectPhysicalContainerImageOperationResult(ctx, data, log), StandardDelay
}

func physicalContainerImageBuildInputsFingerprint(
	build *apiv2.ContainerBuildContext,
	baseImages []physicalContainerImageBaseImageIdentity,
) (string, error) {
	buildInputs := physicalContainerImageBuildInputs{
		ContextDigest: build.Digest,
		Dockerfile:    build.Dockerfile,
		Tags:          slices.Clone(build.Tags),
		Args:          slices.Clone(build.Args),
		Secrets:       slices.Clone(build.Secrets),
		Stage:         build.Stage,
		Labels:        slices.Clone(build.Labels),
		Platform:      build.Platform,
		BaseImages:    slices.Clone(baseImages),
	}

	slices.SortFunc(buildInputs.Secrets, func(left, right apiv2.ContainerBuildSecret) int {
		return strings.Compare(left.ID, right.ID)
	})
	for _, buildArgument := range buildInputs.Args {
		if buildArgument.Value == "" {
			buildInputs.InheritedArgs = append(
				buildInputs.InheritedArgs,
				physicalContainerImageEnvironmentInput(buildArgument.Name),
			)
		}
	}
	for _, secret := range buildInputs.Secrets {
		switch secret.Type {
		case "", apiv2.FileSecret:
			fileIdentity, fileIdentityErr := physicalContainerImageFileInput(secret.Source)
			if fileIdentityErr != nil {
				return "", fmt.Errorf("identify build secret %q: %w", secret.ID, fileIdentityErr)
			}
			buildInputs.FileSecrets = append(buildInputs.FileSecrets, fileIdentity)
		case apiv2.EnvSecret:
			if secret.Value == "" {
				secretSource := secret.Source
				if secretSource == "" {
					secretSource = secret.ID
				}
				buildInputs.EnvironmentSecrets = append(
					buildInputs.EnvironmentSecrets,
					physicalContainerImageEnvironmentInput(secretSource),
				)
			}
		}
	}
	slices.Sort(buildInputs.Tags)
	buildInputs.Tags = slices.Compact(buildInputs.Tags)
	buildInputs.Labels = slices.DeleteFunc(buildInputs.Labels, func(label commonapi.Label) bool {
		switch label.Key {
		case physicalContainerImageBuildInputsLabel,
			PersistentLabel,
			uidLabel,
			CreatorProcessIdLabel,
			CreatorProcessStartTimeLabel:
			return true
		default:
			return false
		}
	})
	slices.SortFunc(buildInputs.Labels, func(left, right commonapi.Label) int {
		return strings.Compare(left.Key, right.Key)
	})
	slices.SortFunc(buildInputs.BaseImages, func(left, right physicalContainerImageBaseImageIdentity) int {
		return strings.Compare(left.Image, right.Image)
	})

	encodedInputs, encodeErr := json.Marshal(buildInputs)
	if encodeErr != nil {
		return "", fmt.Errorf("encode build inputs: %w", encodeErr)
	}

	return fmt.Sprintf("sha256:%x", sha256.Sum256(encodedInputs)), nil
}

func physicalContainerImageEnvironmentInput(name string) physicalContainerImageEnvironmentInputIdentity {
	value, present := os.LookupEnv(name)
	identity := physicalContainerImageEnvironmentInputIdentity{
		Name:    name,
		Present: present,
	}
	if present {
		identity.Digest = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(value)))
	}
	return identity
}

func physicalContainerImageFileInput(path string) (physicalContainerImageFileInputIdentity, error) {
	// Opening or reading a named pipe or device can block indefinitely, so only files that hold their content are read.
	// Other irregular files are accepted: Windows reports files under cloud sync roots (such as OneDrive) as irregular.
	info, statErr := os.Stat(path)
	if statErr != nil {
		return physicalContainerImageFileInputIdentity{}, fmt.Errorf("stat file %q: %w", path, statErr)
	}
	if info.Mode()&(os.ModeNamedPipe|os.ModeSocket|os.ModeDevice) != 0 {
		return physicalContainerImageFileInputIdentity{}, fmt.Errorf("file %q is not a regular file", path)
	}

	file, openErr := usvc_io.OpenFileReadOnly(path)
	if openErr != nil {
		return physicalContainerImageFileInputIdentity{}, fmt.Errorf("open file %q: %w", path, openErr)
	}

	hasher := sha256.New()
	_, hashErr := stdio.Copy(hasher, file)
	closeErr := file.Close()
	var hashFileErr error
	if hashErr != nil {
		hashFileErr = fmt.Errorf("hash file %q: %w", path, hashErr)
	}
	var closeFileErr error
	if closeErr != nil {
		closeFileErr = fmt.Errorf("close file %q: %w", path, closeErr)
	}
	combinedFileErr := errors.Join(hashFileErr, closeFileErr)
	if combinedFileErr != nil {
		return physicalContainerImageFileInputIdentity{}, combinedFileErr
	}

	return physicalContainerImageFileInputIdentity{
		Path:   path,
		Digest: fmt.Sprintf("sha256:%x", hasher.Sum(nil)),
	}, nil
}

func (r *PhysicalContainerImageReconciler) schedulePhysicalContainerImagePull(
	image *apiv2.PhysicalContainerImage,
	currentData *physicalContainerImageData,
	outputImage string,
	log logr.Logger,
) (objectChange, AdditionalReconciliationDelay) {
	stateKey := physicalContainerImageDataKey(image)
	logsErr := currentData.ensureStartupLogs(image)
	if logsErr != nil {
		log.Error(logsErr, "Failed to create image startup logs")
		currentData.state = physicalContainerImageStateInspectFailed
		currentData.workInProgress = false
		currentData.failureMessage = logsErr.Error()
		return noChange, LongDelay
	}
	operationCtx, cancelOperation := context.WithCancel(r.LifetimeCtx)
	data := &physicalContainerImageData{
		state: physicalContainerImageStatePull,

		operation:     &physicalContainerImageOperation{cancel: cancelOperation},
		startupStdout: currentData.startupStdout, startupStderr: currentData.startupStderr, workInProgress: true,
	}
	if !r.imageData.Update(image.NamespacedName(), stateKey, data) {
		cancelOperation()
		return additionalReconciliationNeeded, StandardDelay
	}
	currentData.UpdateFrom(data)
	imageSnapshot := image.DeepCopy()
	dataSnapshot := data.Clone()
	// The work queue supplies the reconciler lifetime context; operationCtx derives from it and
	// additionally lets deletion of the image cancel the pull.
	enqueueErr := r.operationQueue.Enqueue(func(context.Context) {
		defer cancelOperation()
		r.pullPhysicalContainerImage(operationCtx, imageSnapshot, stateKey, dataSnapshot, outputImage, log)
	})
	if enqueueErr != nil {
		cancelOperation()
		log.Error(enqueueErr, "Failed to queue PhysicalContainerImage pull", "Image", outputImage)
		data.operation = nil
		data.state = physicalContainerImageStatePullFailed
		data.workInProgress = false
		data.failureMessage = fmt.Sprintf("Failed to queue image pull: %v", enqueueErr)
		currentData.UpdateFrom(data)
		return noChange, StandardDelay
	}

	log.V(1).Info("Queued PhysicalContainerImage pull", "Image", outputImage)
	return noChange, StandardDelay
}

func (r *PhysicalContainerImageReconciler) schedulePhysicalContainerImageBuild(
	image *apiv2.PhysicalContainerImage,
	currentData *physicalContainerImageData,
	outputImage string,
	buildContext *apiv2.ContainerBuildContext,
	log logr.Logger,
) (objectChange, AdditionalReconciliationDelay) {
	stateKey := physicalContainerImageDataKey(image)
	logsErr := currentData.ensureStartupLogs(image)
	if logsErr != nil {
		log.Error(logsErr, "Failed to create image startup logs")
		currentData.state = physicalContainerImageStateInspectFailed
		currentData.workInProgress = false
		currentData.failureMessage = logsErr.Error()
		return noChange, LongDelay
	}
	operationCtx, cancelOperation := context.WithCancel(r.LifetimeCtx)
	data := &physicalContainerImageData{
		state: physicalContainerImageStateBuild,

		operation:     &physicalContainerImageOperation{cancel: cancelOperation},
		startupStdout: currentData.startupStdout, startupStderr: currentData.startupStderr, workInProgress: true,
	}
	if !r.imageData.Update(image.NamespacedName(), stateKey, data) {
		cancelOperation()
		return additionalReconciliationNeeded, StandardDelay
	}
	currentData.UpdateFrom(data)
	imageSnapshot := image.DeepCopy()
	dataSnapshot := data.Clone()
	buildContextSnapshot := *buildContext
	// The work queue supplies the reconciler lifetime context; operationCtx derives from it and
	// additionally lets deletion of the image cancel the build.
	enqueueErr := r.operationQueue.Enqueue(func(context.Context) {
		defer cancelOperation()
		r.buildPhysicalContainerImage(operationCtx, imageSnapshot, stateKey, dataSnapshot, outputImage, &buildContextSnapshot, log)
	})
	if enqueueErr != nil {
		cancelOperation()
		log.Error(enqueueErr, "Failed to queue PhysicalContainerImage build", "Image", outputImage)
		data.operation = nil
		data.state = physicalContainerImageStateBuildFailed
		data.workInProgress = false
		data.failureMessage = fmt.Sprintf("Failed to queue image build: %v", enqueueErr)
		currentData.UpdateFrom(data)
		return noChange, StandardDelay
	}

	log.V(1).Info("Queued PhysicalContainerImage build", "Context", buildContext.Context, "ContextDigest", buildContext.Digest, "Dockerfile", buildContext.Dockerfile, "Image", outputImage)
	return noChange, StandardDelay
}

func (r *PhysicalContainerImageReconciler) pullPhysicalContainerImage(
	ctx context.Context,
	image *apiv2.PhysicalContainerImage,
	stateKey physicalContainerImageDataStateKey,
	data *physicalContainerImageData,
	outputImage string,
	log logr.Logger,
) {
	log.V(1).Info("Pulling PhysicalContainerImage source image", "Image", outputImage)
	pulledImageID, pullErr := r.pullPhysicalContainerImageWithRetry(ctx, image, data, outputImage, data.startupStreams(), log)
	var verificationErr *pulledImageInspectionError
	inspectionFailed := errors.As(pullErr, &verificationErr)
	if errors.Is(pullErr, statestore.ErrResourceLeaseHeld) {
		data.failureMessage = "Waiting for image pull lease."
		data.retryAfter = time.Now().Add(r.ReconciliationDelay(StandardDelay))
		r.queuePhysicalContainerImageDataResult(image, stateKey, data)
		return
	}
	if errors.Is(pullErr, containers.ErrRuntimeNotHealthy) {
		log.V(1).Info("Container runtime became unhealthy while pulling PhysicalContainerImage, retrying reconciliation later", "Image", outputImage, "Error", pullErr)
		setPhysicalContainerImageRuntimeUnhealthy(data)
		if inspectionFailed {
			data.imageID = verificationErr.reference
		}
		r.queuePhysicalContainerImageDataResult(image, stateKey, data)
		return
	}
	if pullErr != nil || pulledImageID == "" {
		if pullErr == nil {

			data.state = physicalContainerImageStatePullRetry
			data.failureMessage = "Image pull completed without an image ID."
			data.retryAfter = time.Now().Add(r.ReconciliationDelay(LongDelay))
			r.queuePhysicalContainerImageDataResult(image, stateKey, data)
			return
		}
		if inspectionFailed {
			data.state = physicalContainerImageStateUnavailable
			data.inspectionFailureReason = apiv2.PhysicalContainerImageReasonRuntimeImageInspectFailed
			if errors.Is(pullErr, containers.ErrNotFound) {
				data.inspectionFailureReason = apiv2.PhysicalContainerImageReasonLocalImageNotFound
			}
			data.failureMessage = pullErr.Error()
			log.Error(pullErr, "Failed to verify pulled image identity", "Image", outputImage)
			r.queuePhysicalContainerImageDataResult(image, stateKey, data)
			return
		}
		log.Error(pullErr, "Failed to pull PhysicalContainerImage source image", "Image", outputImage)
		data.state = physicalContainerImageStatePullFailed
		data.failureMessage = fmt.Sprintf("Failed to pull image: %v", pullErr)
	} else {
		data.state = physicalContainerImageStatePulled
		data.imageID = pulledImageID
		data.failureMessage = ""
		data.retryAfter = time.Time{}
	}

	r.queuePhysicalContainerImageDataResult(image, stateKey, data)
}

func (r *PhysicalContainerImageReconciler) buildPhysicalContainerImage(
	ctx context.Context,
	image *apiv2.PhysicalContainerImage,
	stateKey physicalContainerImageDataStateKey,
	data *physicalContainerImageData,
	outputImage string,
	buildContext *apiv2.ContainerBuildContext,
	log logr.Logger,
) {
	log.V(1).Info("Building PhysicalContainerImage", "Context", buildContext.Context, "Dockerfile", buildContext.Dockerfile, "Image", outputImage)
	defer r.queuePhysicalContainerImageDataResult(image, stateKey, data)

	baseImages, resolveErr := r.resolvePhysicalContainerImageBuildBaseImages(ctx, image, data, buildContext.BaseImages, data.startupStreams(), log)
	if resolveErr != nil {
		if errors.Is(resolveErr, statestore.ErrResourceLeaseHeld) {
			data.failureMessage = "Waiting for image pull lease."
			data.retryAfter = time.Now().Add(r.ReconciliationDelay(StandardDelay))
			return
		}
		if errors.Is(resolveErr, containers.ErrRuntimeNotHealthy) {
			log.V(1).Info("Container runtime became unhealthy while resolving PhysicalContainerImage build base images, retrying reconciliation later", "Image", outputImage, "Error", resolveErr)
			setPhysicalContainerImageRuntimeUnhealthy(data)
			return
		}
		log.Error(resolveErr, "Failed to resolve PhysicalContainerImage build base images", "Image", outputImage)
		data.state = physicalContainerImageStateBuildFailed
		data.failureMessage = fmt.Sprintf("Failed to resolve image build base images: %v", resolveErr)
		return
	}

	buildInputs, buildInputsErr := physicalContainerImageBuildInputsFingerprint(buildContext, baseImages)
	if buildInputsErr != nil {
		data.state = physicalContainerImageStateBuildFailed
		data.failureMessage = fmt.Sprintf("Failed to identify image build inputs: %v", buildInputsErr)
		return
	}

	if buildContext.Digest != "" &&
		(image.Spec.Image.BuildPolicy == "" || image.Spec.Image.BuildPolicy == apiv2.BuildPolicyIfNeeded) {
		inspectedImage, inspectErr := r.inspectSourceImage(ctx, data, outputImage, false, log)
		if inspectErr == nil && inspectedImage.Labels[physicalContainerImageBuildInputsLabel] == buildInputs {
			data.state = physicalContainerImageStateBuilt
			data.imageID = inspectedImage.Id
			data.failureMessage = ""
			return
		}
		if inspectErr != nil && !errors.Is(inspectErr, containers.ErrNotFound) {
			if runtimeErr := r.containerRuntimeUnhealthyError(ctx, inspectErr); runtimeErr != nil {
				log.V(1).Info("Container runtime became unhealthy while inspecting PhysicalContainerImage build output, retrying reconciliation later", "Image", outputImage, "Error", runtimeErr)
				setPhysicalContainerImageRuntimeUnhealthy(data)
				return
			}
			log.Error(inspectErr, "Failed to inspect PhysicalContainerImage build output", "Image", outputImage)
			data.state = physicalContainerImageStateBuildFailed
			data.failureMessage = fmt.Sprintf("Failed to inspect image build output: %v", inspectErr)
			return
		}
	}
	buildContext.Labels = append(buildContext.Labels, commonapi.Label{Key: physicalContainerImageBuildInputsLabel, Value: buildInputs})

	iidFile, openErr := usvc_io.EnsureEmptyTempFile(physicalContainerImageIDFileName(image), osutil.PermissionOnlyOwnerReadWrite)
	if openErr != nil {
		log.Error(openErr, "Failed to create PhysicalContainerImage build image ID file", "Image", outputImage)
		data.state = physicalContainerImageStateBuildFailed
		data.failureMessage = fmt.Sprintf("Failed to create image ID file: %v", openErr)
		return
	}
	iidFileName := iidFile.Name()
	defer func() {
		removeErr := os.Remove(iidFileName)
		if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			log.Error(removeErr, "Failed to remove PhysicalContainerImage build image ID file", "Path", iidFileName)
		}
	}()
	closeErr := iidFile.Close()
	if closeErr != nil {
		log.Error(closeErr, "Failed to close PhysicalContainerImage build image ID file", "Image", outputImage)
		data.state = physicalContainerImageStateBuildFailed
		data.failureMessage = fmt.Sprintf("Failed to close image ID file: %v", closeErr)
		return
	}

	buildErr := r.orchestrator.BuildImage(ctx, containers.BuildImageOptions{
		IidFile:               iidFileName,
		ContainerBuildContext: v2BuildContextToContainerBuildContext(buildContext),
		StreamCommandOptions:  data.startupStreams(),
	})
	if buildErr != nil {
		if runtimeErr := r.containerRuntimeUnhealthyError(ctx, buildErr); runtimeErr != nil {
			log.V(1).Info("Container runtime became unhealthy while building PhysicalContainerImage, retrying reconciliation later", "Image", outputImage, "Error", runtimeErr)
			setPhysicalContainerImageRuntimeUnhealthy(data)
			return
		}
		log.Error(buildErr, "Failed to build PhysicalContainerImage", "Image", outputImage)
		data.state = physicalContainerImageStateBuildFailed
		data.failureMessage = fmt.Sprintf("Failed to build image: %v", buildErr)
		return
	}

	imageID, readErr := readPhysicalContainerImageIDFile(iidFileName)
	if readErr != nil {
		log.Error(readErr, "Failed to read PhysicalContainerImage build image ID", "Image", outputImage)
		if errors.Is(readErr, errPhysicalContainerImageIDMissing) {

			data.state = physicalContainerImageStateBuildResultMissing
		} else {

			data.state = physicalContainerImageStateBuildFailed
		}
		data.failureMessage = fmt.Sprintf("Failed to read image ID: %v", readErr)
		return
	}

	data.state = physicalContainerImageStateBuilt
	data.imageID = imageID
	data.failureMessage = ""
}

func (r *PhysicalContainerImageReconciler) resolvePhysicalContainerImageBuildBaseImages(
	ctx context.Context,
	image *apiv2.PhysicalContainerImage,
	data *physicalContainerImageData,
	baseImages []string,
	streams containers.StreamCommandOptions,
	log logr.Logger,
) ([]physicalContainerImageBaseImageIdentity, error) {
	sortedBaseImages := slices.Clone(baseImages)
	slices.Sort(sortedBaseImages)
	resolvedBaseImages := make([]physicalContainerImageBaseImageIdentity, 0, len(sortedBaseImages))
	for _, baseImage := range sortedBaseImages {
		inspectedImage, resolveErr := r.resolvePhysicalContainerImageBuildBaseImage(ctx, image, data, baseImage, streams, log)
		if resolveErr != nil {
			return nil, resolveErr
		}

		baseImageIdentity := inspectedImage.Digest
		if baseImageIdentity == "" {
			baseImageIdentity = inspectedImage.Id
		}
		if baseImageIdentity == "" {
			return nil, fmt.Errorf("base image %q has no immutable identity", baseImage)
		}
		resolvedBaseImages = append(resolvedBaseImages, physicalContainerImageBaseImageIdentity{
			Image:    baseImage,
			Identity: baseImageIdentity,
		})
	}
	return resolvedBaseImages, nil
}

func (r *PhysicalContainerImageReconciler) resolvePhysicalContainerImageBuildBaseImage(
	ctx context.Context,
	image *apiv2.PhysicalContainerImage,
	data *physicalContainerImageData,
	baseImage string,
	streams containers.StreamCommandOptions,
	log logr.Logger,
) (*containers.InspectedImage, error) {
	pullPolicy := image.Spec.Image.PullPolicy
	if pullPolicy == apiv2.PullPolicyNever {
		inspectedImage, inspectErr := r.inspectSourceImage(ctx, data, baseImage, true, log)
		if inspectErr == nil {
			return inspectedImage, nil
		}
		if !errors.Is(inspectErr, containers.ErrNotFound) {
			if runtimeErr := r.containerRuntimeUnhealthyError(ctx, inspectErr); runtimeErr != nil {
				return nil, runtimeErr
			}
			return nil, fmt.Errorf("inspect base image %q: %w", baseImage, inspectErr)
		}
		return nil, fmt.Errorf("base image %q is not available locally: %w", baseImage, inspectErr)
	}

	pulledImageID, pullErr := r.pullPhysicalContainerImageWithRetry(ctx, image, data, baseImage, streams, log)
	if pullErr == nil && pulledImageID != "" {
		inspectedImage, inspectErr := r.inspectSourceImage(ctx, data, pulledImageID, true, log)
		if inspectErr != nil {
			if runtimeErr := r.containerRuntimeUnhealthyError(ctx, inspectErr); runtimeErr != nil {
				return nil, runtimeErr
			}
			return nil, fmt.Errorf("inspect pulled base image %q: %w", baseImage, inspectErr)
		}
		return inspectedImage, nil
	}

	if pullErr != nil {
		return nil, fmt.Errorf("pull base image %q: %w", baseImage, pullErr)
	}
	return nil, fmt.Errorf("pull base image %q: %w", baseImage, errPhysicalContainerImageIDMissing)
}

// pulledImageInspectionError retains a successfully pulled reference whose identity could not be verified.
type pulledImageInspectionError struct {
	reference string
	cause     error
}

func (failure *pulledImageInspectionError) Error() string {
	return fmt.Sprintf("inspect pulled image %q: %v", failure.reference, failure.cause)
}

func (failure *pulledImageInspectionError) Unwrap() error {
	return failure.cause
}

// pullPhysicalContainerImageWithRetry returns a verified image ID, never an unresolved reference.
// Inspection failure after successful acquisition returns pulledImageInspectionError with the retained reference.
func (r *PhysicalContainerImageReconciler) pullPhysicalContainerImageWithRetry(
	ctx context.Context,
	image *apiv2.PhysicalContainerImage,
	data *physicalContainerImageData,
	imageReference string,
	streams containers.StreamCommandOptions,
	log logr.Logger,
) (string, error) {
	if r.config.StateStore == nil {
		return "", fmt.Errorf("image pull state store is not configured")
	}
	leaseKey := imagePullLeaseKey(imageReference)
	var resultID string
	leaseErr := r.config.StateStore.WithResourceLease(ctx, leaseKey, r.config.ResourceLeaseOwner,
		resourceLeaseRevalidationInterval, func(leaseCtx context.Context, _ *statestore.ResourceLease) error {
			log.V(1).Info("Acquired image pull lease", "Image", imageReference)
			policy := image.Spec.Image.PullPolicy
			if policy == "" || policy == apiv2.PullPolicyMissing {
				available, inspectErr := r.inspectSourceImage(leaseCtx, data, imageReference, false, log)
				if inspectErr == nil {
					resultID = available.Id
					log.V(1).Info("Using locally available image", "Image", imageReference, "ImageID", resultID)
					return nil
				}
				if !errors.Is(inspectErr, containers.ErrNotFound) {
					return inspectErr
				}
			}
			attempt := 0
			pulledReference, pullErr := resiliency.RetryGet(leaseCtx, imagePullBackoff(image), func() (string, error) {
				runtimeStatus := r.orchestrator.CheckStatus(leaseCtx, containers.CachedRuntimeStatusAllowed)
				if !runtimeStatus.IsHealthy() {
					return "", resiliency.Permanent(physicalContainerRuntimeUnhealthyError(runtimeStatus))
				}
				attempt++
				reference, attemptErr := r.orchestrator.PullImage(leaseCtx, containers.PullImageOptions{
					Image: imageReference, StreamCommandOptions: streams,
				})
				if attemptErr != nil {
					if runtimeErr := r.containerRuntimeUnhealthyError(leaseCtx, attemptErr); runtimeErr != nil {
						return "", resiliency.Permanent(runtimeErr)
					}
					log.V(1).Info("PhysicalContainerImage pull attempt failed", "Image", imageReference, "Attempt", attempt, "Error", attemptErr)
				}
				return reference, attemptErr
			})
			if pullErr == nil && pulledReference != "" {
				inspected, inspectErr := inspectContainerImage(leaseCtx, r.orchestrator, pulledReference)
				if inspectErr != nil {
					pullErr = &pulledImageInspectionError{reference: pulledReference, cause: inspectErr}
				} else {
					resultID = inspected.Id
				}
			}
			if policy == apiv2.PullPolicyBestEffort && (pullErr != nil || resultID == "") && leaseCtx.Err() == nil {
				available, inspectErr := r.inspectSourceImage(leaseCtx, data, imageReference, false, log)
				if inspectErr == nil {
					log.V(1).Info("Using local image after unsuccessful best-effort pull", "Image", imageReference, "PullError", pullErr)
					resultID = available.Id
					return nil
				}
				return errors.Join(pullErr, inspectErr)
			}
			return pullErr
		}, statestore.ExclusiveResourceLease)
	if errors.Is(leaseErr, statestore.ErrResourceLeaseHeld) {
		logResourceLeaseHeld(log, leaseErr, leaseKey.GetLeaseKey(), "Image pull lease is held, retrying reconciliation")
	}
	return resultID, leaseErr
}

type imagePullLeaseKey string

func (key imagePullLeaseKey) GetLeaseKey() string {
	return "image-pulls/" + containers.ImageReferenceWithDefaultTag(string(key))
}

func (r *PhysicalContainerImageReconciler) containerRuntimeUnhealthyError(
	ctx context.Context,
	operationErr error,
) error {
	if errors.Is(operationErr, containers.ErrRuntimeNotHealthy) {
		return operationErr
	}
	runtimeStatus := r.orchestrator.CheckStatus(ctx, containers.IgnoreCachedRuntimeStatus)
	if runtimeStatus.IsHealthy() {
		return nil
	}

	return errors.Join(operationErr, physicalContainerRuntimeUnhealthyError(runtimeStatus))
}

func physicalContainerRuntimeUnhealthyError(runtimeStatus containers.ContainerRuntimeStatus) error {
	if runtimeStatus.Error != "" {
		return fmt.Errorf("%w: %s", containers.ErrRuntimeNotHealthy, runtimeStatus.Error)
	}
	return containers.ErrRuntimeNotHealthy
}

func setPhysicalContainerImageRuntimeUnhealthy(
	data *physicalContainerImageData,
) {
	data.state = physicalContainerImageStateResolve
	data.failureMessage = "Container runtime is not healthy."
	data.retryAfter = time.Time{}
}

func (r *PhysicalContainerImageReconciler) queuePhysicalContainerImageDataResult(
	image *apiv2.PhysicalContainerImage,
	stateKey physicalContainerImageDataStateKey,
	result *physicalContainerImageData,
) {
	result.workInProgress = false

	result.operation = nil
	queued := r.imageData.QueueDeferredOpForStateKey(image.NamespacedName(), stateKey, func(name types.NamespacedName, currentStateKey physicalContainerImageDataStateKey, _ *apiv2.PhysicalContainerImage) {
		_ = r.imageData.Update(name, currentStateKey, result)
	})
	if queued {
		r.ScheduleReconciliation(image.NamespacedName())
		return
	}
	// The image state was discarded while this operation ran; captures are per image UID, so no live state shares them.
	if result.startupStdout != nil {
		enqueueCaptureFileCleanup(r.outputCleanupQueue,
			r.Log.WithValues("PhysicalContainerImage", image.NamespacedName()), result.startupStdout, result.startupStderr)
	}
}

func readPhysicalContainerImageIDFile(name string) (string, error) {
	file, openErr := usvc_io.OpenFileReadOnly(name)
	if openErr != nil {
		return "", fmt.Errorf("open image ID file: %w", openErr)
	}

	contents, readErr := stdio.ReadAll(file)
	closeErr := file.Close()
	if readErr != nil {
		return "", fmt.Errorf("read image ID file: %w", readErr)
	}
	if closeErr != nil {
		return "", fmt.Errorf("close image ID file: %w", closeErr)
	}

	imageID := strings.TrimSpace(string(contents))
	if imageID == "" {
		return "", errPhysicalContainerImageIDMissing
	}
	return imageID, nil
}

var errPhysicalContainerImageInspectionExhausted = errors.New("image inspection retry limit exceeded")

func (r *PhysicalContainerImageReconciler) inspectSourceImage(
	ctx context.Context, data *physicalContainerImageData, image string, retryNotFound bool, log logr.Logger,
) (*containers.InspectedImage, error) {
	return resiliency.RetryGet(ctx, backoff.NewConstantBackOff(imageInspectionRetryInterval), func() (*containers.InspectedImage, error) {
		inspected, inspectErr := r.inspectSourceImageOnce(ctx, data, image, retryNotFound)
		if inspectErr == nil {
			return inspected, nil
		}
		if ctx.Err() != nil || errors.Is(inspectErr, containers.ErrRuntimeNotHealthy) ||
			errors.Is(inspectErr, errPhysicalContainerImageInspectionExhausted) ||
			(errors.Is(inspectErr, containers.ErrNotFound) && !retryNotFound) {
			return nil, resiliency.Permanent(inspectErr)
		}
		log.V(1).Info("Image inspection failed, retrying", "Image", image, "Attempt", data.inspectionFailures, "Error", inspectErr)
		return inspected, inspectErr
	})
}

func (r *PhysicalContainerImageReconciler) inspectSourceImageOnce(
	ctx context.Context, data *physicalContainerImageData, image string, countNotFound bool,
) (*containers.InspectedImage, error) {
	inspected, inspectErr := inspectContainerImageOnce(ctx, r.orchestrator, image)
	if inspectErr == nil {
		data.inspectionFailures, data.inspectionFailureReason = 0, ""
		return inspected, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(inspectErr, containers.ErrRuntimeNotHealthy) || (errors.Is(inspectErr, containers.ErrNotFound) && !countNotFound) {
		return nil, inspectErr
	}
	data.inspectionFailures++
	if data.inspectionFailures > imageInspectionRetryLimit {
		data.inspectionFailureReason = apiv2.PhysicalContainerImageReasonRuntimeImageInspectFailed
		if errors.Is(inspectErr, containers.ErrNotFound) {
			data.inspectionFailureReason = apiv2.PhysicalContainerImageReasonLocalImageNotFound
		}
		return nil, fmt.Errorf("inspect image %q failed after %d attempts: %w",
			image, data.inspectionFailures, errors.Join(errPhysicalContainerImageInspectionExhausted, inspectErr))
	}
	return nil, inspectErr
}

func physicalContainerImageOutputTag(image *apiv2.PhysicalContainerImage) string {
	if image.Spec.Image.Image != "" {
		return image.Spec.Image.Image
	}
	if image.Spec.Image.Build != nil && len(image.Spec.Image.Build.Tags) > 0 {
		return image.Spec.Image.Build.Tags[0]
	}

	uid := "latest"
	if image.UID != "" {
		uid = string(image.UID)
	}
	return fmt.Sprintf("dcp-v2-%s-%s:%s", image.Namespace, image.Name, uid)
}

func physicalContainerImageIDFileName(image *apiv2.PhysicalContainerImage) string {
	identifier := string(image.UID)
	if identifier == "" {
		identifier = image.NamespacedName().String()
	}
	return fmt.Sprintf("pci_iid_%s", MakeValidLabelValue(identifier))
}

func physicalContainerImageBuildTags(tags []string, outputImage string) []string {
	if len(tags) == 0 {
		return []string{outputImage}
	}
	if tags[0] == outputImage {
		return tags
	}

	buildTags := make([]string, 0, len(tags)+1)
	buildTags = append(buildTags, outputImage)
	for _, tag := range tags {
		if tag != outputImage {
			buildTags = append(buildTags, tag)
		}
	}
	return buildTags
}

func setPhysicalContainerImageTags(image *apiv2.PhysicalContainerImage, tags []string) objectChange {
	if slices.Equal(image.Status.Tags, tags) {
		return noChange
	}
	image.Status.Tags = append([]string{}, tags...)
	return statusChanged
}

func v2BuildContextToContainerBuildContext(build *apiv2.ContainerBuildContext) *containers.ContainerBuildContext {
	if build == nil {
		return nil
	}

	return &containers.ContainerBuildContext{
		Context: build.Context,
		Digest:  build.Digest,
		ContextArchive: func() *containers.ContainerBuildContextArchive {
			if build.ContextArchive == nil {
				return nil
			}
			return &containers.ContainerBuildContextArchive{
				Source:      build.ContextArchive.Source,
				SHA256:      build.ContextArchive.SHA256,
				RawContents: build.ContextArchive.RawContents,
			}
		}(),
		Dockerfile: build.Dockerfile,
		Tags:       build.Tags,
		Args:       build.Args,
		Secrets: dcpslices.Map[containers.ContainerBuildSecret](build.Secrets, func(secret apiv2.ContainerBuildSecret) containers.ContainerBuildSecret {
			return containers.ContainerBuildSecret{
				Type:   containers.BuildSecretType(secret.Type),
				ID:     secret.ID,
				Source: secret.Source,
				Value:  secret.Value,
			}
		}),
		Stage:    build.Stage,
		Labels:   v2LabelsToMap(build.Labels),
		Platform: build.Platform,
	}
}
