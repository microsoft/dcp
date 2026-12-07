/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package projectdebug

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/dap"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/randdata"
	"github.com/microsoft/dcp/pkg/resiliency"
)

func (writer *projectDebugStatusWriter) registerProcess(
	ctx context.Context, name types.NamespacedName, uid types.UID, sessionID string, registration *apiv2.ProjectDebugProcessStatus,
) (apiv2.ProjectObject, error) {
	snapshot := registration.DeepCopy()
	if snapshot != nil && snapshot.ID == "" {
		return nil, fmt.Errorf("process registration ID is required")
	}
	return writer.mutate(ctx, name, uid, func(project apiv2.ProjectObject) error {
		if project.GetProjectStatus().Debug == nil {
			return fmt.Errorf("debug session %q is not registered", sessionID)
		}
		index := slices.IndexFunc(project.GetProjectStatus().Debug.Sessions, func(session apiv2.ProjectDebugSessionStatus) bool { return session.ID == sessionID })
		if index < 0 {
			return fmt.Errorf("debug session %q is not registered", sessionID)
		}
		session := &project.GetProjectStatus().Debug.Sessions[index]
		if snapshot != nil {
			for _, existing := range session.Processes {
				if sameProcessRegistration(existing, *snapshot) {
					return nil
				}
			}
			entry := snapshot.DeepCopy()
			entry.Observation = apiv2.ProjectDebugProcessObservation{}
			session.Processes = append(session.Processes, *entry)
		}
		session.ProcessTrackingUnconfirmed, session.ProcessTrackingMessage = false, ""
		if len(session.Processes) == 0 {
			session.ProcessTrackingUnconfirmed = true
			session.ProcessTrackingMessage = "The adapter has not reported a usable local target process identity."
		}
		for _, registered := range session.Processes {
			if registered.TrackingError != "" {
				session.ProcessTrackingUnconfirmed = true
				session.ProcessTrackingMessage = registered.TrackingError
				break
			}
		}
		return nil
	})
}

// sameProcessRegistration reports whether a new registration repeats an existing report of the same process.
// Registrations with captured identities match on that identity, so a reused PID remains a separate process; reports
// without one, including all container targets, match on every adapter-reported detail.
func sameProcessRegistration(existing, registration apiv2.ProjectDebugProcessStatus) bool {
	if existing.ID == registration.ID {
		return true
	}
	if existing.Attached != registration.Attached || existing.ContainerID != registration.ContainerID ||
		(existing.PID == nil) != (registration.PID == nil) || (existing.PID != nil && *existing.PID != *registration.PID) {
		return false
	}
	if existing.IdentityTimestamp.IsZero() || registration.IdentityTimestamp.IsZero() {
		return existing.IdentityTimestamp.IsZero() && registration.IdentityTimestamp.IsZero() && existing.Name == registration.Name
	}
	return osutil.MicroEqual(existing.IdentityTimestamp, registration.IdentityTimestamp)
}

// observeProcessMessage records debug targets from adapter messages. Observation is best-effort: a field it cannot
// decode is treated as absent, so a malformed message is forwarded without ending the session. Only failures to
// publish the observation are returned.
func (runtime *projectDebugRuntime) observeProcessMessage(project apiv2.ProjectObject, sessionID string, message dap.Message) error {
	var kind, event, command string
	var success bool
	_ = json.Unmarshal(message["type"], &kind)
	if kind == "response" {
		_ = json.Unmarshal(message["command"], &command)
		_ = json.Unmarshal(message["success"], &success)
		if (command != "launch" && command != "attach") || !success {
			return nil
		}
		// A launch without a usable target registration is reported as unconfirmed tracking.
		return runtime.publishProcess(project, sessionID, nil)
	}
	if kind != "event" {
		return nil
	}
	_ = json.Unmarshal(message["event"], &event)
	if event != "process" {
		return nil
	}
	var body struct {
		Name        string `json:"name"`
		PID         *int64 `json:"systemProcessId"`
		Local       *bool  `json:"isLocalProcess"`
		StartMethod string `json:"startMethod"`
	}
	if decodeErr := json.Unmarshal(message["body"], &body); decodeErr != nil {
		runtime.log.Info("Ignoring a DAP process event that could not be decoded; the debug target is not tracked",
			"Project", project.NamespacedName(), "Session", sessionID, "Error", decodeErr.Error())
		return nil
	}
	id, idErr := randdata.MakeRandomString(16)
	if idErr != nil {
		return fmt.Errorf("create process registration identity: %w", idErr)
	}
	entry := &apiv2.ProjectDebugProcessStatus{ID: string(id), Name: body.Name, PID: body.PID}
	entry.Attached = body.StartMethod == "attach" || body.StartMethod == "attachForSuspendedLaunch"
	container, isContainer := project.(*apiv2.ProjectContainer)
	switch {
	case isContainer:
		entry.ContainerID = container.Status.ContainerID
		entry.TrackingError = "Container-scoped target identity and liveness are unconfirmed."
	case body.Local != nil && !*body.Local:
		entry.TrackingError = "The adapter reported a non-local target; host process tracking is unconfirmed."
	case body.PID == nil:
		entry.TrackingError = "The adapter did not report a target PID; tracking is unconfirmed."
	default:
		pid, pidErr := process.Int64_ToPidT(*body.PID)
		if pidErr != nil {
			entry.TrackingError = fmt.Sprintf("Target PID is invalid; tracking is unconfirmed: %v", pidErr)
		} else {
			captured, captureErr := runtime.executor.FindProcessHandle(pid)
			if captureErr != nil {
				entry.TrackingError = fmt.Sprintf("Target process identity is unavailable; tracking is unconfirmed: %v", captureErr)
			} else {
				entry.IdentityTimestamp = metav1.NewMicroTime(captured.IdentityTime)
			}
		}
	}
	if entry.TrackingError != "" {
		runtime.log.Info("Debug target tracking is unconfirmed", "Project", project.NamespacedName(), "Session", sessionID, "Reason", entry.TrackingError)
	}
	return runtime.publishProcess(project, sessionID, entry)
}

func (runtime *projectDebugRuntime) publishProcess(project apiv2.ProjectObject, sessionID string, entry *apiv2.ProjectDebugProcessStatus) error {
	ctx, cancel := process.WithDetachedStopTimeout(runtime.ctx)
	defer cancel()
	return resiliency.RetryExponential(ctx, func() error {
		_, updateErr := runtime.writer.registerProcess(ctx, project.NamespacedName(), project.GetUID(), sessionID, entry)
		if apierrors.IsNotFound(updateErr) || apierrors.IsConflict(updateErr) || apierrors.IsForbidden(updateErr) {
			return resiliency.Permanent(updateErr)
		}
		return updateErr
	})
}
