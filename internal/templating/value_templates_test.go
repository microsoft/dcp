/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package templating_test

import (
	"path/filepath"
	"testing"
	"text/template"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1 "github.com/microsoft/dcp/api/v1"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/internal/statestore"
	"github.com/microsoft/dcp/internal/templating"
	"github.com/microsoft/dcp/pkg/commonapi"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

func TestExecuteTemplateFastPath(t *testing.T) {
	t.Parallel()

	tmpl := template.New("test")

	tests := []struct {
		name  string
		input string
	}{
		{name: "empty"},
		{name: "plain text", input: "hello"},
		{name: "number", input: "8080"},
		{name: "path", input: "/usr/bin/env"},
		{name: "values with spaces", input: "value with  spaces  and\t tabs"},
		{name: "single opening brace", input: "{not a template}"},
		{name: "single closing brace", input: "}"},
		{name: "closing delimiter only", input: "}}"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result, err := templating.ExecuteTemplate(tmpl, &apiv1.Container{}, tc.input, "test", logr.Discard())

			require.NoError(t, err)
			require.Equal(t, tc.input, result)
		})
	}
}

func TestExecuteTemplateSubstitution(t *testing.T) {
	t.Parallel()

	tmpl := template.New("test")
	container := &apiv1.Container{}

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{name: "builtin function", input: `{{ printf "hello" }}`, expected: "hello"},
		{name: "multiple actions", input: `address: {{ printf "localhost" }}:{{ printf "8080" }}`, expected: "address: localhost:8080"},
		{name: "promoted metadata field", input: `{{ .Name }}`, expected: ""},
		{name: "control structure", input: `{{- if true -}}yes{{- end -}}`, expected: "yes"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result, err := templating.ExecuteTemplate(tmpl, container, tc.input, "test", logr.Discard())

			require.NoError(t, err)
			require.Equal(t, tc.expected, result)
		})
	}
}

func TestExecuteTemplateUnparsableInput(t *testing.T) {
	t.Parallel()

	tmpl := template.New("test")

	unparsableInputs := []string{
		`{{`,
		`unclosed {{ template`,
		`{{-`,
	}

	for _, input := range unparsableInputs {
		t.Run(input, func(t *testing.T) {
			t.Parallel()

			result, err := templating.ExecuteTemplate(tmpl, &apiv1.Container{}, input, "test", logr.Discard())

			require.NoError(t, err)
			require.Equal(t, input, result)
		})
	}
}

// Verifies that a portForServing template for an Executable never allocates a port that the Executable declares for
// another service, even when that is the only candidate, and reports the failed allocation as a permanent error.
func TestExecutablePortForServingAvoidsDeclaredProducerPorts(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	storeDirectory := t.TempDir()
	require.NoError(t, usvc_io.EnsureRestrictedDirectory(storeDirectory, osutil.PermissionOnlyOwnerReadWriteTraverse))
	store, openErr := statestore.Open(ctx, statestore.Options{Path: filepath.Join(storeDirectory, "state.sqlite3")})
	require.NoError(t, openErr)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	owner, ownerErr := process.This()
	require.NoError(t, ownerErr)
	t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
	// The declared port is the only candidate, so the template allocation can succeed only by taking it.
	t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26130-26130")
	networking.ConfigureStateStorePortAllocator(store, owner)
	t.Cleanup(func() { networking.ConfigureStateStorePortAllocator(nil, process.ProcessHandle{}) })

	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.AddToScheme(scheme))
	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "dynamic"}},
	).Build()
	exe := &apiv1.Executable{ObjectMeta: metav1.ObjectMeta{Name: "producer", Annotations: map[string]string{
		commonapi.ServiceProducerAnnotation: `[{"serviceName":"fixed","address":"127.0.0.1","port":26130},{"serviceName":"dynamic","address":"127.0.0.1"}]`,
	}}}
	reservations := &networking.PortReservationSet{}
	defer reservations.Release(ctx, logr.Discard())
	tmpl, tmplErr := templating.NewSpecValueTemplate(ctx, apiClient, exe, map[types.NamespacedName]int32{}, reservations, logr.Discard())
	require.NoError(t, tmplErr)
	const input = `{{portForServing "dynamic"}}`
	result, executeErr := templating.ExecuteTemplate(tmpl, exe, input, "argument", logr.Discard())
	require.ErrorContains(t, executeErr, "could not allocate a port for service")
	require.False(t, templating.IsTransientTemplateError(executeErr))
	require.Empty(t, result)
}
