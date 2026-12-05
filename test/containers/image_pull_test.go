/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package containers_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/testutil/containertest"
)

const pullImageReference = "mcr.microsoft.com/azurelinux/distroless/minimal:3.0.20260809"

// Verifies that PullImage returns a reference each runtime can inspect, and that inspecting it and the resolved image ID
// return the same image with the pulled tag.
func TestPullAndInspectImageMethods(t *testing.T) {
	t.Parallel()

	forEachHealthyRuntime(t, func(t *testing.T, ctx context.Context, runtime containertest.Runtime) {
		imageReference, pullErr := runtime.Orchestrator.PullImage(ctx, containers.PullImageOptions{
			Image: pullImageReference,
		})
		require.NoError(t, pullErr)
		require.NotEmpty(t, imageReference)

		byName, inspectNameErr := runtime.Orchestrator.InspectImages(ctx, containers.InspectImagesOptions{
			Images: []string{imageReference},
		})
		require.NoError(t, inspectNameErr)
		require.Len(t, byName, 1)
		require.NotEmpty(t, byName[0].Id)
		require.Contains(t, byName[0].Tags, pullImageReference)

		byID, inspectIDErr := runtime.Orchestrator.InspectImages(ctx, containers.InspectImagesOptions{
			Images: []string{byName[0].Id},
		})
		require.NoError(t, inspectIDErr)
		require.Len(t, byID, 1)
		require.NotEmpty(t, byID[0].Id)
		require.Equal(t, byName[0].Id, byID[0].Id)
		require.Contains(t, byID[0].Tags, pullImageReference)
	})
}
