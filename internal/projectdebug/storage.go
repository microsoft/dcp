/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

// Package projectdebug serves Project debug sessions and owns host adapter execution.
package projectdebug

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/gorilla/websocket"
	tiltapiserver "github.com/tilt-dev/tilt-apiserver/pkg/server/apiserver"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metainternal "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	requestinfo "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/generic"
	"k8s.io/apiserver/pkg/registry/rest"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/dap"
	"github.com/microsoft/dcp/pkg/kubeconfig"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/randdata"
)

const DCP_DEBUG_SESSION_TOKEN = "DCP_DEBUG_SESSION_TOKEN"

type projectDebugStorage struct {
	parent                rest.StandardStorage
	namespaces            rest.Getter
	physicalProcesses     rest.Getter
	runtime               *projectDebugRuntime
	ctx                   context.Context
	cancel                context.CancelFunc
	mu                    sync.Mutex
	active                sync.WaitGroup
	destroy               sync.Once
	secureTokenConfigured bool
	debugSessionToken     string
}

// Configure registers debug serving for each Project kind and isolates API-owned status observations.
// A ParameterCodec that is already configured must use config.ExtraConfig.Scheme to decode debug options.
func Configure(config *tiltapiserver.Config, ctx context.Context, log logr.Logger) error {
	if conversionErr := apiv2.RegisterProjectDebugOptionsConversions(config.ExtraConfig.Scheme); conversionErr != nil {
		return conversionErr
	}
	if config.ExtraConfig.ParameterCodec == nil {
		// The default codec only knows metav1 types, so it cannot decode debug options.
		config.ExtraConfig.ParameterCodec = runtime.NewParameterCodec(config.ExtraConfig.Scheme)
	}
	for _, prototype := range []apiv2.ProjectObject{&apiv2.ProjectProcess{}, &apiv2.ProjectContainer{}} {
		if configureErr := configureProjectKind(config, ctx, prototype, log); configureErr != nil {
			return configureErr
		}
	}
	return nil
}

func configureProjectKind(config *tiltapiserver.Config, ctx context.Context, prototype apiv2.ProjectObject, log logr.Logger) error {
	writer := &projectDebugStatusWriter{prototype: prototype}
	if statusErr := configureProjectDebugStatus(config, writer); statusErr != nil {
		return statusErr
	}
	projectGVR := prototype.GetGroupVersionResource()
	parentProvider := config.ExtraConfig.APIs[projectGVR]
	namespaceProvider := config.ExtraConfig.APIs[(&apiv2.Namespace{}).GetGroupVersionResource()]
	physicalProcessProvider := config.ExtraConfig.APIs[(&apiv2.PhysicalProcess{}).GetGroupVersionResource()]
	if parentProvider == nil || namespaceProvider == nil || physicalProcessProvider == nil {
		return fmt.Errorf("project debug serving requires project, namespace and physical process storage")
	}
	debugGVR := projectGVR
	debugGVR.Resource += "/" + apiv2.DebugSubresourceName
	config.ExtraConfig.APIs[debugGVR] = func(scheme *runtime.Scheme, getter generic.RESTOptionsGetter) (rest.Storage, error) {
		parent, parentErr := parentProvider(scheme, getter)
		if parentErr != nil {
			return nil, parentErr
		}
		namespaces, namespaceErr := namespaceProvider(scheme, getter)
		if namespaceErr != nil {
			return nil, namespaceErr
		}
		physicalProcesses, physicalProcessErr := physicalProcessProvider(scheme, getter)
		if physicalProcessErr != nil {
			return nil, physicalProcessErr
		}
		parentStore, parentOK := parent.(rest.StandardStorage)
		namespaceStore, namespaceOK := namespaces.(rest.Getter)
		physicalProcessStore, physicalProcessOK := physicalProcesses.(rest.Getter)
		if !parentOK || !namespaceOK || !physicalProcessOK {
			return nil, fmt.Errorf("project debug serving requires standard parent storage and namespace and physical process getters")
		}
		return newProjectDebugStorage(ctx, parentStore, namespaceStore, physicalProcessStore, writer, process.NewOSExecutor(log), log), nil
	}
	return nil
}

func newProjectDebugStorage(
	ctx context.Context, parent rest.StandardStorage, namespaces, physicalProcesses rest.Getter,
	writer *projectDebugStatusWriter, executor process.Executor, log logr.Logger,
) *projectDebugStorage {
	lifetime, cancel := context.WithCancel(ctx)
	storage := &projectDebugStorage{
		parent: parent, namespaces: namespaces, physicalProcesses: physicalProcesses, ctx: lifetime, cancel: cancel,
		runtime:               newProjectDebugRuntime(lifetime, executor, writer, log),
		secureTokenConfigured: os.Getenv(kubeconfig.DCP_SECURE_TOKEN) != "",
		debugSessionToken:     os.Getenv(DCP_DEBUG_SESSION_TOKEN),
	}
	storage.runtime.adapterRetainable = storage.adapterRetainable
	context.AfterFunc(ctx, storage.Destroy)
	return storage
}

// adapterRetainable reports whether the Project tracks a host debug adapter execution for termination through its
// controlled PhysicalProcess, which has adopted the adapter process, and neither stop or deletion of the Project nor
// termination of its namespace was requested. A PhysicalProcess that has not adopted its process yet would never do so
// once its namespace begins terminating, leaving the adapter untracked.
func (storage *projectDebugStorage) adapterRetainable(name types.NamespacedName, uid types.UID, executionID string, pid process.Pid_t) bool {
	// The in-memory stores fail only when the object is gone or the server is stopping, neither of which permits retention.
	readCtx := context.WithoutCancel(storage.ctx)
	namespacedCtx := requestinfo.WithNamespace(readCtx, name.Namespace)
	current, getErr := storage.parent.Get(namespacedCtx, name.Name, &metav1.GetOptions{})
	if getErr != nil {
		return false
	}
	project := current.(apiv2.ProjectObject)
	if project.GetUID() != uid || !project.GetDeletionTimestamp().IsZero() || project.GetProjectSpec().Stop {
		return false
	}
	namespace, namespaceErr := storage.namespaces.Get(readCtx, name.Namespace, &metav1.GetOptions{})
	if namespaceErr != nil {
		return false
	}
	if currentNamespace := namespace.(*apiv2.Namespace); !currentNamespace.DeletionTimestamp.IsZero() ||
		currentNamespace.Status.Phase == apiv2.NamespacePhaseTerminating {
		return false
	}
	current, trackerErr := storage.physicalProcesses.Get(namespacedCtx, apiv2.DebugAdapterPhysicalProcessName(uid, executionID), &metav1.GetOptions{})
	if trackerErr != nil {
		return false
	}
	tracker := current.(*apiv2.PhysicalProcess)
	return tracker.DeletionTimestamp.IsZero() && metav1.IsControlledBy(tracker, project) &&
		tracker.Spec.PID != nil && *tracker.Spec.PID == int64(pid) && tracker.Status.Phase == apiv2.PhysicalProcessPhaseRunning
}

func (storage *projectDebugStorage) New() runtime.Object {
	return storage.runtime.writer.prototype.DeepCopyObject()
}
func (*projectDebugStorage) NamespaceScoped() bool    { return true }
func (*projectDebugStorage) ConnectMethods() []string { return []string{http.MethodGet} }
func (*projectDebugStorage) NewConnectOptions() (runtime.Object, bool, string) {
	return &apiv2.ProjectDebugOptions{}, false, ""
}

func (storage *projectDebugStorage) Destroy() {
	storage.destroy.Do(func() {
		storage.mu.Lock()
		storage.cancel()
		storage.mu.Unlock()
		storage.active.Wait()
		storage.runtime.background.Wait()
		storage.runtime.executor.Dispose()
	})
}

func (storage *projectDebugStorage) Connect(
	ctx context.Context, name string, options runtime.Object, responder rest.Responder,
) (http.Handler, error) {
	debugOptions, validOptions := options.(*apiv2.ProjectDebugOptions)
	if !validOptions {
		return nil, apierrors.NewInternalError(fmt.Errorf("unexpected debug options type %T", options))
	}
	if optionsErr := debugOptions.Validate(); optionsErr != nil {
		return nil, apierrors.NewBadRequest(optionsErr.Error())
	}
	clientSessionID := debugOptions.ClientSessionID
	parent, getErr := storage.parent.Get(ctx, name, &metav1.GetOptions{})
	if getErr != nil {
		return nil, getErr
	}
	project := parent.(apiv2.ProjectObject)
	if admissionErr := debugProjectAdmission(project); admissionErr != nil {
		return nil, admissionErr
	}
	// Client session groups distinguish independent sessions that share one adapter instance; other transports give every
	// stream its own adapter.
	if clientSessionID != "" && project.GetDebugAdapter().EffectiveMode() != apiv2.DebugAdapterModeTCPConnectShared {
		return nil, apierrors.NewBadRequest("clientSessionID requires a tcp-connect-shared debug adapter, whose sessions share one adapter instance")
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		storage.serve(writer, request, project, clientSessionID, responder)
	}), nil
}

func debugProjectAdmission(project apiv2.ProjectObject) error {
	resource := project.GetGroupVersionResource().GroupResource()
	if project.GetDebugAdapter() == nil {
		return apierrors.NewBadRequest("project has no debugAdapter configuration")
	}
	if !project.GetDeletionTimestamp().IsZero() || project.GetProjectSpec().Stop {
		return apierrors.NewForbidden(resource, project.GetName(), dap.ErrShutdownRequested)
	}
	return nil
}

func validateDebugUpgrade(request *http.Request, resource schema.GroupResource) error {
	if !websocket.IsWebSocketUpgrade(request) || request.Header.Get("Sec-WebSocket-Version") != "13" {
		return apierrors.NewBadRequest("debug requires a WebSocket upgrade")
	}
	key, keyErr := base64.StdEncoding.DecodeString(request.Header.Get("Sec-WebSocket-Key"))
	if keyErr != nil || len(key) != 16 {
		return apierrors.NewBadRequest("invalid WebSocket key")
	}
	if origin := request.Header.Get("Origin"); origin != "" {
		location, originErr := url.Parse(origin)
		if originErr != nil || !strings.EqualFold(location.Host, request.Host) {
			return apierrors.NewForbidden(resource, "", fmt.Errorf("cross-origin debug request"))
		}
	}
	return nil
}

// exitedRunRetainsSessions reports whether established sessions continue after the run ends. ProjectProcess sessions
// own independent host adapters that end naturally or when the Project is stopped or deleted; containers end every
// session with their primary process.
func exitedRunRetainsSessions(project apiv2.ProjectObject) bool {
	_, isProcess := project.(*apiv2.ProjectProcess)
	return isProcess && project.GetProjectStatus().Phase == apiv2.ProjectPhaseExited
}

// validateDebugProjectSnapshot rejects a Project that cannot serve the session; an exited run admits only established
// sessions that it retains.
func validateDebugProjectSnapshot(selected, current apiv2.ProjectObject, established bool) error {
	resource := current.GetGroupVersionResource().GroupResource()
	if current.GetUID() != selected.GetUID() {
		return apierrors.NewConflict(resource, current.GetName(), fmt.Errorf("project identity changed"))
	}
	if admissionErr := debugProjectAdmission(current); admissionErr != nil {
		return admissionErr
	}
	if current.GetProjectStatus().Phase == apiv2.ProjectPhaseFailed {
		return apierrors.NewConflict(resource, current.GetName(), fmt.Errorf("project execution context failed"))
	}
	// The run has ended and cannot be resumed.
	if current.GetProjectStatus().Phase == apiv2.ProjectPhaseExited && !(established && exitedRunRetainsSessions(current)) {
		return apierrors.NewConflict(resource, current.GetName(), fmt.Errorf("project run has exited"))
	}
	selectedContainer, selectedIsContainer := selected.(*apiv2.ProjectContainer)
	currentContainer, currentIsContainer := current.(*apiv2.ProjectContainer)
	if selectedIsContainer != currentIsContainer {
		return apierrors.NewConflict(resource, current.GetName(), fmt.Errorf("project kind changed"))
	}
	if selectedIsContainer && selectedContainer.Status.ContainerID != "" &&
		(currentContainer.Status.ContainerID != selectedContainer.Status.ContainerID ||
			currentContainer.Status.ContainerRuntime != selectedContainer.Status.ContainerRuntime ||
			(selectedContainer.Status.DebugAdapterAddress != "" &&
				(currentContainer.Status.DebugAdapterAddress != selectedContainer.Status.DebugAdapterAddress ||
					currentContainer.Status.DebugAdapterPort != selectedContainer.Status.DebugAdapterPort))) {
		return apierrors.NewConflict(resource, current.GetName(), fmt.Errorf("prepared container identity changed"))
	}
	return nil
}

// monitor watches the parent for prerequisite changes and cancellation for the entire debug request.
// established reports whether the client stream has been upgraded; only established sessions may outlive the run.
func (storage *projectDebugStorage) monitor(
	ctx context.Context, selected apiv2.ProjectObject, ready chan<- apiv2.ProjectObject, established *atomic.Bool,
	cancel context.CancelCauseFunc,
) {
	namespaceSource, supportsWatch := storage.namespaces.(rest.Watcher)
	if !supportsWatch {
		cancel(fmt.Errorf("project debug serving requires namespace watch support"))
		return
	}
	namespaceWatch, namespaceWatchErr := namespaceSource.Watch(ctx, &metainternal.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", selected.GetNamespace()),
	})
	if namespaceWatchErr != nil {
		cancel(namespaceWatchErr)
		return
	}
	defer namespaceWatch.Stop()
	parentWatch, watchErr := storage.parent.Watch(requestinfo.WithNamespace(ctx, selected.GetNamespace()), &metainternal.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", selected.GetName()),
	})
	if watchErr != nil {
		cancel(watchErr)
		return
	}
	defer parentWatch.Stop()
	// Tilt registers each watch before its initial snapshot. Check only for a Project
	// that disappeared during subscription; readiness comes exclusively from watch objects.
	parent, getErr := storage.parent.Get(requestinfo.WithNamespace(ctx, selected.GetNamespace()), selected.GetName(), &metav1.GetOptions{})
	if getErr != nil {
		cancel(getErr)
		return
	}
	if parent.(apiv2.ProjectObject).GetUID() != selected.GetUID() {
		cancel(fmt.Errorf("project identity changed during watch subscription"))
		return
	}
	prepared := false
	var current apiv2.ProjectObject
	var namespace *apiv2.Namespace
	for {
		select {
		case <-ctx.Done():
			return
		case event, open := <-parentWatch.ResultChan():
			if !open {
				cancel(fmt.Errorf("project debug prerequisite watch closed"))
				return
			}
			if event.Type == watch.Error {
				cancel(apierrors.FromObject(event.Object))
				return
			}
			if event.Type == watch.Bookmark {
				continue
			}
			if event.Type != watch.Added && event.Type != watch.Modified && event.Type != watch.Deleted {
				cancel(fmt.Errorf("invalid Project watch event %q", event.Type))
				return
			}
			snapshot, valid := event.Object.(apiv2.ProjectObject)
			if !valid || snapshot.GetName() != selected.GetName() {
				cancel(fmt.Errorf("invalid Project watch snapshot"))
				return
			}
			// Tilt filters live watch events by name but not by namespace.
			if snapshot.GetNamespace() != selected.GetNamespace() {
				continue
			}
			if event.Type == watch.Deleted {
				cancel(errors.Join(dap.ErrShutdownRequested, fmt.Errorf("project was deleted")))
				return
			}
			if validationErr := validateDebugProjectSnapshot(selected, snapshot, established.Load()); validationErr != nil {
				if apierrors.IsForbidden(validationErr) || snapshot.GetProjectStatus().Phase == apiv2.ProjectPhaseExited {
					validationErr = errors.Join(dap.ErrShutdownRequested, validationErr)
				}
				cancel(validationErr)
				return
			}
			current = snapshot
		case event, open := <-namespaceWatch.ResultChan():
			if !open {
				cancel(fmt.Errorf("project debug namespace watch closed"))
				return
			}
			if event.Type == watch.Error {
				cancel(apierrors.FromObject(event.Object))
				return
			}
			if event.Type == watch.Bookmark {
				continue
			}
			if event.Type != watch.Added && event.Type != watch.Modified && event.Type != watch.Deleted {
				cancel(fmt.Errorf("invalid Namespace watch event %q", event.Type))
				return
			}
			snapshot, valid := event.Object.(*apiv2.Namespace)
			if !valid || snapshot.Name != selected.GetNamespace() {
				cancel(fmt.Errorf("invalid Namespace watch snapshot"))
				return
			}
			if event.Type == watch.Deleted || !snapshot.DeletionTimestamp.IsZero() ||
				snapshot.Status.Phase == apiv2.NamespacePhaseTerminating {
				cancel(errors.Join(dap.ErrShutdownRequested, fmt.Errorf("namespace is terminating")))
				return
			}
			if namespace != nil && namespace.UID != snapshot.UID {
				cancel(fmt.Errorf("namespace identity changed"))
				return
			}
			namespace = snapshot
		}
		isReady := false
		if current != nil && current.GetProjectSpec().ShouldStart() && namespace != nil && namespace.Status.Phase == apiv2.NamespacePhaseActive {
			currentStatus := current.GetProjectStatus()
			condition := apimeta.FindStatusCondition(currentStatus.Conditions, string(apiv2.ConditionReady))
			isReady = condition != nil && condition.Status == metav1.ConditionTrue &&
				condition.ObservedGeneration == current.GetGeneration()
			if isReady {
				isReady = (currentStatus.Phase == apiv2.ProjectPhaseReady && condition.Reason == string(apiv2.ProjectReasonPrepared)) ||
					(currentStatus.Phase == apiv2.ProjectPhaseActive && condition.Reason == string(apiv2.ProjectReasonDebugSessionsActive))
			}
		}
		if isReady && !prepared {
			prepared = true
			selected = current.DeepCopyObject().(apiv2.ProjectObject)
			ready <- selected
		} else if prepared && !isReady && !(established.Load() && exitedRunRetainsSessions(current)) {
			cancel(fmt.Errorf("project debug prerequisites are no longer available"))
			return
		}
	}
}

func (storage *projectDebugStorage) serve(
	writer http.ResponseWriter, request *http.Request, project apiv2.ProjectObject, clientSessionID string, responder rest.Responder,
) {
	if !storage.secureTokenConfigured && storage.debugSessionToken == "" {
		responder.Error(apierrors.NewForbidden(project.GetGroupVersionResource().GroupResource(), project.GetName(),
			fmt.Errorf("debug requires DCP_SECURE_TOKEN or DCP_DEBUG_SESSION_TOKEN configuration")))
		return
	}
	if storage.debugSessionToken != "" {
		tokens := request.Header.Values("X-DCP-Debug-Session-Token")
		if len(tokens) != 1 ||
			subtle.ConstantTimeCompare([]byte(tokens[0]), []byte(storage.debugSessionToken)) != 1 {
			responder.Error(apierrors.NewForbidden(project.GetGroupVersionResource().GroupResource(), project.GetName(),
				fmt.Errorf("invalid debug session token")))
			return
		}
	}
	if upgradeErr := validateDebugUpgrade(request, project.GetGroupVersionResource().GroupResource()); upgradeErr != nil {
		responder.Error(upgradeErr)
		return
	}
	storage.mu.Lock()
	if storage.ctx.Err() != nil {
		storage.mu.Unlock()
		responder.Error(apierrors.NewServiceUnavailable("debug server is stopping"))
		return
	}
	storage.active.Add(1)
	storage.mu.Unlock()
	defer storage.active.Done()
	ctx, cancel := context.WithCancelCause(request.Context())
	defer cancel(nil)
	stopServer := context.AfterFunc(storage.ctx, func() { cancel(fmt.Errorf("debug server is stopping")) })
	defer stopServer()
	// An admitted stream reserves the shared adapter it is about to join, such as a child of a session whose stream ends
	// before the child acquires it.
	unreserve := storage.runtime.reserve(project.NamespacedName(), project.GetUID())
	sessionID, idErr := randdata.MakeRandomString(16)
	if idErr != nil {
		if unreserveErr := unreserve(); unreserveErr != nil {
			storage.runtime.log.Error(unreserveErr, "Failed to release debug adapter reservation")
		}
		responder.Error(idErr)
		return
	}
	session := &apiv2.ProjectDebugSessionStatus{ID: string(sessionID), ClientSessionID: clientSessionID, Phase: apiv2.ProjectDebugPhasePending}
	if _, publishErr := storage.runtime.writer.update(ctx, project.NamespacedName(), project.GetUID(), nil, session); publishErr != nil {
		if unreserveErr := unreserve(); unreserveErr != nil {
			storage.runtime.log.Error(unreserveErr, "Failed to release debug adapter reservation")
		}
		responder.Error(publishErr)
		return
	}
	var sessionErr error
	defer func() {
		// The reservation is released before the session is reported finished, so an adapter that its release stops is
		// gone before the Project observes no active session.
		if unreserveErr := unreserve(); unreserveErr != nil {
			sessionErr = errors.Join(sessionErr, unreserveErr)
			storage.runtime.log.Error(unreserveErr, "Failed to release debug adapter reservation")
		}
		session.Phase, session.FinishedAt = apiv2.ProjectDebugPhaseExited, metav1.NowMicro()
		apimeta.SetStatusCondition(&session.Conditions, debugCondition("SessionClosed", "The debug session closed.", false, project.GetGeneration()))
		if sessionErr != nil {
			session.Phase = apiv2.ProjectDebugPhaseFailed
			apimeta.SetStatusCondition(&session.Conditions, debugCondition("SessionFailed", sessionErr.Error(), false, project.GetGeneration()))
		}
		if publishErr := storage.runtime.publish(project.NamespacedName(), project.GetUID(), nil, session); publishErr != nil {
			storage.runtime.log.Error(publishErr, "Failed to publish debug session completion")
		}
	}()
	ready := make(chan apiv2.ProjectObject, 1)
	var established atomic.Bool
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		storage.monitor(ctx, project, ready, &established, cancel)
	}()
	defer func() { cancel(nil); <-monitorDone }()
	var prepared apiv2.ProjectObject
	select {
	case prepared = <-ready:
	case <-ctx.Done():
		sessionErr = context.Cause(ctx)
		var statusErr *apierrors.StatusError
		if errors.As(sessionErr, &statusErr) {
			responder.Error(statusErr)
		} else {
			responder.Error(sessionErr)
		}
		return
	}
	project = prepared
	setupCtx, setupCancel := context.WithTimeout(ctx, project.GetDebugAdapterConnectionTimeout())
	execution, transport, release, acquireErr := storage.runtime.acquire(setupCtx, project)
	setupCancel()
	unreserveErr := unreserve()
	if unreserveErr != nil {
		sessionErr = errors.Join(sessionErr, unreserveErr)
		storage.runtime.log.Error(unreserveErr, "Failed to release debug adapter reservation")
	}
	if acquireErr != nil {
		sessionErr = acquireErr
		var statusErr *apierrors.StatusError
		if ctx.Err() != nil {
			// The monitor or server ended the request during setup; report why, as the prerequisite wait does.
			sessionErr = context.Cause(ctx)
			if errors.As(sessionErr, &statusErr) {
				responder.Error(statusErr)
			} else {
				responder.Error(sessionErr)
			}
		} else if errors.Is(acquireErr, context.DeadlineExceeded) {
			responder.Error(apierrors.NewTimeoutError("debug adapter transport setup timed out", 0))
		} else if errors.As(acquireErr, &statusErr) {
			responder.Error(statusErr)
		} else {
			responder.Error(apierrors.NewInternalError(acquireErr))
		}
		// The reservation's release can stop an unused adapter, so its failure stays part of the session result.
		sessionErr = errors.Join(sessionErr, unreserveErr)
		return
	}
	transport = bufferProjectDebugTransport(transport)
	stopOutputFailure := context.AfterFunc(transport.failure, func() {
		cancel(fmt.Errorf("debug adapter output failed: %w", context.Cause(transport.failure)))
	})
	defer stopOutputFailure()
	defer func() {
		if closeErr := transport.Close(); closeErr != nil {
			storage.runtime.log.Error(closeErr, "Failed to close debug adapter transport")
		}
		if releaseErr := release(); releaseErr != nil {
			sessionErr = errors.Join(sessionErr, releaseErr)
			storage.runtime.log.Error(releaseErr, "Failed to release debug adapter execution")
		}
	}()
	session.ExecutionID = execution.status.ID
	apimeta.SetStatusCondition(&session.Conditions, debugCondition("ClientConnectionPending", "The adapter transport is connected; waiting for the client stream.", false, project.GetGeneration()))
	if _, publishErr := storage.runtime.writer.update(ctx, project.NamespacedName(), project.GetUID(), nil, session); publishErr != nil {
		sessionErr = publishErr
		responder.Error(publishErr)
		return
	}
	upgrader := websocket.Upgrader{Subprotocols: []string{"dap"}}
	connection, upgradeErr := upgrader.Upgrade(writer, request, nil)
	if upgradeErr != nil {
		sessionErr = upgradeErr
		return
	}
	defer connection.Close()
	established.Store(true)
	connection.SetReadLimit(dap.MaxFramedMessageSize)
	session.Phase = apiv2.ProjectDebugPhaseRunning
	apimeta.SetStatusCondition(&session.Conditions, debugCondition("DAPInitializationPending", "Both streams are connected; waiting for DAP initialization.", false, project.GetGeneration()))
	if _, publishErr := storage.runtime.writer.update(ctx, project.NamespacedName(), project.GetUID(), nil, session); publishErr != nil {
		sessionErr = publishErr
		return
	}
	stream := &debugWebSocketStream{connection: connection}
	closeClient := func() error {
		// The bridge closes the client stream when the session ends; a close frame lets the client distinguish that from a dropped connection.
		_ = connection.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(100*time.Millisecond))
		return connection.Close()
	}
	sessionErr = dap.Bridge(ctx,
		&debugDAPTransport{reader: bufio.NewReader(stream), writer: stream, close: closeClient},
		&debugDAPTransport{reader: bufio.NewReader(transport), writer: transport, close: transport.Close},
		execution.done, transport.readDone, apiv2.ProjectDebugShutdownGrace, func(direction dap.Direction, message dap.Message) (func() error, error) {
			if direction != dap.AdapterToClient {
				return nil, nil
			}
			return storage.runtime.observeProcessMessage(project, session.ID, message)
		}, func(state dap.SessionState) error {
			return storage.runtime.publishProgress(project, session.ID, state)
		})
	if ctx.Err() != nil && !errors.Is(context.Cause(ctx), dap.ErrShutdownRequested) {
		sessionErr = errors.Join(sessionErr, context.Cause(ctx))
	}
}

var _ rest.Storage = (*projectDebugStorage)(nil)
var _ rest.Connecter = (*projectDebugStorage)(nil)
var _ rest.Scoper = (*projectDebugStorage)(nil)
