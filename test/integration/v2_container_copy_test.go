/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that PhysicalContainer directory copies apply the declared default owner, group and umask, and that an
// omitted umask yields 0755 directories and 0644 files regardless of private source permissions.
func TestV2PhysicalContainerDirectoryCopyOwnershipAndPermissions(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	namespace := createV2ExecNamespace(t, ctx, client, "v2-copy-directory-ownership")
	image := &apiv2.PhysicalContainerImage{ObjectMeta: metav1.ObjectMeta{Name: "image", Namespace: namespace.Name},
		Spec: apiv2.PhysicalContainerImageSpec{Image: &apiv2.PhysicalContainerImageConfig{Image: namespace.Name + "-image"}}}
	require.NoError(t, client.Create(ctx, image))
	source := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(source, "private"), 0700))
	require.NoError(t, usvc_io.WriteFile(filepath.Join(source, "private", "adapter.dll"), []byte("adapter"), 0600))
	strictUmask := fs.FileMode(077)
	resource := &apiv2.PhysicalContainer{ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec: apiv2.PhysicalContainerSpec{Container: &apiv2.PhysicalContainerConfig{
			ImageRef: image.Name, ContainerName: namespace.Name,
			CopyFiles: []apiv2.ContainerCopyFileContext{
				{Directory: source, Destination: "/opt/default", DefaultOwner: 1000, DefaultGroup: 1001},
				{Directory: source, Destination: "/opt/strict", Umask: &strictUmask},
			},
		}}}
	require.NoError(t, client.Create(ctx, resource))
	running := waitObjectAssumesStateEx(t, ctx, client, resource.NamespacedName(), func(current *apiv2.PhysicalContainer) (bool, error) {
		return current.Status.Phase == apiv2.PhysicalContainerPhaseRunning, nil
	})
	copied, copiedErr := containerOrchestrator.GetCreatedFiles(running.Status.ContainerID)
	require.NoError(t, copiedErr)
	require.Len(t, copied, 2)
	headers := make(map[string]*tar.Header)
	for _, copy := range copied {
		reader := tar.NewReader(bytes.NewReader(copy.Tar.Bytes()))
		for {
			header, nextErr := reader.Next()
			if errors.Is(nextErr, io.EOF) {
				break
			}
			require.NoError(t, nextErr)
			headers[header.Name] = header
		}
	}
	for _, expected := range []struct {
		name       string
		uid, gid   int
		permission int64
	}{
		{name: "opt/default/private", uid: 1000, gid: 1001, permission: 0755},
		{name: "opt/default/private/adapter.dll", uid: 1000, gid: 1001, permission: 0644},
		{name: "opt/strict/private", permission: 0700},
		{name: "opt/strict/private/adapter.dll", permission: 0600},
	} {
		header := headers[expected.name]
		require.NotNil(t, header, expected.name)
		require.Equal(t, expected.uid, header.Uid, expected.name)
		require.Equal(t, expected.gid, header.Gid, expected.name)
		require.Equal(t, expected.permission, header.Mode&0777, expected.name)
	}
	require.NoError(t, client.Delete(ctx, resource))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, resource)
}

// Verifies that PhysicalContainer copies verified file and inline archives before startup, fails for missing, mismatched,
// or uncopyable archives without starting the container, skips copying when stop precedes creation, and never deletes
// the caller-owned source archive.
func TestV2PhysicalContainerCopyArchives(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"file", "inline", "hash-failure", "missing", "copy-failure", "create-failure", "early-stop"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			t.Cleanup(cancel)
			namespace := createV2ExecNamespace(t, ctx, client, "v2-copy-"+scenario)
			switch scenario {
			case "copy-failure":
				containerOrchestrator.FailNextCopyFiles(namespace.Name, errors.New("archive copy denied"))
			case "create-failure":
				containerOrchestrator.FailNextCreateContainer(namespace.Name,
					errors.Join(containers.ErrCouldNotAllocate, errors.New("container creation denied")))
			}
			image := &apiv2.PhysicalContainerImage{ObjectMeta: metav1.ObjectMeta{Name: "image", Namespace: namespace.Name},
				Spec: apiv2.PhysicalContainerImageSpec{Image: &apiv2.PhysicalContainerImageConfig{Image: namespace.Name + "-image"}}}
			require.NoError(t, client.Create(ctx, image))
			writer := usvc_io.NewTarWriter()
			now := time.Now()
			require.NoError(t, writer.WriteFile([]byte("dependency"), "dependency.txt", 0, 0, 0644, now, now, now))
			buffer, finalizeErr := writer.Buffer()
			require.NoError(t, finalizeErr)
			source := filepath.Join(t.TempDir(), "copy.tar")
			require.NoError(t, usvc_io.WriteFile(source, buffer.Bytes(), 0600))
			hash := sha256.Sum256(buffer.Bytes())
			copyContext := apiv2.ContainerCopyFileContext{Source: source, SHA256: fmt.Sprintf("%x", hash)}
			switch scenario {
			case "hash-failure":
				copyContext.SHA256 = strings.Repeat("0", 64)
			case "missing":
				require.NoError(t, os.Remove(source))
			case "inline":
				copyContext = apiv2.ContainerCopyFileContext{RawContents: base64.StdEncoding.EncodeToString(buffer.Bytes())}
			}
			resource := &apiv2.PhysicalContainer{ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
				Spec: apiv2.PhysicalContainerSpec{Stop: scenario == "early-stop", Container: &apiv2.PhysicalContainerConfig{
					ImageRef: image.Name, ContainerName: namespace.Name, CopyFiles: []apiv2.ContainerCopyFileContext{copyContext},
				}}}
			require.NoError(t, client.Create(ctx, resource))
			phase := apiv2.PhysicalContainerPhaseRunning
			switch scenario {
			case "hash-failure", "missing", "copy-failure", "create-failure":
				phase = apiv2.PhysicalContainerPhaseFailed
			case "early-stop":
				phase = apiv2.PhysicalContainerPhaseExited
			}
			observed := waitObjectAssumesStateEx(t, ctx, client, resource.NamespacedName(), func(current *apiv2.PhysicalContainer) (bool, error) {
				return current.Status.Phase == phase, nil
			})
			switch phase {
			case apiv2.PhysicalContainerPhaseRunning:
				copied, copiedErr := containerOrchestrator.GetCreatedFiles(observed.Status.ContainerID)
				require.NoError(t, copiedErr)
				require.Len(t, copied, 1)
				require.Equal(t, buffer.Bytes(), copied[0].Tar.Bytes())
			case apiv2.PhysicalContainerPhaseExited:
				require.Zero(t, containerOrchestrator.CopyFilesCallCount(namespace.Name))
			}
			require.NoError(t, client.Delete(ctx, resource))
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, resource)
			if scenario != "missing" && scenario != "inline" {
				require.FileExists(t, source)
			}
		})
	}
}

// Verifies that deleting a PhysicalContainer during an outstanding archive copy completes once the copy settles,
// and leaves the caller-owned source archive in place.
func TestV2PhysicalContainerDeletionSettlesArchiveCopy(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	namespace := createV2ExecNamespace(t, ctx, client, "v2-copy-deleting")
	unblock := containerOrchestrator.BlockCopyFiles(namespace.Name)
	t.Cleanup(unblock)
	image := &apiv2.PhysicalContainerImage{ObjectMeta: metav1.ObjectMeta{Name: "image", Namespace: namespace.Name},
		Spec: apiv2.PhysicalContainerImageSpec{Image: &apiv2.PhysicalContainerImageConfig{Image: namespace.Name + "-image"}}}
	require.NoError(t, client.Create(ctx, image))
	source := filepath.Join(t.TempDir(), "copy.tar")
	writer := usvc_io.NewTarWriter()
	now := time.Now()
	require.NoError(t, writer.WriteFile([]byte("data"), "data", 0, 0, 0644, now, now, now))
	buffer, finalizeErr := writer.Buffer()
	require.NoError(t, finalizeErr)
	require.NoError(t, usvc_io.WriteFile(source, buffer.Bytes(), 0600))
	hash := sha256.Sum256(buffer.Bytes())
	resource := &apiv2.PhysicalContainer{ObjectMeta: metav1.ObjectMeta{Name: "container", Namespace: namespace.Name},
		Spec: apiv2.PhysicalContainerSpec{Container: &apiv2.PhysicalContainerConfig{ImageRef: image.Name, ContainerName: namespace.Name,
			CopyFiles: []apiv2.ContainerCopyFileContext{{Source: source, SHA256: fmt.Sprintf("%x", hash)}},
		}}}
	require.NoError(t, client.Create(ctx, resource))
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
		return containerOrchestrator.CopyFilesCallCount(namespace.Name) == 1, nil
	}), "archive copy did not start")
	require.NoError(t, client.Delete(ctx, resource))
	require.FileExists(t, source)
	unblock()
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, resource)
	require.FileExists(t, source)
}
