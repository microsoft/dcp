/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package v2

import (
	"encoding/base64"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/microsoft/dcp/pkg/commonapi"
)

// The container shapes below are owned by v2 rather than shared with v1. v1 derives container
// lifecycle keys from gob encodings of its own types, so a shared type could not evolve without
// orphaning containers created by an earlier DCP version. Only trivial, cross-cutting value
// types (commonapi.EnvVar, commonapi.Label, commonapi.PortProtocol) are shared.

type VolumeMountType string

const (
	// A volume mount to a host directory.
	BindMount VolumeMountType = "bind"

	// A volume mount to a named volume managed by an orchestrator.
	NamedVolumeMount VolumeMountType = "volume"
)

// VolumeMount describes a file system to make available inside a container.
// +k8s:openapi-gen=true
type VolumeMount struct {
	Type VolumeMountType `json:"type"`

	// Source is the host directory to mount for bind mounts.
	Source string `json:"source,omitempty"`

	// VolumeRef identifies a PhysicalContainerVolume in the same namespace using <name> or <namespace>/<name>.
	// Cross-namespace references are not supported.
	VolumeRef string `json:"volumeRef,omitempty"`

	// The path within the container that the mount will use.
	Target string `json:"target"`

	// True if the mounted file system is supposed to be read-only.
	// +optional
	ReadOnly bool `json:"readOnly,omitempty"`
}

func ValidateVolumeMounts(mounts []VolumeMount, namespace string, mountsPath *field.Path) field.ErrorList {
	errorList := field.ErrorList{}

	for i, mount := range mounts {
		mountPath := mountsPath.Index(i)
		switch mount.Type {
		case BindMount:
			if mount.Source == "" {
				errorList = append(errorList, field.Required(mountPath.Child("source"), "source must be set for bind mounts"))
			}
			if mount.VolumeRef != "" {
				errorList = append(errorList, field.Forbidden(mountPath.Child("volumeRef"), "volumeRef cannot be set for bind mounts"))
			}
		case NamedVolumeMount:
			if mount.Source != "" {
				errorList = append(errorList, field.Forbidden(mountPath.Child("source"), "source cannot be set for volume mounts"))
			}
			errorList = append(errorList, ValidateSameNamespaceResourceReference(mount.VolumeRef, namespace, mountPath.Child("volumeRef"))...)
		default:
			errorList = append(errorList, field.NotSupported(mountPath.Child("type"), mount.Type, []string{string(BindMount), string(NamedVolumeMount)}))
		}
	}

	return errorList
}

// ContainerPort describes a port, or contiguous range of ports, to publish from a container.
// +k8s:openapi-gen=true
type ContainerPort struct {
	// Optional: If specified, this must be a valid port number, 0 < x < 65536.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=65535
	// +optional
	HostPort int32 `json:"hostPort,omitempty"`

	// Required: This must be a valid port number, 0 < x < 65536.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=65535
	ContainerPort int32 `json:"containerPort"`

	// Number of consecutive ports to publish, starting at ContainerPort and HostPort (if specified).
	// Defaults to 1.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default:=1
	// +optional
	RangeSize int32 `json:"rangeSize,omitempty"`

	// The protocol to be used, defaults to TCP.
	// +optional
	Protocol commonapi.PortProtocol `json:"protocol,omitempty"`

	// Optional: What host IP to bind the external port to.
	// +optional
	HostIP string `json:"hostIP,omitempty"`
}

// EffectiveRangeSize returns the number of consecutive ports to publish.
func (cp *ContainerPort) EffectiveRangeSize() int32 {
	if cp.RangeSize > 0 {
		return cp.RangeSize
	}

	return 1
}

func ValidateContainerPorts(ports []ContainerPort, portsPath *field.Path) field.ErrorList {
	errorList := field.ErrorList{}

	for i, port := range ports {
		portPath := portsPath.Index(i)

		if port.ContainerPort <= 0 || port.ContainerPort > 65535 {
			errorList = append(errorList, field.Invalid(portPath.Child("containerPort"), port.ContainerPort, "containerPort must be between 1 and 65535"))
		}

		if port.RangeSize < 0 || port.RangeSize > 65535 {
			errorList = append(errorList, field.Invalid(portPath.Child("rangeSize"), port.RangeSize, "rangeSize must be between 1 and 65535 when specified"))
		}

		if port.HostPort < 0 || port.HostPort > 65535 {
			errorList = append(errorList, field.Invalid(portPath.Child("hostPort"), port.HostPort, "hostPort must be between 0 and 65535"))
		}

		if port.Protocol != "" && port.Protocol != commonapi.PortProtocolTCP && port.Protocol != commonapi.PortProtocolUDP {
			errorList = append(errorList, field.NotSupported(portPath.Child("protocol"), port.Protocol, []string{string(commonapi.PortProtocolTCP), string(commonapi.PortProtocolUDP)}))
		}

		rangeSize := int64(port.EffectiveRangeSize())
		containerPortEnd := int64(port.ContainerPort) + rangeSize - 1
		if containerPortEnd > 65535 {
			errorList = append(errorList, field.Invalid(portPath.Child("rangeSize"), port.RangeSize, "container port range must fit within 1 and 65535"))
		}

		if port.HostPort != 0 {
			hostPortEnd := int64(port.HostPort) + rangeSize - 1
			if hostPortEnd > 65535 {
				errorList = append(errorList, field.Invalid(portPath.Child("rangeSize"), port.RangeSize, "host port range must fit within 1 and 65535"))
			}
		}
	}

	return errorList
}

// ContainerNetworkConnectionConfig describes a PhysicalContainerNetwork to attach to a container.
// +k8s:openapi-gen=true
type ContainerNetworkConnectionConfig struct {
	// NetworkRef identifies a PhysicalContainerNetwork in the same namespace using <name> or <namespace>/<name>.
	// Cross-namespace references are not supported.
	NetworkRef string `json:"networkRef"`

	// Aliases of the container on the network.
	// +listType=set
	// +optional
	Aliases []string `json:"aliases,omitempty"`
}

func (cncc *ContainerNetworkConnectionConfig) Equal(other *ContainerNetworkConnectionConfig) bool {
	if cncc == other {
		return true
	}

	if cncc == nil || other == nil {
		return false
	}

	if cncc.NetworkRef != other.NetworkRef {
		return false
	}

	return slices.Equal(cncc.Aliases, other.Aliases)
}

type BuildSecretType string

const (
	EnvSecret  BuildSecretType = "env"
	FileSecret BuildSecretType = "file"
)

// ContainerBuildSecret is a secret made available to the image builder.
// +k8s:openapi-gen=true
type ContainerBuildSecret struct {
	// The type of secret (defaults to file).
	// +optional
	Type BuildSecretType `json:"type,omitempty"`

	// The ID of the secret.
	ID string `json:"id"`

	// For file secrets, the source filepath of the secret; for env secrets, the environment
	// variable name. Required for file secrets, optional for env secrets (defaults to the ID).
	// +optional
	Source string `json:"source,omitempty"`

	// Only used for env secrets. If set, this value is applied via the configured environment
	// variable to the build command. If unset, the value comes from the ambient environment.
	// +optional
	Value string `json:"value,omitempty"`
}

// ContainerBuildContext describes how to build a container image from source.
// +k8s:openapi-gen=true
type ContainerBuildContext struct {
	// The path to the directory to be used as the root of the build context.
	// Exactly one of context or contextArchive must be set.
	// +optional
	Context string `json:"context,omitempty"`

	// A tar archive to stream to the image builder as the build context.
	// Exactly one of context or contextArchive must be set.
	// +optional
	ContextArchive *ContainerBuildContextArchive `json:"contextArchive,omitempty"`

	// An opaque identifier for the logical contents of the build context. PhysicalContainerImage
	// uses this value to determine whether an existing build output can be reused. If omitted,
	// the build context is treated as changed and the output is rebuilt.
	// +optional
	Digest string `json:"digest,omitempty"`

	// The path to a Dockerfile to use for the build, passed unchanged to the container runtime.
	// Archive paths must be relative to the archive root. If omitted, the runtime uses its default.
	// +optional
	Dockerfile string `json:"dockerfile,omitempty"`

	// Additional tags to apply to the image.
	// +listType=set
	// +optional
	Tags []string `json:"tags,omitempty"`

	// Additional --build-arg values to pass to the build command.
	// +listType=atomic
	// +optional
	Args []commonapi.EnvVar `json:"args,omitempty"`

	// Build time secrets to be passed in to the builder via --secret.
	// +listType=atomic
	// +optional
	Secrets []ContainerBuildSecret `json:"secrets,omitempty"`

	// Optional: the name of the build stage to use for the build.
	// +optional
	Stage string `json:"stage,omitempty"`

	// Labels to apply to the built image. When used by PhysicalContainerImage,
	// DCP harvesting and physical resource UID labels are reserved and set by the controller.
	// +listType=map
	// +listMapKey=key
	// +optional
	Labels []commonapi.Label `json:"labels,omitempty"`

	// Optional target platform for the build (e.g. "linux/amd64").
	// +optional
	Platform string `json:"platform,omitempty"`

	// BaseImages identifies image references used by the build. PhysicalContainerImage applies
	// its pull policy to these images and includes their resolved identities when determining
	// whether an existing build output is current.
	// +listType=set
	// +optional
	BaseImages []string `json:"baseImages,omitempty"`
}

// ContainerBuildContextArchive describes a tar archive containing an image build context.
// +k8s:openapi-gen=true
type ContainerBuildContextArchive struct {
	// Path to a tar file on the host filesystem. Mutually exclusive with RawContents.
	Source string `json:"source,omitempty"`

	// SHA256 hash of the tar file referenced by Source. Required when Source is set.
	SHA256 string `json:"sha256,omitempty"`

	// Base64-encoded tar file contents. Mutually exclusive with Source.
	RawContents string `json:"rawContents,omitempty"`
}

// ContainerCopyFileContext describes a tar archive to extract into a container before startup.
// Exactly one of Directory, Source and RawContents is required.
// +k8s:openapi-gen=true
type ContainerCopyFileContext struct {
	// Destination is the absolute container destination, defaulting to "/".
	// File and inline archives require an existing destination. Directory copies write only the directory's contents:
	// an existing destination keeps its ownership and permissions, and a missing one is created by the runtime.
	Destination string `json:"destination,omitempty"`
	// Directory is an absolute host directory packaged as a tar stream during copy. Source ownership and permissions are
	// not copied; DefaultOwner, DefaultGroup and Umask determine them. Relative internal symlinks are preserved; absolute, dangling or escaping links and junctions
	// within the directory are rejected.
	Directory string `json:"directory,omitempty"`
	// ExecutableFiles lists regular files relative to Directory that receive executable permissions in the archive.
	// Paths use forward slashes without "." or ".." components, must match file names exactly including case,
	// and source files are not modified.
	// +listType=atomic
	ExecutableFiles []string `json:"executableFiles,omitempty"`
	// The default UID applied to entries copied from Directory. Requires Directory.
	// +optional
	DefaultOwner int32 `json:"defaultOwner,omitempty"`
	// The default GID applied to entries copied from Directory. Requires Directory.
	// +optional
	DefaultGroup int32 `json:"defaultGroup,omitempty"`
	// Umask is removed from the default permissions (0777 for directories and executable files, 0666 for other files)
	// of entries copied from Directory, defaulting to 022. Requires Directory.
	// +optional
	Umask *fs.FileMode `json:"umask,omitempty"`
	// Source is an absolute host tar file path. Mutually exclusive with Directory and RawContents. DCP copies and verifies
	// Source into a temporary file before extracting it, so later changes to Source do not affect the copy. DCP only reads Source during pre-start
	// file copy and never deletes it; its producer owns the file and may remove it once the container's Ready condition
	// reports a reason after CopyingFiles, the container reports a terminal phase, or the PhysicalContainer is deleted.
	Source string `json:"source,omitempty"`
	// SHA256 verifies the archive at Source. Required when Source is set.
	SHA256 string `json:"sha256,omitempty"`
	// RawContents contains a base64-encoded tar archive. Mutually exclusive with Directory and Source.
	RawContents string `json:"rawContents,omitempty"`
}

func validateCopyFiles(contexts []ContainerCopyFileContext, contextsPath *field.Path) field.ErrorList {
	var errorList field.ErrorList
	for index, copyContext := range contexts {
		contextPath := contextsPath.Index(index)
		if copyContext.Destination != "" && !path.IsAbs(copyContext.Destination) {
			errorList = append(errorList, field.Invalid(contextPath.Child("destination"), copyContext.Destination, "destination must be absolute"))
		}
		inputs := 0
		for _, input := range []string{copyContext.Directory, copyContext.Source, copyContext.RawContents} {
			if input != "" {
				inputs++
			}
		}
		if inputs != 1 {
			errorList = append(errorList, field.Invalid(contextPath, nil, "exactly one of directory, source, or rawContents is required"))
		}
		if copyContext.Source != "" && !filepath.IsAbs(copyContext.Source) {
			errorList = append(errorList, field.Invalid(contextPath.Child("source"), copyContext.Source, "source must be an absolute host path"))
		}
		if copyContext.Directory != "" && !filepath.IsAbs(copyContext.Directory) {
			errorList = append(errorList, field.Invalid(contextPath.Child("directory"), copyContext.Directory, "directory must be an absolute host path"))
		}
		if len(copyContext.ExecutableFiles) != 0 && copyContext.Directory == "" {
			errorList = append(errorList, field.Forbidden(contextPath.Child("executableFiles"), "executableFiles requires directory"))
		}
		if copyContext.DefaultOwner != 0 && copyContext.Directory == "" {
			errorList = append(errorList, field.Forbidden(contextPath.Child("defaultOwner"), "defaultOwner requires directory"))
		}
		if copyContext.DefaultOwner < 0 {
			errorList = append(errorList, field.Invalid(contextPath.Child("defaultOwner"), copyContext.DefaultOwner, "default owner must be a non-negative integer"))
		}
		if copyContext.DefaultGroup != 0 && copyContext.Directory == "" {
			errorList = append(errorList, field.Forbidden(contextPath.Child("defaultGroup"), "defaultGroup requires directory"))
		}
		if copyContext.DefaultGroup < 0 {
			errorList = append(errorList, field.Invalid(contextPath.Child("defaultGroup"), copyContext.DefaultGroup, "default group must be a non-negative integer"))
		}
		if copyContext.Umask != nil && copyContext.Directory == "" {
			errorList = append(errorList, field.Forbidden(contextPath.Child("umask"), "umask requires directory"))
		}
		if copyContext.Umask != nil && !(*copyContext.Umask).IsRegular() {
			errorList = append(errorList, field.Invalid(contextPath.Child("umask"), *copyContext.Umask, "umask must not include type bits"))
		}
		errorList = append(errorList, validateExecutableFiles(copyContext.ExecutableFiles, contextPath.Child("executableFiles"))...)
		if copyContext.Source != "" && copyContext.SHA256 == "" {
			errorList = append(errorList, field.Required(contextPath.Child("sha256"), "sha256 is required with source"))
		}
		if copyContext.Source == "" && copyContext.SHA256 != "" {
			errorList = append(errorList, field.Forbidden(contextPath.Child("sha256"), "sha256 requires source"))
		}
		if copyContext.SHA256 != "" {
			hash := copyContext.SHA256
			if strings.HasPrefix(strings.ToLower(hash), "sha256:") {
				hash = hash[len("sha256:"):]
			}
			if !validSHA256HexRegexp.MatchString(hash) {
				errorList = append(errorList, field.Invalid(contextPath.Child("sha256"), copyContext.SHA256, "sha256 must be a 64-character hex string, optionally prefixed with sha256:"))
			}
		}
		if copyContext.RawContents != "" {
			if _, decodeErr := base64.StdEncoding.DecodeString(copyContext.RawContents); decodeErr != nil {
				errorList = append(errorList, field.Invalid(contextPath.Child("rawContents"), "<base64 data>", decodeErr.Error()))
			}
		}
	}
	return errorList
}

func validateExecutableFiles(files []string, filesPath *field.Path) field.ErrorList {
	var errorList field.ErrorList
	for index, name := range files {
		if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00") {
			errorList = append(errorList, field.Invalid(filesPath.Index(index), name, "must be a root-relative file path using forward slashes without '.' or '..' components"))
		}
	}
	return errorList
}

type ImagePullPolicy string

const (
	// Always pull the container image.
	PullPolicyAlways ImagePullPolicy = "always"

	// Attempt to pull a source image, but use an existing local image if pulling fails.
	// For builds, declared base images are resolved this way and their immutable identities
	// participate in deciding whether an existing build output can be reused.
	PullPolicyBestEffort ImagePullPolicy = "bestEffort"

	// Pull the container image only if it is not present.
	PullPolicyMissing ImagePullPolicy = "missing"

	// Never pull the container image.
	PullPolicyNever ImagePullPolicy = "never"
)

type ImageBuildPolicy string

const (
	// Reuse an existing image when its material build inputs match.
	BuildPolicyIfNeeded ImageBuildPolicy = "ifNeeded"

	// Always build the container image.
	BuildPolicyAlways ImageBuildPolicy = "always"
)

type FileSystemEntryType string

const (
	FileSystemEntryTypeFile    FileSystemEntryType = "file"    // default
	FileSystemEntryTypeOpenSSL FileSystemEntryType = "openssl" // special type for OpenSSL certificates
	FileSystemEntryTypeDir     FileSystemEntryType = "directory"
)

// FileSystemEntry represents part of the file structure to be created in the container.
// +k8s:openapi-gen=true
type FileSystemEntry struct {
	// The type of entry (file or directory).
	// +optional
	Type FileSystemEntryType `json:"type,omitempty"`

	// The name of the entry (required).
	Name string `json:"name"`

	// The UID of the file owner. Defaults to 0 (root).
	// +optional
	Owner *int32 `json:"owner,omitempty"`

	// The ID of the file group. Defaults to 0 (root).
	// +optional
	Group *int32 `json:"group,omitempty"`

	// The unix mode permissions of this entry. If Mode is 0, the umask for the create file request is applied.
	// +optional
	Mode fs.FileMode `json:"mode,omitempty"`

	// For file type entries, an optional path to a source file to copy.
	// It is an error to set both Source and Contents for a file.
	// +optional
	Source string `json:"source,omitempty"`

	// For file type entries, the string contents of the file. Optional.
	// +optional
	Contents string `json:"contents,omitempty"`

	// For file type entries, the Base64 encoded byte contents of the file. Optional.
	// +optional
	RawContents string `json:"rawContents,omitempty"`

	// For file type entries, if true, errors creating this file are logged but do not fail the operation.
	// +optional
	ContinueOnError bool `json:"continueOnError,omitempty"`

	// For directory type entries, the child entries (files or directories). Optional.
	// +listType=atomic
	// +optional
	Entries []FileSystemEntry `json:"entries,omitempty"`
}

func (fse *FileSystemEntry) GetType() FileSystemEntryType {
	if fse.Type == "" {
		return FileSystemEntryTypeFile
	}

	return fse.Type
}

func (fse *FileSystemEntry) Validate(fieldPath *field.Path) field.ErrorList {
	if fse == nil {
		return nil
	}

	var errorList field.ErrorList

	if fse.Name == "" {
		errorList = append(errorList, field.Required(fieldPath.Child("name"), "name must be set to a non-empty value"))
	}

	if path.Dir(fse.Name) != "." {
		errorList = append(errorList, field.Invalid(fieldPath.Child("name"), fse.Name, "name must not include a path component"))
	}

	if fse.Owner != nil && *fse.Owner < 0 {
		errorList = append(errorList, field.Invalid(fieldPath.Child("owner"), fse.Owner, "owner must be a non-negative integer"))
	}

	if fse.Group != nil && *fse.Group < 0 {
		errorList = append(errorList, field.Invalid(fieldPath.Child("group"), fse.Group, "group must be a non-negative integer"))
	}

	if fse.GetType() != FileSystemEntryTypeFile && fse.GetType() != FileSystemEntryTypeOpenSSL && fse.GetType() != FileSystemEntryTypeDir {
		errorList = append(errorList, field.Invalid(fieldPath.Child("type"), fse.Type, "type must be one of 'file', 'openssl', or 'directory'"))
	}

	if fse.GetType() == FileSystemEntryTypeFile || fse.GetType() == FileSystemEntryTypeOpenSSL {
		if len(fse.Entries) > 0 {
			errorList = append(errorList, field.Forbidden(fieldPath.Child("entries"), fmt.Sprintf("entries cannot be set for %s type entries", fse.GetType())))
		}

		if fse.Source != "" && fse.Contents != "" {
			errorList = append(errorList, field.Forbidden(fieldPath.Child("contents"), "source and contents cannot be set at the same time"))
		}

		if fse.Source != "" && fse.RawContents != "" {
			errorList = append(errorList, field.Forbidden(fieldPath.Child("rawContents"), "source and rawContents cannot be set at the same time"))
		}

		if fse.Contents != "" && fse.RawContents != "" {
			errorList = append(errorList, field.Forbidden(fieldPath.Child("rawContents"), "contents and rawContents cannot be set at the same time"))
		}
	}

	if fse.GetType() == FileSystemEntryTypeDir {
		if fse.Source != "" {
			errorList = append(errorList, field.Forbidden(fieldPath.Child("source"), "source cannot be set for directory type entries"))
		}

		if fse.Contents != "" {
			errorList = append(errorList, field.Forbidden(fieldPath.Child("contents"), "contents cannot be set for directory type entries"))
		}

		if fse.RawContents != "" {
			errorList = append(errorList, field.Forbidden(fieldPath.Child("rawContents"), "rawContents cannot be set for directory type entries"))
		}

		for i, entry := range fse.Entries {
			errorList = append(errorList, entry.Validate(fieldPath.Child("entries").Index(i))...)
		}
	}

	if !fse.Mode.IsRegular() {
		errorList = append(errorList, field.Invalid(fieldPath.Child("mode"), fse.Mode, "mode must not include type bits"))
	}

	return errorList
}

// CreateFileSystem describes a set of files and directories to create inside a container.
// +k8s:openapi-gen=true
type CreateFileSystem struct {
	// The absolute path in the container that the entries are created relative to.
	Destination string `json:"destination"`

	// The default UID applied to entries that do not specify an owner.
	// +optional
	DefaultOwner int32 `json:"defaultOwner,omitempty"`

	// The default GID applied to entries that do not specify a group.
	// +optional
	DefaultGroup int32 `json:"defaultGroup,omitempty"`

	// The umask applied to entries that do not specify a mode.
	// +optional
	Umask *fs.FileMode `json:"umask,omitempty"`

	// The entries to create.
	// +listType=atomic
	Entries []FileSystemEntry `json:"entries,omitempty"`
}

func validateContainerNetworks(networks []ContainerNetworkConnectionConfig, namespace string, networksPath *field.Path) field.ErrorList {
	errorList := field.ErrorList{}
	for i, network := range networks {
		errorList = append(errorList, ValidateSameNamespaceResourceReference(network.NetworkRef, namespace, networksPath.Index(i).Child("networkRef"))...)
	}
	return errorList
}

func validateCreateFiles(createFiles []CreateFileSystem, createFilesPath *field.Path) field.ErrorList {
	errorList := field.ErrorList{}
	for i, createFile := range createFiles {
		createFilePath := createFilesPath.Index(i)
		if createFile.Destination != "" && !path.IsAbs(createFile.Destination) {
			errorList = append(errorList, field.Invalid(createFilePath.Child("destination"), createFile.Destination, "destination must be absolute"))
		}
		if createFile.Umask != nil && !(*createFile.Umask).IsRegular() {
			errorList = append(errorList, field.Invalid(createFilePath.Child("umask"), *createFile.Umask, "umask must not include type bits"))
		}
		if len(createFile.Entries) == 0 {
			errorList = append(errorList, field.Required(createFilePath.Child("entries"), "at least one child entry must be specified"))
		}
		for j, item := range createFile.Entries {
			errorList = append(errorList, item.Validate(createFilePath.Child("entries").Index(j))...)
		}
		if createFile.DefaultOwner < 0 {
			errorList = append(errorList, field.Invalid(createFilePath.Child("defaultOwner"), createFile.DefaultOwner, "default owner must be a non-negative integer"))
		}
		if createFile.DefaultGroup < 0 {
			errorList = append(errorList, field.Invalid(createFilePath.Child("defaultGroup"), createFile.DefaultGroup, "default group must be a non-negative integer"))
		}
	}
	return errorList
}
