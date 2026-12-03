/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/testutil"
)

type uncertainPhysicalCreateClient struct {
	ctrl_client.Client
	kind          string
	attempts      atomic.Int32
	created       chan struct{}
	release       <-chan struct{}
	alreadyExists bool
	foreign       bool
}

func (client *uncertainPhysicalCreateClient) Create(ctx context.Context, obj ctrl_client.Object, options ...ctrl_client.CreateOption) error {
	target := false
	switch obj.(type) {
	case *apiv2.PhysicalContainer:
		target = client.kind == "container"
	case *apiv2.PhysicalContainerImage:
		target = client.kind == "image"
	}
	if target {
		client.attempts.Add(1)
	}
	var createErr error
	if target && client.foreign {
		committed := obj.DeepCopyObject().(ctrl_client.Object)
		foreignOwner := &apiv2.LogicalContainer{ObjectMeta: metav1.ObjectMeta{Name: "another-owner", Namespace: obj.GetNamespace(), UID: "foreign-uid"}}
		committed.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(foreignOwner, apiv2.GroupVersion.WithKind("LogicalContainer"))})
		createErr = client.Client.Create(ctx, committed, options...)
	} else {
		createErr = client.Client.Create(ctx, obj, options...)
	}
	if createErr != nil || !target {
		return createErr
	}
	close(client.created)
	select {
	case <-client.release:
		if client.alreadyExists {
			resource := "physicalcontainers"
			if client.kind == "image" {
				resource = "physicalcontainerimages"
			}
			return apierrors.NewAlreadyExists(apiv2.GroupVersion.WithResource(resource).GroupResource(), obj.GetName())
		}
		return errors.New("injected response failure after committed physical resource create")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Verifies that lifecycle preparation, lookup, and physical resource declaration run in one Pending pass,
// committed creates recover on reconciliation, AlreadyExists validates ownership, and concurrent stop reaches owned physical resources.
func TestV2LogicalContainerResolvesUncertainPhysicalCreate(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name          string
		kind          string
		alreadyExists bool
		foreign       bool
	}{
		{name: "container", kind: "container"},
		{name: "image", kind: "image"},
		{name: "container-already-exists", kind: "container", alreadyExists: true},
		{name: "image-already-exists", kind: "image", alreadyExists: true},
		{name: "foreign-container", kind: "container", alreadyExists: true, foreign: true},
		{name: "foreign-image", kind: "image", alreadyExists: true, foreign: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseResponse := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseResponse()
			var decorated *uncertainPhysicalCreateClient
			server, environment, startErr := StartTestEnvironmentWithOptions(t, ctx,
				NamespaceController|LogicalContainerController|PhysicalContainerController|PhysicalContainerImageController,
				t.Name(), t.TempDir(), TestEnvironmentOptions{
					DecorateAPIClient: func(client ctrl_client.Client) ctrl_client.Client {
						decorated = &uncertainPhysicalCreateClient{
							Client: client, kind: testCase.kind, created: make(chan struct{}), release: release,
							alreadyExists: testCase.alreadyExists, foreign: testCase.foreign,
						}
						return decorated
					},
				})
			require.NoError(t, startErr)
			namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "uncertain-create"}}
			require.NoError(t, server.Client.Create(ctx, namespace))
			logical := &apiv2.LogicalContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "logical", Namespace: namespace.Name},
				Spec: apiv2.LogicalContainerSpec{
					Mode:          apiv2.LogicalContainerModePersistent,
					ContainerName: "uncertain-runtime",
					Container:     &apiv2.LogicalContainerConfig{Image: &apiv2.PhysicalContainerImageConfig{Image: "uncertain-image"}},
				},
			}
			require.NoError(t, server.Client.Create(ctx, logical))
			select {
			case <-decorated.created:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			pending := &apiv2.LogicalContainer{}
			require.NoError(t, server.Client.Get(ctx, logical.NamespacedName(), pending))
			require.Empty(t, pending.Status.LifecycleKey, "preparation and lookup must not publish intermediate phases before declaring the physical resource")
			name := types.NamespacedName{Namespace: namespace.Name, Name: "logical-" + string(logical.UID)}
			expectedPhase := apiv2.LogicalContainerPhaseRunning
			if testCase.kind == "container" && !testCase.foreign {
				waitObjectAssumesStateEx(t, ctx, server.Client, name, func(current *apiv2.PhysicalContainer) (bool, error) {
					return current.Status.Phase == apiv2.PhysicalContainerPhaseRunning, nil
				})
				require.NoError(t, retryOnConflictEx(ctx, server.Client, logical.NamespacedName(), func(updateCtx context.Context, current *apiv2.LogicalContainer) error {
					current.Spec.Stop = true
					return server.Client.Update(updateCtx, current)
				}))
				expectedPhase = apiv2.LogicalContainerPhaseExited
			}
			releaseResponse()
			if testCase.foreign {
				failed := waitObjectAssumesStateEx(t, ctx, server.Client, logical.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
					return current.Status.Phase == apiv2.LogicalContainerPhaseFailed, nil
				})
				require.Contains(t, failed.Status.Conditions[0].Message, "different owner")
				require.Equal(t, int32(1), decorated.attempts.Load())
				// The startup lease is released by the reconciliation after the one that projects the terminal phase.
				waitResourceLeaseReleasedEx(t, ctx, environment.StateStore, environment.ResourceLeaseOwner, logical)
				var foreign ctrl_client.Object = &apiv2.PhysicalContainer{}
				if testCase.kind == "image" {
					foreign = &apiv2.PhysicalContainerImage{}
				}
				require.NoError(t, server.Client.Get(ctx, name, foreign))
				require.False(t, metav1.IsControlledBy(foreign, logical))
				require.NoError(t, server.Client.Delete(ctx, logical))
				ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, logical)
				require.NoError(t, server.Client.Get(ctx, name, foreign))
				require.True(t, foreign.GetDeletionTimestamp().IsZero())
				require.NoError(t, server.Client.Delete(ctx, foreign))
				return
			}
			settled := waitObjectAssumesStateEx(t, ctx, server.Client, logical.NamespacedName(), func(current *apiv2.LogicalContainer) (bool, error) {
				return current.Status.Phase == expectedPhase, nil
			})
			require.NotEmpty(t, settled.Status.ContainerID)
			require.Equal(t, name.Name, settled.Status.PhysicalContainerRef)
			require.Equal(t, int32(1), decorated.attempts.Load())
			physical := &apiv2.PhysicalContainer{}
			require.NoError(t, server.Client.Get(ctx, name, physical))
			require.True(t, metav1.IsControlledBy(physical, logical))
			if testCase.kind == "container" {
				require.True(t, physical.Spec.Stop)
				require.Equal(t, apiv2.PhysicalContainerPhaseExited, physical.Status.Phase)
			}
		})
	}
}
