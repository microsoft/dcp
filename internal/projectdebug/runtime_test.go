/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package projectdebug

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/registry/rest"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/dap"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/internal/statestore"
	internaltest "github.com/microsoft/dcp/internal/testutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	dcpio "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that a per-stream TCP-connect debug adapter claims its port in the state store while it runs, releases the
// claim once its execution ends, and finishes that release before the runtime's background work completes on shutdown.
func TestProjectDebugAdapterPortReservationReleasedOnExit(t *testing.T) {
	for _, scenario := range []string{"adapter-exit", "runtime-stop"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, 0)
			defer cancel()
			storeDirectory := t.TempDir()
			require.NoError(t, dcpio.EnsureRestrictedDirectory(storeDirectory, osutil.PermissionOnlyOwnerReadWriteTraverse))
			store, openErr := statestore.Open(ctx, statestore.Options{Path: filepath.Join(storeDirectory, "state.sqlite3")})
			require.NoError(t, openErr)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			db, dbErr := sql.Open("sqlite", store.Path())
			require.NoError(t, dbErr)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			owner, ownerErr := process.This()
			require.NoError(t, ownerErr)
			t.Setenv(networking.DCP_PORT_ALLOCATOR, "statestore")
			t.Setenv(networking.DCP_PORT_ALLOCATION_RANGE, "26200-26210")
			networking.ConfigureStateStorePortAllocator(store, owner)
			t.Cleanup(func() { networking.ConfigureStateStorePortAllocator(nil, process.ProcessHandle{}) })
			claims := func() int {
				var count int
				require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM port_allocations").Scan(&count))
				return count
			}

			apiClient, writer := startProjectDebugStatusServer(t, ctx)
			project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeTCPConnect, "listen")
			executor := newAdapterServingExecutor(ctx)
			t.Cleanup(executor.Dispose)
			runtimeCtx, stopRuntime := context.WithCancel(ctx)
			defer stopRuntime()
			debugRuntime := newProjectDebugRuntime(runtimeCtx, executor, writer, logr.Discard())
			_, transport, release, acquireErr := debugRuntime.acquire(ctx, project)
			require.NoError(t, acquireErr)
			require.Equal(t, 1, claims())
			if scenario == "runtime-stop" {
				// Storage destruction stops the runtime and waits for its background work before the state store closes.
				stopRuntime()
				debugRuntime.background.Wait()
				require.Zero(t, claims())
				require.NoError(t, transport.Close())
				return
			}
			require.NoError(t, transport.Close())
			require.NoError(t, release())
			require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
				return claims() == 0, nil
			}))
		})
	}
}

// Verifies that releasing a per-stream host adapter preserves an unconfirmed descendant cleanup warning after confirmed
// root exit, both for an incomplete tree and for any other tree stop failure, while a later adapter that exits cleanly is
// pruned.
func TestProjectDebugReleasePreservesDescendantCleanupWarning(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	apiClient, writer := startProjectDebugStatusServer(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
	executor := newAdapterServingExecutor(ctx)
	t.Cleanup(executor.Dispose)
	debugRuntime := newProjectDebugRuntime(ctx, executor, writer, logr.Discard())
	execution, transport, release, acquireErr := debugRuntime.acquire(ctx, project)
	require.NoError(t, acquireErr)
	require.NoError(t, transport.Close())
	executor.incompleteTree.Store(true)
	require.ErrorIs(t, release(), process.ErrIncompleteProcessTree)
	require.True(t, process.IsProcessGoneErr(executor.CheckProcessRunning(execution.handle)))
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	require.Len(t, project.GetProjectStatus().Debug.Executions, 1)
	completed := project.GetProjectStatus().Debug.Executions[0]
	require.Equal(t, apiv2.ProjectDebugPhaseExited, completed.Phase)
	require.False(t, completed.FinishedAt.IsZero())
	require.Len(t, completed.Conditions, 1)
	require.Equal(t, "DescendantCleanupUnconfirmed", completed.Conditions[0].Reason)
	require.Contains(t, completed.Conditions[0].Message, process.ErrIncompleteProcessTree.Error())

	executor.incompleteTree.Store(false)
	replacement, replacementTransport, releaseReplacement, replacementErr := debugRuntime.acquire(ctx, project)
	require.NoError(t, replacementErr)
	require.NotEqual(t, execution.status.ID, replacement.status.ID)
	require.NoError(t, replacementTransport.Close())
	require.NoError(t, releaseReplacement())
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	// The cleanly exited replacement, referenced by no session, is pruned; the cleanup warning is retained.
	require.Len(t, project.GetProjectStatus().Debug.Executions, 1)
	require.Equal(t, execution.status.ID, project.GetProjectStatus().Debug.Executions[0].ID)
	require.Equal(t, "DescendantCleanupUnconfirmed", project.GetProjectStatus().Debug.Executions[0].Conditions[0].Reason)

	executor.failTreeStop.Store(true)
	// Windows stops adapters through dcp stop-process-tree, which reports a generic failure only by its exit code.
	treeStopFailure := "injected tree stop failure"
	if osutil.IsWindows() {
		treeStopFailure = "command returned non-zero exit code: 1"
	}
	failed, failedTransport, releaseFailed, failedErr := debugRuntime.acquire(ctx, project)
	require.NoError(t, failedErr)
	require.NoError(t, failedTransport.Close())
	require.ErrorContains(t, releaseFailed(), treeStopFailure)
	require.True(t, process.IsProcessGoneErr(executor.CheckProcessRunning(failed.handle)))
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	failedIndex := slices.IndexFunc(project.GetProjectStatus().Debug.Executions, func(entry apiv2.ProjectDebugExecutionStatus) bool {
		return entry.ID == failed.status.ID
	})
	require.GreaterOrEqual(t, failedIndex, 0, "a failed tree stop after root exit keeps the execution as a cleanup warning")
	failedReady := project.GetProjectStatus().Debug.Executions[failedIndex].Conditions[0]
	require.Equal(t, "DescendantCleanupUnconfirmed", failedReady.Reason)
	require.Contains(t, failedReady.Message, treeStopFailure)
}

// Verifies that a host adapter that DCP stops is reported finished only once its process tree stop completes, although
// its root process exit is observed first, so a Project waiting for the execution does not finish while the adapter's
// descendants are still stopping.
func TestProjectDebugStopReportsCompletionAfterTreeStop(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	apiClient, writer := startProjectDebugStatusServer(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
	executor := newAdapterServingExecutor(ctx)
	t.Cleanup(executor.Dispose)
	debugRuntime := newProjectDebugRuntime(ctx, executor, writer, logr.Discard())
	execution, transport, release, acquireErr := debugRuntime.acquire(ctx, project)
	require.NoError(t, acquireErr)
	require.NoError(t, transport.Close())
	descendantsStopped := make(chan struct{})
	executor.descendantStopGate.Store(&descendantsStopped)
	released := make(chan error, 1)
	go func() { released <- release() }()

	select {
	case <-execution.done:
	case <-ctx.Done():
		require.FailNow(t, "the adapter root process did not exit")
	}
	// The exit callback holds the status lock until it finishes, including any publication.
	execution.statusMu.Lock()
	execution.statusMu.Unlock()
	require.True(t, process.IsProcessGoneErr(executor.CheckProcessRunning(execution.handle)))
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	require.Len(t, project.GetProjectStatus().Debug.Executions, 1)
	stopping := project.GetProjectStatus().Debug.Executions[0]
	require.Equal(t, apiv2.ProjectDebugPhaseRunning, stopping.Phase)
	require.True(t, stopping.FinishedAt.IsZero())

	close(descendantsStopped)
	select {
	case releaseErr := <-released:
		require.NoError(t, releaseErr)
	case <-ctx.Done():
		require.FailNow(t, "the adapter release did not complete")
	}
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	// The cleanly stopped adapter, referenced by no session, is pruned once its completion is published.
	require.Empty(t, project.GetProjectStatus().Debug.Executions)
}

// Verifies that acquisition waits behind stopping host/container providers without launching,
// cancellation preserves the fence, and a waiting acquisition proceeds when a ready provider replaces it.
func TestProjectDebugAcquireFencesStoppingProvider(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"host", "container"} {
		t.Run(mode, func(subtest *testing.T) {
			testCtx, cancelTest := testutil.GetTestContext(subtest, 0)
			deadline, hasDeadline := testCtx.Deadline()
			budget := time.Until(deadline)
			cancelTest()
			synctest.Test(subtest, func(test *testing.T) {
				ctx := test.Context()
				if hasDeadline {
					boundedCtx, cancelBounded := context.WithTimeout(ctx, budget)
					defer cancelBounded()
					ctx = boundedCtx
				}
				executor := internaltest.NewTestProcessExecutor(ctx)
				defer executor.Dispose()
				meta := metav1.ObjectMeta{Name: "project", Namespace: "debug", UID: "project-uid"}
				adapterConfig := apiv2.DebugAdapterConfig{Mode: apiv2.DebugAdapterModeTCPConnectShared}
				var project apiv2.ProjectObject = &apiv2.ProjectProcess{ObjectMeta: meta, Spec: apiv2.ProjectProcessSpec{DebugAdapter: &adapterConfig}}
				var containerID, adapterAddress string
				if mode == "container" {
					containerID, adapterAddress = "prepared-container", "prepared-endpoint"
					project = &apiv2.ProjectContainer{ObjectMeta: meta,
						Spec:   apiv2.ProjectContainerSpec{DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: adapterConfig}},
						Status: apiv2.ProjectContainerStatus{ContainerID: containerID, DebugAdapterAddress: adapterAddress}}
				}
				debugRuntime := newProjectDebugRuntime(ctx, executor, &projectDebugStatusWriter{prototype: project}, logr.Discard())
				fencedExecution := &projectDebugExecution{containerID: containerID, address: adapterAddress}
				fenced := &projectDebugProvider{
					stopping: true, stopped: make(chan struct{}), ready: make(chan struct{}),
					execution: fencedExecution, initial: &projectDebugTransport{},
				}
				close(fenced.ready)
				debugRuntime.providers[project.GetUID()] = fenced
				type acquisition struct {
					execution *projectDebugExecution
					transport *projectDebugTransport
					release   func() error
					err       error
				}
				results := make(chan acquisition, 1)
				acquire := func(acquireCtx context.Context) {
					execution, transport, release, acquireErr := debugRuntime.acquire(acquireCtx, project)
					results <- acquisition{execution, transport, release, acquireErr}
				}
				assertFenced := func() {
					test.Helper()
					synctest.Wait()
					select {
					case result := <-results:
						test.Fatalf("acquisition completed while provider remained fenced: %v", result.err)
					default:
					}
					require.Same(test, fenced, debugRuntime.providers[project.GetUID()])
					require.Zero(test, fenced.refs)
					require.Empty(test, executor.Executions)
				}
				requestCtx, cancelRequest := context.WithCancel(ctx)
				defer cancelRequest()
				go acquire(requestCtx)
				assertFenced()
				cancelRequest()
				select {
				case canceled := <-results:
					require.ErrorIs(test, canceled.err, context.Canceled)
					require.Nil(test, canceled.execution)
					require.Nil(test, canceled.transport)
					require.Nil(test, canceled.release)
				case <-ctx.Done():
					test.Fatal("fenced acquisition did not return after cancellation")
				}
				require.Same(test, fenced, debugRuntime.providers[project.GetUID()])
				select {
				case <-fenced.stopped:
					test.Fatal("request cancellation released the provider fence")
				default:
				}

				go acquire(ctx)
				assertFenced()
				execution := &projectDebugExecution{containerID: containerID, address: adapterAddress}
				transport := &projectDebugTransport{}
				replacement := &projectDebugProvider{
					ready: make(chan struct{}), stopped: make(chan struct{}),
					execution: execution, initial: transport, refs: 1,
				}
				close(replacement.ready)
				debugRuntime.mu.Lock()
				debugRuntime.providers[project.GetUID()] = replacement
				close(fenced.stopped)
				debugRuntime.mu.Unlock()
				select {
				case acquired := <-results:
					require.NoError(test, acquired.err)
					require.Same(test, execution, acquired.execution)
					require.Same(test, transport, acquired.transport)
					require.NotNil(test, acquired.release)
					require.Equal(test, 2, replacement.refs)
					require.NoError(test, acquired.release())
					require.Equal(test, 1, replacement.refs)
				case <-ctx.Done():
					test.Fatal("ready replacement did not release the waiting acquisition")
				}
				require.Empty(test, executor.Executions)
			})
		})
	}
}

// Verifies that an acquisition waiting behind a releasing tcp-connect-shared provider is refused as soon as the release
// fences the provider for unconfirmed termination, rather than waiting until its own deadline.
func TestProjectDebugAcquireRefusesWaiterWhenReleaseFencesProvider(t *testing.T) {
	synctest.Test(t, func(test *testing.T) {
		ctx := test.Context()
		executor := internaltest.NewTestProcessExecutor(ctx)
		defer executor.Dispose()
		project := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "debug", UID: "project-uid"},
			Spec: apiv2.ProjectContainerSpec{DebugAdapter: &apiv2.ContainerDebugAdapterConfig{
				DebugAdapterConfig: apiv2.DebugAdapterConfig{Mode: apiv2.DebugAdapterModeTCPConnectShared}}},
			Status: apiv2.ProjectContainerStatus{ContainerID: "container"}}
		// The release keeps stopping while publication of the termination outcome is blocked, then fences the provider
		// once the publication fails.
		storage := &blockedStatusStorage{prototype: project, release: make(chan struct{})}
		debugRuntime := newProjectDebugRuntime(ctx, executor, &projectDebugStatusWriter{prototype: project, storage: storage}, logr.Discard())
		execution := &projectDebugExecution{runtime: debugRuntime, containerID: "container", done: make(chan struct{}),
			projectName: project.NamespacedName(), projectUID: project.UID,
			cancel: func() {}, status: apiv2.ProjectDebugExecutionStatus{ID: "execution", Phase: apiv2.ProjectDebugPhaseRunning}}
		// The attachment ended without confirming the adapter's exit.
		close(execution.done)
		provider := &projectDebugProvider{shared: true, ready: make(chan struct{}), stopped: make(chan struct{}),
			execution: execution, refs: 1, cancel: func() {}}
		close(provider.ready)
		debugRuntime.providers[project.GetUID()] = provider

		released := make(chan error, 1)
		go func() { released <- debugRuntime.release(project.NamespacedName(), project.GetUID(), provider) }()
		synctest.Wait()
		require.True(test, provider.stopping)
		require.False(test, provider.fenced)

		acquireCtx, cancelAcquire := context.WithTimeout(ctx, time.Minute)
		defer cancelAcquire()
		started := time.Now()
		acquired := make(chan error, 1)
		go func() {
			_, _, _, acquireErr := debugRuntime.acquire(acquireCtx, project)
			acquired <- acquireErr
		}()
		synctest.Wait()
		close(storage.release)
		require.ErrorContains(test, <-released, "termination is unconfirmed")
		acquireErr := <-acquired
		require.True(test, apierrors.IsConflict(acquireErr), "%v", acquireErr)
		require.ErrorContains(test, acquireErr, "recreate the Project")
		require.Less(test, time.Since(started), time.Minute)
	})
}

// Verifies that projectDebugRuntime.acquire never joins a shared adapter that has exited: it waits for a completed
// adapter that a stream still holds to be released, then launches a new adapter.
func TestProjectDebugAcquireDoesNotJoinExitedSharedAdapter(t *testing.T) {
	synctest.Test(t, func(test *testing.T) {
		ctx := test.Context()
		executor := internaltest.NewTestProcessExecutor(ctx)
		defer executor.Dispose()
		project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "debug", UID: "project-uid"},
			Spec: apiv2.ProjectProcessSpec{DebugAdapter: &apiv2.DebugAdapterConfig{Mode: apiv2.DebugAdapterModeTCPConnectShared}}}
		// Without status storage, a new launch fails at its first status write, which identifies the launch.
		debugRuntime := newProjectDebugRuntime(ctx, executor, &projectDebugStatusWriter{prototype: project}, logr.Discard())
		// The handle names no process the executor knows, so the adapter's termination is confirmed.
		execution := &projectDebugExecution{runtime: debugRuntime, done: make(chan struct{}), cancel: func() {},
			handle: process.NewHandle(4242, time.Now())}
		execution.stopOnce.Do(func() {})
		// The adapter exited while the stream that holds it is still releasing.
		provider := &projectDebugProvider{shared: true, ready: make(chan struct{}), stopped: make(chan struct{}),
			execution: execution, refs: 1, cancel: func() {}}
		close(provider.ready)
		close(execution.done)
		debugRuntime.providers[project.GetUID()] = provider

		acquired := make(chan error, 1)
		go func() {
			_, _, _, acquireErr := debugRuntime.acquire(ctx, project)
			acquired <- acquireErr
		}()
		synctest.Wait()
		select {
		case acquireErr := <-acquired:
			test.Fatalf("acquisition completed against an adapter that exited: %v", acquireErr)
		default:
		}
		require.Equal(test, 1, provider.refs, "a new session must not join an exited adapter")
		require.NoError(test, debugRuntime.release(project.NamespacedName(), project.GetUID(), provider))
		acquireErr := <-acquired
		require.ErrorContains(test, acquireErr, "status storage is not initialized",
			"the session must launch a new adapter instead of joining the exited one")
	})
}

// Verifies that reserve keeps an untracked shared host adapter running for an admitted stream when the last acquired
// stream ends first, that the stream then joins the same adapter, and that the adapter is stopped by the final release
// of its last stream or of an unused reservation.
func TestProjectDebugReservationKeepsSharedAdapterForAdmittedStream(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	apiClient, writer := startProjectDebugStatusServer(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeTCPConnectShared, "listen")
	executor := newAdapterServingExecutor(ctx)
	t.Cleanup(executor.Dispose)
	debugRuntime := newProjectDebugRuntime(ctx, executor, writer, logr.Discard())
	// The Project does not track the adapter yet, so no idle adapter may be retained.
	debugRuntime.adapterRetainable = func(types.NamespacedName, types.UID, string, process.Pid_t) bool { return false }

	parent, parentTransport, releaseParent, parentErr := debugRuntime.acquire(ctx, project)
	require.NoError(t, parentErr)
	unreserveChild := debugRuntime.reserve(project.NamespacedName(), project.GetUID())
	require.NoError(t, parentTransport.Close())
	require.NoError(t, releaseParent())
	require.NoError(t, executor.CheckProcessRunning(parent.handle), "the reservation keeps the adapter running")
	child, childTransport, releaseChild, childErr := debugRuntime.acquire(ctx, project)
	require.NoError(t, childErr)
	require.Equal(t, parent.status.ID, child.status.ID, "the admitted stream joins the adapter it reserved")
	require.NoError(t, unreserveChild())
	require.NoError(t, executor.CheckProcessRunning(child.handle))
	require.NoError(t, childTransport.Close())
	require.NoError(t, releaseChild())
	require.True(t, process.IsProcessGoneErr(executor.CheckProcessRunning(child.handle)))

	next, nextTransport, releaseNext, nextErr := debugRuntime.acquire(ctx, project)
	require.NoError(t, nextErr)
	require.NotEqual(t, parent.status.ID, next.status.ID)
	unreserveUnused := debugRuntime.reserve(project.NamespacedName(), project.GetUID())
	require.NoError(t, nextTransport.Close())
	require.NoError(t, releaseNext())
	require.NoError(t, executor.CheckProcessRunning(next.handle))
	require.NoError(t, unreserveUnused())
	require.True(t, process.IsProcessGoneErr(executor.CheckProcessRunning(next.handle)),
		"an unused reservation makes the final release decision")
	require.NoError(t, unreserveUnused(), "a reservation is released once")
}

// Verifies that acquire settles an idle shared host provider whose execution has already exited before its release,
// fencing an unconfirmed exit immediately and forgetting a confirmed exit instead of dialing the dead adapter.
func TestProjectDebugAcquireSettlesExitedIdleProvider(t *testing.T) {
	t.Parallel()
	for _, confirmed := range []bool{false, true} {
		t.Run(fmt.Sprintf("confirmed=%t", confirmed), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, time.Minute)
			defer cancel()
			apiClient, writer := startProjectDebugStatusServer(t, ctx)
			project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeTCPConnectShared, "listen")
			executor := newAdapterServingExecutor(ctx)
			t.Cleanup(executor.Dispose)
			debugRuntime := newProjectDebugRuntime(ctx, executor, writer, logr.Discard())

			staleStatus := apiv2.ProjectDebugExecutionStatus{ID: "stale", Phase: apiv2.ProjectDebugPhaseFailed}
			if confirmed {
				staleStatus = apiv2.ProjectDebugExecutionStatus{ID: "stale", Phase: apiv2.ProjectDebugPhaseExited, FinishedAt: metav1.NowMicro()}
			}
			stale := &projectDebugExecution{runtime: debugRuntime, done: make(chan struct{}), status: staleStatus}
			close(stale.done)
			idle := &projectDebugProvider{shared: true, ready: make(chan struct{}), stopped: make(chan struct{}), execution: stale}
			close(idle.ready)
			debugRuntime.providers[project.GetUID()] = idle

			execution, transport, release, acquireErr := debugRuntime.acquire(ctx, project)
			if !confirmed {
				require.True(t, apierrors.IsConflict(acquireErr), "%v", acquireErr)
				require.ErrorContains(t, acquireErr, "recreate the Project")
				return
			}
			require.NoError(t, acquireErr)
			require.NotEqual(t, "stale", execution.status.ID)
			require.NoError(t, transport.Close())
			require.NoError(t, release())
		})
	}
}

// Verifies that a host adapter's exit callback, delivered with its context's cancellation after a stop has already
// recorded StopFailed or DescendantCleanupUnconfirmed, keeps that outcome instead of replacing it with AdapterStopped.
func TestProjectDebugExitCallbackPreservesRecordedStopOutcome(t *testing.T) {
	t.Parallel()
	for _, outcome := range []struct {
		phase    apiv2.ProjectDebugPhase
		reason   string
		finished bool
	}{
		{phase: apiv2.ProjectDebugPhaseFailed, reason: "StopFailed"},
		{phase: apiv2.ProjectDebugPhaseExited, reason: string(apiv2.PhysicalProcessReasonDescendantCleanupUnconfirmed), finished: true},
	} {
		t.Run(outcome.reason, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, time.Minute)
			defer cancel()
			apiClient, writer := startProjectDebugStatusServer(t, ctx)
			project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
			executor := newAdapterServingExecutor(ctx)
			t.Cleanup(executor.Dispose)
			executor.gateExitCallbacks.Store(true)
			debugRuntime := newProjectDebugRuntime(ctx, executor, writer, logr.Discard())
			execution, transport, launchErr := debugRuntime.launch(ctx, project, apiv2.DebugAdapterModeStdio)
			require.NoError(t, launchErr)
			defer transport.Close()

			// Record the outcome a stop publishes when it stops waiting for the exit callback.
			execution.stopRequested.Store(true)
			execution.statusMu.Lock()
			execution.status.Phase, execution.status.FinishedAt = outcome.phase, metav1.MicroTime{}
			if outcome.finished {
				execution.status.FinishedAt = metav1.NowMicro()
			}
			apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition(outcome.reason, "recorded by stop", false, project.GetGeneration()))
			recordedFinish := execution.status.FinishedAt
			require.NoError(t, debugRuntime.publish(project.NamespacedName(), project.GetUID(), execution.status.DeepCopy(), nil))
			execution.statusMu.Unlock()

			require.NoError(t, executor.StopProcess(ctx, execution.handle))
			select {
			case <-execution.done:
			case <-ctx.Done():
				t.Fatal("the adapter exit callback did not run")
			}
			// The callback publishes while holding statusMu, so acquiring it confirms that publication completed.
			execution.statusMu.Lock()
			recorded := execution.status.DeepCopy()
			execution.statusMu.Unlock()
			require.Equal(t, outcome.phase, recorded.Phase)
			require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
			require.Len(t, project.GetProjectStatus().Debug.Executions, 1)
			published := project.GetProjectStatus().Debug.Executions[0]
			require.Equal(t, outcome.phase, published.Phase)
			require.WithinDuration(t, recordedFinish.Time, published.FinishedAt.Time, time.Microsecond)
			ready := apimeta.FindStatusCondition(published.Conditions, string(apiv2.ConditionReady))
			require.NotNil(t, ready)
			require.Equal(t, outcome.reason, ready.Reason)
		})
	}
}

// blockedStatusStorage holds status updates until release is closed, then fails them.
type blockedStatusStorage struct {
	prototype apiv2.ProjectObject
	release   chan struct{}
}

func (storage *blockedStatusStorage) New() runtime.Object {
	return storage.prototype.DeepCopyObject()
}

func (storage *blockedStatusStorage) Update(ctx context.Context, _ string, _ rest.UpdatedObjectInfo,
	_ rest.ValidateObjectFunc, _ rest.ValidateObjectUpdateFunc, _ bool, _ *metav1.UpdateOptions,
) (runtime.Object, bool, error) {
	select {
	case <-storage.release:
		return nil, false, errors.New("status storage is unavailable")
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
}

// disposalObservingExecutor records when its executor is disposed.
type disposalObservingExecutor struct {
	*internaltest.TestProcessExecutor
	disposed chan struct{}
}

func (executor *disposalObservingExecutor) Dispose() {
	close(executor.disposed)
	executor.TestProcessExecutor.Dispose()
}

// Verifies that projectDebugStorage.Destroy waits for debug runtime goroutines that outlive their requests, such as
// a retained container adapter's completion observation, before disposing the adapter executor.
func TestProjectDebugStorageDestroyWaitsForBackgroundWork(t *testing.T) {
	synctest.Test(t, func(test *testing.T) {
		ctx := test.Context()
		executor := &disposalObservingExecutor{TestProcessExecutor: internaltest.NewTestProcessExecutor(ctx), disposed: make(chan struct{})}
		project := &apiv2.ProjectContainer{}
		storage := newProjectDebugStorage(ctx, nil, nil, nil, &projectDebugStatusWriter{prototype: project}, executor, logr.Discard())
		finishBackground := make(chan struct{})
		storage.runtime.background.Go(func() {
			<-storage.runtime.ctx.Done()
			<-finishBackground
		})

		destroyed := make(chan struct{})
		go func() {
			storage.Destroy()
			close(destroyed)
		}()
		synctest.Wait()
		select {
		case <-executor.disposed:
			require.FailNow(test, "the executor was disposed while background debug work was still running")
		default:
		}
		close(finishBackground)
		<-destroyed
		select {
		case <-executor.disposed:
		default:
			require.FailNow(test, "Destroy returned without disposing the executor")
		}
	})
}

// Verifies that stopContainer ends a container adapter that does not exit on its own after the shutdown grace,
// then waits for the ended attachment to report the adapter's completion.
func TestProjectDebugStopContainerCancelsAfterGraceAndAwaitsCompletion(t *testing.T) {
	synctest.Test(t, func(test *testing.T) {
		ctx := test.Context()
		executor := internaltest.NewTestProcessExecutor(ctx)
		defer executor.Dispose()
		project := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "debug", UID: "project-uid"}}
		debugRuntime := newProjectDebugRuntime(ctx, executor, &projectDebugStatusWriter{prototype: project}, logr.Discard())
		// The completion the runtime reports once the attachment ends confirms the adapter's exit.
		execution := &projectDebugExecution{runtime: debugRuntime, containerID: "container", done: make(chan struct{}),
			status: apiv2.ProjectDebugExecutionStatus{Phase: apiv2.ProjectDebugPhaseExited, FinishedAt: metav1.NowMicro()}}
		started := time.Now()
		var canceledAfter time.Duration
		execution.cancel = sync.OnceFunc(func() {
			canceledAfter = time.Since(started)
			go func() {
				time.Sleep(time.Second)
				close(execution.done)
			}()
		})

		require.NoError(test, execution.stopContainer())
		require.Equal(test, apiv2.ProjectDebugShutdownGrace, canceledAfter)
		select {
		case <-execution.done:
		default:
			require.FailNow(test, "stopContainer returned before the ended attachment reported completion")
		}
	})
}

// Verifies that redialingAdapterConnection replays client output on a new connection when a runtime port proxy
// closes the first connection before the adapter responds, and fails once its deadline expires without a response.
func TestRedialingAdapterConnection(t *testing.T) {
	for _, scenario := range []string{"proxy-close", "never-listening"} {
		t.Run(scenario, func(t *testing.T) {
			listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, listenErr)
			defer listener.Close()
			go func() {
				for attempt := 0; ; attempt++ {
					accepted, acceptErr := listener.Accept()
					if acceptErr != nil {
						return
					}
					request := make([]byte, len("request"))
					_, readErr := io.ReadFull(accepted, request)
					if readErr == nil && scenario == "proxy-close" && attempt > 0 {
						_, _ = accepted.Write(append([]byte("reply:"), request...))
						_, _ = io.Copy(io.Discard, accepted)
					}
					_ = accepted.Close()
				}
			}()

			ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
			defer cancel()
			// The never-listening scenario needs a short deadline to observe redial expiry.
			redialCtx, redialCancel := context.WithTimeout(ctx, 2*time.Second)
			dial := func(dialCtx context.Context) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(dialCtx, "tcp", listener.Addr().String())
			}
			first, dialErr := dial(redialCtx)
			require.NoError(t, dialErr)
			connection := newRedialingAdapterConnection(redialCtx, redialCancel, dial, first)
			defer connection.Close()

			written, writeErr := connection.Write([]byte("request"))
			require.NoError(t, writeErr)
			require.Equal(t, len("request"), written)
			response := make([]byte, len("reply:request"))
			_, readErr := io.ReadFull(connection, response)
			if scenario == "never-listening" {
				require.Error(t, readErr)
				return
			}
			require.NoError(t, readErr)
			require.Equal(t, "reply:request", string(response))
		})
	}
}

// Verifies that projectDebugExecution.connect keeps a container adapter connection redialable after the setup deadline,
// so a client whose first request arrives after setup still reaches an adapter behind a runtime port proxy.
func TestContainerAdapterConnectionOutlivesSetupDeadline(t *testing.T) {
	listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, listenErr)
	defer listener.Close()
	go func() {
		for attempt := 0; ; attempt++ {
			accepted, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			// The first connection models a runtime port proxy that accepts before the adapter listens.
			if attempt > 0 {
				request := make([]byte, len("request"))
				if _, readErr := io.ReadFull(accepted, request); readErr == nil {
					_, _ = accepted.Write(append([]byte("reply:"), request...))
					_, _ = io.Copy(io.Discard, accepted)
				}
			}
			_ = accepted.Close()
		}
	}()

	ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
	defer cancel()
	executor := internaltest.NewTestProcessExecutor(ctx)
	defer executor.Dispose()
	project := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "debug", UID: "project-uid"}}
	debugRuntime := newProjectDebugRuntime(ctx, executor, &projectDebugStatusWriter{prototype: project}, logr.Discard())
	execution := &projectDebugExecution{
		runtime: debugRuntime, containerID: "container", address: listener.Addr().String(), done: make(chan struct{}),
	}
	setupCtx, setupCancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer setupCancel()
	connection, connectErr := execution.connect(setupCtx)
	require.NoError(t, connectErr)
	defer connection.Close()

	readDone := make(chan error, 1)
	response := make([]byte, len("reply:request"))
	go func() {
		_, readErr := io.ReadFull(connection, response)
		readDone <- readErr
	}()
	<-setupCtx.Done()
	_, writeErr := connection.Write([]byte("request"))
	require.NoError(t, writeErr)
	select {
	case readErr := <-readDone:
		require.NoError(t, readErr)
		require.Equal(t, "reply:request", string(response))
	case <-ctx.Done():
		require.FailNow(t, "the adapter response was not received")
	}
}

// Verifies that redialingAdapterConnection forwards a maximum-size DAP message sent before the adapter responds,
// and that exceeding that bound ends the connection with the overflow error instead of redialing a truncated replay.
func TestRedialingAdapterConnectionBuffersFullMessageBeforeResponse(t *testing.T) {
	for _, scenario := range []string{"large-message", "overflow"} {
		t.Run(scenario, func(t *testing.T) {
			size := 2 * 1024 * 1024
			if scenario == "overflow" {
				size = dap.MaxFramedMessageSize + 1
			}
			listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, listenErr)
			defer listener.Close()
			go func() {
				accepted, acceptErr := listener.Accept()
				if acceptErr != nil {
					return
				}
				defer accepted.Close()
				if scenario == "overflow" {
					_, _ = io.Copy(io.Discard, accepted)
					return
				}
				if _, readErr := io.ReadFull(accepted, make([]byte, size)); readErr == nil {
					_, _ = accepted.Write([]byte("reply"))
				}
				_, _ = io.Copy(io.Discard, accepted)
			}()

			ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
			defer cancel()
			redialCtx, redialCancel := context.WithCancel(ctx)
			first, dialErr := (&net.Dialer{}).DialContext(redialCtx, "tcp", listener.Addr().String())
			require.NoError(t, dialErr)
			dial := func(context.Context) (net.Conn, error) {
				t.Error("the connection must not redial")
				return nil, errors.New("unexpected redial")
			}
			connection := newRedialingAdapterConnection(redialCtx, redialCancel, dial, first)
			defer connection.Close()

			_, writeErr := connection.Write(make([]byte, size))
			response := make([]byte, len("reply"))
			_, readErr := io.ReadFull(connection, response)
			if scenario == "overflow" {
				require.ErrorContains(t, readErr, "buffered more than")
				if writeErr != nil {
					require.ErrorContains(t, writeErr, "buffered more than")
				}
				return
			}
			require.NoError(t, writeErr)
			require.NoError(t, readErr)
			require.Equal(t, "reply", string(response))
		})
	}
}

type earlyClosingAdapterConnection struct {
	net.Conn
}

func (*earlyClosingAdapterConnection) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (*earlyClosingAdapterConnection) Write(payload []byte) (int, error) {
	return len(payload), nil
}

func (*earlyClosingAdapterConnection) Close() error {
	return nil
}

// Verifies that redialingAdapterConnection backs off between connections closed before the adapter responds.
func TestRedialingAdapterConnectionBacksOffOnEarlyClose(t *testing.T) {
	synctest.Test(t, func(test *testing.T) {
		ctx, cancel := context.WithCancel(test.Context())
		defer cancel()
		dials := make(chan struct{}, 1)
		dial := func(dialCtx context.Context) (net.Conn, error) {
			select {
			case dials <- struct{}{}:
				return &earlyClosingAdapterConnection{}, nil
			case <-dialCtx.Done():
				return nil, dialCtx.Err()
			}
		}
		connection := &redialingAdapterConnection{
			ctx: ctx, cancel: cancel, dial: dial, connection: &earlyClosingAdapterConnection{},
		}
		done := make(chan error, 1)
		go func() {
			_, readErr := connection.Read(make([]byte, 1))
			done <- readErr
		}()

		synctest.Wait()
		if len(dials) != 0 {
			test.Error("redialed immediately after the initial connection closed")
			cancel()
			<-done
			return
		}
		<-dials
		synctest.Wait()
		if len(dials) != 0 {
			test.Error("redialed immediately after the replacement connection closed")
		}
		cancel()
		require.ErrorIs(test, <-done, context.Canceled)
	})
}

// Verifies that redialingAdapterConnection cancels an in-progress replay when its context is canceled.
func TestRedialingAdapterConnectionCancelsBlockedReplay(t *testing.T) {
	synctest.Test(t, func(test *testing.T) {
		ctx, cancel := context.WithCancel(test.Context())
		defer cancel()
		candidate, peer := net.Pipe()
		defer peer.Close()
		dials := make(chan struct{})
		dial := func(dialCtx context.Context) (net.Conn, error) {
			select {
			case dials <- struct{}{}:
				return candidate, nil
			case <-dialCtx.Done():
				return nil, dialCtx.Err()
			}
		}
		connection := &redialingAdapterConnection{
			ctx: ctx, cancel: cancel, dial: dial,
			connection: &earlyClosingAdapterConnection{}, replay: []byte("request"),
		}
		done := make(chan error, 1)
		go func() {
			_, readErr := connection.Read(make([]byte, 1))
			done <- readErr
		}()
		<-dials
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case readErr := <-done:
			require.ErrorIs(test, readErr, context.Canceled)
		default:
			test.Error("replay did not stop when the connection context was canceled")
			require.NoError(test, peer.Close())
			<-done
		}
	})
}

// Verifies that redialingAdapterConnection ends a read blocked on a connection that stays open without a response
// when its context ends.
func TestRedialingAdapterConnectionEndsHeldOpenRead(t *testing.T) {
	synctest.Test(t, func(test *testing.T) {
		ctx, cancel := context.WithCancel(test.Context())
		defer cancel()
		held, peer := net.Pipe()
		defer peer.Close()
		dial := func(dialCtx context.Context) (net.Conn, error) {
			<-dialCtx.Done()
			return nil, dialCtx.Err()
		}
		connection := &redialingAdapterConnection{ctx: ctx, cancel: cancel, dial: dial, connection: held}
		done := make(chan error, 1)
		go func() {
			_, readErr := connection.Read(make([]byte, 1))
			done <- readErr
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case readErr := <-done:
			require.ErrorIs(test, readErr, context.Canceled)
		default:
			test.Error("read on a held-open connection did not end when the connection context was canceled")
			require.NoError(test, held.Close())
			<-done
		}
	})
}

// Verifies that debugAdapterEnvironment removes DCP-only variables from both the inherited environment and
// explicit adapter configuration while keeping other values.
func TestDebugAdapterEnvironmentSuppressesDCPVariables(t *testing.T) {
	t.Setenv("DCP_ADAPTER_ENV_TEST", "inherited")
	t.Setenv("ADAPTER_ENV_TEST_INHERITED", "kept")
	environment := debugAdapterEnvironment(&apiv2.DebugAdapterConfig{Env: []commonapi.EnvVar{
		{Name: "DCP_SECURE_TOKEN", Value: "secret"},
		{Name: "DEBUG_SESSION_PORT", Value: "1234"},
		{Name: "ADAPTER_ENV_TEST_DECLARED", Value: "kept"},
	}})
	require.Contains(t, environment, "ADAPTER_ENV_TEST_INHERITED=kept")
	require.Contains(t, environment, "ADAPTER_ENV_TEST_DECLARED=kept")
	for _, entry := range environment {
		require.NotRegexp(t, `^(?i)(DCP_|DEBUG_SESSION)`, entry)
	}
}
