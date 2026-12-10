/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package apiserver_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that the API server maintains metadata.generation for V2 resources: it starts at 1 on create,
// increments only when the spec changes, and ignores client-supplied values, metadata-only updates and patches,
// and status updates and patches, including for Namespace, which has no spec.
func TestV2MetadataGenerationAPI(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultApiServerTestTimeout)
	defer cancel()
	serverInfo, startupErr := createApiServerForHttpHandlerTests(t.Name(), ctx)
	require.NoError(t, startupErr)
	defer serverInfo.Dispose()

	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "generation", Generation: 5}}
	require.NoError(t, serverInfo.Client.Create(ctx, namespace))
	require.Equal(t, int64(1), namespace.Generation)
	namespace.Annotations = map[string]string{"test": "updated"}
	namespace.Generation = 9
	require.NoError(t, serverInfo.Client.Update(ctx, namespace))
	require.Equal(t, int64(1), namespace.Generation)
	namespace.Status.Phase = apiv2.NamespacePhaseActive
	namespace.Generation = 9
	require.NoError(t, serverInfo.Client.Status().Update(ctx, namespace))
	require.Equal(t, int64(1), namespace.Generation)

	pid := int64(2147483647)
	process := &apiv2.PhysicalProcess{
		ObjectMeta: metav1.ObjectMeta{Name: "process", Namespace: namespace.Name, Generation: 5},
		Spec:       apiv2.PhysicalProcessSpec{PID: &pid},
	}
	require.NoError(t, serverInfo.Client.Create(ctx, process))
	require.Equal(t, int64(1), process.Generation)

	process.Labels = map[string]string{"test": "label"}
	process.Generation = 9
	require.NoError(t, serverInfo.Client.Update(ctx, process))
	require.Equal(t, int64(1), process.Generation)

	process.Status.LogsComplete = true
	process.Generation = 9
	require.NoError(t, serverInfo.Client.Status().Update(ctx, process))
	require.Equal(t, int64(1), process.Generation)

	process.Spec.Stop = true
	require.NoError(t, serverInfo.Client.Update(ctx, process))
	require.Equal(t, int64(2), process.Generation)

	statusPatch := ctrl_client.MergeFrom(process.DeepCopy())
	process.Status.Phase = apiv2.PhysicalProcessPhaseExited
	require.NoError(t, serverInfo.Client.Status().Patch(ctx, process, statusPatch))
	require.Equal(t, int64(2), process.Generation)

	metadataPatch := ctrl_client.MergeFrom(process.DeepCopy())
	process.Annotations = map[string]string{"test": "patched"}
	require.NoError(t, serverInfo.Client.Patch(ctx, process, metadataPatch))
	require.Equal(t, int64(2), process.Generation)

	stored := &apiv2.PhysicalProcess{}
	require.NoError(t, serverInfo.Client.Get(ctx, process.NamespacedName(), stored))
	require.Equal(t, int64(2), stored.Generation)
	require.True(t, stored.Status.LogsComplete)
	require.Equal(t, apiv2.PhysicalProcessPhaseExited, stored.Status.Phase)
	require.Equal(t, "label", stored.Labels["test"])
	require.Equal(t, "patched", stored.Annotations["test"])
}
