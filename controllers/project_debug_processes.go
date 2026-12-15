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
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/dcpproc"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
)

// projectAdapterTermination records a Project's termination of one recorded host debug adapter process.
type projectAdapterTermination struct {
	// inProgress reports that a queued stop has not reported its outcome yet.
	inProgress bool
	// confirmed reports that the adapter process is gone; it is never stopped again, because its PID may be reused.
	confirmed bool
	// cleanupWarning reports that the adapter process is gone, but cleanup of its descendants could not be confirmed.
	cleanupWarning string
	// message describes the last failed stop attempt.
	message string
	// retryAfter delays the next stop attempt after a failure.
	retryAfter time.Time
}

// terminateProjectAdapters stops the recorded host debug adapters whose termination is unconfirmed and reports whether
// none remains, with a message describing the wait. Callers wait for debug sessions to end first, so sessions can
// disconnect gracefully, and no new adapter can be recorded once stop or deletion has begun.
func (r *ProjectProcessReconciler) terminateProjectAdapters(
	resource *apiv2.ProjectProcess, data *projectProcessData, log logr.Logger,
) (bool, string) {
	if data.adapters == nil {
		data.adapters = make(map[process.ProcessHandle]projectAdapterTermination)
	}
	// A finish time confirms termination; container executions and failed launches have no host process identity.
	var unfinished []process.ProcessHandle
	if resource.Status.Debug != nil {
		for _, execution := range resource.Status.Debug.Executions {
			if !execution.FinishedAt.IsZero() || execution.PID == nil || execution.IdentityTimestamp.IsZero() {
				continue
			}
			pid, pidErr := process.Int64_ToPidT(*execution.PID)
			if pidErr != nil {
				continue
			}
			handle := process.NewHandle(pid, execution.IdentityTimestamp.Time)
			if handle.Validate() == nil {
				unfinished = append(unfinished, handle)
			}
		}
	}

	terminated := true
	for handle, termination := range data.adapters {
		switch {
		case termination.inProgress:
			// The adapter's finish time is recorded once its root exits, while the queued stop may still be stopping its
			// descendants, so the stop must settle regardless of the recorded execution.
			terminated = false
		case !termination.confirmed && !slices.Contains(unfinished, handle):
			// The adapter exited after a failed stop attempt, before a retry ran, so its descendants were not stopped.
			data.adapters[handle] = projectAdapterTermination{confirmed: true, cleanupWarning: adapterExitedAfterFailedStop(handle)}
		}
	}

	var failures []string
	for _, handle := range unfinished {
		termination := data.adapters[handle]
		if termination.confirmed {
			continue
		}
		terminated = false
		if termination.message != "" {
			failures = append(failures, termination.message)
		}
		if termination.inProgress || time.Now().Before(termination.retryAfter) {
			continue
		}
		name, uid := resource.NamespacedName(), resource.UID
		enqueueErr := r.operationQueue.Enqueue(func(operationCtx context.Context) {
			r.stopProjectAdapter(operationCtx, name, uid, handle, log)
		})
		if enqueueErr != nil {
			log.Error(enqueueErr, "Failed to queue debug adapter termination", "PID", handle.Pid)
			continue
		}
		termination.inProgress = true
		data.adapters[handle] = termination
	}
	if terminated {
		return true, ""
	}
	if len(failures) > 0 {
		return false, strings.Join(failures, " ")
	}
	return false, "Waiting for debug adapters to stop."
}

// adapterExitedAfterFailedStop describes an adapter whose root exited after a failed stop attempt, which leaves its
// descendants unidentifiable and their cleanup unconfirmed.
func adapterExitedAfterFailedStop(handle process.ProcessHandle) string {
	return fmt.Sprintf("Debug adapter process %d exited after a failed stop attempt, so cleanup of its descendant processes could not be confirmed.",
		handle.Pid)
}

// adapterRetryPending reports whether a failed debug adapter termination is waiting out its retry backoff.
func (data *projectProcessData) adapterRetryPending() bool {
	for _, termination := range data.adapters {
		if !termination.inProgress && !termination.confirmed && time.Now().Before(termination.retryAfter) {
			return true
		}
	}
	return false
}

// withAdapterCleanupWarnings appends to a stop outcome message the warnings of terminated debug adapters whose
// descendant cleanup could not be confirmed, because their executions no longer report it once pruned.
func (data *projectProcessData) withAdapterCleanupWarnings(message string) string {
	handles := slices.SortedFunc(maps.Keys(data.adapters), func(first, second process.ProcessHandle) int {
		return cmp.Compare(first.Pid, second.Pid)
	})
	warnings := []string{message}
	for _, handle := range handles {
		if warning := data.adapters[handle].cleanupWarning; warning != "" {
			warnings = append(warnings, warning)
		}
	}
	return strings.Join(warnings, " ")
}

// stopProjectAdapter stops a recorded host debug adapter process tree and queues the outcome for reconciliation.
func (r *ProjectProcessReconciler) stopProjectAdapter(
	ctx context.Context, name types.NamespacedName, uid types.UID, handle process.ProcessHandle, log logr.Logger,
) {
	var stopErr error
	if osutil.IsWindows() {
		// Windows stops through an out-of-process monitor so it can attach to the adapter's console.
		cleanupCtx, cleanupCancel := process.WithDetachedMonitoredProcessStopTimeout(ctx)
		defer cleanupCancel()
		stopErr = dcpproc.StopProcessTree(cleanupCtx, r.processExecutor, handle, log)
	} else {
		cleanupCtx, cleanupCancel := process.WithDetachedStopTimeout(ctx)
		defer cleanupCancel()
		stopErr = r.processExecutor.StopProcess(cleanupCtx, handle)
	}
	termination := projectAdapterTermination{confirmed: true}
	runningErr := r.processExecutor.CheckProcessRunning(handle)
	if !process.IsProcessGoneErr(runningErr) {
		terminationErr := errors.Join(stopErr, runningErr, fmt.Errorf("adapter termination could not be confirmed"))
		log.Error(terminationErr, "Failed to stop debug adapter", "PID", handle.Pid)
		termination = projectAdapterTermination{
			message:    fmt.Sprintf("Failed to stop debug adapter process %d: %v", handle.Pid, terminationErr),
			retryAfter: time.Now().Add(r.ReconciliationDelay(LongDelay)),
		}
	} else if stopErr != nil && !process.IsProcessGoneErr(stopErr) {
		// The root exited, but the tree stop failed or timed out, so its descendants may still be running.
		log.Info("Debug adapter exited, but descendant cleanup could not be confirmed", "PID", handle.Pid, "Error", stopErr.Error())
		termination.cleanupWarning = fmt.Sprintf("Debug adapter process %d exited, but cleanup of its descendant processes could not be confirmed: %v",
			handle.Pid, stopErr)
	}
	// A root that was already gone when this stop began no longer identifies its descendants.
	rootGoneBeforeStop := process.IsProcessGoneErr(stopErr)
	queued := r.projects.QueueDeferredOpForStateKey(name, uid, func(current types.NamespacedName, stateKey types.UID, _ *apiv2.ProjectProcess) {
		_, data := r.projects.BorrowByNamespacedName(current)
		if data == nil {
			return
		}
		updated := data.Clone()
		if updated.adapters == nil {
			updated.adapters = make(map[process.ProcessHandle]projectAdapterTermination)
		}
		// After a failed attempt, the root may have exited while its descendants survived, as PhysicalProcess assumes.
		if previous := updated.adapters[handle]; termination.confirmed && termination.cleanupWarning == "" &&
			previous.message != "" && rootGoneBeforeStop {
			termination.cleanupWarning = adapterExitedAfterFailedStop(handle)
		}
		updated.adapters[handle] = termination
		_ = r.projects.Update(current, stateKey, updated)
	})
	if queued {
		r.ScheduleReconciliation(name)
	}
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
