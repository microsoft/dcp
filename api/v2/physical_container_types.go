/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package v2

import (
	"context"
	"fmt"
	"reflect"
	"regexp"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"

	apiserver "github.com/tilt-dev/tilt-apiserver/pkg/server/apiserver"
	apiserver_resource "github.com/tilt-dev/tilt-apiserver/pkg/server/builder/resource"
	apiserver_resourcerest "github.com/tilt-dev/tilt-apiserver/pkg/server/builder/resource/resourcerest"
	apiserver_resourcestrategy "github.com/tilt-dev/tilt-apiserver/pkg/server/builder/resource/resourcestrategy"

	"github.com/microsoft/dcp/pkg/commonapi"
)

var (
	// See: https://github.com/moby/moby/blob/master/daemon/names/names.go
	validContainerName       = `^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`
	validContainerNameRegexp = regexp.MustCompile(validContainerName)
)

// PhysicalContainerPhase describes the lifecycle phase of a PhysicalContainer.
type PhysicalContainerPhase PhysicalResourcePhase

const (
	// PhysicalContainerPhasePending indicates that the container is waiting for prerequisites.
	PhysicalContainerPhasePending PhysicalContainerPhase = PhysicalContainerPhase(PhysicalResourcePhasePending)

	// PhysicalContainerPhaseRunning indicates that the runtime container is running.
	PhysicalContainerPhaseRunning PhysicalContainerPhase = PhysicalContainerPhase(PhysicalResourcePhaseRunning)

	// PhysicalContainerPhasePaused indicates that the runtime container is paused.
	PhysicalContainerPhasePaused PhysicalContainerPhase = PhysicalContainerPhase(PhysicalResourcePhasePaused)

	// PhysicalContainerPhaseExited indicates that the container has exited or stop completed before startup.
	PhysicalContainerPhaseExited PhysicalContainerPhase = PhysicalContainerPhase(PhysicalResourcePhaseExited)

	// PhysicalContainerPhaseUnknown indicates that the runtime container state is unavailable or indeterminate.
	PhysicalContainerPhaseUnknown PhysicalContainerPhase = PhysicalContainerPhase(PhysicalResourcePhaseUnknown)

	// PhysicalContainerPhaseFailed indicates confirmed runtime absence or a terminal dependency or operation failure.
	// Replacing a failed dependency does not restart this container's startup.
	PhysicalContainerPhaseFailed PhysicalContainerPhase = PhysicalContainerPhase(PhysicalResourcePhaseFailed)
)

const (
	// PhysicalContainerReasonResolvingRuntimeContainer indicates that the runtime container identity is being resolved.
	PhysicalContainerReasonResolvingRuntimeContainer ConditionReason = "ResolvingRuntimeContainer"

	// PhysicalContainerReasonDependenciesNotReady indicates that a referenced dependency is missing, terminating, or not ready.
	PhysicalContainerReasonDependenciesNotReady ConditionReason = "DependenciesNotReady"

	// PhysicalContainerReasonDependencyLookupFailed indicates that a referenced dependency could not be read.
	PhysicalContainerReasonDependencyLookupFailed ConditionReason = "DependencyLookupFailed"

	// PhysicalContainerReasonDependencyFailed indicates that a referenced dependency failed terminally.
	PhysicalContainerReasonDependencyFailed ConditionReason = "DependencyFailed"

	// PhysicalContainerReasonCreating indicates that runtime container creation is in progress.
	PhysicalContainerReasonCreating ConditionReason = "Creating"

	// PhysicalContainerReasonCreated indicates that runtime container creation completed.
	PhysicalContainerReasonCreated ConditionReason = "Created"

	// PhysicalContainerReasonCopyingFiles indicates that pre-start file copy is in progress.
	PhysicalContainerReasonCopyingFiles ConditionReason = "CopyingFiles"

	// PhysicalContainerReasonFilesCreated indicates that pre-start file copy completed.
	PhysicalContainerReasonFilesCreated ConditionReason = "FilesCreated"

	// PhysicalContainerReasonStarting indicates that runtime container start is in progress.
	PhysicalContainerReasonStarting ConditionReason = "Starting"

	// PhysicalContainerReasonStarted indicates that runtime container start completed.
	PhysicalContainerReasonStarted ConditionReason = "Started"

	// PhysicalContainerReasonAwaitingStart indicates that the container is fully prepared and waiting to be started
	// because start is false.
	PhysicalContainerReasonAwaitingStart ConditionReason = "AwaitingStart"

	// PhysicalContainerReasonStopRequested indicates that stop completed without creating or starting the container.
	PhysicalContainerReasonStopRequested ConditionReason = "StopRequested"

	// PhysicalContainerReasonCreateFailed indicates that runtime container creation failed.
	PhysicalContainerReasonCreateFailed ConditionReason = "CreateFailed"

	// PhysicalContainerReasonExistingContainerReplacementFailed indicates that an existing runtime container could not be replaced.
	PhysicalContainerReasonExistingContainerReplacementFailed ConditionReason = "ExistingContainerReplacementFailed"

	// PhysicalContainerReasonFileCopyFailed indicates that pre-start file copy failed.
	PhysicalContainerReasonFileCopyFailed ConditionReason = "FileCopyFailed"

	// PhysicalContainerReasonStartFailed indicates that runtime container start failed.
	PhysicalContainerReasonStartFailed ConditionReason = "StartFailed"

	// PhysicalContainerReasonPartialContainerCleanupFailed indicates that a runtime container left by a failed create could not be removed.
	PhysicalContainerReasonPartialContainerCleanupFailed ConditionReason = "PartialContainerCleanupFailed"

	// PhysicalContainerReasonRuntimeContainerInspectFailed indicates that the runtime container could not be inspected.
	PhysicalContainerReasonRuntimeContainerInspectFailed ConditionReason = "RuntimeContainerInspectFailed"

	// PhysicalContainerReasonRuntimeContainerStopFailed indicates that the runtime container could not be stopped.
	PhysicalContainerReasonRuntimeContainerStopFailed ConditionReason = "RuntimeContainerStopFailed"

	// PhysicalContainerReasonRuntimeContainerRemoveFailed indicates that the runtime container could not be removed.
	PhysicalContainerReasonRuntimeContainerRemoveFailed ConditionReason = "RuntimeContainerRemoveFailed"

	// PhysicalContainerReasonPortMappingResolutionFailed indicates that runtime port mappings could not be resolved.
	PhysicalContainerReasonPortMappingResolutionFailed ConditionReason = "PortMappingResolutionFailed"

	// PhysicalContainerReasonRuntimeContainerMissing indicates that the runtime container was not found, rather than
	// removed by DCP on deletion.
	PhysicalContainerReasonRuntimeContainerMissing ConditionReason = "RuntimeContainerMissing"

	// PhysicalContainerReasonRuntimeContainerAlreadyTracked indicates that another PhysicalContainer tracks the runtime container.
	PhysicalContainerReasonRuntimeContainerAlreadyTracked ConditionReason = "RuntimeContainerAlreadyTracked"

	// PhysicalContainerReasonRuntimeContainerRunning indicates that the runtime container is running.
	PhysicalContainerReasonRuntimeContainerRunning ConditionReason = "RuntimeContainerRunning"

	// PhysicalContainerReasonRuntimeContainerExited indicates that the runtime container has exited.
	PhysicalContainerReasonRuntimeContainerExited ConditionReason = "RuntimeContainerExited"

	// PhysicalContainerReasonRuntimeContainerStopped indicates that the runtime container exited after DCP began stopping
	// it, at the request of spec.stop or because deletion removed the running container.
	PhysicalContainerReasonRuntimeContainerStopped ConditionReason = "RuntimeContainerStopped"

	// PhysicalContainerReasonRuntimeContainerDead indicates that the runtime reports the container as dead.
	PhysicalContainerReasonRuntimeContainerDead ConditionReason = "RuntimeContainerDead"

	// PhysicalContainerReasonRuntimeContainerPaused indicates that the runtime container is paused.
	PhysicalContainerReasonRuntimeContainerPaused ConditionReason = "RuntimeContainerPaused"

	// PhysicalContainerReasonRuntimeContainerRestarting indicates that the runtime container is restarting.
	PhysicalContainerReasonRuntimeContainerRestarting ConditionReason = "RuntimeContainerRestarting"

	// PhysicalContainerReasonRuntimeContainerCreated indicates that the runtime container has been created but is not running.
	PhysicalContainerReasonRuntimeContainerCreated ConditionReason = "RuntimeContainerCreated"

	// PhysicalContainerReasonRuntimeContainerRemoving indicates that the runtime container is being removed.
	PhysicalContainerReasonRuntimeContainerRemoving ConditionReason = "RuntimeContainerRemoving"

	// PhysicalContainerReasonRuntimeContainerStatusUnknown indicates that the runtime returned an unrecognized container status.
	PhysicalContainerReasonRuntimeContainerStatusUnknown ConditionReason = "RuntimeContainerStatusUnknown"
)

// PhysicalContainerSpec describes either an existing runtime container or how to create one.
// +k8s:openapi-gen=true
type PhysicalContainerSpec struct {
	// ContainerID identifies an existing runtime container to track. Exactly one of containerID or container must be set.
	ContainerID string `json:"containerID,omitempty"`

	// Container describes a runtime container to create. Exactly one of containerID or container must be set.
	Container *PhysicalContainerConfig `json:"container,omitempty"`

	// Start requests that the controller start a created container after file preparation. Defaults to true.
	// When false, the prepared container remains created for another component to start; a runtime start
	// is then observed like any other lifecycle change. It may be changed from false to true, but not back to false.
	// False is forbidden when containerID is set; referenced containers are not started by the controller.
	// +kubebuilder:default:=true
	Start *bool `json:"start,omitempty"`

	// Stop requests that the tracked runtime container be stopped or prevents creation if it has not begun.
	// Once true, it cannot be reset.
	Stop bool `json:"stop,omitempty"`
}

// PhysicalContainerConfig describes a runtime container to create.
// +k8s:openapi-gen=true
type PhysicalContainerConfig struct {
	// RetainRuntimeContainer keeps a runtime container created by this resource in place when the resource is deleted.
	RetainRuntimeContainer bool `json:"retainRuntimeContainer,omitempty"`

	// MonitorPID optionally scopes a retained runtime container to another process lifetime.
	// When set, monitorTimestamp must also be set and retainRuntimeContainer must be true.
	// The container is stopped but not removed when the monitored process exits; a container that never started is removed.
	MonitorPID *int64 `json:"monitorPID,omitempty"`

	// MonitorTimestamp identifies the process in monitorPID and guards against PID reuse.
	MonitorTimestamp metav1.MicroTime `json:"monitorTimestamp,omitempty"`

	// ImageRef identifies a PhysicalContainerImage in the same namespace using <name> or <namespace>/<name>.
	// Cross-namespace references are not supported.
	ImageRef string `json:"imageRef,omitempty"`

	// ContainerName is the runtime name to use when creating a new container.
	ContainerName string `json:"containerName,omitempty"`

	// ReplaceExisting removes an existing runtime container with containerName before creating a new one.
	ReplaceExisting bool `json:"replaceExisting,omitempty"`

	// Entrypoint is the container runtime entrypoint to run.
	Entrypoint string `json:"entrypoint,omitempty"`

	// Command is the command arguments passed to the container entrypoint.
	// +listType=atomic
	Command []string `json:"command,omitempty"`

	// RunArgs contains additional container runtime arguments passed before the image name.
	// Arguments are passed literally and in order, without shell parsing or template expansion.
	// +listType=atomic
	RunArgs []string `json:"runArgs,omitempty"`

	// Env contains environment variables to set in the container.
	// +listType=map
	// +listMapKey=name
	Env []commonapi.EnvVar `json:"env,omitempty"`

	// Ports describes ports to expose from the container.
	// +listType=atomic
	Ports []ContainerPort `json:"ports,omitempty"`

	// VolumeMounts describes volume and bind mounts for the container.
	// +listType=atomic
	VolumeMounts []VolumeMount `json:"volumeMounts,omitempty"`

	// Networks describes PhysicalContainerNetworks to attach the container to.
	// If omitted, the container runtime chooses the default network.
	// +listType=atomic
	Networks []ContainerNetworkConnectionConfig `json:"networks,omitempty"`

	// CreateFiles describes files and folders to copy into the container before it starts.
	// +listType=atomic
	CreateFiles []CreateFileSystem `json:"createFiles,omitempty"`

	// CopyFiles contains tar archives to copy after CreateFiles and before container startup.
	// +listType=atomic
	CopyFiles []ContainerCopyFileContext `json:"copyFiles,omitempty"`

	// Labels contains labels to apply to a newly-created runtime container.
	// DCP harvesting and physical resource UID labels are reserved and set by the controller.
	// +listType=map
	// +listMapKey=key
	Labels []commonapi.Label `json:"labels,omitempty"`

	// OpenStdin keeps standard input open without allocating a terminal, so the client that starts the container can attach to it.
	OpenStdin bool `json:"openStdin,omitempty"`

	// DisableLogCapture stops DCP from capturing and serving the container's stdout and stderr, which are reported as
	// empty completed streams. The container runtime's own log store is unaffected.
	DisableLogCapture bool `json:"disableLogCapture,omitempty"`
}

// ShouldStart reports whether the controller should start the created container.
func (spec *PhysicalContainerSpec) ShouldStart() bool {
	return spec.Start == nil || *spec.Start
}

// PhysicalContainerPortMapping describes the observed host binding for one runtime container port.
// +k8s:openapi-gen=true
type PhysicalContainerPortMapping struct {
	// ContainerPort is the port exposed by the runtime container.
	ContainerPort int32 `json:"containerPort"`

	// Protocol is the port protocol.
	Protocol commonapi.PortProtocol `json:"protocol,omitempty"`

	// HostIP is the host address for the published port.
	HostIP string `json:"hostIP,omitempty"`

	// HostPort is the published host port.
	HostPort int32 `json:"hostPort,omitempty"`
}

// PhysicalContainerStatus describes the observed runtime container.
// +k8s:openapi-gen=true
type PhysicalContainerStatus struct {
	// EffectiveCommand contains the container command reported by runtime inspection, separately from its entrypoint.
	// +listType=atomic
	EffectiveCommand []string `json:"effectiveCommand,omitempty"`

	// EffectiveEntrypoint contains the container entrypoint reported by runtime inspection.
	// +listType=atomic
	EffectiveEntrypoint []string `json:"effectiveEntrypoint,omitempty"`

	// EffectiveEnv contains environment variables reported by runtime inspection, including image and environment-file values.
	// +listType=map
	// +listMapKey=name
	EffectiveEnv []commonapi.EnvVar `json:"effectiveEnv,omitempty"`

	// Phase summarizes the runtime container lifecycle.
	// +kubebuilder:validation:Enum=Pending;Running;Paused;Exited;Unknown;Failed
	// +optional
	Phase PhysicalContainerPhase `json:"phase,omitempty"`

	// ContainerID is the runtime container ID being tracked.
	ContainerID string `json:"containerID,omitempty"`

	// ContainerName is the runtime container name.
	ContainerName string `json:"containerName,omitempty"`

	// Image is the resolved runtime image reference used to create the container.
	Image string `json:"image,omitempty"`

	// RuntimeStatus is the raw status reported by the container runtime.
	RuntimeStatus string `json:"runtimeStatus,omitempty"`

	// CreatedAt is the runtime container creation timestamp.
	CreatedAt metav1.MicroTime `json:"createdAt,omitempty"`

	// StartedAt is the runtime container start timestamp.
	StartedAt metav1.MicroTime `json:"startedAt,omitempty"`

	// FinishedAt is the runtime container finish timestamp.
	FinishedAt metav1.MicroTime `json:"finishedAt,omitempty"`

	// ExitCode is the runtime container exit code, when available.
	ExitCode *int32 `json:"exitCode,omitempty"`

	// PortMappings are the observed host bindings for runtime container ports.
	// They are published only while the runtime container is running or paused.
	// +listType=atomic
	PortMappings []PhysicalContainerPortMapping `json:"portMappings,omitempty"`

	// Conditions describe readiness and reconciliation progress.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

func (pcs PhysicalContainerStatus) CopyTo(dest apiserver_resource.ObjectWithStatusSubResource) {
	pcs.DeepCopyInto(&dest.(*PhysicalContainer).Status)
}

// PhysicalContainer represents one physical container instance in a DCP V2 namespace.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +k8s:openapi-gen=true
// +kubebuilder:resource:scope=Namespaced,path=physicalcontainers,shortName=pctr
type PhysicalContainer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PhysicalContainerSpec   `json:"spec,omitempty"`
	Status PhysicalContainerStatus `json:"status,omitempty"`
}

func (pc *PhysicalContainer) GetGroupVersionResource() schema.GroupVersionResource {
	return schema.GroupVersionResource{
		Group:    GroupVersion.Group,
		Version:  GroupVersion.Version,
		Resource: "physicalcontainers",
	}
}

// GetResourceId identifies the resource-specific system log stream.
func (pc *PhysicalContainer) GetResourceId() string {
	return fmt.Sprintf("physicalcontainer-%s", pc.UID)
}

// StopFlag returns a pointer to the resource's stop request field.
func (pc *PhysicalContainer) StopFlag() *bool {
	return &pc.Spec.Stop
}

// GetLogSource describes the runtime capture selected by the observed container lifecycle.
func (pc *PhysicalContainer) GetLogSource() *LogSource {
	if pc.Spec.Container != nil && pc.Spec.Container.DisableLogCapture {
		return &LogSource{Name: pc.Name, UID: pc.UID, Complete: true}
	}
	complete := pc.Status.Phase == PhysicalContainerPhaseExited || pc.Status.Phase == PhysicalContainerPhaseFailed
	available := pc.Status.ContainerID != "" && (!pc.Status.StartedAt.IsZero() || complete)
	if ready := apimeta.FindStatusCondition(pc.Status.Conditions, string(ConditionReady)); ready != nil &&
		ready.ObservedGeneration == pc.Generation && ready.Reason == string(PhysicalContainerReasonRuntimeContainerMissing) {
		complete = true
	}
	return &LogSource{
		Name: pc.Name, UID: pc.UID, ContainerID: pc.Status.ContainerID,
		Available: available,
		Complete:  complete,
	}
}

func (pc *PhysicalContainer) GetLogStreams() LogStreams {
	return capturedLogStreams(pc.GetLogSource())
}

func (*PhysicalContainer) GenericSubResources() []apiserver_resource.GenericSubResource {
	return []apiserver_resource.GenericSubResource{&PhysicalContainerLogResource{}}
}

// PhysicalContainerLogResource registers the physical container log subresource.
// +k8s:openapi-gen=false
// +kubebuilder:object:generate=false
type PhysicalContainerLogResource struct{}

func (*PhysicalContainerLogResource) Name() string { return LogSubresourceName }

func (*PhysicalContainerLogResource) GetStorageProvider(
	obj apiserver_resource.Object, _ string, parentProvider apiserver.StorageProvider,
) apiserver.StorageProvider {
	return newLogStorageProvider(obj, parentProvider)
}

func (pc *PhysicalContainer) GetObjectMeta() *metav1.ObjectMeta {
	return &pc.ObjectMeta
}

func (pc *PhysicalContainer) GetStatus() apiserver_resource.StatusSubResource {
	return pc.Status
}

func (pc *PhysicalContainer) New() runtime.Object {
	return &PhysicalContainer{}
}

func (pc *PhysicalContainer) NewList() runtime.Object {
	return &PhysicalContainerList{}
}

func (pc *PhysicalContainer) IsStorageVersion() bool {
	return true
}

func (pc *PhysicalContainer) NamespaceScoped() bool {
	return true
}

func (pc *PhysicalContainer) ShortNames() []string {
	return []string{"pctr"}
}

func (pc *PhysicalContainer) NamespacedName() types.NamespacedName {
	return NamespacedName(pc)
}

func (pc *PhysicalContainer) Validate(ctx context.Context) field.ErrorList {
	errorList := ValidateNamespacedResourceMetadata(pc)
	specPath := field.NewPath("spec")

	if commonapi.ResourceCreationProhibited.Load() && pc.DeletionTimestamp.IsZero() {
		errorList = append(errorList, field.Forbidden(nil, commonapi.ErrResourceCreationProhibited.Error()))
	}

	errorList = append(errorList, commonapi.ValidateAnnotationsSize(pc.Annotations, field.NewPath("metadata", "annotations"))...)

	if pc.Spec.ContainerID == "" && pc.Spec.Container == nil {
		errorList = append(errorList, field.Required(specPath, "exactly one of containerID or container must be set"))
		return errorList
	}
	if pc.Spec.ContainerID != "" && pc.Spec.Container != nil {
		errorList = append(errorList, field.Forbidden(specPath.Child("container"), "container cannot be set when containerID is set"))
		return errorList
	}
	if pc.Spec.Container == nil {
		if !pc.Spec.ShouldStart() {
			errorList = append(errorList, field.Forbidden(specPath.Child("start"), "start cannot be false when containerID is set"))
		}
		return errorList
	}

	container := pc.Spec.Container
	containerPath := specPath.Child("container")
	errorList = append(
		errorList,
		validateRetainedResourceMonitor(
			container.RetainRuntimeContainer,
			container.MonitorPID,
			container.MonitorTimestamp,
			containerPath,
		)...,
	)
	errorList = append(errorList, ValidateSameNamespaceResourceReference(container.ImageRef, pc.Namespace, containerPath.Child("imageRef"))...)
	if container.ContainerName != "" && !validContainerNameRegexp.MatchString(container.ContainerName) {
		errorList = append(errorList, field.Invalid(containerPath.Child("containerName"), container.ContainerName, fmt.Sprintf("containerName must match regex '%s'", validContainerName)))
	}
	if container.ReplaceExisting && container.ContainerName == "" {
		errorList = append(errorList, field.Required(containerPath.Child("containerName"), "containerName must be set when replaceExisting is true"))
	}

	errorList = append(errorList, validateContainerNetworks(container.Networks, pc.Namespace, containerPath.Child("networks"))...)
	errorList = append(errorList, ValidateVolumeMounts(container.VolumeMounts, pc.Namespace, containerPath.Child("volumeMounts"))...)
	errorList = append(errorList, ValidateContainerPorts(container.Ports, containerPath.Child("ports"))...)
	errorList = append(errorList, validateLabels(container.Labels, containerPath.Child("labels"))...)

	errorList = append(errorList, validateCreateFiles(container.CreateFiles, containerPath.Child("createFiles"))...)
	errorList = append(errorList, validateCopyFiles(container.CopyFiles, containerPath.Child("copyFiles"))...)

	return errorList
}

func (pc *PhysicalContainer) PrepareForCreate(_ context.Context) {
	pc.Generation = 1
}

func (pc *PhysicalContainer) PrepareForUpdate(_ context.Context, old runtime.Object) {
	oldResource := old.(*PhysicalContainer)
	prepareGenerationForUpdate(&pc.ObjectMeta, &oldResource.ObjectMeta, &pc.Spec, &oldResource.Spec)
}

func (pc *PhysicalContainer) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	errorList := field.ErrorList{}

	oldPhysicalContainer := old.(*PhysicalContainer)
	if oldPhysicalContainer.Spec.Stop && !pc.Spec.Stop {
		errorList = append(errorList, field.Forbidden(field.NewPath("spec", "stop"), "stop cannot be set to false once it has been set to true"))
	}

	if oldPhysicalContainer.Spec.ShouldStart() && !pc.Spec.ShouldStart() {
		errorList = append(errorList, field.Forbidden(field.NewPath("spec", "start"), "start cannot be set to false once it is true"))
	}

	oldSpec := oldPhysicalContainer.Spec
	newSpec := pc.Spec
	oldSpec.Stop = false
	newSpec.Stop = false
	oldSpec.Start = nil
	newSpec.Start = nil
	if !reflect.DeepEqual(oldSpec, newSpec) {
		errorList = append(errorList, field.Forbidden(field.NewPath("spec"), "spec is immutable"))
	}

	return errorList
}

// PhysicalContainerList contains a list of PhysicalContainer instances.
// +k8s:openapi-gen=true
// +kubebuilder:object:root=true
type PhysicalContainerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PhysicalContainer `json:"items"`
}

func (pcl *PhysicalContainerList) GetListMeta() *metav1.ListMeta {
	return &pcl.ListMeta
}

func (pcl *PhysicalContainerList) ItemCount() uint32 {
	return uint32(len(pcl.Items))
}

func (pcl *PhysicalContainerList) GetItems() []*PhysicalContainer {
	retval := make([]*PhysicalContainer, len(pcl.Items))
	for i := range pcl.Items {
		retval[i] = &pcl.Items[i]
	}
	return retval
}

func init() {
	SchemeBuilder.Register(&PhysicalContainer{}, &PhysicalContainerList{})
}

// Ensure types support interfaces expected by our API server.
var _ apiserver_resource.Object = (*PhysicalContainer)(nil)
var _ LogStreamingResource = (*PhysicalContainer)(nil)
var _ apiserver_resource.ObjectWithGenericSubResource = (*PhysicalContainer)(nil)
var _ apiserver_resource.GenericSubResource = (*PhysicalContainerLogResource)(nil)
var _ apiserver_resource.ObjectWithStatusSubResource = (*PhysicalContainer)(nil)
var _ apiserver_resource.StatusSubResource = (*PhysicalContainerStatus)(nil)
var _ apiserver_resource.ObjectList = (*PhysicalContainerList)(nil)
var _ commonapi.ListWithObjectItems[PhysicalContainer, *PhysicalContainer] = (*PhysicalContainerList)(nil)
var _ apiserver_resourcerest.ShortNamesProvider = (*PhysicalContainer)(nil)
var _ apiserver_resourcestrategy.Validater = (*PhysicalContainer)(nil)
var _ apiserver_resourcestrategy.ValidateUpdater = (*PhysicalContainer)(nil)
var _ apiserver_resourcestrategy.PrepareForCreater = (*PhysicalContainer)(nil)
var _ apiserver_resourcestrategy.PrepareForUpdater = (*PhysicalContainer)(nil)
