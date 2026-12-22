/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package v2

import (
	"context"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/microsoft/dcp/pkg/commonapi"
)

// Verifies that PhysicalContainer validates copy archive inputs, hash references, destinations, and directory
// ownership and umasks.
func TestPhysicalContainerCopyContextValidation(t *testing.T) {
	t.Parallel()
	validUmask, typedUmask := fs.FileMode(022), fs.ModeDir|022
	for _, testCase := range []struct {
		name  string
		copy  ContainerCopyFileContext
		valid bool
	}{
		{name: "file", copy: ContainerCopyFileContext{Source: filepath.Join(t.TempDir(), "copy.tar"), SHA256: strings.Repeat("a", 64)}, valid: true},
		{name: "relative file", copy: ContainerCopyFileContext{Source: "copy.tar", SHA256: strings.Repeat("a", 64)}},
		{name: "inline", copy: ContainerCopyFileContext{RawContents: "dGFy"}, valid: true},
		{name: "directory", copy: ContainerCopyFileContext{Directory: t.TempDir()}, valid: true},
		{name: "directory executables", copy: ContainerCopyFileContext{Directory: t.TempDir(), ExecutableFiles: []string{"bin/adapter"}}, valid: true},
		{name: "directory umask", copy: ContainerCopyFileContext{Directory: t.TempDir(), Umask: &validUmask}, valid: true},
		{name: "executable requires directory", copy: ContainerCopyFileContext{RawContents: "dGFy", ExecutableFiles: []string{"adapter"}}},
		{name: "directory ownership", copy: ContainerCopyFileContext{Directory: t.TempDir(), DefaultOwner: 1000, DefaultGroup: 1001}, valid: true},
		{name: "owner requires directory", copy: ContainerCopyFileContext{RawContents: "dGFy", DefaultOwner: 1000}},
		{name: "group requires directory", copy: ContainerCopyFileContext{RawContents: "dGFy", DefaultGroup: 1001}},
		{name: "negative owner", copy: ContainerCopyFileContext{Directory: t.TempDir(), DefaultOwner: -1}},
		{name: "negative group", copy: ContainerCopyFileContext{Directory: t.TempDir(), DefaultGroup: -1}},
		{name: "umask requires directory", copy: ContainerCopyFileContext{RawContents: "dGFy", Umask: &validUmask}},
		{name: "umask type bits", copy: ContainerCopyFileContext{Directory: t.TempDir(), Umask: &typedUmask}},
		{name: "escaping executable", copy: ContainerCopyFileContext{Directory: t.TempDir(), ExecutableFiles: []string{"../adapter"}}},
		{name: "absolute executable", copy: ContainerCopyFileContext{Directory: t.TempDir(), ExecutableFiles: []string{"/adapter"}}},
		{name: "Windows executable path", copy: ContainerCopyFileContext{Directory: t.TempDir(), ExecutableFiles: []string{`C:\adapter`}}},
		{name: "relative directory", copy: ContainerCopyFileContext{Directory: "relative"}},
		{name: "directory and archive", copy: ContainerCopyFileContext{Directory: t.TempDir(), Source: "copy.tar", SHA256: strings.Repeat("a", 64)}},
		{name: "missing"},
		{name: "missing hash", copy: ContainerCopyFileContext{Source: "copy.tar"}},
		{name: "conflicting inputs", copy: ContainerCopyFileContext{Source: "copy.tar", SHA256: strings.Repeat("a", 64), RawContents: "dGFy"}},
		{name: "invalid hash", copy: ContainerCopyFileContext{Source: "copy.tar", SHA256: "invalid"}},
		{name: "relative destination", copy: ContainerCopyFileContext{RawContents: "dGFy", Destination: "relative"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			resource := &PhysicalContainer{ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: "test"},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "image", CopyFiles: []ContainerCopyFileContext{testCase.copy}}}}
			validationErrors := resource.Validate(context.Background())
			if testCase.valid {
				require.Empty(t, validationErrors)
			} else {
				require.NotEmpty(t, validationErrors)
			}
		})
	}
}

// Verifies that GetLogSource completes confirmed missing runtime output without enabling
// capture for a container that never started or completing transient inspection failures.
func TestPhysicalContainerLogSourceMissingRuntimeCompletion(t *testing.T) {
	container := &PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "container", UID: "physical-uid", Generation: 1},
		Status: PhysicalContainerStatus{
			ContainerID: "runtime-id", Phase: PhysicalContainerPhaseUnknown,
			Conditions: []metav1.Condition{{
				Type: string(ConditionReady), Status: metav1.ConditionFalse, ObservedGeneration: 1,
				Reason: string(PhysicalContainerReasonRuntimeContainerMissing),
			}},
		},
	}
	source := container.GetLogSource()
	require.True(t, source.Complete)
	require.False(t, source.Available)
	container.Status.StartedAt = metav1.NowMicro()
	startedSource := container.GetLogSource()
	require.True(t, startedSource.Complete)
	require.True(t, startedSource.Available)
	container.Status.Conditions[0].Reason = string(PhysicalContainerReasonRuntimeContainerInspectFailed)
	require.False(t, container.GetLogSource().Complete)
	container.Status.Conditions[0].Reason = string(PhysicalContainerReasonRuntimeContainerMissing)
	container.Generation++
	require.False(t, container.GetLogSource().Complete)
}

func TestPhysicalContainerValidate(t *testing.T) {
	monitorPID := int64(42)
	invalidMonitorPID := int64(0)
	monitorTimestamp := metav1.NewMicroTime(time.Now().UTC())
	testCases := []struct {
		name          string
		container     PhysicalContainer
		expectedError string
	}{
		{
			name: "valid created container",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image"}},
			},
		},
		{
			name: "valid retained container monitor",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-container", Namespace: "test-namespace"},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef:               "test-image",
					RetainRuntimeContainer: true,
					MonitorPID:             &monitorPID,
					MonitorTimestamp:       monitorTimestamp,
				}},
			},
		},
		{
			name: "valid existing container",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{
					ContainerID: "existing-container-id",
					Stop:        true,
				},
			},
		},
		{
			name: "valid created container with port range",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image",
					Ports: []ContainerPort{
						{
							ContainerPort: 8080,
							RangeSize:     3,
							HostPort:      18080,
						},
					}},
				},
			},
		},
		{
			name: "valid created container with bind and volume mounts",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef: "test-image",
					VolumeMounts: []VolumeMount{
						{Type: BindMount, Source: "/host/data", Target: "/data"},
						{Type: NamedVolumeMount, VolumeRef: "test-volume", Target: "/cache"},
					},
				}},
			},
		},
		{
			name: "valid explicit same namespace references",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef: "test-namespace/test-image",
					VolumeMounts: []VolumeMount{
						{Type: NamedVolumeMount, VolumeRef: "test-namespace/test-volume", Target: "/cache"},
					},
					Networks: []ContainerNetworkConnectionConfig{
						{NetworkRef: "test-namespace/test-network"},
					},
				}},
			},
		},
		{
			name: "missing namespace",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-container",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image"}},
			},
			expectedError: "metadata.namespace",
		},
		{
			name: "missing container source",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
			},
			expectedError: "spec",
		},
		{
			name: "missing imageRef for created container",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{}},
			},
			expectedError: "spec.container.imageRef",
		},
		{
			name: "invalid imageRef",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "/"}},
			},
			expectedError: "spec.container.imageRef",
		},
		{
			name: "cross-namespace imageRef",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "other-namespace/test-image"}},
			},
			expectedError: "cross-namespace references are not supported",
		},
		{
			name: "imageRef conflicts with existing container ID",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{
					ContainerID: "existing-container-id", Container: &PhysicalContainerConfig{ImageRef: "test-image"},
				},
			},
			expectedError: "spec.container",
		},
		{
			name: "creation fields conflict with existing container ID",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{
					ContainerID: "existing-container-id", Container: &PhysicalContainerConfig{Command: []string{"run"}},
				},
			},
			expectedError: "spec.container",
		},
		{
			name: "retain runtime container conflicts with existing container ID",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{
					ContainerID: "existing-container-id", Container: &PhysicalContainerConfig{RetainRuntimeContainer: true},
				},
			},
			expectedError: "spec.container",
		},
		{
			name: "replaceExisting conflicts with existing container ID",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{
					ContainerID: "existing-container-id", Container: &PhysicalContainerConfig{ReplaceExisting: true},
				},
			},
			expectedError: "spec.container",
		},
		{
			name: "replaceExisting requires containerName",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image",
					ReplaceExisting: true},
				},
			},
			expectedError: "spec.container.containerName",
		},
		{
			name: "monitor requires retained container",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-container", Namespace: "test-namespace"},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef:         "test-image",
					MonitorPID:       &monitorPID,
					MonitorTimestamp: monitorTimestamp,
				}},
			},
			expectedError: "spec.container.monitorPID",
		},
		{
			name: "monitor pid requires timestamp",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-container", Namespace: "test-namespace"},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef:               "test-image",
					RetainRuntimeContainer: true,
					MonitorPID:             &monitorPID,
				}},
			},
			expectedError: "spec.container.monitorTimestamp",
		},
		{
			name: "monitor timestamp requires pid",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-container", Namespace: "test-namespace"},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef:               "test-image",
					RetainRuntimeContainer: true,
					MonitorTimestamp:       monitorTimestamp,
				}},
			},
			expectedError: "spec.container.monitorPID",
		},
		{
			name: "monitor pid must be valid",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-container", Namespace: "test-namespace"},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef:               "test-image",
					RetainRuntimeContainer: true,
					MonitorPID:             &invalidMonitorPID,
					MonitorTimestamp:       monitorTimestamp,
				}},
			},
			expectedError: "spec.container.monitorPID",
		},
		{
			name: "invalid container port range size",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image",
					Ports: []ContainerPort{
						{
							ContainerPort: 65535,
							RangeSize:     2,
						},
					}},
				},
			},
			expectedError: "spec.container.ports[0].rangeSize",
		},
		{
			name: "invalid host port range end",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image",
					Ports: []ContainerPort{
						{
							ContainerPort: 8080,
							RangeSize:     3,
							HostPort:      65534,
						},
					}},
				},
			},
			expectedError: "spec.container.ports[0].rangeSize",
		},
		{
			name: "unsupported port protocol",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image",
					Ports: []ContainerPort{
						{
							ContainerPort: 8080,
							Protocol:      commonapi.PortProtocol("SCTP"),
						},
					}},
				},
			},
			expectedError: "spec.container.ports[0].protocol",
		},
		{
			name: "invalid container name",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image",
					ContainerName: "-invalid-container"},
				},
			},
			expectedError: "spec.container.containerName",
		},
		{
			name: "bind mount requires source",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef:     "test-image",
					VolumeMounts: []VolumeMount{{Type: BindMount, Target: "/data"}},
				}},
			},
			expectedError: "spec.container.volumeMounts[0].source",
		},
		{
			name: "bind mount rejects volumeRef",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef: "test-image",
					VolumeMounts: []VolumeMount{{
						Type: BindMount, Source: "/host/data", VolumeRef: "test-volume", Target: "/data",
					}},
				}},
			},
			expectedError: "spec.container.volumeMounts[0].volumeRef",
		},
		{
			name: "volume mount requires volumeRef",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef:     "test-image",
					VolumeMounts: []VolumeMount{{Type: NamedVolumeMount, Target: "/data"}},
				}},
			},
			expectedError: "spec.container.volumeMounts[0].volumeRef",
		},
		{
			name: "volume mount rejects source",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef: "test-image",
					VolumeMounts: []VolumeMount{{
						Type: NamedVolumeMount, Source: "runtime-volume", VolumeRef: "test-volume", Target: "/data",
					}},
				}},
			},
			expectedError: "spec.container.volumeMounts[0].source",
		},
		{
			name: "volume mount rejects invalid volumeRef",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef: "test-image",
					VolumeMounts: []VolumeMount{{
						Type: NamedVolumeMount, VolumeRef: "/", Target: "/data",
					}},
				}},
			},
			expectedError: "spec.container.volumeMounts[0].volumeRef",
		},
		{
			name: "volume mount rejects cross-namespace volumeRef",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef: "test-image",
					VolumeMounts: []VolumeMount{{
						Type: NamedVolumeMount, VolumeRef: "other-namespace/test-volume", Target: "/data",
					}},
				}},
			},
			expectedError: "cross-namespace references are not supported",
		},
		{
			name: "network rejects cross-namespace reference",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef: "test-image",
					Networks: []ContainerNetworkConnectionConfig{{
						NetworkRef: "other-namespace/test-network",
					}},
				}},
			},
			expectedError: "cross-namespace references are not supported",
		},
		{
			name: "unsupported volume mount type",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{
					ImageRef:     "test-image",
					VolumeMounts: []VolumeMount{{Type: VolumeMountType("unsupported"), Target: "/data"}},
				}},
			},
			expectedError: "spec.container.volumeMounts[0].type",
		},
		{
			name: "missing label key",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image",
					Labels: []commonapi.Label{
						{Value: "test-value"},
					}},
				},
			},
			expectedError: "spec.container.labels[0].key",
		},
		{
			name: "missing label value",
			container: PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-container",
					Namespace: "test-namespace",
				},
				Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image",
					Labels: []commonapi.Label{
						{Key: "test-label"},
					}},
				},
			},
			expectedError: "spec.container.labels[0].value",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			errorList := tc.container.Validate(context.Background())
			if tc.expectedError == "" {
				require.Empty(t, errorList)
			} else {
				require.NotEmpty(t, errorList)
				require.Contains(t, errorList.ToAggregate().Error(), tc.expectedError)
			}
		})
	}
}

func TestPhysicalContainerValidateUpdateRejectsSpecChanges(t *testing.T) {
	oldContainer := &PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-container",
			Namespace: "test-namespace",
		},
		Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image"}},
	}
	newContainer := oldContainer.DeepCopy()
	newContainer.Spec.Container.ImageRef = "different-image"

	errorList := newContainer.ValidateUpdate(context.Background(), oldContainer)

	require.NotEmpty(t, errorList)
	require.Contains(t, errorList.ToAggregate().Error(), "spec")
}

func TestPhysicalContainerValidateUpdateAllowsStopRequest(t *testing.T) {
	oldContainer := &PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-container",
			Namespace: "test-namespace",
		},
		Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image"}},
	}
	newContainer := oldContainer.DeepCopy()
	newContainer.Spec.Stop = true

	errorList := newContainer.ValidateUpdate(context.Background(), oldContainer)

	require.Empty(t, errorList)
}

func TestPhysicalContainerValidateUpdateAllowsStatusUpdateDuringShutdown(t *testing.T) {
	commonapi.ResourceCreationProhibited.Store(true)
	defer commonapi.ResourceCreationProhibited.Store(false)

	oldContainer := &PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-container",
			Namespace: "test-namespace",
		},
		Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image"}},
	}
	newContainer := oldContainer.DeepCopy()
	newContainer.Status.Phase = PhysicalContainerPhaseRunning

	validationErr := newContainer.Validate(context.Background()).ToAggregate()
	require.Error(t, validationErr)
	require.Contains(t, validationErr.Error(), commonapi.ErrResourceCreationProhibited.Error())

	errorList := newContainer.ValidateUpdate(context.Background(), oldContainer)

	require.Empty(t, errorList)
}

func TestPhysicalContainerValidateUpdateRejectsClearingStop(t *testing.T) {
	oldContainer := &PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-container",
			Namespace: "test-namespace",
		},
		Spec: PhysicalContainerSpec{

			Stop: true, Container: &PhysicalContainerConfig{ImageRef: "test-image"},
		},
	}
	newContainer := oldContainer.DeepCopy()
	newContainer.Spec.Stop = false

	errorList := newContainer.ValidateUpdate(context.Background(), oldContainer)

	require.NotEmpty(t, errorList)
	require.Contains(t, errorList.ToAggregate().Error(), "spec.stop")
}

// Verifies that PhysicalContainer.Validate rejects deferring start for an existing container,
// permits default or explicit true for references, and permits deferred creation.
func TestPhysicalContainerValidateStartWithExistingContainer(t *testing.T) {
	t.Parallel()
	startFalse, startTrue := false, true
	for _, testCase := range []struct {
		name     string
		start    *bool
		existing bool
		valid    bool
	}{
		{name: "existing default", existing: true, valid: true},
		{name: "existing true", start: &startTrue, existing: true, valid: true},
		{name: "existing false", start: &startFalse, existing: true},
		{name: "created default", valid: true},
		{name: "created true", start: &startTrue, valid: true},
		{name: "created false", start: &startFalse, valid: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			container := &PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: "test"},
				Spec:       PhysicalContainerSpec{Start: testCase.start},
			}
			if testCase.existing {
				container.Spec.ContainerID = "existing-container"
			} else {
				container.Spec.Container = &PhysicalContainerConfig{ImageRef: "image"}
			}
			errorList := container.Validate(context.Background())
			if testCase.valid {
				require.Empty(t, errorList)
			} else {
				require.NotEmpty(t, errorList)
				require.Contains(t, errorList.ToAggregate().Error(), "spec.start")
			}
		})
	}
}

// Verifies that PhysicalContainer.ValidateUpdate allows requesting a deferred start, rejects deferring an
// already requested start, and leaves both input objects unchanged.
func TestPhysicalContainerValidateUpdateStartTransitions(t *testing.T) {
	t.Parallel()

	falseValue := false
	trueValue := true
	testCases := []struct {
		name     string
		oldStart *bool
		newStart *bool
		allowed  bool
	}{
		{name: "false to true", oldStart: &falseValue, newStart: &trueValue, allowed: true},
		{name: "false to default", oldStart: &falseValue, newStart: nil, allowed: true},
		{name: "default to false", oldStart: nil, newStart: &falseValue, allowed: false},
		{name: "true to false", oldStart: &trueValue, newStart: &falseValue, allowed: false},
		{name: "true to default", oldStart: &trueValue, newStart: nil, allowed: true},
		{name: "default to true", oldStart: nil, newStart: &trueValue, allowed: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			oldContainer := &PhysicalContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-container", Namespace: "test-namespace"},
				Spec:       PhysicalContainerSpec{Start: testCase.oldStart, Container: &PhysicalContainerConfig{ImageRef: "test-image"}},
			}
			newContainer := oldContainer.DeepCopy()
			newContainer.Spec.Start = testCase.newStart
			oldSnapshot, newSnapshot := oldContainer.DeepCopy(), newContainer.DeepCopy()

			errorList := newContainer.ValidateUpdate(context.Background(), oldContainer)

			if testCase.allowed {
				require.Empty(t, errorList)
			} else {
				require.NotEmpty(t, errorList)
				require.Contains(t, errorList.ToAggregate().Error(), "spec.start")
			}
			require.Equal(t, oldSnapshot, oldContainer)
			require.Equal(t, newSnapshot, newContainer)
		})
	}
}
