/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package controllers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
)

// projectAdapterTracker records the owned PhysicalProcess that tracks one registered host debug adapter execution.
type projectAdapterTracker struct {
	// uid identifies the created PhysicalProcess; it is empty until its creation is confirmed.
	uid types.UID
	// pid identifies the adapter process in messages.
	pid int64
	// untracked reports that the Project does not stop the adapter: its PhysicalProcess never acted because its namespace
	// began terminating, or the adapter was registered too late to be tracked and the API server could not confirm its
	// termination.
	untracked bool
	// rootExited reports that the PhysicalProcess observed the adapter process exit; the API server finishes the adapter's
	// execution once it has stopped the adapter's descendants.
	rootExited bool
	// warning reports unconfirmed termination or descendant cleanup, retained after the PhysicalProcess is removed.
	warning string
}

func projectAdapterPhysicalPrefix(resource *apiv2.ProjectProcess) string {
	return apiv2.DebugAdapterPhysicalProcessName(resource.UID, "")
}

// trackProjectAdapters keeps an owned, PID-adopting PhysicalProcess for every host debug adapter registered while the
// Project runs, so that its controller confirms the adapter's termination, requests that they stop when stop is set, and
// removes those whose adapter has exited. Once stop or deletion is requested, no adapter is registered and none is newly
// tracked; the API server keeps an idle shared adapter only while this Project tracks it, and otherwise stops it when its
// last stream ends, so an untracked adapter, or one whose PhysicalProcess observed it exit while the API server still
// stops its descendants, is waited for until its execution finishes or reports unconfirmed termination, which is
// reported as a warning. It reports
// whether no adapter remains tracked and, if some do, a message describing the wait. A non-nil error means the
// observation is incomplete and must be retried.
func (r *ProjectProcessReconciler) trackProjectAdapters(
	ctx context.Context, resource *apiv2.ProjectProcess, data *projectProcessData, stop bool, log logr.Logger,
) (bool, string, error) {
	if data.adapters == nil {
		data.adapters = make(map[string]projectAdapterTracker)
	}
	var children apiv2.PhysicalProcessList
	listErr := r.List(ctx, &children, ctrl_client.InNamespace(resource.Namespace),
		ctrl_client.MatchingFields{projectProcessOwnerUIDField: string(resource.UID)})
	if listErr != nil {
		return false, "", fmt.Errorf("list debug adapter physical processes: %w", listErr)
	}
	if resolveErr := resolveUnobservedLogicalChildren(ctx, r.NoCacheClient, resource, data.unobservedChildren, &children.Items); resolveErr != nil {
		return false, "", fmt.Errorf("resolve debug adapter physical processes: %w", resolveErr)
	}
	observed := make(map[string]*apiv2.PhysicalProcess)
	for index := range children.Items {
		child := &children.Items[index]
		if metav1.IsControlledBy(child, resource) {
			observed[strings.TrimPrefix(child.Name, projectAdapterPhysicalPrefix(resource))] = child
		}
	}

	var trackingErr error
	// stoppingExecutions counts adapter executions that no PhysicalProcess tracks and the API server is still stopping.
	stoppingExecutions := 0
	if resource.Status.Debug != nil {
		creating := resource.DeletionTimestamp.IsZero() && !resource.Spec.Stop
		for _, execution := range resource.Status.Debug.Executions {
			// A finish time confirms termination; container executions and failed launches have no host process identity.
			if observed[execution.ID] != nil || !execution.FinishedAt.IsZero() || execution.PID == nil || execution.IdentityTimestamp.IsZero() {
				continue
			}
			tracker, tracked := data.adapters[execution.ID]
			if tracked && (creating || !tracker.rootExited) {
				continue
			}
			if !creating {
				// Once stop or deletion is requested no adapter is newly tracked, and the API server stops an untracked
				// adapter when its last stream ends, finishing its execution only once its descendants are stopped; an
				// unfinished Failed execution reports that it could not confirm the termination, which nothing retries.
				if execution.Phase != apiv2.ProjectDebugPhaseFailed {
					stoppingExecutions++
					continue
				}
				if tracker.warning == "" {
					message := "The debug adapter's termination could not be confirmed."
					if ready := apimeta.FindStatusCondition(execution.Conditions, string(apiv2.ConditionReady)); ready != nil && ready.Message != "" {
						message = ready.Message
					}
					tracker.warning = fmt.Sprintf("Termination of debug adapter process %d could not be confirmed: %s", *execution.PID, message)
				}
				tracker.pid, tracker.untracked, tracker.rootExited = *execution.PID, true, false
				data.adapters[execution.ID] = tracker
				continue
			}
			physical, createErr := r.createProjectAdapterProcess(ctx, resource, data, execution)
			if createErr != nil {
				trackingErr = errors.Join(trackingErr, createErr)
				continue
			}
			observed[execution.ID] = physical
		}
	}

	var waits []string
	for _, executionID := range slices.Sorted(maps.Keys(observed)) {
		physical := observed[executionID]
		tracker := data.adapters[executionID]
		if tracker.uid == "" {
			tracker.uid = physical.UID
		}
		if physical.Spec.PID != nil {
			tracker.pid = *physical.Spec.PID
		}
		// The logical hold is released once the PhysicalProcess controller finishes with a deleted PhysicalProcess, which
		// can remain while other finalizers are pending.
		holdRequired := physical.DeletionTimestamp.IsZero() || hasFinalizer(physical, physicalProcessFinalizer)
		if physical.UID != tracker.uid || (holdRequired && !hasFinalizer(physical, LogicalPhysicalHoldFinalizer)) {
			trackingErr = errors.Join(trackingErr, fmt.Errorf("debug adapter physical process %q has a different UID or no logical hold", physical.NamespacedName()))
			continue
		}
		ready := apimeta.FindStatusCondition(physical.Status.Conditions, string(apiv2.ConditionReady))
		switch physical.Status.Phase {
		case apiv2.PhysicalProcessPhaseExited:
			if physicalProcessReportsDescendantCleanupUnconfirmed(physical) {
				tracker.warning = fmt.Sprintf("Debug adapter process %d exited, but cleanup of its descendant processes could not be confirmed: %s",
					tracker.pid, ready.Message)
			}
			tracker.rootExited = true
			data.adapters[executionID] = tracker
			trackingErr = errors.Join(trackingErr, releaseProjectAdapterProcess(ctx, r.Client, physical))
		case apiv2.PhysicalProcessPhaseFailed:
			message := physicalStatusMessage("PhysicalProcess", physical.Status.Conditions)
			tracker.warning = fmt.Sprintf("Termination of debug adapter process %d could not be confirmed: %s", tracker.pid, message)
			data.adapters[executionID] = tracker
			trackingErr = errors.Join(trackingErr, releaseProjectAdapterProcess(ctx, r.Client, physical))
		case apiv2.PhysicalProcessPhasePending:
			if ready != nil && ready.Reason == string(apiv2.PhysicalResourceReasonNamespaceTerminating) {
				// A PhysicalProcess that has not resolved its process before its namespace began terminating never acts,
				// and namespace cleanup deletes it only after this Project is gone. The API server retains only adapters
				// whose PhysicalProcess adopted them, so it stops this adapter when its last stream ends or when it shuts
				// down, with dcpproc as the backstop.
				if !tracker.untracked {
					tracker.untracked = true
					tracker.warning = fmt.Sprintf("Debug adapter process %d could not be tracked for termination: %s", tracker.pid, ready.Message)
				}
				data.adapters[executionID] = tracker
				trackingErr = errors.Join(trackingErr, releaseProjectAdapterProcess(ctx, r.Client, physical))
				break
			}
			fallthrough
		default:
			data.adapters[executionID] = tracker
			if stop {
				trackingErr = errors.Join(trackingErr, requestPhysicalStop(ctx, r.Client, physical, log))
			}
			if ready != nil && ready.Reason == string(apiv2.PhysicalProcessReasonStopFailed) && ready.Message != "" {
				waits = append(waits, fmt.Sprintf("Debug adapter process %d: %s", tracker.pid, ready.Message))
			}
		}
	}
	// A tracker is kept while its PhysicalProcess exists, while its execution has not finished, so the adapter is not
	// tracked again, or while it carries a warning that no other status reports.
	unfinished := make(map[string]bool)
	if resource.Status.Debug != nil {
		for _, execution := range resource.Status.Debug.Executions {
			if execution.FinishedAt.IsZero() {
				unfinished[execution.ID] = true
			}
		}
	}
	maps.DeleteFunc(data.adapters, func(executionID string, tracker projectAdapterTracker) bool {
		return tracker.warning == "" && observed[executionID] == nil && !unfinished[executionID]
	})
	if len(observed) == 0 && stoppingExecutions == 0 {
		return trackingErr == nil, "", trackingErr
	}
	if len(waits) == 0 {
		return false, "Waiting for debug adapters to stop.", trackingErr
	}
	return false, strings.Join(waits, " "), trackingErr
}

// createProjectAdapterProcess declares the owned PhysicalProcess that adopts a registered host debug adapter process.
func (r *ProjectProcessReconciler) createProjectAdapterProcess(
	ctx context.Context, resource *apiv2.ProjectProcess, data *projectProcessData, execution apiv2.ProjectDebugExecutionStatus,
) (*apiv2.PhysicalProcess, error) {
	pid := *execution.PID
	physical := &apiv2.PhysicalProcess{
		ObjectMeta: metav1.ObjectMeta{Name: apiv2.DebugAdapterPhysicalProcessName(resource.UID, execution.ID), Namespace: resource.Namespace},
		Spec:       apiv2.PhysicalProcessSpec{PID: &pid, IdentityTimestamp: execution.IdentityTimestamp},
	}
	var uid types.UID
	declared, createErr := createPhysicalResource(ctx, r.Client, r.NoCacheClient, resource, physical, &uid, &data.unobservedChildren,
		func(existing *apiv2.PhysicalProcess) error {
			if existing.Spec.PID == nil || *existing.Spec.PID != pid || !osutil.MicroEqual(existing.Spec.IdentityTimestamp, execution.IdentityTimestamp) {
				return fmt.Errorf("physical process %q tracks a different process", existing.NamespacedName())
			}
			return nil
		})
	if uid != "" {
		data.adapters[execution.ID] = projectAdapterTracker{uid: uid, pid: pid}
	}
	if createErr != nil {
		return nil, fmt.Errorf("create debug adapter physical process for process %d: %w", pid, createErr)
	}
	return declared, nil
}

// releaseProjectAdapterProcess removes the PhysicalProcess of an adapter that has exited, releasing the logical hold
// once its controller has finished with it.
func releaseProjectAdapterProcess(ctx context.Context, client ctrl_client.Client, physical *apiv2.PhysicalProcess) error {
	if physical.DeletionTimestamp.IsZero() {
		return deleteLogicalPhysicalResource(ctx, client, physical)
	}
	if hasFinalizer(physical, physicalProcessFinalizer) {
		return nil
	}
	if releaseErr := ReleaseLogicalPhysicalHoldFinalizer(ctx, client, physical); releaseErr != nil && !apierrors.IsNotFound(releaseErr) {
		return fmt.Errorf("release debug adapter physical process: %w", releaseErr)
	}
	return nil
}

// withAdapterWarnings appends to a status message the warnings of debug adapters whose termination or descendant
// cleanup could not be confirmed, because neither their pruned executions nor their removed PhysicalProcesses report it.
func (data *projectProcessData) withAdapterWarnings(message string) string {
	trackers := slices.SortedFunc(maps.Values(data.adapters), func(first, second projectAdapterTracker) int {
		return cmp.Compare(first.pid, second.pid)
	})
	warnings := []string{}
	if message != "" {
		warnings = append(warnings, message)
	}
	for _, tracker := range trackers {
		if tracker.warning != "" {
			warnings = append(warnings, tracker.warning)
		}
	}
	return strings.Join(warnings, " ")
}

func registeredProjectProcess(entry apiv2.ProjectDebugProcessStatus) (process.ProcessHandle, error) {
	if entry.ContainerID != "" || entry.TrackingError != "" || entry.PID == nil || entry.IdentityTimestamp.IsZero() {
		return process.ProcessHandle{}, fmt.Errorf("local process identity is unconfirmed")
	}
	pid, pidErr := process.Int64_ToPidT(*entry.PID)
	if pidErr != nil {
		return process.ProcessHandle{}, pidErr
	}
	handle := process.NewHandle(pid, entry.IdentityTimestamp.Time)
	return handle, handle.Validate()
}

// observeProjectProcesses checks liveness of registered local debug targets and reports whether any remain active.
func observeProjectProcesses(executor process.Executor, status *apiv2.ProjectCommonStatus, data *projectProcessData, log logr.Logger) bool {
	active := false
	if data.processes == nil {
		data.processes = make(map[process.ProcessHandle]apiv2.ProjectDebugProcessObservation)
	}
	if status.Debug == nil {
		return false
	}
	registeredHandles := make(map[process.ProcessHandle]bool, len(data.processes))
	for _, session := range status.Debug.Sessions {
		for _, registered := range session.Processes {
			handle, handleErr := registeredProjectProcess(registered)
			if handleErr != nil {
				continue
			}
			registeredHandles[handle] = true
			current := data.processes[handle]
			if current.Phase == apiv2.ProjectDebugProcessExited {
				// A confirmed exit is final; inspecting again could observe an unrelated process reusing the PID.
				continue
			}
			runningErr := executor.CheckProcessRunning(handle)
			switch {
			case runningErr == nil:
				current.Phase, current.Message = apiv2.ProjectDebugProcessRunning, ""
				active = true
			case process.IsProcessGoneErr(runningErr):
				current.Phase, current.Message = apiv2.ProjectDebugProcessExited, ""
				if current.FinishedAt.IsZero() {
					current.FinishedAt = metav1.NowMicro()
				}
			default:
				if current.Message != runningErr.Error() {
					log.Error(runningErr, "Failed to observe Project target process", "PID", handle.Pid)
				}
				current.Phase, current.Message = apiv2.ProjectDebugProcessUnknown, runningErr.Error()
				active = true
			}
			data.processes[handle] = current
		}
	}
	// Pruned debug history takes its registrations with it, so their observations are no longer needed.
	maps.DeleteFunc(data.processes, func(handle process.ProcessHandle, _ apiv2.ProjectDebugProcessObservation) bool {
		return !registeredHandles[handle]
	})
	return active
}

func projectProcessObservations(
	status *apiv2.ProjectCommonStatus, processes map[process.ProcessHandle]apiv2.ProjectDebugProcessObservation,
) objectChange {
	if status.Debug == nil {
		return noChange
	}
	change := noChange
	for sessionIndex := range status.Debug.Sessions {
		session := &status.Debug.Sessions[sessionIndex]
		for processIndex := range session.Processes {
			registered := &session.Processes[processIndex]
			handle, handleErr := registeredProjectProcess(*registered)
			observation := apiv2.ProjectDebugProcessObservation{}
			if handleErr != nil {
				observation.Phase = apiv2.ProjectDebugProcessUnknown
				observation.Message = registered.TrackingError
				if observation.Message == "" {
					observation.Message = handleErr.Error()
				}
			} else if observed, found := processes[handle]; found {
				observation = observed
			} else {
				continue
			}
			change |= setValue(&registered.Observation.Phase, observation.Phase)
			change |= setTimestamp(&registered.Observation.FinishedAt, observation.FinishedAt)
			change |= setValue(&registered.Observation.Message, observation.Message)
		}
	}
	return change
}
