/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package controllers

import (
	"fmt"
	std_slices "slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/pkg/commonapi"
)

type physicalContainerDataStateKey string

type physicalContainerState int

func physicalContainerRuntimeState(status containers.ContainerStatus) physicalContainerState {
	switch status {
	case containers.ContainerStatusRunning:
		return physicalContainerStateRunning
	case containers.ContainerStatusPaused:
		return physicalContainerStatePaused
	case containers.ContainerStatusRestarting:
		return physicalContainerStateRestarting
	case containers.ContainerStatusCreated:
		return physicalContainerStateNotStarted
	case containers.ContainerStatusRemoving:
		return physicalContainerStateRemoving
	case containers.ContainerStatusExited:
		return physicalContainerStateExited
	case containers.ContainerStatusDead:
		return physicalContainerStateDead
	default:
		return physicalContainerStateUnknown
	}
}

const (
	physicalContainerStateAwaitingStart physicalContainerState = iota + 1
	physicalContainerStateCleanupFailed
	physicalContainerStateCleanupRetry
	physicalContainerStateCopyFiles
	physicalContainerStateCreate
	physicalContainerStateCreateFailed
	physicalContainerStateCreateRetry
	physicalContainerStateCreated
	physicalContainerStateCreationSkipped
	physicalContainerStateDead
	physicalContainerStateDependencies
	physicalContainerStateDependencyFailed
	physicalContainerStateDependencyLookupFailed
	physicalContainerStateExited
	physicalContainerStateFileCopyFailed
	physicalContainerStateFilesCopied
	physicalContainerStateInspectFailed
	physicalContainerStateInvalid
	physicalContainerStateMissing
	physicalContainerStateNotStarted
	physicalContainerStatePaused
	physicalContainerStatePortReservationRetry
	physicalContainerStateRemoveRetry
	physicalContainerStateRemoving
	physicalContainerStateReplaceRetry
	physicalContainerStateResolve
	physicalContainerStateResolveRetry
	physicalContainerStateRestarting
	physicalContainerStateRunning
	physicalContainerStateRuntimeStopped
	physicalContainerStateStart
	physicalContainerStateStartFailed
	physicalContainerStateStarted
	physicalContainerStateStopRetry
	physicalContainerStateStopped
	physicalContainerStateStopping
	physicalContainerStateUnknown
)

func (state physicalContainerState) String() string {
	switch state {
	case 0:
		return "Unset"
	case physicalContainerStateAwaitingStart:
		return "AwaitingStart"
	case physicalContainerStateCleanupFailed:
		return "CleanupFailed"
	case physicalContainerStateCleanupRetry:
		return "CleanupRetry"
	case physicalContainerStateCopyFiles:
		return "CopyFiles"
	case physicalContainerStateCreate:
		return "Create"
	case physicalContainerStateCreateFailed:
		return "CreateFailed"
	case physicalContainerStateCreateRetry:
		return "CreateRetry"
	case physicalContainerStateCreated:
		return "Created"
	case physicalContainerStateCreationSkipped:
		return "CreationSkipped"
	case physicalContainerStateDead:
		return "Dead"
	case physicalContainerStateDependencies:
		return "Dependencies"
	case physicalContainerStateDependencyFailed:
		return "DependencyFailed"
	case physicalContainerStateDependencyLookupFailed:
		return "DependencyLookupFailed"
	case physicalContainerStateExited:
		return "Exited"
	case physicalContainerStateFileCopyFailed:
		return "FileCopyFailed"
	case physicalContainerStateFilesCopied:
		return "FilesCopied"
	case physicalContainerStateInspectFailed:
		return "InspectFailed"
	case physicalContainerStateInvalid:
		return "Invalid"
	case physicalContainerStateMissing:
		return "Missing"
	case physicalContainerStateNotStarted:
		return "NotStarted"
	case physicalContainerStatePaused:
		return "Paused"
	case physicalContainerStatePortReservationRetry:
		return "PortReservationRetry"
	case physicalContainerStateRemoveRetry:
		return "RemoveRetry"
	case physicalContainerStateRemoving:
		return "Removing"
	case physicalContainerStateReplaceRetry:
		return "ReplaceRetry"
	case physicalContainerStateResolve:
		return "Resolve"
	case physicalContainerStateResolveRetry:
		return "ResolveRetry"
	case physicalContainerStateRestarting:
		return "Restarting"
	case physicalContainerStateRunning:
		return "Running"
	case physicalContainerStateRuntimeStopped:
		return "RuntimeStopped"
	case physicalContainerStateStart:
		return "Start"
	case physicalContainerStateStartFailed:
		return "StartFailed"
	case physicalContainerStateStarted:
		return "Started"
	case physicalContainerStateStopRetry:
		return "StopRetry"
	case physicalContainerStateStopped:
		return "Stopped"
	case physicalContainerStateStopping:
		return "Stopping"
	case physicalContainerStateUnknown:
		return "Unknown"
	default:
		return fmt.Sprintf("physicalContainerState(%d)", int(state))
	}
}

type physicalContainerData struct {
	// UID of the PhysicalContainer that owns this data.
	resourceUID types.UID

	// Current reconciliation concern.
	state physicalContainerState

	// Whether the current asynchronous operation is still outstanding.
	workInProgress bool

	// ID of the associated runtime container, including a partially created container.
	containerID string

	// Name of the runtime container from its latest inspection.
	containerName string

	// Image name resolved from the referenced PhysicalContainerImage.
	image string

	// Command arguments of the runtime container from its latest inspection.
	effectiveCommand []string

	// Entrypoint of the runtime container from its latest inspection.
	effectiveEntrypoint []string

	// Environment variables of the runtime container from its latest inspection.
	effectiveEnv []commonapi.EnvVar

	// Published host port bindings resolved from the running or paused runtime container.
	portMappings []apiv2.PhysicalContainerPortMapping

	// Diagnostic message from the current failed runtime operation.
	failureMessage string

	// Diagnostic from the latest port-mapping projection failure.
	portMappingFailureMessage string

	// Diagnostic message from the latest partial-container cleanup failure.
	cleanupMessage string

	// Earliest time at which a failed operation should be retried.
	retryAfter time.Time

	// Whether the retained-container lifecycle monitor has been launched.
	retainedMonitorStarted bool

	// Lifecycle outcome reported once deletion removes the runtime container, kept while removal is retried.
	removalOutcome physicalContainerState

	// Diagnostic message of the removal outcome, kept while removal is retried.
	removalOutcomeMessage string

	// Whether deletion removed the runtime container.
	runtimeContainerRemoved bool

	// Whether DCP began stopping the runtime container, so that an exit observed afterwards is credited to the stop.
	stopStarted bool

	// Status of the runtime container from its latest inspection.
	runtimeStatus string

	// Creation time of the runtime container from its latest inspection.
	createdAt metav1.MicroTime

	// Start time of the runtime container from its latest inspection.
	startedAt metav1.MicroTime

	// Finish time of the runtime container from its latest inspection.
	finishedAt metav1.MicroTime

	// Exit code of the runtime container from its latest inspection, set once it has finished.
	exitCode *int32
}

func (data *physicalContainerData) Clone() *physicalContainerData {
	return &physicalContainerData{
		resourceUID:               data.resourceUID,
		state:                     data.state,
		workInProgress:            data.workInProgress,
		containerID:               data.containerID,
		containerName:             data.containerName,
		image:                     data.image,
		effectiveCommand:          std_slices.Clone(data.effectiveCommand),
		effectiveEntrypoint:       std_slices.Clone(data.effectiveEntrypoint),
		effectiveEnv:              std_slices.Clone(data.effectiveEnv),
		portMappings:              std_slices.Clone(data.portMappings),
		failureMessage:            data.failureMessage,
		portMappingFailureMessage: data.portMappingFailureMessage,
		cleanupMessage:            data.cleanupMessage,
		retryAfter:                data.retryAfter,
		retainedMonitorStarted:    data.retainedMonitorStarted,
		removalOutcome:            data.removalOutcome,
		removalOutcomeMessage:     data.removalOutcomeMessage,
		runtimeContainerRemoved:   data.runtimeContainerRemoved,
		stopStarted:               data.stopStarted,
		runtimeStatus:             data.runtimeStatus,
		createdAt:                 data.createdAt,
		startedAt:                 data.startedAt,
		finishedAt:                data.finishedAt,
		exitCode:                  cloneInt32Pointer(data.exitCode),
	}
}

func (data *physicalContainerData) UpdateFrom(other *physicalContainerData) bool {
	if other == nil {
		return false
	}

	updated := false
	if data.state != other.state {
		data.state = other.state
		updated = true
	}
	if data.workInProgress != other.workInProgress {
		data.workInProgress = other.workInProgress
		updated = true
	}
	if data.containerID != other.containerID {
		data.containerID = other.containerID
		updated = true
	}
	if data.containerName != other.containerName {
		data.containerName = other.containerName
		updated = true
	}
	if data.image != other.image {
		data.image = other.image
		updated = true
	}
	if !std_slices.Equal(data.effectiveCommand, other.effectiveCommand) {
		data.effectiveCommand = std_slices.Clone(other.effectiveCommand)
		updated = true
	}
	if !std_slices.Equal(data.effectiveEntrypoint, other.effectiveEntrypoint) {
		data.effectiveEntrypoint = std_slices.Clone(other.effectiveEntrypoint)
		updated = true
	}
	if !std_slices.Equal(data.effectiveEnv, other.effectiveEnv) {
		data.effectiveEnv = std_slices.Clone(other.effectiveEnv)
		updated = true
	}
	if !std_slices.EqualFunc(data.portMappings, other.portMappings, physicalContainerPortMappingEqual) {
		data.portMappings = std_slices.Clone(other.portMappings)
		updated = true
	}
	if data.failureMessage != other.failureMessage {
		data.failureMessage = other.failureMessage
		updated = true
	}
	if data.portMappingFailureMessage != other.portMappingFailureMessage {
		data.portMappingFailureMessage = other.portMappingFailureMessage
		updated = true
	}
	if data.cleanupMessage != other.cleanupMessage {
		data.cleanupMessage = other.cleanupMessage
		updated = true
	}
	if !data.retryAfter.Equal(other.retryAfter) {
		data.retryAfter = other.retryAfter
		updated = true
	}
	if data.retainedMonitorStarted != other.retainedMonitorStarted {
		data.retainedMonitorStarted = other.retainedMonitorStarted
		updated = true
	}
	if data.removalOutcome != other.removalOutcome {
		data.removalOutcome = other.removalOutcome
		updated = true
	}
	if data.removalOutcomeMessage != other.removalOutcomeMessage {
		data.removalOutcomeMessage = other.removalOutcomeMessage
		updated = true
	}
	if data.runtimeContainerRemoved != other.runtimeContainerRemoved {
		data.runtimeContainerRemoved = other.runtimeContainerRemoved
		updated = true
	}
	if data.stopStarted != other.stopStarted {
		data.stopStarted = other.stopStarted
		updated = true
	}
	if data.runtimeStatus != other.runtimeStatus {
		data.runtimeStatus = other.runtimeStatus
		updated = true
	}
	if !data.createdAt.Equal(&other.createdAt) {
		data.createdAt = other.createdAt
		updated = true
	}
	if !data.startedAt.Equal(&other.startedAt) {
		data.startedAt = other.startedAt
		updated = true
	}
	if !data.finishedAt.Equal(&other.finishedAt) {
		data.finishedAt = other.finishedAt
		updated = true
	}
	if !int32PointersEqual(data.exitCode, other.exitCode) {
		data.exitCode = cloneInt32Pointer(other.exitCode)
		updated = true
	}

	return updated
}

// recordInspectedDetails records the configuration and lifecycle reported by inspecting the runtime container.
func (data *physicalContainerData) recordInspectedDetails(inspectedContainer *containers.InspectedContainer) {
	data.containerID = inspectedContainer.Id
	data.containerName = inspectedContainer.Name
	data.effectiveCommand = std_slices.Clone(inspectedContainer.Command)
	data.effectiveEntrypoint = std_slices.Clone(inspectedContainer.Entrypoint)
	var environment []commonapi.EnvVar
	for name, value := range inspectedContainer.Env {
		environment = append(environment, commonapi.EnvVar{Name: name, Value: value})
	}
	std_slices.SortFunc(environment, func(left, right commonapi.EnvVar) int { return strings.Compare(left.Name, right.Name) })
	data.effectiveEnv = environment
	data.runtimeStatus = string(inspectedContainer.Status)
	data.createdAt = metav1.NewMicroTime(inspectedContainer.CreatedAt)
	data.startedAt = metav1.NewMicroTime(inspectedContainer.StartedAt)
	data.finishedAt = metav1.NewMicroTime(inspectedContainer.FinishedAt)
	data.exitCode = nil
	if !inspectedContainer.FinishedAt.IsZero() {
		exitCode := inspectedContainer.ExitCode
		data.exitCode = &exitCode
	}
}

func (data *physicalContainerData) operationInProgress() bool {
	return data != nil && data.workInProgress
}

func (data *physicalContainerData) applyTo(
	container *apiv2.PhysicalContainer,
) (objectChange, AdditionalReconciliationDelay, bool) {
	change := setValue(&container.Status.ContainerID, data.containerID)
	containerName := data.containerName
	if containerName == "" && data.containerID != "" && container.Spec.Container != nil {
		containerName = container.Spec.Container.ContainerName
	}
	change |= setValue(&container.Status.ContainerName, containerName)
	change |= setValue(&container.Status.Image, data.image)
	if !std_slices.Equal(container.Status.EffectiveCommand, data.effectiveCommand) {
		container.Status.EffectiveCommand = std_slices.Clone(data.effectiveCommand)
		change |= statusChanged
	}
	if !std_slices.Equal(container.Status.EffectiveEntrypoint, data.effectiveEntrypoint) {
		container.Status.EffectiveEntrypoint = std_slices.Clone(data.effectiveEntrypoint)
		change |= statusChanged
	}
	if !std_slices.Equal(container.Status.EffectiveEnv, data.effectiveEnv) {
		container.Status.EffectiveEnv = std_slices.Clone(data.effectiveEnv)
		change |= statusChanged
	}
	change |= setValue(&container.Status.RuntimeStatus, data.runtimeStatus)
	change |= setTimestamp(&container.Status.CreatedAt, data.createdAt)
	change |= setTimestamp(&container.Status.StartedAt, data.startedAt)
	change |= setTimestamp(&container.Status.FinishedAt, data.finishedAt)
	change |= setExitCode(&container.Status.ExitCode, data.exitCode)

	message := data.failureMessage
	if data.state == physicalContainerStateCleanupFailed || data.state == physicalContainerStateCleanupRetry || data.cleanupMessage != "" {
		message = data.cleanupMessage
	}
	projection, valid := physicalContainerProjections.project(data.state)
	portMappings := data.portMappings
	if valid && (projection.phase == apiv2.PhysicalContainerPhaseExited || projection.phase == apiv2.PhysicalContainerPhaseFailed) {
		portMappings = nil
	}
	change |= setPhysicalContainerPortMappings(container, portMappings)
	if !(valid && (projection.phase == apiv2.PhysicalContainerPhaseExited || projection.phase == apiv2.PhysicalContainerPhaseFailed)) &&
		data.portMappingFailureMessage != "" {
		if !valid {
			stateChange, delay, _ := physicalContainerProjections.apply(
				data.state,

				message,
				&container.Status.Phase,
				&container.Status.Conditions,
				container.Generation,
			)
			return change | stateChange, delay, false
		}

		stateChange := setValue(&container.Status.Phase, projection.phase)
		stateChange |= setCondition(
			&container.Status.Conditions,
			apiv2.ConditionReady,
			container.Generation,
			metav1.ConditionFalse,
			apiv2.PhysicalContainerReasonPortMappingResolutionFailed,
			data.portMappingFailureMessage,
		)
		stateChange |= additionalReconciliationNeeded
		return change | stateChange, LongDelay, true
	}

	stateChange, delay, valid := physicalContainerProjections.apply(
		data.state,

		message,
		&container.Status.Phase,
		&container.Status.Conditions,
		container.Generation,
	)
	return change | stateChange, delay, valid
}

var physicalContainerProjections = physicalResourceProjectionTable[physicalContainerState, apiv2.PhysicalContainerPhase]{
	invalidPhase: apiv2.PhysicalContainerPhaseUnknown,
	projections: map[physicalContainerState]physicalResourceProjection[apiv2.PhysicalContainerPhase]{
		physicalContainerStateResolve: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse,
			conditionReason: apiv2.PhysicalContainerReasonResolvingRuntimeContainer, message: "Resolving the runtime container identity.",
			requeue: true,
		},
		physicalContainerStateDependencies: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonDependenciesNotReady,
		},
		physicalContainerStatePortReservationRetry: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonDependenciesNotReady,
			requeue: true, requeueDelay: LongDelay,
		},
		physicalContainerStateDependencyLookupFailed: {
			phase: apiv2.PhysicalContainerPhaseUnknown, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonDependencyLookupFailed,
			requeue: true, requeueDelay: LongDelay,
		},
		physicalContainerStateDependencyFailed: {
			phase: apiv2.PhysicalContainerPhaseFailed, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonDependencyFailed,
		},
		physicalContainerStateCreate: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonCreating,
			message: "Physical container creation is in progress.",
		},
		physicalContainerStateCreated: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonCreated,
			message: "Physical container creation completed.",
		},
		physicalContainerStateCreationSkipped: {
			phase: apiv2.PhysicalContainerPhaseExited, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonStopRequested,
			message: "Runtime container was not created because stop was requested.",
		},
		physicalContainerStateCreateRetry: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonCreateFailed,
			requeue: true, requeueDelay: LongDelay,
		},
		physicalContainerStateCreateFailed: {
			phase: apiv2.PhysicalContainerPhaseFailed, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonCreateFailed,
		},
		physicalContainerStateReplaceRetry: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonExistingContainerReplacementFailed,
			requeue: true, requeueDelay: LongDelay,
		},
		physicalContainerStateCopyFiles: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonCopyingFiles,
			message: "Physical container file copy is in progress.",
		},
		physicalContainerStateFilesCopied: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonFilesCreated,
			message: "Physical container file copy completed.",
		},
		physicalContainerStateFileCopyFailed: {
			phase: apiv2.PhysicalContainerPhaseFailed, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonFileCopyFailed,
		},
		physicalContainerStateAwaitingStart: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonAwaitingStart,
			message: "Physical container is prepared and waiting to be started.", requeue: true, requeueDelay: MonitoringDelay,
		},
		physicalContainerStateStart: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonStarting,
			message: "Physical container start is in progress.",
		},
		physicalContainerStateStarted: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonStarted,
			message: "Physical container start completed.",
		},
		physicalContainerStateStartFailed: {
			phase: apiv2.PhysicalContainerPhaseFailed, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonStartFailed,
		},
		physicalContainerStateCleanupRetry: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonPartialContainerCleanupFailed,
			requeue: true, requeueDelay: LongDelay,
		},
		physicalContainerStateCleanupFailed: {
			phase: apiv2.PhysicalContainerPhaseFailed, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonPartialContainerCleanupFailed,
			requeue: true, requeueDelay: LongDelay,
		},
		physicalContainerStateRunning: {
			phase: apiv2.PhysicalContainerPhaseRunning, conditionStatus: metav1.ConditionTrue, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerRunning,
			message: "Runtime container is running.", requeue: true, requeueDelay: MonitoringDelay,
		},
		physicalContainerStatePaused: {
			phase: apiv2.PhysicalContainerPhasePaused, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerPaused,
			message: "Runtime container is paused.", requeue: true, requeueDelay: MonitoringDelay,
		},
		physicalContainerStateRestarting: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerRestarting,
			message: "Runtime container is restarting.", requeue: true,
		},
		physicalContainerStateNotStarted: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerCreated,
			message: "Runtime container has been created but is not running.", requeue: true, requeueDelay: MonitoringDelay,
		},
		physicalContainerStateRemoving: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerRemoving,
			message: "Runtime container is being removed.", requeue: true, requeueDelay: MonitoringDelay,
		},
		physicalContainerStateExited: {
			phase: apiv2.PhysicalContainerPhaseExited, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerExited,
			message: "Runtime container has exited.",
		},
		physicalContainerStateRuntimeStopped: {
			phase: apiv2.PhysicalContainerPhaseExited, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerStopped,
			message: "Runtime container exited after DCP began stopping it.",
		},
		physicalContainerStateDead: {
			phase: apiv2.PhysicalContainerPhaseExited, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerDead,
			message: "Runtime container is dead.",
		},
		physicalContainerStateUnknown: {
			phase: apiv2.PhysicalContainerPhaseUnknown, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerStatusUnknown,
			requeue: true,
		},
		physicalContainerStateMissing: {
			phase: apiv2.PhysicalContainerPhaseFailed, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerMissing,
			message: "Runtime container was not found.",
		},
		physicalContainerStateInspectFailed: {
			phase: apiv2.PhysicalContainerPhaseUnknown, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerInspectFailed,
			requeue: true, requeueDelay: LongDelay,
		},
		physicalContainerStateStopRetry: {
			phase: apiv2.PhysicalContainerPhaseUnknown, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerStopFailed,
			requeue: true, requeueDelay: LongDelay,
		},
		physicalContainerStateStopping: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse,
			conditionReason: apiv2.PhysicalContainerReasonStopRequested, message: "Waiting to stop the runtime container.",
			requeue: true,
		},
		physicalContainerStateStopped: {
			phase: apiv2.PhysicalContainerPhaseExited, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonStopRequested,
			message: "Runtime container is already stopped or was never started.",
		},
		physicalContainerStateRemoveRetry: {
			phase: apiv2.PhysicalContainerPhaseUnknown, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerRemoveFailed,
			requeue: true, requeueDelay: LongDelay,
		},
		physicalContainerStateResolveRetry: {
			phase: apiv2.PhysicalContainerPhasePending, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalContainerReasonRuntimeContainerAlreadyTracked,
			requeue: true, requeueDelay: LongDelay,
		},
		physicalContainerStateInvalid: {
			phase: apiv2.PhysicalContainerPhaseUnknown, conditionStatus: metav1.ConditionFalse, conditionReason: apiv2.PhysicalResourceReasonOperationStateInvalid,
		},
	},
}

// Claims the runtime container identity for the resource. On success the caller's reconciliation
// state is replaced with the newly recorded state.
func storeStartedPhysicalContainerData(
	containerData *ObjectStateMap[physicalContainerDataStateKey, physicalContainerData, *physicalContainerData, *apiv2.PhysicalContainer],
	container *apiv2.PhysicalContainer,
	oldStateKey physicalContainerDataStateKey,
	containerID string,
	data *physicalContainerData,
) (types.NamespacedName, bool) {
	startedData := &physicalContainerData{
		resourceUID: container.UID,
		state:       physicalContainerStateNotStarted,

		containerID: containerID,
	}
	owner, updated := containerData.UpdateChangingStateKeyIfUnclaimed(
		container.NamespacedName(),
		oldStateKey,
		physicalContainerDataContainerIDKey(containerID),
		startedData,
	)
	if updated {
		*data = *startedData.Clone()
	}
	return owner, updated
}

func physicalContainerDataKey(container *apiv2.PhysicalContainer) physicalContainerDataStateKey {
	if container.UID != "" {
		return physicalContainerDataStateKey(container.UID)
	}
	return physicalContainerDataStateKey(container.NamespacedName().String())
}

func physicalContainerDataContainerIDKey(containerID string) physicalContainerDataStateKey {
	return physicalContainerDataStateKey(containerID)
}
