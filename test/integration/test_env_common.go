/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/microsoft/dcp/controllers"
	"github.com/microsoft/dcp/internal/statestore"
)

type IncludedController uint32

var testReconciliationTiming = controllers.ReconciliationTiming{
	StandardDelay:    200 * time.Millisecond,
	RetryDelay:       200 * time.Millisecond,
	MonitoringDelay:  time.Second,
	DebounceDelay:    20 * time.Millisecond,
	MaxDebounceDelay: 200 * time.Millisecond,
}

const (
	ExecutableController IncludedController = 1 << iota
	ExecutableReplicaSetController
	NetworkController
	ContainerController
	ContainerExecController
	VolumeController
	ServiceController
	ContainerNetworkTunnelProxyController
	NamespaceController
	PhysicalContainerImageController
	PhysicalContainerController
	PhysicalContainerNetworkController
	PhysicalContainerVolumeController
	PhysicalProcessController
	LogicalContainerController
	LogicalContainerNetworkController
	LogicalProcessController
	PhysicalContainerExecController
	LogicalContainerExecController
	LogicalServiceController
	ProjectController
	LogicalContainerTunnelProxyController
	NoControllers  IncludedController = 0
	AllControllers IncludedController = ^NoControllers
)

const (
	NoSeparateWorkingDir = ""
)

func createTestStateStore(ctx context.Context, testTempDir string) (*statestore.Store, func(), error) {
	stateStoreParentDir := testTempDir
	removeStateStoreDir := false
	if stateStoreParentDir == NoSeparateWorkingDir {
		tempDir, tempDirErr := os.MkdirTemp("", "dcp-state-store-*")
		if tempDirErr != nil {
			return nil, nil, tempDirErr
		}
		stateStoreParentDir = tempDir
		removeStateStoreDir = true
	}

	stateStoreDir := filepath.Join(stateStoreParentDir, "state-store")
	stateStorePath := filepath.Join(stateStoreDir, "state.sqlite3")
	stateStore, stateStoreErr := statestore.Open(ctx, statestore.Options{Path: stateStorePath})
	if stateStoreErr != nil {
		if removeStateStoreDir {
			_ = os.RemoveAll(stateStoreParentDir)
		}
		return nil, nil, stateStoreErr
	}

	cleanup := func() {
		_ = stateStore.Close()
		if removeStateStoreDir {
			_ = os.RemoveAll(stateStoreParentDir)
		}
	}

	return stateStore, cleanup, nil
}
