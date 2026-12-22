/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package projectdebug

import (
	"context"
	"fmt"
	"slices"

	tiltapiserver "github.com/tilt-dev/tilt-apiserver/pkg/server/apiserver"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	requestinfo "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/generic"
	"k8s.io/apiserver/pkg/registry/rest"

	apiv2 "github.com/microsoft/dcp/api/v2"
)

// projectDebugStatusWriter publishes API-owned observations through the shared status store.
type projectDebugStatusWriter struct {
	// prototype identifies the Project kind whose status this writer updates.
	prototype apiv2.ProjectObject
	storage   rest.Updater
}

func configureProjectDebugStatus(config *tiltapiserver.Config, writer *projectDebugStatusWriter) error {
	gvr := writer.prototype.GetGroupVersionResource()
	gvr.Resource += "/status"
	provider, found := config.ExtraConfig.APIs[gvr]
	if !found || provider == nil {
		return fmt.Errorf("missing project status storage provider")
	}
	config.ExtraConfig.APIs[gvr] = func(scheme *runtime.Scheme, getter generic.RESTOptionsGetter) (rest.Storage, error) {
		inner, storageErr := provider(scheme, getter)
		if storageErr != nil {
			return nil, fmt.Errorf("create project status storage: %w", storageErr)
		}
		statusGetter, getterOK := inner.(rest.Getter)
		statusUpdater, updaterOK := inner.(rest.Updater)
		if !getterOK || !updaterOK {
			return nil, fmt.Errorf("project status storage does not support get and update: %T", inner)
		}
		writer.storage = statusUpdater
		return &projectControllerStatusStorage{Getter: statusGetter, Updater: statusUpdater}, nil
	}
	return nil
}

// projectControllerStatusStorage preserves API-owned observations on ordinary status updates and patches.
type projectControllerStatusStorage struct {
	rest.Getter
	rest.Updater
}

func (*projectControllerStatusStorage) Destroy() {}

func (storage *projectControllerStatusStorage) Update(
	ctx context.Context, name string, info rest.UpdatedObjectInfo,
	createValidation rest.ValidateObjectFunc, updateValidation rest.ValidateObjectUpdateFunc,
	forceAllowCreate bool, options *metav1.UpdateOptions,
) (runtime.Object, bool, error) {
	isolated := rest.WrapUpdatedObjectInfo(info, func(_ context.Context, proposed, current runtime.Object) (runtime.Object, error) {
		next := proposed.(apiv2.ProjectObject).GetProjectStatus()
		if current == nil {
			next.Debug = nil
			return proposed, nil
		}
		proposedDebug := next.Debug
		next.Debug = current.(apiv2.ProjectObject).GetProjectStatus().Debug.DeepCopy()
		if next.Debug != nil {
			if proposedDebug != nil {
				for sessionIndex := range next.Debug.Sessions {
					storedSession := &next.Debug.Sessions[sessionIndex]
					for _, proposedSession := range proposedDebug.Sessions {
						if proposedSession.ID != storedSession.ID {
							continue
						}
						for processIndex := range storedSession.Processes {
							storedProcess := &storedSession.Processes[processIndex]
							for _, proposedProcess := range proposedSession.Processes {
								if proposedProcess.ID == storedProcess.ID && proposedProcess.Observation.Phase != "" {
									storedProcess.Observation = proposedProcess.Observation
								}
							}
						}
					}
				}
			}
		}
		return proposed, nil
	})
	return storage.Updater.Update(ctx, name, isolated, createValidation, updateValidation, forceAllowCreate, options)
}

// update changes only the supplied execution/session entries, preserving sibling entries and application status.
func (writer *projectDebugStatusWriter) update(
	ctx context.Context, name types.NamespacedName, uid types.UID,
	execution *apiv2.ProjectDebugExecutionStatus, session *apiv2.ProjectDebugSessionStatus,
) (apiv2.ProjectObject, error) {
	if writer.storage == nil {
		return nil, fmt.Errorf("project debug status storage is not initialized")
	}
	if uid == "" || (execution == nil && session == nil) ||
		(execution != nil && execution.ID == "") || (session != nil && session.ID == "") {
		return nil, fmt.Errorf("project UID and debug entry identities are required")
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return nil, contextErr
	}
	// Storage can retry the transformation, so snapshot inputs before invoking it.
	executionSnapshot, sessionSnapshot := execution.DeepCopy(), session.DeepCopy()
	return writer.mutate(ctx, name, uid, func(project apiv2.ProjectObject) error {
		if project.GetProjectStatus().Debug == nil {
			project.GetProjectStatus().Debug = &apiv2.ProjectDebugStatus{}
		}
		debug := project.GetProjectStatus().Debug
		executionIndex, sessionIndex := -1, -1
		if executionSnapshot != nil {
			executionIndex = slices.IndexFunc(debug.Executions, func(entry apiv2.ProjectDebugExecutionStatus) bool { return entry.ID == executionSnapshot.ID })
		}
		if sessionSnapshot != nil {
			sessionIndex = slices.IndexFunc(debug.Sessions, func(entry apiv2.ProjectDebugSessionStatus) bool { return entry.ID == sessionSnapshot.ID })
		}
		if (!project.GetDeletionTimestamp().IsZero() || project.GetProjectSpec().Stop) &&
			((executionSnapshot != nil && executionIndex < 0) || (sessionSnapshot != nil && sessionIndex < 0)) {
			return apierrors.NewForbidden(project.GetGroupVersionResource().GroupResource(), name.Name, fmt.Errorf("cannot add debug entries to a stopping or deleting project"))
		}
		// Rejecting here, rather than after the session is recorded, keeps rejected streams out of the retained history.
		if sessionSnapshot != nil && sessionIndex < 0 && singleDebugSessionProject(project) && debugSessionClaimed(debug) {
			return singleDebugSessionError(project)
		}
		if sessionSnapshot != nil && sessionIndex < 0 && clientSessionEnded(project, sessionSnapshot.ClientSessionID) {
			return clientSessionEndedError(project, sessionSnapshot.ClientSessionID)
		}
		if executionSnapshot != nil {
			nextExecution := executionSnapshot.DeepCopy()
			if executionIndex < 0 {
				debug.Executions = append(debug.Executions, *nextExecution)
			} else {
				attributeProjectAdapterTermination(project, &debug.Executions[executionIndex], nextExecution)
				debug.Executions[executionIndex] = *nextExecution
			}
		}
		if sessionSnapshot != nil {
			nextSession := sessionSnapshot.DeepCopy()
			if sessionIndex < 0 {
				nextSession.Progress = nil
				nextSession.Processes = nil
				nextSession.ProcessTrackingUnconfirmed = false
				nextSession.ProcessTrackingMessage = ""
				debug.Sessions = append(debug.Sessions, *nextSession)
			} else {
				storedSession := &debug.Sessions[sessionIndex]
				nextSession.Progress = storedSession.Progress.DeepCopy()
				if storedSession.Phase == apiv2.ProjectDebugPhaseExited || storedSession.Phase == apiv2.ProjectDebugPhaseFailed {
					nextSession.Phase, nextSession.FinishedAt = storedSession.Phase, storedSession.FinishedAt
					nextSession.Conditions = slices.Clone(storedSession.Conditions)
				} else {
					applyProjectDebugSessionProgress(nextSession, project.GetGeneration())
					// Apply the resulting conditions to the stored ones so transition times change only with status.
					desired := nextSession.Conditions
					nextSession.Conditions = slices.Clone(storedSession.Conditions)
					for _, condition := range desired {
						condition.LastTransitionTime = metav1.Time{}
						apimeta.SetStatusCondition(&nextSession.Conditions, condition)
					}
				}
				nextSession.Processes = storedSession.Processes
				nextSession.ProcessTrackingUnconfirmed = storedSession.ProcessTrackingUnconfirmed
				nextSession.ProcessTrackingMessage = storedSession.ProcessTrackingMessage
				debug.Sessions[sessionIndex] = *nextSession
				recordClientSession(project, nextSession)
			}
		}
		pruneDebugHistory(debug)
		return nil
	})
}

// attributeProjectAdapterTermination records a running host adapter or attached container adapter command whose exit is
// recorded after its Project's stop or deletion was requested as stopped by DCP, however it exited, because Project
// reconciliation terminates them outside the runtime that observes their exit. A nonzero exit code it reports is then not
// an adapter failure.
func attributeProjectAdapterTermination(project apiv2.ProjectObject, stored, next *apiv2.ProjectDebugExecutionStatus) {
	if project.GetDeletionTimestamp().IsZero() && !project.GetProjectSpec().Stop {
		return
	}
	if stored.Phase != apiv2.ProjectDebugPhaseRunning || next.Phase != apiv2.ProjectDebugPhaseExited {
		return
	}
	ready := apimeta.FindStatusCondition(next.Conditions, string(apiv2.ConditionReady))
	if ready == nil || (ready.Reason != adapterExitedReason && ready.Reason != adapterExecExitedReason) {
		return
	}
	ready.Reason, ready.Message = adapterStoppedReason, "The adapter exited after its Project was stopped or deleted."
}

// recordClientSession starts the session's client session group when the session is the group's first stream to connect,
// and ends the group, recording the session's outcome, when the session is the group's last pending or running stream to
// end. An ended group does not start again. Only a ProjectProcess records its default group, which is its main session
// and whose end ends the run; a container's run ends with its primary adapter instead.
func recordClientSession(project apiv2.ProjectObject, session *apiv2.ProjectDebugSessionStatus) {
	if _, isProcess := project.(*apiv2.ProjectProcess); session.ClientSessionID == "" && !isProcess {
		return
	}
	debug := project.GetProjectStatus().Debug
	record := debug.ClientSession(session.ClientSessionID)
	if record == nil {
		if session.Progress == nil || !session.Progress.StreamsConnected {
			return
		}
		debug.ClientSessions = append(debug.ClientSessions, apiv2.ProjectDebugClientSessionStatus{
			ClientSessionID: session.ClientSessionID, Phase: apiv2.ProjectDebugPhaseRunning,
		})
		record = &debug.ClientSessions[len(debug.ClientSessions)-1]
	}
	if record.Phase != apiv2.ProjectDebugPhaseRunning || !debugSessionFinished(session) {
		return
	}
	// Pending streams keep the group alive, so a child session that is still connecting is not rejected as its parent ends.
	if slices.ContainsFunc(debug.Sessions, func(other apiv2.ProjectDebugSessionStatus) bool {
		return other.ClientSessionID == session.ClientSessionID && !debugSessionFinished(&other)
	}) {
		return
	}
	record.Phase, record.FinishedAt = session.Phase, session.FinishedAt
}

func debugSessionFinished(session *apiv2.ProjectDebugSessionStatus) bool {
	return session.Phase == apiv2.ProjectDebugPhaseExited || session.Phase == apiv2.ProjectDebugPhaseFailed
}

// clientSessionEnded reports whether the client session group has ended. Ending a ProjectProcess's default group, its main
// session, ends the run, so it admits no new streams even before the controller observes the end. A container records no
// default group, so its default-group streams are admitted until its run ends, unless it admits a single session.
func clientSessionEnded(project apiv2.ProjectObject, clientSessionID string) bool {
	record := project.GetProjectStatus().Debug.ClientSession(clientSessionID)
	return record != nil && record.Phase != apiv2.ProjectDebugPhaseRunning
}

// singleDebugSessionProject reports whether the Project admits only one debug session per run. A container's tcp-connect
// adapter is its primary process and publishes the container's only adapter port, so no second adapter can serve a session.
func singleDebugSessionProject(project apiv2.ProjectObject) bool {
	_, isContainer := project.(*apiv2.ProjectContainer)
	return isContainer && project.GetDebugAdapter() != nil && project.GetDebugAdapter().EffectiveMode() == apiv2.DebugAdapterModeTCPConnect
}

// debugSessionClaimed reports whether a session is pending or running, or a primary adapter has started the container.
func debugSessionClaimed(debug *apiv2.ProjectDebugStatus) bool {
	return slices.ContainsFunc(debug.Sessions, func(session apiv2.ProjectDebugSessionStatus) bool { return !debugSessionFinished(&session) }) ||
		slices.ContainsFunc(debug.Executions, func(execution apiv2.ProjectDebugExecutionStatus) bool { return execution.Primary })
}

func singleDebugSessionError(project apiv2.ProjectObject) error {
	return apierrors.NewConflict(project.GetGroupVersionResource().GroupResource(), project.GetName(),
		fmt.Errorf("a container tcp-connect debug adapter supports only one debug session"))
}

func clientSessionEndedError(project apiv2.ProjectObject, clientSessionID string) error {
	endedErr := fmt.Errorf("debug session %q has ended", clientSessionID)
	if clientSessionID == "" {
		endedErr = fmt.Errorf("the main debug session has ended")
	}
	return apierrors.NewConflict(project.GetGroupVersionResource().GroupResource(), project.GetName(), endedErr)
}

// pruneDebugHistory bounds finished history. It removes sessions that ended successfully, and removes successfully
// finished executions that are not a container's primary adapter, report neither a failed launch nor unconfirmed
// descendant cleanup, exited with code zero or were stopped by DCP, and that no remaining session references. Executions are kept while a
// session is still acquiring its adapter, because it may yet reference an execution that has already finished. Client
// session records are never pruned.
func pruneDebugHistory(debug *apiv2.ProjectDebugStatus) {
	debug.Sessions = slices.DeleteFunc(debug.Sessions, func(session apiv2.ProjectDebugSessionStatus) bool {
		return session.Phase == apiv2.ProjectDebugPhaseExited
	})
	referenced := make(map[string]bool, len(debug.Sessions))
	for _, session := range debug.Sessions {
		if session.Phase == apiv2.ProjectDebugPhasePending && session.ExecutionID == "" {
			return
		}
		referenced[session.ExecutionID] = true
	}
	debug.Executions = slices.DeleteFunc(debug.Executions, func(execution apiv2.ProjectDebugExecutionStatus) bool {
		if execution.Phase != apiv2.ProjectDebugPhaseExited || execution.Primary || referenced[execution.ID] {
			return false
		}
		// A container adapter that exited during failed setup stays Exited, because its termination is confirmed, but
		// no session references it; it is kept like a failure, as is a cleanup warning.
		ready := apimeta.FindStatusCondition(execution.Conditions, string(apiv2.ConditionReady))
		if ready != nil && (ready.Reason == string(apiv2.PhysicalProcessReasonLaunchFailed) ||
			ready.Reason == string(apiv2.PhysicalProcessReasonDescendantCleanupUnconfirmed)) {
			return false
		}
		// A nonzero exit code is a failure diagnostic unless DCP stopped the adapter, which can leave one on Windows. An
		// adapter that ended on its own without an exit code, such as one killed by a signal, is kept like a crash.
		return (execution.ExitCode != nil && *execution.ExitCode == 0) || (ready != nil && ready.Reason == adapterStoppedReason)
	})
}

func (writer *projectDebugStatusWriter) mutate(
	ctx context.Context, name types.NamespacedName, uid types.UID, mutate func(apiv2.ProjectObject) error,
) (apiv2.ProjectObject, error) {
	if writer.storage == nil || uid == "" {
		return nil, fmt.Errorf("project debug status storage and UID are required")
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return nil, contextErr
	}
	info := rest.DefaultUpdatedObjectInfo(nil, func(_ context.Context, _, current runtime.Object) (runtime.Object, error) {
		if current == nil {
			return nil, apierrors.NewNotFound(writer.prototype.GetGroupVersionResource().GroupResource(), name.Name)
		}
		project := current.(apiv2.ProjectObject).DeepCopyObject().(apiv2.ProjectObject)
		// A Project recreated under the same name is a different object; the one that owned this status is gone.
		if project.GetUID() != uid {
			return nil, apierrors.NewNotFound(project.GetGroupVersionResource().GroupResource(), name.Name)
		}
		if mutationErr := mutate(project); mutationErr != nil {
			return nil, mutationErr
		}
		return project, nil
	})
	updated, _, updateErr := writer.storage.Update(requestinfo.WithNamespace(ctx, name.Namespace), name.Name, info, nil, nil, false, &metav1.UpdateOptions{})
	if updateErr != nil {
		return nil, updateErr
	}
	return updated.(apiv2.ProjectObject), nil
}
