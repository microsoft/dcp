/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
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

// Returns the test reconciliation timing with retries deferred past the deadline of the given test context,
// so that state waiting for a retry stays observable for the rest of the test.
func testReconciliationTimingDeferringRetries(t *testing.T, ctx context.Context) controllers.ReconciliationTiming {
	t.Helper()
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		t.Fatal("deferring retries requires a test context with a deadline")
	}
	timing := testReconciliationTiming
	timing.RetryDelay = time.Until(deadline)
	return timing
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
