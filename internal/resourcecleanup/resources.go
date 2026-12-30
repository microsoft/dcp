/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package resourcecleanup

import (
	"k8s.io/apimachinery/pkg/runtime/schema"

	apiv1 "github.com/microsoft/dcp/api/v1"
	apiv2 "github.com/microsoft/dcp/api/v2"
)

// CleanupResource describes a resource kind and the resource kinds that must be cleaned up first.
type CleanupResource struct {
	GVR schema.GroupVersionResource

	// CleanUpAfter specifies what other resource kinds need to be cleaned up first.
	CleanUpAfter []schema.GroupVersionResource
}

// ShutdownResources are resource kinds that need to be automatically cleaned up at shutdown.
var ShutdownResources = []*CleanupResource{
	{
		GVR: (&apiv1.ContainerExec{}).GetGroupVersionResource(),
	},
	{
		GVR: (&apiv1.ExecutableReplicaSet{}).GetGroupVersionResource(),
	},
	{
		GVR: (&apiv1.Service{}).GetGroupVersionResource(),
	},
	{
		GVR: (&apiv1.Container{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv1.ContainerExec{}).GetGroupVersionResource(),
		},
	},
	{
		GVR:          (&apiv1.Executable{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{(&apiv1.ExecutableReplicaSet{}).GetGroupVersionResource()},
	},
	{
		GVR: (&apiv1.ContainerNetworkConnection{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv1.Container{}).GetGroupVersionResource(),
		},
	},
	{
		GVR: (&apiv1.ContainerNetwork{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv1.Container{}).GetGroupVersionResource(),
			(&apiv1.ContainerNetworkConnection{}).GetGroupVersionResource(),
			(&apiv1.ContainerNetworkTunnelProxy{}).GetGroupVersionResource(),
		},
	},
	{
		GVR: (&apiv1.ContainerVolume{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv1.Container{}).GetGroupVersionResource(),
		},
	},
	{
		GVR: (&apiv1.ContainerNetworkTunnelProxy{}).GetGroupVersionResource(),
	},
	{
		GVR: (&apiv2.Namespace{}).GetGroupVersionResource(),
	},
}

// NamespaceResources are namespace-scoped V2 resource kinds that are deleted when a V2 Namespace is deleted.
var NamespaceResources = []*CleanupResource{
	{
		GVR: (&apiv2.LogicalContainerTunnelProxy{}).GetGroupVersionResource(),
	},
	{
		GVR: (&apiv2.LogicalService{}).GetGroupVersionResource(),
	},
	{
		GVR: (&apiv2.ServiceEndpoint{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv2.LogicalContainerTunnelProxy{}).GetGroupVersionResource(),
			(&apiv2.LogicalProcess{}).GetGroupVersionResource(),
			(&apiv2.LogicalContainer{}).GetGroupVersionResource(),
			(&apiv2.ProjectProcess{}).GetGroupVersionResource(),
			(&apiv2.ProjectContainer{}).GetGroupVersionResource(),
		},
	},
	{
		GVR: (&apiv2.LogicalContainerExec{}).GetGroupVersionResource(),
	},
	{
		GVR: (&apiv2.PhysicalContainerExec{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv2.LogicalContainerExec{}).GetGroupVersionResource(),
		},
	},
	{
		GVR: (&apiv2.ProjectProcess{}).GetGroupVersionResource(),
	},
	{
		GVR: (&apiv2.ProjectContainer{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv2.LogicalContainerExec{}).GetGroupVersionResource(),
			(&apiv2.PhysicalContainerExec{}).GetGroupVersionResource(),
		},
	},
	{
		GVR: (&apiv2.LogicalProcess{}).GetGroupVersionResource(),
	},
	{
		GVR: (&apiv2.LogicalContainer{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv2.LogicalContainerExec{}).GetGroupVersionResource(),
			(&apiv2.PhysicalContainerExec{}).GetGroupVersionResource(),
		},
	},
	{
		GVR: (&apiv2.LogicalContainerNetwork{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv2.LogicalContainerTunnelProxy{}).GetGroupVersionResource(),
			(&apiv2.PhysicalContainer{}).GetGroupVersionResource(),
			(&apiv2.PhysicalContainerNetworkConnection{}).GetGroupVersionResource(),
		},
	},
	{
		GVR: (&apiv2.PhysicalProcess{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv2.LogicalProcess{}).GetGroupVersionResource(),
			(&apiv2.ProjectProcess{}).GetGroupVersionResource(),
		},
	},
	{
		// Removing a connection disconnects a container that still exists, including one that outlives its PhysicalContainer.
		GVR: (&apiv2.PhysicalContainerNetworkConnection{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv2.PhysicalContainer{}).GetGroupVersionResource(),
		},
	},
	{
		GVR: (&apiv2.PhysicalContainer{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv2.LogicalContainerTunnelProxy{}).GetGroupVersionResource(),
			(&apiv2.PhysicalContainerExec{}).GetGroupVersionResource(),
			(&apiv2.LogicalContainer{}).GetGroupVersionResource(),
			(&apiv2.ProjectContainer{}).GetGroupVersionResource(),
		},
	},
	{
		GVR: (&apiv2.PhysicalContainerImage{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv2.PhysicalContainer{}).GetGroupVersionResource(),
		},
	},
	{
		GVR: (&apiv2.PhysicalContainerNetwork{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv2.PhysicalContainer{}).GetGroupVersionResource(),
			(&apiv2.PhysicalContainerNetworkConnection{}).GetGroupVersionResource(),
			(&apiv2.LogicalContainerNetwork{}).GetGroupVersionResource(),
		},
	},
	{
		GVR: (&apiv2.PhysicalContainerVolume{}).GetGroupVersionResource(),
		CleanUpAfter: []schema.GroupVersionResource{
			(&apiv2.PhysicalContainer{}).GetGroupVersionResource(),
		},
	},
}
