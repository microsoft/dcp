/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package projectdebug

import (
	"context"
	"fmt"
	"slices"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/dap"
	"github.com/microsoft/dcp/pkg/process"
)

func (writer *projectDebugStatusWriter) updateProgress(ctx context.Context, name types.NamespacedName, uid types.UID,
	sessionID string, progress *apiv2.ProjectDebugSessionProgress,
) (apiv2.ProjectObject, error) {
	snapshot := progress.DeepCopy()
	return writer.mutate(ctx, name, uid, func(project apiv2.ProjectObject) error {
		if project.GetProjectStatus().Debug == nil {
			return fmt.Errorf("debug session %q is not registered", sessionID)
		}
		index := slices.IndexFunc(project.GetProjectStatus().Debug.Sessions, func(session apiv2.ProjectDebugSessionStatus) bool {
			return session.ID == sessionID
		})
		if index < 0 {
			return fmt.Errorf("debug session %q is not registered", sessionID)
		}
		session := &project.GetProjectStatus().Debug.Sessions[index]
		session.Progress = snapshot.DeepCopy()
		applyProjectDebugSessionProgress(session, project.GetGeneration())
		recordClientSession(project.GetProjectStatus().Debug, session)
		return nil
	})
}

func applyProjectDebugSessionProgress(session *apiv2.ProjectDebugSessionStatus, generation int64) {
	if session.Progress == nil || session.Phase == apiv2.ProjectDebugPhaseExited || session.Phase == apiv2.ProjectDebugPhaseFailed {
		return
	}
	progress := session.Progress
	ready := progress.Phase == apiv2.ProjectDebugConnectionConnected &&
		progress.InitializeRequested && (progress.AdapterInitialized || progress.LaunchSucceeded || progress.AttachSucceeded)
	reason, message := "DAPInitializationPending", "Both streams are connected; waiting for DAP initialization."
	switch progress.Phase {
	case apiv2.ProjectDebugConnectionTerminating:
		reason, message = "SessionTerminating", "Debug session termination has started."
	case apiv2.ProjectDebugConnectionDisconnected:
		reason, message = "StreamDisconnected", "A debug stream has disconnected."
	default:
		if ready && progress.AdapterInitialized {
			reason, message = "DAPInitialized", "Client initialization and adapter initialized event have been observed."
		} else if ready && progress.LaunchSucceeded {
			reason, message = "LaunchSucceeded", "Client initialization and a successful adapter launch response have been observed."
		} else if ready {
			reason, message = "AttachSucceeded", "Client initialization and a successful adapter attach response have been observed."
		}
	}
	if progress.Message != "" {
		message = progress.Message
	}
	apimeta.SetStatusCondition(&session.Conditions, debugCondition(reason, message, ready, generation))
}

func (runtime *projectDebugRuntime) publishProgress(project apiv2.ProjectObject, sessionID string, state dap.SessionState) error {
	var phase apiv2.ProjectDebugConnectionPhase
	switch state.Phase {
	case dap.ConnectionConnected:
		phase = apiv2.ProjectDebugConnectionConnected
	case dap.ConnectionTerminating:
		phase = apiv2.ProjectDebugConnectionTerminating
	case dap.ConnectionDisconnected:
		phase = apiv2.ProjectDebugConnectionDisconnected
	default:
		return fmt.Errorf("invalid bridge connection phase %d", state.Phase)
	}
	progress := &apiv2.ProjectDebugSessionProgress{
		Phase: phase, StreamsConnected: state.StreamsConnected, InitializeRequested: state.InitializeRequested,
		LaunchRequested: state.LaunchRequested, LaunchSucceeded: state.LaunchSucceeded, AttachRequested: state.AttachRequested, AttachSucceeded: state.AttachSucceeded, AdapterInitialized: state.AdapterInitialized,
		ProcessReported: state.ProcessReported, ClientTerminating: state.ClientTerminating, AdapterTerminating: state.AdapterTerminating,
		ResourceTerminating: state.ResourceTerminating, DebuggeeExited: state.DebuggeeExited, DebuggeeExitCode: state.DebuggeeExitCode,
		ClientDisconnected: state.ClientDisconnected, AdapterDisconnected: state.AdapterDisconnected,
		ClientDisconnectMessage: state.ClientDisconnectMessage, AdapterDisconnectMessage: state.AdapterDisconnectMessage, Message: state.Message,
	}
	ctx, cancel := process.WithDetachedStopTimeout(runtime.ctx)
	defer cancel()
	_, updateErr := runtime.writer.updateProgress(ctx, project.NamespacedName(), project.GetUID(), sessionID, progress)
	return updateErr
}
