/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package v2

import (
	"context"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	apiserver_resource "github.com/tilt-dev/tilt-apiserver/pkg/server/builder/resource"
	apiserver_resourcestrategy "github.com/tilt-dev/tilt-apiserver/pkg/server/builder/resource/resourcestrategy"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/microsoft/dcp/pkg/commonapi"
)

// Verifies that every persisted V2 resource provides both creation and update validation hooks.
func TestPersistentResourcesValidateCreationAndUpdates(t *testing.T) {
	t.Parallel()
	for _, resource := range PersistentTypes {
		t.Run(resource.GetGroupVersionResource().Resource, func(t *testing.T) {
			t.Parallel()
			require.Implements(t, (*apiserver_resourcestrategy.Validater)(nil), resource)
			require.Implements(t, (*apiserver_resourcestrategy.ValidateUpdater)(nil), resource)
		})
	}
}

// Verifies that every persisted V2 resource starts at generation 1 on create, ignoring client-supplied
// values, and that resources with a spec keep the stored generation when an update leaves the spec unchanged.
func TestPersistentResourcesMaintainGeneration(t *testing.T) {
	t.Parallel()
	for _, resource := range PersistentTypes {
		t.Run(resource.GetGroupVersionResource().Resource, func(t *testing.T) {
			t.Parallel()
			require.Implements(t, (*apiserver_resourcestrategy.PrepareForCreater)(nil), resource)
			created := resource.New().(apiserver_resource.Object)
			created.GetObjectMeta().Generation = 7
			created.(apiserver_resourcestrategy.PrepareForCreater).PrepareForCreate(context.Background())
			require.Equal(t, int64(1), created.GetObjectMeta().Generation)

			if !reflect.ValueOf(resource).Elem().FieldByName("Spec").IsValid() {
				return
			}
			require.Implements(t, (*apiserver_resourcestrategy.PrepareForUpdater)(nil), resource)
			old := resource.New().(apiserver_resource.Object)
			old.GetObjectMeta().Generation = 3
			updated := resource.New().(apiserver_resource.Object)
			updated.GetObjectMeta().Generation = 7
			updated.(apiserver_resourcestrategy.PrepareForUpdater).PrepareForUpdate(context.Background(), old)
			require.Equal(t, int64(3), updated.GetObjectMeta().Generation)
		})
	}
}

// Verifies that prepareGenerationForUpdate keeps the stored generation for semantically equal specs,
// increments it for spec changes, and ignores the generation supplied with the update.
func TestPrepareGenerationForUpdate(t *testing.T) {
	t.Parallel()
	type testSpec struct {
		Stop bool
		Args []string
	}
	testCases := []struct {
		name               string
		spec               testSpec
		oldSpec            testSpec
		expectedGeneration int64
	}{
		{name: "unchanged spec", spec: testSpec{Args: []string{"a"}}, oldSpec: testSpec{Args: []string{"a"}}, expectedGeneration: 4},
		{name: "nil and empty slices are equal", spec: testSpec{Args: []string{}}, oldSpec: testSpec{}, expectedGeneration: 4},
		{name: "changed spec", spec: testSpec{Stop: true}, oldSpec: testSpec{}, expectedGeneration: 5},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			objectMeta := metav1.ObjectMeta{Generation: 42}
			oldObjectMeta := metav1.ObjectMeta{Generation: 4}
			prepareGenerationForUpdate(&objectMeta, &oldObjectMeta, &testCase.spec, &testCase.oldSpec)
			require.Equal(t, testCase.expectedGeneration, objectMeta.Generation)
		})
	}
}

// Verifies that typed condition reasons preserve the status strings consumed by API clients.
func TestConditionReasonsPreserveStatusValues(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		reason ConditionReason
		value  string
	}{
		{LogicalContainerReasonStarting, "Starting"},
		{LogicalContainerReasonStopping, "Stopping"},
		{LogicalProcessReasonStopped, "Stopped"},
		{LogicalContainerNetworkReasonReady, "Ready"},
		{LogicalServiceReasonAllocated, "Allocated"},
		{LogicalServiceReasonReady, "Ready"},
		{ContainerExecReasonContainerUnavailable, "ContainerUnavailable"},
		{ContainerExecReasonStopping, "Stopping"},
		{LogicalContainerExecReasonMissing, "Missing"},
		{LogicalContainerExecReasonCompleted, "Completed"},
		{LogicalProcessReasonFailedToStart, "FailedToStart"},
		{LogicalContainerNetworkReasonLookupFailed, "LookupFailed"},
		{PhysicalContainerReasonResolvingRuntimeContainer, "ResolvingRuntimeContainer"},
	} {
		t.Run(testCase.value, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, testCase.value, string(testCase.reason))
		})
	}
}

// Verifies that both process APIs accept supported ambient environment behaviors, default to inheritance,
// and reject unsupported values at the nested behavior field.
func TestProcessAmbientEnvironmentValidation(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name     string
		behavior EnvironmentBehavior
		valid    bool
	}{
		{"default", "", true},
		{"inherit", EnvironmentBehaviorInherit, true},
		{"do not inherit", EnvironmentBehaviorDoNotInherit, true},
		{"unsupported", "Unknown", false},
		{"incorrect casing", "inherit", false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			environment := AmbientEnvironment{Behavior: testCase.behavior}
			expectedBehavior := testCase.behavior
			if expectedBehavior == "" {
				expectedBehavior = EnvironmentBehaviorInherit
			}
			require.Equal(t, expectedBehavior, environment.EffectiveBehavior())
			metadata := metav1.ObjectMeta{Name: "process", Namespace: "test"}
			logical := &LogicalProcess{ObjectMeta: metadata, Spec: LogicalProcessSpec{
				Process: &LogicalProcessConfig{ExecutablePath: "program", AmbientEnvironment: environment},
			}}
			physical := &PhysicalProcess{ObjectMeta: metadata, Spec: PhysicalProcessSpec{
				Process: &PhysicalProcessConfig{ExecutablePath: "program", AmbientEnvironment: environment},
			}}
			for _, validationErrors := range []field.ErrorList{
				logical.Validate(t.Context()), physical.Validate(t.Context()),
			} {
				if testCase.valid {
					require.Empty(t, validationErrors)
				} else {
					require.Len(t, validationErrors, 1)
					require.Equal(t, "spec.process.ambientEnvironment.behavior", validationErrors[0].Field)
					require.Equal(t, field.ErrorTypeNotSupported, validationErrors[0].Type)
				}
			}
		})
	}
}

func TestNamespacedName(t *testing.T) {
	obj := &metav1.PartialObjectMetadata{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-object",
			Namespace: "test-namespace",
		},
	}

	require.Equal(t, types.NamespacedName{Namespace: "test-namespace", Name: "test-object"}, NamespacedName(obj))
}

func TestValidateNamespacedResourceMetadata(t *testing.T) {
	testCases := []struct {
		name          string
		namespace     string
		expectedError string
	}{
		{
			name:      "valid namespace",
			namespace: "test-namespace",
		},
		{
			name:          "missing namespace",
			expectedError: "metadata.namespace",
		},
		{
			name:          "invalid namespace",
			namespace:     "Invalid_Namespace",
			expectedError: "metadata.namespace",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			obj := &metav1.PartialObjectMetadata{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-object",
					Namespace: tc.namespace,
				},
			}

			errorList := ValidateNamespacedResourceMetadata(obj)
			if tc.expectedError == "" {
				require.Empty(t, errorList)
			} else {
				require.NotEmpty(t, errorList)
				require.Contains(t, errorList.ToAggregate().Error(), tc.expectedError)
			}
		})
	}
}

// Verifies that ValidateSameNamespaceResourceReference rejects invalid names and namespaces
// while accepting unqualified names and explicitly qualified same-namespace references.
func TestValidateSameNamespaceResourceReference(t *testing.T) {
	testCases := []struct {
		name          string
		reference     string
		expectedError string
	}{
		{
			name:      "name",
			reference: "test-resource",
		},
		{
			name:      "explicit same namespace",
			reference: "test-namespace/test-resource",
		},
		{
			name:          "missing reference",
			expectedError: "reference must be set",
		},
		{
			name:          "cross namespace",
			reference:     "other-namespace/test-resource",
			expectedError: "cross-namespace references are not supported",
		},
		{
			name:          "missing explicit namespace",
			reference:     "/test-resource",
			expectedError: "lowercase RFC 1123 label",
		},
		{
			name:          "missing explicit name",
			reference:     "test-namespace/",
			expectedError: "lowercase RFC 1123 subdomain",
		},
		{
			name:          "additional separator",
			reference:     "test-namespace/test-resource/extra",
			expectedError: "lowercase RFC 1123 subdomain",
		},
		{
			name:          "invalid explicit namespace",
			reference:     "INVALID/test-resource",
			expectedError: "lowercase RFC 1123 label",
		},
		{
			name:          "invalid name",
			reference:     "INVALID",
			expectedError: "lowercase RFC 1123 subdomain",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			errorList := ValidateSameNamespaceResourceReference(
				tc.reference,
				"test-namespace",
				field.NewPath("spec", "reference"),
			)
			if tc.expectedError == "" {
				require.Empty(t, errorList)
			} else {
				require.NotEmpty(t, errorList)
				require.Contains(t, errorList.ToAggregate().Error(), tc.expectedError)
			}
		})
	}
}

func TestResourceCreationProhibited(t *testing.T) {
	commonapi.ResourceCreationProhibited.Store(true)
	defer commonapi.ResourceCreationProhibited.Store(false)

	testCases := []struct {
		name     string
		validate func() error
	}{
		{
			name: "namespace",
			validate: func() error {
				namespace := &Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: "test-namespace"},
				}
				return namespace.Validate(context.Background()).ToAggregate()
			},
		},
		{
			name: "physical container image",
			validate: func() error {
				image := &PhysicalContainerImage{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-image",
						Namespace: "test-namespace",
					},
					Spec: PhysicalContainerImageSpec{Image: &PhysicalContainerImageConfig{Image: "test-image"}},
				}
				return image.Validate(context.Background()).ToAggregate()
			},
		},
		{
			name: "physical container",
			validate: func() error {
				container := &PhysicalContainer{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-container",
						Namespace: "test-namespace",
					},
					Spec: PhysicalContainerSpec{Container: &PhysicalContainerConfig{ImageRef: "test-image"}},
				}
				return container.Validate(context.Background()).ToAggregate()
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			validationErr := tc.validate()
			require.Error(t, validationErr)
			require.Contains(t, validationErr.Error(), commonapi.ErrResourceCreationProhibited.Error())
		})
	}
}
