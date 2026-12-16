/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package controllers

import (
	"fmt"
	"maps"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/pkg/process"
)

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
