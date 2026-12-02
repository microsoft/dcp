//go:build !windows

/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that PhysicalContainerImageReconciler fails a build whose file secret is a named pipe and reports the
// secret path, instead of blocking the build until a writer opens the pipe.
func TestV2PhysicalContainerImageControllerRejectsNamedPipeFileSecret(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()

	secretPath := filepath.Join(t.TempDir(), "secret-pipe")
	require.NoError(t, unix.Mkfifo(secretPath, uint32(osutil.PermissionOnlyOwnerReadWrite)))
	namespace := createActiveV2Namespace(t, ctx, "v2-pci-pipe-file-secret")
	image := &apiv2.PhysicalContainerImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pipe-file-secret",
			Namespace: namespace.Name,
		},
		Spec: apiv2.PhysicalContainerImageSpec{Image: &apiv2.PhysicalContainerImageConfig{
			Image: "v2-pci-pipe-file-secret-target",
			Build: &apiv2.ContainerBuildContext{
				Digest:         "context-v1",
				ContextArchive: &apiv2.ContainerBuildContextArchive{RawContents: "dGVzdA=="},
				Secrets: []apiv2.ContainerBuildSecret{{
					Type:   apiv2.FileSecret,
					ID:     "secret",
					Source: secretPath,
				}},
			},
		}},
	}
	require.NoError(t, client.Create(ctx, image))

	failedImage := waitPhysicalContainerImagePhase(t, ctx, image.NamespacedName(), apiv2.PhysicalContainerImagePhaseFailed)
	requireReadyCondition(t, failedImage.Status.Conditions, metav1.ConditionFalse, apiv2.PhysicalContainerImageReasonBuildFailed)
	readyCondition := apimeta.FindStatusCondition(failedImage.Status.Conditions, string(apiv2.ConditionReady))
	require.NotNil(t, readyCondition)
	require.Contains(t, readyCondition.Message, secretPath)
	require.Contains(t, readyCondition.Message, "not a regular file")
}
