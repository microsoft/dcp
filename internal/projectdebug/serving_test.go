/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package projectdebug

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	tiltapiserver "github.com/tilt-dev/tilt-apiserver/pkg/server/apiserver"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/registry/generic"
	"k8s.io/apiserver/pkg/registry/rest"
	clientrest "k8s.io/client-go/rest"
	clientwebsocket "k8s.io/client-go/transport/websocket"
	"k8s.io/client-go/util/retry"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/dap"
	"github.com/microsoft/dcp/internal/dcppaths"
	"github.com/microsoft/dcp/internal/dcpproc"
	internaltest "github.com/microsoft/dcp/internal/testutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/kubeconfig"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

// adapterServingExecutor injects echo-adapter behavior only at the process-executor boundary.
type adapterServingExecutor struct {
	*internaltest.TestProcessExecutor
	lifetime       context.Context
	mu             sync.Mutex
	stops          map[process.Pid_t]func()
	exitGates      map[process.Pid_t]func()
	unconfirmed    atomic.Bool
	incompleteTree atomic.Bool
	// gateExitCallbacks holds each adapter's exit callback until StopProcess is called for it, modeling an exit callback
	// that runs only after DCP has requested the adapter's termination. Like OSExecutor, the held callback reports the
	// cancellation of the adapter's context together with its exit code.
	gateExitCallbacks atomic.Bool
}

type adapterRunningStatusInterceptor struct {
	rest.Updater
	intercept func(*apiv2.ProjectDebugExecutionStatus) error
}

func (storage *adapterRunningStatusInterceptor) Update(
	ctx context.Context, name string, info rest.UpdatedObjectInfo,
	createValidation rest.ValidateObjectFunc, updateValidation rest.ValidateObjectUpdateFunc,
	forceAllowCreate bool, options *metav1.UpdateOptions,
) (runtime.Object, bool, error) {
	observed := rest.WrapUpdatedObjectInfo(info, func(_ context.Context, proposed, _ runtime.Object) (runtime.Object, error) {
		project := proposed.(*apiv2.ProjectProcess)
		if project.GetProjectStatus().Debug != nil {
			for index := range project.GetProjectStatus().Debug.Executions {
				execution := &project.GetProjectStatus().Debug.Executions[index]
				if execution.Phase == apiv2.ProjectDebugPhaseRunning && execution.PID != nil {
					if interceptErr := storage.intercept(execution); interceptErr != nil {
						return nil, interceptErr
					}
				}
			}
		}
		return proposed, nil
	})
	return storage.Updater.Update(ctx, name, observed, createValidation, updateValidation, forceAllowCreate, options)
}

// Verifies that a host adapter monitor is launched before publishing the running execution,
// including when that publication fails and adapter launch must be cleaned up.
func TestProjectDebugMonitorsAdapterBeforeRunningPublication(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	dcppaths.EnableTestPathProbing()
	dcpPath, pathErr := dcppaths.GetDcpExePath()
	require.NoError(t, pathErr)
	apiClient, writer := startProjectDebugStatusServer(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
	executor := newAdapterServingExecutor(ctx)
	t.Cleanup(executor.Dispose)
	var monitored atomic.Bool
	writer.storage = &adapterRunningStatusInterceptor{Updater: writer.storage, intercept: func(execution *apiv2.ProjectDebugExecutionStatus) error {
		monitors := executor.FindAll([]string{dcpPath, "monitor-process", "--child", strconv.FormatInt(*execution.PID, 10)}, "", nil)
		monitored.Store(len(monitors) == 1)
		return errors.New("injected running publication failure")
	}}
	debugRuntime := newProjectDebugRuntime(ctx, executor, writer, logr.Discard())
	execution, transport, launchErr := debugRuntime.launch(ctx, project, apiv2.DebugAdapterModeStdio)
	require.ErrorContains(t, launchErr, "injected running publication failure")
	require.Nil(t, transport)
	require.NotNil(t, execution)
	require.True(t, monitored.Load())
	require.True(t, process.IsProcessGoneErr(executor.CheckProcessRunning(execution.handle)))
}

// Verifies that unread adapter output fails the real debug endpoint at the backlog limit, closes a non-reading client's
// connection, stops per-stream stdio, tcp-connect and tcp-callback adapters, and keeps the tcp-connect-shared adapter running.
func TestProjectDebugServingDisconnectsSlowClient(t *testing.T) {
	for _, mode := range []apiv2.DebugAdapterMode{
		apiv2.DebugAdapterModeStdio, apiv2.DebugAdapterModeTCPConnect, apiv2.DebugAdapterModeTCPConnectShared, apiv2.DebugAdapterModeTCPCallback,
	} {
		t.Run(string(mode), func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, 0)
			defer cancel()
			apiClient, config, executor := startDebugServingTest(t, ctx)
			command := "stdio"
			if mode.IsTCPConnect() {
				command = "listen"
			} else if mode == apiv2.DebugAdapterModeTCPCallback {
				command = "callback"
			}
			project := createDebugServingProject(t, ctx, apiClient, mode, command)
			connection, connectErr := connectDebugServing(ctx, config, project)
			require.NoError(t, connectErr)
			defer connection.Close()
			stopCancellation := context.AfterFunc(ctx, func() { _ = connection.Close() })
			defer stopCancellation()
			deadline, hasDeadline := ctx.Deadline()
			require.True(t, hasDeadline)
			require.NoError(t, connection.SetWriteDeadline(deadline))
			body, encodeErr := json.Marshal(map[string]string{"output": strings.Repeat("x", 64*1024)})
			require.NoError(t, encodeErr)
			var frame bytes.Buffer
			require.NoError(t, dap.WriteMessage(&frame, dap.Message{
				"seq": json.RawMessage("1"), "type": json.RawMessage(`"event"`),
				"event": json.RawMessage(`"output"`), "body": body,
			}))
			floodDone := make(chan error, 1)
			go func() {
				defer close(floodDone)
				for {
					if writeErr := connection.WriteMessage(websocket.BinaryMessage, frame.Bytes()); writeErr != nil {
						floodDone <- writeErr
						return
					}
				}
			}()
			t.Cleanup(func() { _ = connection.Close(); <-floodDone })
			require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
				current := &apiv2.ProjectProcess{}
				if getErr := apiClient.Get(ctx, project.NamespacedName(), current); getErr != nil {
					return false, getErr
				}
				if current.GetProjectStatus().Debug == nil || len(current.GetProjectStatus().Debug.Sessions) != 1 {
					return false, nil
				}
				session := current.GetProjectStatus().Debug.Sessions[0]
				if session.Phase != apiv2.ProjectDebugPhaseFailed {
					return false, nil
				}
				require.NotEmpty(t, session.Conditions)
				require.Contains(t, session.Conditions[0].Message, dap.ErrQueueOverflow.Error())
				return true, nil
			}))
			select {
			case writeErr := <-floodDone:
				require.Error(t, writeErr)
			case <-ctx.Done():
				t.Fatal("buffer overflow left the client connection open")
			}
			executions := executor.FindAll([]string{"test-adapter"}, "", nil)
			require.Len(t, executions, 1)
			handle := process.NewHandle(executions[0].PID, executions[0].StartedAt)
			if mode == apiv2.DebugAdapterModeTCPConnectShared {
				require.NoError(t, executor.CheckProcessRunning(handle), "the shared adapter must outlive its failed stream")
				return
			}
			require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
				return process.IsProcessGoneErr(executor.CheckProcessRunning(handle)), nil
			}))
		})
	}
}

// Verifies that a debug session does not start an adapter until the Project's start, lifecycle,
// and current-generation readiness permit it, and then completes setup.
func TestProjectDebugServingWaitsForPrerequisites(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		phase    apiv2.ProjectPhase
		status   metav1.ConditionStatus
		reason   apiv2.ConditionReason
		mode     apiv2.ProjectLaunchMode
		active   bool
		deferred bool
		stale    bool
	}{
		{name: "missing-condition", phase: apiv2.ProjectPhaseReady},
		{name: "paused", phase: apiv2.ProjectPhaseReady, status: metav1.ConditionFalse, reason: apiv2.ProjectReasonPaused},
		{name: "wrong-phase", phase: apiv2.ProjectPhasePending, status: metav1.ConditionTrue, reason: apiv2.ProjectReasonPrepared},
		{name: "wrong-reason", phase: apiv2.ProjectPhaseReady, status: metav1.ConditionTrue, reason: apiv2.ProjectReasonPreparing},
		{name: "active-recovery", phase: apiv2.ProjectPhaseUnknown, status: metav1.ConditionFalse, reason: apiv2.ProjectReasonLookupFailed, active: true},
		{name: "deferred-start", phase: apiv2.ProjectPhaseReady, status: metav1.ConditionTrue, reason: apiv2.ProjectReasonPrepared, deferred: true},
		{name: "direct-prepared", phase: apiv2.ProjectPhaseReady, status: metav1.ConditionTrue, reason: apiv2.ProjectReasonPrepared, mode: apiv2.ProjectLaunchModeDirect},
		{name: "direct-debug-active", phase: apiv2.ProjectPhaseActive, status: metav1.ConditionTrue, reason: apiv2.ProjectReasonDebugSessionsActive, mode: apiv2.ProjectLaunchModeDirect},
		{name: "direct-stale-generation", phase: apiv2.ProjectPhaseActive, status: metav1.ConditionTrue, reason: apiv2.ProjectReasonApplicationRunning, mode: apiv2.ProjectLaunchModeDirect, stale: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, time.Minute)
			defer cancel()
			apiClient, config, executor := startDebugServingTest(t, ctx)
			project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
			// Use a separate resource because the launch configuration is immutable.
			require.NoError(t, apiClient.Delete(ctx, project))
			project.ResourceVersion, project.UID = "", ""
			project.Spec.LaunchMode = scenario.mode
			if scenario.deferred {
				start := false
				project.Spec.Start = &start
			}
			project.Status = apiv2.ProjectProcessStatus{}
			require.NoError(t, apiClient.Create(ctx, project))
			project.GetProjectStatus().Phase = scenario.phase
			if scenario.status != "" {
				project.GetProjectStatus().Conditions = []metav1.Condition{{Type: string(apiv2.ConditionReady), Status: scenario.status,
					Reason: string(scenario.reason), ObservedGeneration: project.Generation, LastTransitionTime: metav1.Now()}}
				if scenario.stale {
					project.GetProjectStatus().Conditions[0].ObservedGeneration++
				}
			}
			require.NoError(t, apiClient.Status().Update(ctx, project))
			connectCtx, cancelConnect := context.WithCancel(ctx)
			defer cancelConnect()
			type result struct {
				connection *websocket.Conn
				err        error
			}
			connected := make(chan result, 1)
			selected := project.DeepCopy()
			go func() {
				connection, connectErr := connectDebugServing(connectCtx, config, selected)
				connected <- result{connection, connectErr}
			}()
			require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
				current := &apiv2.ProjectProcess{}
				if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
					return false, getErr
				}
				return current.GetProjectStatus().Debug != nil && len(current.GetProjectStatus().Debug.Sessions) == 1, nil
			}))
			// A session waiting on prerequisites must not complete or start an adapter while the Project stays unready.
			timer := time.NewTimer(200 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case early := <-connected:
				if early.connection != nil {
					_ = early.connection.Close()
				}
				t.Fatalf("debug stream completed before readiness: %v", early.err)
			case <-ctx.Done():
				t.Fatal("test timed out before prerequisite check")
			}
			require.Empty(t, executor.FindAll([]string{"test-adapter"}, "", nil))
			if scenario.deferred {
				require.NoError(t, apiClient.Patch(ctx, project, ctrlclient.RawPatch(types.MergePatchType, []byte(`{"spec":{"start":true}}`))))
			}
			require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
			phase, reason := apiv2.ProjectPhaseReady, apiv2.ProjectReasonPrepared
			if scenario.mode == apiv2.ProjectLaunchModeDirect {
				phase, reason = apiv2.ProjectPhaseActive, apiv2.ProjectReasonApplicationRunning
			} else if scenario.active {
				phase, reason = apiv2.ProjectPhaseActive, apiv2.ProjectReasonDebugSessionsActive
			}
			require.NoError(t, apiClient.Status().Patch(ctx, project, ctrlclient.RawPatch(types.MergePatchType,
				[]byte(fmt.Sprintf(`{"status":{"phase":%q,"conditions":[{"type":"Ready","status":"True","reason":%q,"observedGeneration":%d,"lastTransitionTime":%q}]}}`,
					phase, reason, project.Generation, metav1.Now().Format(time.RFC3339))))))
			select {
			case established := <-connected:
				require.NoError(t, established.err)
				exchangeDebugBytes(t, ctx, established.connection)
				closeDebugServing(t, established.connection)
			case <-ctx.Done():
				t.Fatal("ready debug stream did not upgrade")
			}
		})
	}
}

// Verifies that a debug session waiting on Project prerequisites outlasts the adapter connection timeout,
// which bounds only adapter transport setup.
func TestProjectDebugServingPrerequisiteWaitOutlastsConnectionTimeout(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, config, executor := startDebugServingTest(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
	// Use a separate resource because adapter configuration is immutable.
	require.NoError(t, apiClient.Delete(ctx, project))
	project.ResourceVersion, project.UID = "", ""
	project.Spec.DebugAdapter.ConnectionTimeout = &metav1.Duration{Duration: 100 * time.Millisecond}
	project.Status = apiv2.ProjectProcessStatus{}
	require.NoError(t, apiClient.Create(ctx, project))
	project.GetProjectStatus().Phase = apiv2.ProjectPhasePending
	project.GetProjectStatus().Conditions = []metav1.Condition{{Type: string(apiv2.ConditionReady), Status: metav1.ConditionFalse,
		Reason: string(apiv2.ProjectReasonPreparing), ObservedGeneration: project.Generation, LastTransitionTime: metav1.Now()}}
	require.NoError(t, apiClient.Status().Update(ctx, project))
	connectCtx, cancelConnect := context.WithCancel(ctx)
	defer cancelConnect()
	connected := make(chan error, 1)
	selected := project.DeepCopy()
	go func() {
		connection, connectErr := connectDebugServing(connectCtx, config, selected)
		if connection != nil {
			_ = connection.Close()
		}
		connected <- connectErr
	}()
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		current := &apiv2.ProjectProcess{}
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
			return false, getErr
		}
		return current.GetProjectStatus().Debug != nil && len(current.GetProjectStatus().Debug.Sessions) == 1, nil
	}))
	timer := time.NewTimer(2 * project.Spec.DebugAdapter.GetConnectionTimeout())
	defer timer.Stop()
	select {
	case <-timer.C:
	case early := <-connected:
		t.Fatalf("debug stream completed while waiting on prerequisites: %v", early)
	case <-ctx.Done():
		t.Fatal("test timed out before the connection timeout elapsed")
	}
	require.Empty(t, executor.FindAll([]string{"test-adapter"}, "", nil))
	require.NoError(t, apiClient.Delete(ctx, project))
	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal("deleting the Project did not end the waiting debug stream")
	}
}

// Verifies that failed TCP setup returns before upgrade and retains an unfinished provider
// fence when cleanup is unconfirmed, while confirmed cleanup permits a subsequent launch.
func TestProjectDebugServingSetupTimeout(t *testing.T) {
	for _, unconfirmed := range []bool{false, true} {
		t.Run(fmt.Sprintf("unconfirmed=%t", unconfirmed), func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, 0)
			defer cancel()
			apiClient, config, executor := startDebugServingTest(t, ctx)
			project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeTCPConnectShared, "stall")
			require.NoError(t, apiClient.Delete(ctx, project))
			project.ResourceVersion, project.UID = "", ""
			project.Spec.DebugAdapter.ConnectionTimeout = &metav1.Duration{Duration: 100 * time.Millisecond}
			project.Status = apiv2.ProjectProcessStatus{}
			require.NoError(t, apiClient.Create(ctx, project))
			project.GetProjectStatus().Phase = apiv2.ProjectPhaseReady
			project.GetProjectStatus().Conditions = []metav1.Condition{{Type: string(apiv2.ConditionReady), Status: metav1.ConditionTrue,
				Reason: string(apiv2.ProjectReasonPrepared), ObservedGeneration: project.Generation, LastTransitionTime: metav1.Now()}}
			require.NoError(t, apiClient.Status().Update(ctx, project))
			executor.unconfirmed.Store(unconfirmed)
			defer executor.unconfirmed.Store(false)
			for attempt := 1; attempt <= 2; attempt++ {
				connectCtx, cancelConnect := context.WithTimeout(ctx, time.Second)
				connection, connectErr := connectDebugServing(connectCtx, config, project)
				cancelConnect()
				if connection != nil {
					require.NoError(t, connection.Close())
				}
				require.Error(t, connectErr)
				expectedExecutions := attempt
				if unconfirmed {
					expectedExecutions = 1
				}
				executions := executor.FindAll([]string{"test-adapter"}, "", nil)
				require.Len(t, executions, expectedExecutions)
				require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
					current := &apiv2.ProjectProcess{}
					if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
						return false, getErr
					}
					if current.GetProjectStatus().Debug == nil || len(current.GetProjectStatus().Debug.Sessions) != attempt ||
						len(current.GetProjectStatus().Debug.Executions) != expectedExecutions {
						return false, nil
					}
					for _, session := range current.GetProjectStatus().Debug.Sessions {
						if session.Phase != apiv2.ProjectDebugPhaseFailed {
							return false, nil
						}
					}
					for _, observed := range current.GetProjectStatus().Debug.Executions {
						if observed.Phase != apiv2.ProjectDebugPhaseFailed || observed.FinishedAt.IsZero() != unconfirmed {
							return false, nil
						}
					}
					return true, nil
				}))
				for _, execution := range executions {
					handle := process.NewHandle(execution.PID, execution.StartedAt)
					require.True(t, process.IsProcessGoneErr(executor.TestProcessExecutor.CheckProcessRunning(handle)),
						"injected uncertainty must not leak fixture processes")
					if unconfirmed {
						require.NoError(t, executor.CheckProcessRunning(handle))
					}
				}
			}
		})
	}
}

// Verifies that simultaneous tcp-connect-shared requests share one provider and keep sibling sessions usable, that a new
// request after final release reuses the retained provider, and that a request after the provider exits on its own
// launches a new execution.
func TestProjectDebugServingConcurrentProviderAcquisition(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, config, executor := startDebugServingTest(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeTCPConnectShared, "listen")
	type result struct {
		connection *websocket.Conn
		err        error
	}
	const count = 6
	results := make(chan result, count)
	for range count {
		go func() {
			connection, connectErr := connectDebugServing(ctx, config, project)
			results <- result{connection, connectErr}
		}()
	}
	var connections []*websocket.Conn
	for range count {
		select {
		case connected := <-results:
			require.NoError(t, connected.err)
			connections = append(connections, connected.connection)
			t.Cleanup(func() { _ = connected.connection.Close() })
		case <-ctx.Done():
			t.Fatal("concurrent debug connection did not complete")
		}
	}
	require.Len(t, executor.FindAll([]string{"test-adapter"}, "", nil), 1)
	for _, connection := range connections {
		exchangeDebugBytes(t, ctx, connection)
		closeDebugServing(t, connection)
	}
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		current := &apiv2.ProjectProcess{}
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
			return false, getErr
		}
		for _, session := range current.GetProjectStatus().Debug.Sessions {
			if session.Phase == apiv2.ProjectDebugPhaseRunning {
				return false, nil
			}
		}
		executions := current.GetProjectStatus().Debug.Executions
		return len(executions) == 1 && executions[0].Phase == apiv2.ProjectDebugPhaseRunning, nil
	}))
	reused, reusedErr := connectDebugServing(ctx, config, project)
	require.NoError(t, reusedErr)
	defer reused.Close()
	executions := executor.FindAll([]string{"test-adapter"}, "", nil)
	require.Len(t, executions, 1, "a new request must reuse the idle retained provider")
	exchangeDebugBytes(t, ctx, reused)
	closeDebugServing(t, reused)

	executor.SimulateProcessExit(t, executions[0].PID, 0)
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		current := &apiv2.ProjectProcess{}
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
			return false, getErr
		}
		return len(current.GetProjectStatus().Debug.Executions) == 1 &&
			current.GetProjectStatus().Debug.Executions[0].Phase == apiv2.ProjectDebugPhaseExited, nil
	}))
	fresh, freshErr := connectDebugServing(ctx, config, project)
	require.NoError(t, freshErr)
	defer fresh.Close()
	require.Len(t, executor.FindAll([]string{"test-adapter"}, "", nil), 2)
	exchangeDebugBytes(t, ctx, fresh)
	closeDebugServing(t, fresh)
}

// Verifies that Project stop terminates active adapter sessions and processes independently of
// application status, without waiting for the client to close its WebSocket; on Windows, adapters stop through the
// dcp stop-process-tree subcommand.
func TestProjectDebugServingParentStop(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, config, executor := startDebugServingTest(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
	connection, connectErr := connectDebugServing(ctx, config, project)
	require.NoError(t, connectErr)
	defer connection.Close()
	exchangeDebugBytes(t, ctx, connection)
	require.NoError(t, apiClient.Patch(ctx, project, ctrlclient.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	_, _, readErr := connection.ReadMessage()
	require.Error(t, readErr)
	// The adapter ends itself on the injected disconnect, racing DCP's own stop on release. If DCP's stop wins, the
	// execution records AdapterStopped and is pruned with its session; otherwise the adapter's own exit is kept.
	var remaining []apiv2.ProjectDebugExecutionStatus
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		current := &apiv2.ProjectProcess{}
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
			return false, getErr
		}
		remaining = current.GetProjectStatus().Debug.Executions
		return !slices.ContainsFunc(current.GetProjectStatus().Debug.Sessions, debugSessionActive) &&
			!slices.ContainsFunc(remaining, func(execution apiv2.ProjectDebugExecutionStatus) bool {
				return execution.Phase == apiv2.ProjectDebugPhasePending || execution.Phase == apiv2.ProjectDebugPhaseRunning
			}), nil
	}))
	for _, execution := range remaining {
		require.Equal(t, apiv2.ProjectDebugPhaseExited, execution.Phase)
	}
	executions := executor.FindAll([]string{"test-adapter"}, "", nil)
	require.Len(t, executions, 1)
	require.True(t, process.IsProcessGoneErr(executor.CheckProcessRunning(process.NewHandle(executions[0].PID, executions[0].StartedAt))))
	if osutil.IsWindows() {
		dcpPath, dcpPathErr := dcppaths.GetDcpExePath()
		require.NoError(t, dcpPathErr)
		stops := executor.FindAll([]string{dcpPath, "stop-process-tree", "--pid", strconv.FormatInt(int64(executions[0].PID), 10)}, "", nil)
		require.Len(t, stops, 1, "Windows adapters stop through the out-of-process tree stop")
	}
}

// Verifies that a direct application's exit refuses a waiting debug request without starting an adapter,
// while an established session continues until the Project is stopped.
func TestProjectDebugServingDirectApplicationExit(t *testing.T) {
	for _, active := range []bool{false, true} {
		name := "waiting"
		if active {
			name = "active"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, time.Minute)
			defer cancel()
			apiClient, config, executor := startDebugServingTest(t, ctx)
			project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
			require.NoError(t, apiClient.Delete(ctx, project))
			project.ResourceVersion, project.UID = "", ""
			project.Spec.LaunchMode = apiv2.ProjectLaunchModeDirect
			project.Status = apiv2.ProjectProcessStatus{}
			require.NoError(t, apiClient.Create(ctx, project))
			project.Status.Phase = apiv2.ProjectPhasePending
			condition := metav1.Condition{Type: string(apiv2.ConditionReady), Status: metav1.ConditionFalse,
				Reason: string(apiv2.ProjectReasonPreparing), ObservedGeneration: project.Generation, LastTransitionTime: metav1.Now()}
			if active {
				project.Status.Phase = apiv2.ProjectPhaseActive
				condition.Status, condition.Reason = metav1.ConditionTrue, string(apiv2.ProjectReasonApplicationRunning)
			}
			project.Status.Conditions = []metav1.Condition{condition}
			require.NoError(t, apiClient.Status().Update(ctx, project))

			type result struct {
				connection *websocket.Conn
				err        error
				status     int
			}
			connected := make(chan result, 1)
			selected := project.DeepCopy()
			tlsConfig, tlsErr := clientrest.TLSConfigFor(config)
			require.NoError(t, tlsErr)
			dialer := &websocket.Dialer{TLSClientConfig: tlsConfig, Subprotocols: []string{"dap"}}
			location := strings.Replace(config.Host, "https://", "wss://", 1) +
				"/apis/" + apiv2.GroupVersion.String() + "/namespaces/" + selected.Namespace + "/projectprocesses/" + selected.Name + "/debug"
			headers := http.Header{"Authorization": []string{"Bearer " + config.BearerToken}}
			go func() {
				connection, response, connectErr := dialer.DialContext(ctx, location, headers)
				status := 0
				if response != nil {
					status = response.StatusCode
					if connectErr != nil {
						_ = response.Body.Close()
					}
				}
				connected <- result{connection: connection, err: connectErr, status: status}
			}()
			var connection *websocket.Conn
			if active {
				select {
				case established := <-connected:
					require.NoError(t, established.err)
					connection = established.connection
					defer connection.Close()
					exchangeDebugBytes(t, ctx, connection)
				case <-ctx.Done():
					t.Fatal("direct application debug session did not start")
				}
			} else {
				require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
					current := &apiv2.ProjectProcess{}
					if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
						return false, getErr
					}
					return current.Status.Debug != nil && len(current.Status.Debug.Sessions) == 1, nil
				}))
			}
			require.NoError(t, apiClient.Status().Patch(ctx, project, ctrlclient.RawPatch(types.MergePatchType,
				[]byte(fmt.Sprintf(`{"status":{"phase":"Exited","conditions":[{"type":"Ready","status":"False","reason":"Completed","observedGeneration":%d,"lastTransitionTime":%q}]}}`,
					project.Generation, metav1.Now().Format(time.RFC3339))))))
			if active {
				// The established session outlives the application and ends only when the Project is stopped.
				exchangeDebugBytes(t, ctx, connection)
				require.NoError(t, apiClient.Patch(ctx, project, ctrlclient.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
				_, _, readErr := connection.ReadMessage()
				require.Error(t, readErr)
			} else {
				select {
				case outcome := <-connected:
					if outcome.connection != nil {
						_ = outcome.connection.Close()
					}
					require.Error(t, outcome.err)
					require.Equal(t, http.StatusConflict, outcome.status)
				case <-ctx.Done():
					t.Fatal("direct application exit did not cancel the waiting request")
				}
			}
			require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
				current := &apiv2.ProjectProcess{}
				if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
					return false, getErr
				}
				if current.Status.Debug == nil || slices.ContainsFunc(current.Status.Debug.Sessions, debugSessionActive) {
					return false, nil
				}
				// A refused request fails and is retained; a session that stop shut down gracefully is pruned.
				return active || len(current.Status.Debug.Sessions) == 1, nil
			}))
			executions := executor.FindAll([]string{"test-adapter"}, "", nil)
			if !active {
				require.Empty(t, executions)
				return
			}
			require.Len(t, executions, 1)
			require.True(t, process.IsProcessGoneErr(executor.CheckProcessRunning(process.NewHandle(executions[0].PID, executions[0].StartedAt))))
		})
	}
}

// Verifies that caller cancellation during prerequisite waiting leaves a terminal session observation
// and never launches an adapter after the request has gone away.
func TestProjectDebugServingCancelsPendingSession(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, config, executor := startDebugServingTest(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
	project.GetProjectStatus().Conditions = nil
	require.NoError(t, apiClient.Status().Update(ctx, project))
	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	httpClient, clientErr := clientrest.HTTPClientFor(config)
	require.NoError(t, clientErr)
	request, requestErr := http.NewRequestWithContext(requestCtx, http.MethodGet,
		config.Host+"/apis/"+apiv2.GroupVersion.String()+"/namespaces/debug/projectprocesses/project/debug", nil)
	require.NoError(t, requestErr)
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	request.Header.Set("Sec-WebSocket-Version", "13")
	request.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	result := make(chan error, 1)
	go func() {
		response, connectErr := httpClient.Do(request)
		if response != nil {
			_ = response.Body.Close()
		}
		result <- connectErr
	}()
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		current := &apiv2.ProjectProcess{}
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
			return false, getErr
		}
		return current.GetProjectStatus().Debug != nil && len(current.GetProjectStatus().Debug.Sessions) == 1, nil
	}))
	cancelRequest()
	select {
	case cancellationErr := <-result:
		require.Error(t, cancellationErr)
	case <-ctx.Done():
		t.Fatal("cancelled debug request did not return")
	}
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		current := &apiv2.ProjectProcess{}
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
			return false, getErr
		}
		return current.GetProjectStatus().Debug.Sessions[0].Phase == apiv2.ProjectDebugPhaseFailed, nil
	}))
	require.Empty(t, executor.FindAll([]string{"test-adapter"}, "", nil))
}

// Verifies that stopping a Project while its debug adapter transport is being set up reports the shutdown cause,
// rather than the cancelled setup, to the client and in the session's terminal observation.
func TestProjectDebugServingStopDuringSetupReportsCause(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, config, executor := startDebugServingTest(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeTCPConnect, "stall")
	result := make(chan error, 1)
	go func() {
		connection, connectErr := connectDebugServing(ctx, config, project)
		if connection != nil {
			_ = connection.Close()
		}
		result <- connectErr
	}()
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
		return len(executor.FindAll([]string{"test-adapter"}, "", nil)) == 1, nil
	}))
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if getErr := apiClient.Get(ctx, project.NamespacedName(), project); getErr != nil {
			return getErr
		}
		project.GetProjectSpec().Stop = true
		return apiClient.Update(ctx, project)
	}))
	select {
	case connectErr := <-result:
		require.Error(t, connectErr)
	case <-ctx.Done():
		t.Fatal("debug request did not return after the Project was stopped")
	}
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		current := &apiv2.ProjectProcess{}
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
			return false, getErr
		}
		debug := current.GetProjectStatus().Debug
		return debug != nil && len(debug.Sessions) == 1 && debug.Sessions[0].Phase == apiv2.ProjectDebugPhaseFailed, nil
	}))
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	failure := apimeta.FindStatusCondition(project.GetProjectStatus().Debug.Sessions[0].Conditions, string(apiv2.ConditionReady))
	require.NotNil(t, failure)
	require.Contains(t, failure.Message, dap.ErrShutdownRequested.Error())
	require.NotContains(t, failure.Message, context.Canceled.Error())
}

// Verifies that stopping Projects and non-upgrade requests fail explicitly without creating adapter executions.
func TestProjectDebugServingAdmission(t *testing.T) {
	for _, scenario := range []string{"stopping", "not-websocket"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, time.Minute)
			defer cancel()
			apiClient, config, executor := startDebugServingTest(t, ctx)
			project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
			require.NoError(t, apiClient.Delete(ctx, project))
			project.ResourceVersion, project.UID = "", ""
			project.Status = apiv2.ProjectProcessStatus{}
			if scenario == "stopping" {
				project.GetProjectSpec().Stop = true
			}
			require.NoError(t, apiClient.Create(ctx, project))
			if scenario == "not-websocket" {
				httpClient, httpClientErr := clientrest.HTTPClientFor(config)
				require.NoError(t, httpClientErr)
				request, requestErr := http.NewRequestWithContext(ctx, http.MethodGet,
					config.Host+"/apis/"+apiv2.GroupVersion.String()+"/namespaces/debug/projectprocesses/project/debug", nil)
				require.NoError(t, requestErr)
				response, responseErr := httpClient.Do(request)
				require.NoError(t, responseErr)
				require.Equal(t, http.StatusBadRequest, response.StatusCode)
				require.NoError(t, response.Body.Close())
			} else {
				connection, connectErr := connectDebugServing(ctx, config, project)
				if connection != nil {
					_ = connection.Close()
				}
				require.Error(t, connectErr)
			}
			require.Empty(t, executor.FindAll([]string{"test-adapter"}, "", nil))
		})
	}
}

// Verifies that projectDebugStorage records the client session ID, rejects an invalid ID before publishing a session or
// launching an adapter, and rejects a new stream for a client session group whose only stream ended without recording it,
// while other groups, including the default group, keep sharing the tcp-connect-shared adapter.
func TestProjectDebugServingClientSessionGroups(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, config, executor := startDebugServingTest(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeTCPConnectShared, "listen")
	for _, invalid := range []string{"", "tab one", strings.Repeat("x", apiv2.MaxClientSessionIDLength+1)} {
		connection, connectErr := connectDebugServing(ctx, config, project, invalid)
		if connection != nil {
			_ = connection.Close()
		}
		require.Error(t, connectErr, "client session ID %q must be rejected", invalid)
	}
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	require.Nil(t, project.Status.Debug)
	require.Empty(t, executor.FindAll([]string{"test-adapter"}, "", nil))
	requireSharedAdapter := func() {
		t.Helper()
		require.Len(t, executor.FindAll([]string{"test-adapter"}, "", nil), 1)
	}
	currentDebug := func() *apiv2.ProjectDebugStatus {
		t.Helper()
		current := &apiv2.ProjectProcess{}
		require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), current))
		return current.Status.Debug
	}
	waitClientSession := func(clientSessionID string, ended bool) *apiv2.ProjectDebugClientSessionStatus {
		t.Helper()
		var record *apiv2.ProjectDebugClientSessionStatus
		require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
			current := &apiv2.ProjectProcess{}
			if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
				return false, getErr
			}
			record = current.Status.Debug.ClientSession(clientSessionID)
			return record != nil && ended == (record.Phase != apiv2.ProjectDebugPhaseRunning), nil
		}))
		return record
	}

	tab := strings.Repeat("t", apiv2.MaxClientSessionIDLength-5) + "-1._A"
	first, firstErr := connectDebugServing(ctx, config, project, tab)
	require.NoError(t, firstErr)
	require.Equal(t, tab, waitClientSession(tab, false).ClientSessionID)
	other, otherErr := connectDebugServing(ctx, config, project, "tab-2")
	require.NoError(t, otherErr)
	defer other.Close()
	exchangeDebugBytes(t, ctx, other)
	requireSharedAdapter()

	closeDebugServing(t, first)
	waitClientSession(tab, true)
	sessions := len(currentDebug().Sessions)
	ended, endedErr := connectDebugServing(ctx, config, project, tab)
	if ended != nil {
		_ = ended.Close()
	}
	require.ErrorContains(t, endedErr, "has ended", "an ended client session group must not admit new streams")
	require.Len(t, currentDebug().Sessions, sessions, "a rejected stream must not be recorded")

	exchangeDebugBytes(t, ctx, other)
	unnamed, unnamedErr := connectDebugServing(ctx, config, project)
	require.NoError(t, unnamedErr)
	defer unnamed.Close()
	exchangeDebugBytes(t, ctx, unnamed)
	require.Empty(t, waitClientSession("", false).ClientSessionID)
	requireSharedAdapter()
}

// Verifies that projectDebugStorage rejects a client session ID for every adapter mode other than tcp-connect-shared, on
// both Project kinds, without recording a session or launching or starting an adapter, while default-group streams are admitted.
func TestProjectDebugServingRejectsClientSessionIDWithoutSharedAdapter(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		container bool
		mode      apiv2.DebugAdapterMode
		command   string
	}{
		{"process-stdio", false, apiv2.DebugAdapterModeStdio, "stdio"},
		{"process-tcp-connect", false, apiv2.DebugAdapterModeTCPConnect, "listen"},
		{"process-tcp-callback", false, apiv2.DebugAdapterModeTCPCallback, "callback"},
		{"container-stdio", true, apiv2.DebugAdapterModeStdio, "stdio"},
		{"container-tcp-connect", true, apiv2.DebugAdapterModeTCPConnect, "listen"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, time.Minute)
			defer cancel()
			containerExec := &containerAdapterExecutor{created: true}
			if testCase.container && testCase.mode.IsTCPConnect() {
				listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, listenErr)
				defer listener.Close()
				containerExec.tcpListener, containerExec.tcpComplete = listener, make(chan int32, 1)
			}
			apiClient, config, executor := startDebugServingTest(t, ctx,
				func(string) (containerAdapterRuntime, error) { return containerExec, nil })
			var project apiv2.ProjectObject
			if testCase.container {
				project = createDebugServingContainerProject(t, ctx, apiClient, testCase.mode, testCase.command)
			} else {
				project = createDebugServingProject(t, ctx, apiClient, testCase.mode, testCase.command)
			}
			connection, connectErr := connectDebugServing(ctx, config, project, "tab-1")
			if connection != nil {
				_ = connection.Close()
			}
			require.ErrorContains(t, connectErr, "clientSessionID requires a tcp-connect-shared debug adapter")
			current := project.DeepCopyObject().(apiv2.ProjectObject)
			require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), current))
			require.Nil(t, current.GetProjectStatus().Debug)
			require.Empty(t, executor.FindAll([]string{"test-adapter"}, "", nil))
			require.Empty(t, containerExec.attachedStarts())

			unnamed, unnamedErr := connectDebugServing(ctx, config, project)
			require.NoError(t, unnamedErr)
			defer unnamed.Close()
			exchangeDebugBytes(t, ctx, unnamed)
			closeDebugServing(t, unnamed)
		})
	}
}

// Verifies that server-lifetime cancellation closes upgraded sockets and stops adapter processes,
// rather than relying on HTTP shutdown to close hijacked connections.
func TestProjectDebugServingServerShutdown(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	serverCtx, cancelServer := context.WithCancel(ctx)
	defer cancelServer()
	apiClient, config, executor := startDebugServingTest(t, serverCtx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
	connection, connectErr := connectDebugServing(ctx, config, project)
	require.NoError(t, connectErr)
	defer connection.Close()
	exchangeDebugBytes(t, ctx, connection)
	cancelServer()
	_, _, readErr := connection.ReadMessage()
	require.Error(t, readErr)
	executions := executor.FindAll([]string{"test-adapter"}, "", nil)
	require.Len(t, executions, 1)
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
		return process.IsProcessGoneErr(executor.CheckProcessRunning(process.NewHandle(executions[0].PID, executions[0].StartedAt))), nil
	}))
}
func (executor *adapterServingExecutor) StartProcess(
	ctx context.Context, cmd *exec.Cmd, handler process.ProcessExitHandler,
	flags process.ProcessCreationFlag, creator process.SysCreateProcessFunc,
) (process.ProcessHandle, func(), error) {
	if len(cmd.Args) > 1 && cmd.Args[1] == "fail" {
		return process.ProcessHandle{}, nil, errors.New("injected adapter launch failure")
	}
	releaseExit := func() {}
	// Only adapters are gated; dcp stop-process-tree must complete normally for RunToCompletion to observe its result.
	if executor.gateExitCallbacks.Load() && handler != nil && len(cmd.Args) > 0 && cmd.Args[0] == "test-adapter" {
		gate := make(chan struct{})
		var gateOnce sync.Once
		releaseExit = func() { gateOnce.Do(func() { close(gate) }) }
		gated := handler
		handler = process.ProcessExitHandlerFunc(func(pid process.Pid_t, code int32, exitErr error) {
			select {
			case <-gate:
				gated.OnProcessExited(pid, code, errors.Join(exitErr, context.Canceled))
			case <-executor.lifetime.Done():
			}
		})
	}
	handle, startWait, startErr := executor.TestProcessExecutor.StartProcess(ctx, cmd, handler, flags, creator)
	if startErr != nil {
		return handle, startWait, startErr
	}
	var once sync.Once
	var closeResources func()
	switch cmd.Args[1] {
	case "stdio":
		closeResources = func() {
			_ = cmd.Stdin.(io.Closer).Close()
			_ = cmd.Stdout.(io.Closer).Close()
		}
		go serveTestDebugAdapter(cmd.Stdin, cmd.Stdout, func() {
			_ = executor.StopProcess(context.WithoutCancel(ctx), handle)
		})
	case "callback":
		connection, connectErr := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", cmd.Args[2]))
		if connectErr != nil {
			startWait()
			_ = executor.TestProcessExecutor.StopProcess(ctx, handle)
			return process.ProcessHandle{}, nil, connectErr
		}
		closeResources = func() { _ = connection.Close() }
		go serveTestDebugAdapter(connection, connection, func() {
			_ = executor.StopProcess(context.WithoutCancel(ctx), handle)
		})
	case "listen":
		listener, listenErr := net.Listen("tcp", net.JoinHostPort("127.0.0.1", cmd.Args[2]))
		if listenErr != nil {
			startWait()
			_ = executor.TestProcessExecutor.StopProcess(ctx, handle)
			return process.ProcessHandle{}, nil, listenErr
		}
		var connectionsMu sync.Mutex
		var connections []net.Conn
		closed := false
		closeResources = func() {
			_ = listener.Close()
			connectionsMu.Lock()
			defer connectionsMu.Unlock()
			closed = true
			for _, connection := range connections {
				_ = connection.Close()
			}
		}
		go func() {
			for {
				connection, acceptErr := listener.Accept()
				if acceptErr != nil {
					return
				}
				connectionsMu.Lock()
				if closed {
					_ = connection.Close()
				} else {
					connections = append(connections, connection)
					go serveTestDebugAdapter(connection, connection, func() { _ = connection.Close() })
				}
				connectionsMu.Unlock()
			}
		}()
	default:
		closeResources = func() {}
	}
	executor.mu.Lock()
	executor.stops[handle.Pid] = func() { once.Do(closeResources) }
	executor.exitGates[handle.Pid] = releaseExit
	executor.mu.Unlock()
	context.AfterFunc(ctx, func() { _ = executor.StopProcess(context.WithoutCancel(ctx), handle) })
	return handle, startWait, nil
}

func serveTestDebugAdapter(input io.Reader, output io.Writer, terminate func()) {
	reader := bufio.NewReader(input)
	for {
		message, readErr := dap.ReadMessage(reader)
		if readErr != nil {
			return
		}
		var command string
		_ = json.Unmarshal(message["command"], &command)
		if command == "disconnect" {
			response := dap.Message{
				"seq": message["seq"], "type": json.RawMessage(`"response"`),
				"request_seq": message["seq"], "command": message["command"], "success": json.RawMessage("true"),
			}
			_ = dap.WriteMessage(output, response)
			terminate()
			return
		}
		if writeErr := dap.WriteMessage(output, message); writeErr != nil {
			return
		}
	}
}

func (executor *adapterServingExecutor) StopProcess(ctx context.Context, handle process.ProcessHandle, options ...process.ProcessStopOption) error {
	executor.mu.Lock()
	stop, releaseExit := executor.stops[handle.Pid], executor.exitGates[handle.Pid]
	executor.mu.Unlock()
	if stop != nil {
		stop()
	}
	if releaseExit != nil {
		releaseExit()
	}
	stopErr := executor.TestProcessExecutor.StopProcess(ctx, handle, options...)
	if executor.incompleteTree.Load() {
		stopErr = errors.Join(stopErr, process.ErrIncompleteProcessTree)
	}
	if executor.unconfirmed.Load() {
		return errors.Join(stopErr, errors.New("injected adapter cleanup uncertainty"))
	}
	return stopErr
}

// debugSessionActive reports whether a debug session is still pending or running.
func debugSessionActive(session apiv2.ProjectDebugSessionStatus) bool {
	return session.Phase == apiv2.ProjectDebugPhasePending || session.Phase == apiv2.ProjectDebugPhaseRunning
}

// exitAdapter simulates an adapter exiting on its own with the given code. The exit is recorded before the adapter's
// transport closes, so DCP's cleanup observes an already-exited process.
func (executor *adapterServingExecutor) exitAdapter(t *testing.T, pid process.Pid_t, code int32) {
	t.Helper()
	executor.mu.Lock()
	stop := executor.stops[pid]
	executor.mu.Unlock()
	require.NotNil(t, stop)
	executor.SimulateProcessExit(t, pid, code)
	stop()
}

// newAdapterServingExecutor creates a test executor whose exit callbacks outlive ctx, so they remain deliverable
// during server shutdown cleanup.
func newAdapterServingExecutor(ctx context.Context) *adapterServingExecutor {
	dcppaths.EnableTestPathProbing()
	executor := &adapterServingExecutor{TestProcessExecutor: internaltest.NewTestProcessExecutor(context.WithoutCancel(ctx)), lifetime: ctx,
		stops: make(map[process.Pid_t]func()), exitGates: make(map[process.Pid_t]func())}
	// Windows stops adapters through the dcp stop-process-tree subcommand, which this executor simulates.
	executor.InstallAutoExecution(internaltest.AutoExecution{
		Condition:  internaltest.ProcessSearchCriteria{Command: []string{"dcp", "stop-process-tree"}},
		RunCommand: executor.simulateStopProcessTree,
	})
	return executor
}

// simulateStopProcessTree stops the requested adapter through this executor's injected stop behavior and reports
// the outcome with the dcp stop-process-tree exit codes.
func (executor *adapterServingExecutor) simulateStopProcessTree(execution *internaltest.ProcessExecution) int32 {
	index := slices.Index(execution.Cmd.Args, "--pid")
	if index < 0 || index+1 >= len(execution.Cmd.Args) {
		return 1
	}
	pid, pidErr := process.StringToPidT(execution.Cmd.Args[index+1])
	if pidErr != nil {
		return 1
	}
	// The stop request reaches the adapter even when it already exited, so it opens the adapter's exit callback gate.
	executor.mu.Lock()
	releaseExit := executor.exitGates[pid]
	executor.mu.Unlock()
	if releaseExit != nil {
		releaseExit()
	}
	handle, handleErr := executor.FindProcessHandle(pid)
	if handleErr != nil {
		return dcpproc.StopProcessTreeProcessGoneExitCode
	}
	stopErr := executor.StopProcess(context.Background(), handle)
	switch {
	case stopErr == nil:
		return 0
	case errors.Is(stopErr, process.ErrIncompleteProcessTree):
		return dcpproc.StopProcessTreeIncompleteExitCode
	case process.IsProcessGoneErr(stopErr):
		return dcpproc.StopProcessTreeProcessGoneExitCode
	default:
		return 1
	}
}

func (executor *adapterServingExecutor) CheckProcessRunning(handle process.ProcessHandle) error {
	if executor.unconfirmed.Load() {
		return nil
	}
	return executor.TestProcessExecutor.CheckProcessRunning(handle)
}

func startDebugServingTest(t *testing.T, ctx context.Context, containerRuntime ...func(string) (containerAdapterRuntime, error)) (ctrlclient.WithWatch, *clientrest.Config, *adapterServingExecutor) {
	t.Helper()
	executor := newAdapterServingExecutor(ctx)
	var clientConfig *clientrest.Config
	apiClient, _ := startProjectDebugStatusServer(t, ctx, func(config *tiltapiserver.Config, writer *projectDebugStatusWriter) {
		clientConfig = clientrest.CopyConfig(config.GenericConfig.LoopbackClientConfig)
		gvr := writer.prototype.GetGroupVersionResource()
		parentProvider := config.ExtraConfig.APIs[gvr]
		namespaceProvider := config.ExtraConfig.APIs[(&apiv2.Namespace{}).GetGroupVersionResource()]
		gvr.Resource += "/" + apiv2.DebugSubresourceName
		config.ExtraConfig.APIs[gvr] = func(scheme *runtime.Scheme, getter generic.RESTOptionsGetter) (rest.Storage, error) {
			parent, parentErr := parentProvider(scheme, getter)
			if parentErr != nil {
				return nil, parentErr
			}
			namespaces, namespaceErr := namespaceProvider(scheme, getter)
			if namespaceErr != nil {
				return nil, namespaceErr
			}
			storage := newProjectDebugStorage(ctx, parent.(rest.StandardStorage), namespaces.(rest.Getter), writer, executor, logr.Discard())
			// This fixture authenticates with an explicitly configured test bearer token.
			storage.secureTokenConfigured, storage.debugSessionToken = true, ""
			if len(containerRuntime) != 0 {
				storage.runtime.findContainerRuntime = containerRuntime[0]
			}
			return storage, nil
		}
	})
	return apiClient, clientConfig, executor
}

// Verifies that Project debug serving requires explicitly configured credentials and validates
// the separate header token before creating a session, without weakening API bearer authentication.
func TestProjectDebugServingTokens(t *testing.T) {
	const sessionToken = "test+debug/session=&"
	for _, scenario := range []struct {
		name        string
		secureToken string
		debugToken  string
		tokens      []string
		query       string
		badBearer   bool
		status      int
	}{
		{name: "neither-configured", status: http.StatusForbidden},
		{name: "header-without-configuration", tokens: []string{sessionToken}, status: http.StatusForbidden},
		{name: "secure-only", secureToken: "test-secure-token", status: http.StatusSwitchingProtocols},
		{name: "debug-only-missing", debugToken: sessionToken, status: http.StatusForbidden},
		{name: "debug-only-empty", debugToken: sessionToken, tokens: []string{""}, status: http.StatusForbidden},
		{name: "debug-only-wrong", debugToken: sessionToken, tokens: []string{"wrong"}, status: http.StatusForbidden},
		{name: "debug-only-correct", debugToken: sessionToken, tokens: []string{sessionToken}, status: http.StatusSwitchingProtocols},
		{name: "duplicate-token", debugToken: sessionToken, tokens: []string{sessionToken, "wrong"}, status: http.StatusForbidden},
		{name: "query-token-not-accepted", debugToken: sessionToken, query: "token=" + url.QueryEscape(sessionToken), status: http.StatusForbidden},
		{name: "both-missing", secureToken: "test-secure-token", debugToken: sessionToken, status: http.StatusForbidden},
		{name: "both-wrong", secureToken: "test-secure-token", debugToken: sessionToken, tokens: []string{"wrong"}, status: http.StatusForbidden},
		{name: "both-correct", secureToken: "test-secure-token", debugToken: sessionToken, tokens: []string{sessionToken}, status: http.StatusSwitchingProtocols},
		{name: "invalid-bearer", debugToken: sessionToken, tokens: []string{sessionToken}, badBearer: true, status: http.StatusForbidden},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Setenv(kubeconfig.DCP_SECURE_TOKEN, scenario.secureToken)
			t.Setenv(DCP_DEBUG_SESSION_TOKEN, scenario.debugToken)
			ctx, cancel := testutil.GetTestContext(t, 0)
			defer cancel()
			var config *clientrest.Config
			apiClient, _ := startProjectDebugStatusServer(t, ctx, func(serverConfig *tiltapiserver.Config, writer *projectDebugStatusWriter) {
				config = clientrest.CopyConfig(serverConfig.GenericConfig.LoopbackClientConfig)
				registerDebugServingTestStorage(serverConfig, ctx, writer, logr.Discard())
			})
			tool, toolErr := internaltest.GetTestToolPath("delay")
			require.NoError(t, toolErr)
			project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
			require.NoError(t, apiClient.Delete(ctx, project))
			project.ResourceVersion, project.UID = "", ""
			project.Spec.DebugAdapter.Args = []string{tool, "--dap-stdio"}
			prepared := project.Status
			project.Status = apiv2.ProjectProcessStatus{}
			require.NoError(t, apiClient.Create(ctx, project))
			project.Status = prepared
			require.NoError(t, apiClient.Status().Update(ctx, project))
			if scenario.badBearer {
				config.BearerToken = "invalid-test-bearer"
			}
			tlsConfig, tlsErr := clientrest.TLSConfigFor(config)
			require.NoError(t, tlsErr)
			headers := http.Header{"Authorization": []string{"Bearer " + config.BearerToken}}
			for _, token := range scenario.tokens {
				headers.Add("X-DCP-Debug-Session-Token", token)
			}
			location := strings.Replace(config.Host, "https://", "wss://", 1) +
				"/apis/" + apiv2.GroupVersion.String() + "/namespaces/debug/projectprocesses/project/debug"
			if scenario.query != "" {
				location += "?" + scenario.query
			}
			dialer := &websocket.Dialer{TLSClientConfig: tlsConfig, Subprotocols: []string{"dap"}}
			connection, response, connectErr := dialer.DialContext(ctx, location, headers)
			require.NotNil(t, response)
			defer response.Body.Close()
			require.Equal(t, scenario.status, response.StatusCode)
			if scenario.status != http.StatusSwitchingProtocols {
				require.Error(t, connectErr)
				body, readErr := io.ReadAll(response.Body)
				require.NoError(t, readErr)
				require.NotContains(t, string(body), sessionToken)
				require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
				require.Nil(t, project.GetProjectStatus().Debug)
			} else {
				require.NoError(t, connectErr)
				require.NoError(t, connection.Close())
				require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
					if getErr := apiClient.Get(ctx, project.NamespacedName(), project); getErr != nil {
						return false, getErr
					}
					return project.GetProjectStatus().Debug != nil && len(project.GetProjectStatus().Debug.Sessions) == 1 &&
						(project.GetProjectStatus().Debug.Sessions[0].Phase == apiv2.ProjectDebugPhaseFailed ||
							project.GetProjectStatus().Debug.Sessions[0].Phase == apiv2.ProjectDebugPhaseExited), nil
				}))
			}
		})
	}
}

func createDebugServingProject(t *testing.T, ctx context.Context, apiClient ctrlclient.Client, mode apiv2.DebugAdapterMode, command string) *apiv2.ProjectProcess {
	t.Helper()
	project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: createDebugServingNamespace(t, ctx, apiClient)},
		Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()},
			Process:      apiv2.ProjectProcessTemplate{LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "application"}},
			DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"test-adapter", command, "{{port}}"}, Mode: mode}}}
	require.NoError(t, apiClient.Create(ctx, project))
	project.Status.ProjectCommonStatus = readyDebugServingStatus(project.Generation)
	require.NoError(t, apiClient.Status().Update(ctx, project))
	return project
}

func createDebugServingContainerProject(t *testing.T, ctx context.Context, apiClient ctrlclient.Client, mode apiv2.DebugAdapterMode, command string) *apiv2.ProjectContainer {
	t.Helper()
	project := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: createDebugServingNamespace(t, ctx, apiClient)},
		Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()},
			Container: apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{ImageRef: "image"}},
			DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{
				Directory: t.TempDir(), Args: []string{"test-adapter", command, "{{port}}"}, Mode: mode,
				Env: []commonapi.EnvVar{{Name: "ADAPTER_SETTING", Value: "kept"}, {Name: "DCP_SECURE_TOKEN", Value: "secret"}}}}}}
	require.NoError(t, apiClient.Create(ctx, project))
	project.Status.ProjectCommonStatus = readyDebugServingStatus(project.Generation)
	project.Status.ContainerID, project.Status.ContainerRuntime = "container-id", "test-runtime"
	require.NoError(t, apiClient.Status().Update(ctx, project))
	return project
}

func createDebugServingNamespace(t *testing.T, ctx context.Context, apiClient ctrlclient.Client) string {
	t.Helper()
	namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "debug"}}
	require.NoError(t, apiClient.Create(ctx, namespace))
	namespace.Status.Phase = apiv2.NamespacePhaseActive
	require.NoError(t, apiClient.Status().Update(ctx, namespace))
	return namespace.Name
}

func readyDebugServingStatus(generation int64) apiv2.ProjectCommonStatus {
	return apiv2.ProjectCommonStatus{Phase: apiv2.ProjectPhaseReady, Conditions: []metav1.Condition{{Type: string(apiv2.ConditionReady),
		Status: metav1.ConditionTrue, Reason: string(apiv2.ProjectReasonPrepared), ObservedGeneration: generation, LastTransitionTime: metav1.Now()}}}
}

// connectDebugServing opens a debug stream, naming the optional client session group.
func connectDebugServing(ctx context.Context, config *clientrest.Config, project apiv2.ProjectObject, clientSessionID ...string) (*websocket.Conn, error) {
	transport, holder, transportErr := clientwebsocket.RoundTripperFor(config)
	if transportErr != nil {
		return nil, transportErr
	}
	location := config.Host + "/apis/" + apiv2.GroupVersion.String() + "/namespaces/" + project.GetNamespace() + "/" + project.GetGroupVersionResource().Resource + "/" + project.GetName() + "/debug"
	if len(clientSessionID) != 0 {
		location += "?" + url.Values{"clientSessionID": clientSessionID}.Encode()
	}
	request, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if requestErr != nil {
		return nil, requestErr
	}
	return clientwebsocket.Negotiate(transport, holder, request, "dap")
}

func exchangeDebugBytes(t *testing.T, ctx context.Context, connection *websocket.Conn) {
	t.Helper()
	deadline, hasDeadline := ctx.Deadline()
	require.True(t, hasDeadline)
	require.NoError(t, connection.SetReadDeadline(deadline))
	body := `{"seq":1,"type":"request","command":"initialize","arguments":{}}`
	payload := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
	// DAP framing is independent of WebSocket message boundaries.
	require.NoError(t, connection.WriteMessage(websocket.BinaryMessage, []byte(payload[:10])))
	require.NoError(t, connection.WriteMessage(websocket.BinaryMessage, []byte(payload[10:])))
	var received []byte
	for len(received) < len(payload) {
		_, chunk, readErr := connection.ReadMessage()
		require.NoError(t, readErr)
		received = append(received, chunk...)
	}
	actual, decodeErr := dap.ReadMessage(bufio.NewReader(strings.NewReader(string(received))))
	require.NoError(t, decodeErr)
	require.JSONEq(t, `"request"`, string(actual["type"]))
	require.JSONEq(t, `"initialize"`, string(actual["command"]))
	require.JSONEq(t, `{}`, string(actual["arguments"]))
}

func closeDebugServing(t *testing.T, connection *websocket.Conn) {
	t.Helper()
	require.NoError(t, connection.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")))
	require.NoError(t, connection.Close())
}

// Verifies that adapter completion drains its final DAP bytes before ending the stream with a normal close frame, records
// the ended main session in its client session record while pruning its session entry, keeps the execution that reports
// the adapter's own nonzero exit code, and leaves independently observed application status unchanged.
func TestProjectDebugServingAdapterCompletion(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, config, executor := startDebugServingTest(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
	connection, connectErr := connectDebugServing(ctx, config, project)
	require.NoError(t, connectErr)
	defer connection.Close()
	deadline, hasDeadline := ctx.Deadline()
	require.True(t, hasDeadline)
	require.NoError(t, connection.SetReadDeadline(deadline))
	executions := executor.FindAll([]string{"test-adapter"}, "", nil)
	require.Len(t, executions, 1)
	require.Equal(t, project.Spec.DebugAdapter.Directory, executions[0].Cmd.Dir)
	body := `{"seq":2,"type":"event","event":"terminated"}`
	payload := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
	_, writeErr := io.WriteString(executions[0].Cmd.Stdout, payload)
	require.NoError(t, writeErr)
	executor.SimulateProcessExit(t, executions[0].PID, 7)
	_, received, readErr := connection.ReadMessage()
	require.NoError(t, readErr)
	actual, decodeErr := dap.ReadMessage(bufio.NewReader(strings.NewReader(string(received))))
	require.NoError(t, decodeErr)
	require.JSONEq(t, `"terminated"`, string(actual["event"]))
	_, _, closeErr := connection.ReadMessage()
	require.True(t, websocket.IsCloseError(closeErr, websocket.CloseNormalClosure), "expected a normal close frame, got %v", closeErr)
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		current := &apiv2.ProjectProcess{}
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
			return false, getErr
		}
		debug := current.GetProjectStatus().Debug
		if record := debug.ClientSession(""); record == nil || record.Phase != apiv2.ProjectDebugPhaseExited ||
			len(debug.Sessions) != 0 || len(debug.Executions) != 1 {
			return false, nil
		}
		require.Equal(t, apiv2.ProjectPhaseReady, current.GetProjectStatus().Phase)
		require.NotNil(t, debug.Executions[0].ExitCode)
		require.Equal(t, int32(7), *debug.Executions[0].ExitCode)
		return true, nil
	}))
}

// Verifies that an adapter that exits on its own records its own outcome, rather than DCP-initiated termination, so
// pruning keeps its nonzero exit code: a per-stream adapter whose exit callback runs only after the release of its stream
// requested its termination and reports that cancellation with its exit code, and a retained tcp-connect-shared adapter,
// which the release of its last stream does not stop.
func TestProjectDebugServingAdapterOwnExitKeepsOutcome(t *testing.T) {
	for _, testCase := range []struct {
		mode    apiv2.DebugAdapterMode
		command string
	}{
		{apiv2.DebugAdapterModeStdio, "stdio"},
		{apiv2.DebugAdapterModeTCPConnectShared, "listen"},
	} {
		t.Run(string(testCase.mode), func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, time.Minute)
			defer cancel()
			apiClient, config, executor := startDebugServingTest(t, ctx)
			// Only a per-stream adapter is stopped by its stream's release, which opens the gate.
			executor.gateExitCallbacks.Store(testCase.mode == apiv2.DebugAdapterModeStdio)
			project := createDebugServingProject(t, ctx, apiClient, testCase.mode, testCase.command)
			connection, connectErr := connectDebugServing(ctx, config, project)
			require.NoError(t, connectErr)
			defer connection.Close()
			exchangeDebugBytes(t, ctx, connection)
			executions := executor.FindAll([]string{"test-adapter"}, "", nil)
			require.Len(t, executions, 1)
			executor.exitAdapter(t, executions[0].PID, 7)
			var debug *apiv2.ProjectDebugStatus
			require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
				current := &apiv2.ProjectProcess{}
				if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
					return false, getErr
				}
				debug = current.GetProjectStatus().Debug
				record := debug.ClientSession("")
				return record != nil && record.Phase != apiv2.ProjectDebugPhaseRunning &&
					!slices.ContainsFunc(debug.Executions, func(execution apiv2.ProjectDebugExecutionStatus) bool {
						return execution.FinishedAt.IsZero()
					}), nil
			}))
			require.Len(t, debug.Executions, 1, "an adapter's own nonzero exit must not be pruned")
			exited := debug.Executions[0]
			require.NotNil(t, exited.ExitCode)
			require.Equal(t, int32(7), *exited.ExitCode)
			ready := apimeta.FindStatusCondition(exited.Conditions, string(apiv2.ConditionReady))
			require.NotNil(t, ready)
			require.NotEqual(t, adapterStoppedReason, ready.Reason, "an adapter that already exited was not terminated by DCP")
		})
	}
}

// Verifies that unconfirmed adapter cleanup fails the session without a false execution finish time.
func TestProjectDebugServingReportsUnconfirmedCleanup(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, config, executor := startDebugServingTest(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
	connection, connectErr := connectDebugServing(ctx, config, project)
	require.NoError(t, connectErr)
	exchangeDebugBytes(t, ctx, connection)
	executor.unconfirmed.Store(true)
	defer executor.unconfirmed.Store(false)
	closeDebugServing(t, connection)
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		current := &apiv2.ProjectProcess{}
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
			return false, getErr
		}
		execution := current.GetProjectStatus().Debug.Executions[0]
		return execution.Phase == apiv2.ProjectDebugPhaseFailed && execution.FinishedAt.IsZero() &&
			current.GetProjectStatus().Debug.Sessions[0].Phase == apiv2.ProjectDebugPhaseFailed, nil
	}))
	require.Len(t, executor.FindAll([]string{"test-adapter"}, "", nil), 1)
}

// Verifies that closing one shared-provider TCP connection bounds final output to a slow client without stopping the
// provider or disrupting a sibling session, and that the provider stays running after its last session ends.
func TestProjectDebugServingSharedConnectionEOFBoundsDrain(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	apiClient, config, executor := startDebugServingTest(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeTCPConnectShared, "listen")
	first, firstErr := connectDebugServing(ctx, config, project)
	require.NoError(t, firstErr)
	defer first.Close()
	second, secondErr := connectDebugServing(ctx, config, project)
	require.NoError(t, secondErr)
	defer second.Close()
	exchangeDebugBytes(t, ctx, first)
	exchangeDebugBytes(t, ctx, second)
	secured, securedOK := first.UnderlyingConn().(*tls.Conn)
	require.True(t, securedOK)
	socket, socketOK := secured.NetConn().(*net.TCPConn)
	require.True(t, socketOK)
	require.NoError(t, socket.SetReadBuffer(1024))
	deadline, hasDeadline := ctx.Deadline()
	require.True(t, hasDeadline)
	require.NoError(t, first.SetWriteDeadline(deadline))
	var frame bytes.Buffer
	payload, encodeErr := json.Marshal(strings.Repeat("x", 7*1024*1024))
	require.NoError(t, encodeErr)
	require.NoError(t, dap.WriteMessage(&frame, dap.Message{
		"seq": json.RawMessage("71"), "type": json.RawMessage(`"request"`),
		"command": json.RawMessage(`"customExtension"`), "arguments": payload,
	}))
	require.NoError(t, first.WriteMessage(websocket.BinaryMessage, frame.Bytes()))
	frame.Reset()
	require.NoError(t, dap.WriteMessage(&frame, dap.Message{
		"seq": json.RawMessage("72"), "type": json.RawMessage(`"request"`),
		"command": json.RawMessage(`"disconnect"`), "arguments": json.RawMessage(`{}`),
	}))
	require.NoError(t, first.WriteMessage(websocket.BinaryMessage, frame.Bytes()))
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		current := &apiv2.ProjectProcess{}
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
			return false, getErr
		}
		if current.GetProjectStatus().Debug == nil || len(current.GetProjectStatus().Debug.Sessions) != 2 || len(current.GetProjectStatus().Debug.Executions) != 1 {
			return false, nil
		}
		var failed, running int
		for _, session := range current.GetProjectStatus().Debug.Sessions {
			if session.Phase == apiv2.ProjectDebugPhaseFailed {
				require.NotEmpty(t, session.Conditions)
				require.Contains(t, session.Conditions[0].Message, "output drain timed out")
				failed++
			} else if session.Phase == apiv2.ProjectDebugPhaseRunning {
				running++
			}
		}
		return failed == 1 && running == 1 && current.GetProjectStatus().Debug.Executions[0].Phase == apiv2.ProjectDebugPhaseRunning, nil
	}))
	exchangeDebugBytes(t, ctx, second)
	executions := executor.FindAll([]string{"test-adapter"}, "", nil)
	require.Len(t, executions, 1)
	handle := process.NewHandle(executions[0].PID, executions[0].StartedAt)
	require.NoError(t, executor.CheckProcessRunning(handle))
	closeDebugServing(t, second)
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		current := &apiv2.ProjectProcess{}
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
			return false, getErr
		}
		return !projectDebugSessionRunning(current.GetProjectStatus().Debug), nil
	}))
	require.NoError(t, executor.CheckProcessRunning(handle))
}

// projectDebugSessionRunning reports whether any recorded session is still pending or running.
func projectDebugSessionRunning(debug *apiv2.ProjectDebugStatus) bool {
	return debug != nil && slices.ContainsFunc(debug.Sessions, func(session apiv2.ProjectDebugSessionStatus) bool {
		return !debugSessionFinished(&session)
	})
}

// Verifies that the actual debug subresource launches per-stream stdio/tcp-connect/callback adapters, stopped with their
// streams, or one tcp-connect-shared provider that stays running after its last stream ends, and relays unmodified DAP
// bytes.
func TestProjectDebugServingTransportsAndSharing(t *testing.T) {
	for _, testCase := range []struct {
		mode       apiv2.DebugAdapterMode
		command    string
		executions int
	}{
		{apiv2.DebugAdapterModeStdio, "stdio", 2},
		{apiv2.DebugAdapterModeTCPConnect, "listen", 2},
		{apiv2.DebugAdapterModeTCPCallback, "callback", 2},
		{apiv2.DebugAdapterModeTCPConnectShared, "listen", 1},
	} {
		t.Run(string(testCase.mode), func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, time.Minute)
			defer cancel()
			apiClient, config, executor := startDebugServingTest(t, ctx)
			project := createDebugServingProject(t, ctx, apiClient, testCase.mode, testCase.command)
			require.Empty(t, executor.FindAll([]string{"test-adapter"}, "", nil))
			first, firstErr := connectDebugServing(ctx, config, project)
			require.NoError(t, firstErr)
			defer first.Close()
			second, secondErr := connectDebugServing(ctx, config, project)
			require.NoError(t, secondErr)
			defer second.Close()
			require.Len(t, executor.FindAll([]string{"test-adapter"}, "", nil), testCase.executions)
			exchangeDebugBytes(t, ctx, first)
			exchangeDebugBytes(t, ctx, second)
			closeDebugServing(t, first)
			exchangeDebugBytes(t, ctx, second)
			closeDebugServing(t, second)
			require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
				current := &apiv2.ProjectProcess{}
				if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
					return false, getErr
				}
				if current.GetProjectStatus().Debug == nil || len(current.GetProjectStatus().Debug.Sessions) != 2 || len(current.GetProjectStatus().Debug.Executions) != testCase.executions {
					return false, nil
				}
				for _, session := range current.GetProjectStatus().Debug.Sessions {
					if session.Phase != apiv2.ProjectDebugPhaseFailed {
						return false, nil
					}
				}
				expected := apiv2.ProjectDebugPhaseExited
				if testCase.mode == apiv2.DebugAdapterModeTCPConnectShared {
					expected = apiv2.ProjectDebugPhaseRunning
				}
				for _, execution := range current.GetProjectStatus().Debug.Executions {
					if execution.Phase != expected {
						return false, nil
					}
				}
				require.Equal(t, apiv2.ProjectPhaseReady, current.GetProjectStatus().Phase)
				require.Equal(t, string(apiv2.ProjectReasonPrepared), current.GetProjectStatus().Conditions[0].Reason)
				return true, nil
			}))
		})
	}
}

// Verifies that a launch failure returns an API error before upgrade and records one failed
// execution/session without fabricating a process identity or changing the application's phase.
func TestProjectDebugServingLaunchFailure(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, config, _ := startDebugServingTest(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "fail")
	connection, connectErr := connectDebugServing(ctx, config, project)
	require.Error(t, connectErr)
	require.Nil(t, connection)
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		current := &apiv2.ProjectProcess{}
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
			return false, getErr
		}

		if current.GetProjectStatus().Debug == nil || len(current.GetProjectStatus().Debug.Sessions) != 1 || len(current.GetProjectStatus().Debug.Executions) != 1 {
			return false, nil
		}
		if current.GetProjectStatus().Debug.Sessions[0].Phase != apiv2.ProjectDebugPhaseFailed {
			return false, nil
		}
		require.Equal(t, apiv2.ProjectDebugPhaseFailed, current.GetProjectStatus().Debug.Executions[0].Phase)
		require.Nil(t, current.GetProjectStatus().Debug.Executions[0].PID)
		require.Equal(t, apiv2.ProjectPhaseReady, current.GetProjectStatus().Phase)
		return true, nil
	}))
}

// Verifies that ProjectDebugStorage refuses a TCP container adapter when the container is already running without a
// claimed primary adapter, because only the attached primary start can bring up the shared TCP provider.
func TestProjectDebugServingRejectsUnclaimedRunningTCPContainer(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, listenErr)
	defer listener.Close()
	containerExec := &containerAdapterExecutor{tcpListener: listener, tcpComplete: make(chan int32, 1)}
	apiClient, config, _ := startDebugServingTest(t, ctx,
		func(string) (containerAdapterRuntime, error) { return containerExec, nil })
	project := createDebugServingContainerProject(t, ctx, apiClient, apiv2.DebugAdapterModeTCPConnect, "listen")
	connection, connectErr := connectDebugServing(ctx, config, project)
	if connection != nil {
		_ = connection.Close()
	}
	require.ErrorContains(t, connectErr, `container status is "running"`)
	require.Empty(t, containerExec.attachedStarts())
	containerExec.mu.Lock()
	defer containerExec.mu.Unlock()
	require.Empty(t, containerExec.options, "a TCP adapter must not be exec'd into a running container")
}

// Verifies that ProjectDebugStorage starts a created container attached to its first stdio adapter session as the
// primary process, and runs later concurrent stdio sessions as additional adapters exec'd into the running container.
func TestProjectDebugServingContainerStdioPrimary(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	containerExec := &containerAdapterExecutor{created: true}
	apiClient, config, _ := startDebugServingTest(t, ctx,
		func(string) (containerAdapterRuntime, error) { return containerExec, nil })
	project := createDebugServingContainerProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
	primary, primaryErr := connectDebugServing(ctx, config, project)
	require.NoError(t, primaryErr)
	defer primary.Close()
	exchangeDebugBytes(t, ctx, primary)
	starts := containerExec.attachedStarts()
	require.Len(t, starts, 1)
	require.Equal(t, "container-id", starts[0].Container)
	require.NotNil(t, starts[0].StdInStream)
	secondary, secondaryErr := connectDebugServing(ctx, config, project)
	require.NoError(t, secondaryErr)
	defer secondary.Close()
	exchangeDebugBytes(t, ctx, secondary)
	require.Len(t, containerExec.attachedStarts(), 1, "a running container is never started again")
	containerExec.mu.Lock()
	invocations := slices.Clone(containerExec.options)
	containerExec.mu.Unlock()
	require.Len(t, invocations, 1)
	require.Equal(t, "container-id", invocations[0].Container)
	require.Equal(t, "test-adapter", invocations[0].Command)
	require.NotNil(t, invocations[0].StdInStream)
	closeDebugServing(t, secondary)
	closeDebugServing(t, primary)
}

// Verifies that ProjectDebugStorage answers a direct-mode Project's launch request with a DAP error without forwarding it,
// keeps the session open for a following attach, and records the rejection without tracking the launch as requested.
func TestProjectDebugServingDirectModeRejectsLaunch(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, config, _ := startDebugServingTest(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
	require.NoError(t, apiClient.Delete(ctx, project))
	project.ResourceVersion, project.UID = "", ""
	project.Spec.LaunchMode = apiv2.ProjectLaunchModeDirect
	project.Status = apiv2.ProjectProcessStatus{}
	require.NoError(t, apiClient.Create(ctx, project))
	project.Status.Phase = apiv2.ProjectPhaseActive
	project.Status.Conditions = []metav1.Condition{{Type: string(apiv2.ConditionReady), Status: metav1.ConditionTrue,
		Reason: string(apiv2.ProjectReasonApplicationRunning), ObservedGeneration: project.Generation, LastTransitionTime: metav1.Now()}}
	require.NoError(t, apiClient.Status().Update(ctx, project))

	connection, connectErr := connectDebugServing(ctx, config, project)
	require.NoError(t, connectErr)
	defer connection.Close()
	deadline, hasDeadline := ctx.Deadline()
	require.True(t, hasDeadline)
	require.NoError(t, connection.SetReadDeadline(deadline))
	stream := &debugWebSocketStream{connection: connection}
	reader := bufio.NewReader(stream)
	request := func(sequence int, command string) dap.Message {
		return dap.Message{"seq": json.RawMessage(strconv.Itoa(sequence)), "type": json.RawMessage(`"request"`),
			"command": json.RawMessage(`"` + command + `"`), "arguments": json.RawMessage(`{}`)}
	}
	require.NoError(t, dap.WriteMessage(stream, request(7, "launch")))
	rejected, rejectedErr := dap.ReadMessage(reader)
	require.NoError(t, rejectedErr)
	require.JSONEq(t, `"response"`, string(rejected["type"]))
	require.JSONEq(t, `"launch"`, string(rejected["command"]))
	require.JSONEq(t, `7`, string(rejected["request_seq"]))
	require.JSONEq(t, `false`, string(rejected["success"]))
	require.Contains(t, string(rejected["message"]), "use attach instead of launch")

	// The test adapter echoes requests, so receiving the attach request proves the rejected launch was never forwarded.
	require.NoError(t, dap.WriteMessage(stream, request(8, "attach")))
	echoed, echoedErr := dap.ReadMessage(reader)
	require.NoError(t, echoedErr)
	require.JSONEq(t, `"request"`, string(echoed["type"]))
	require.JSONEq(t, `"attach"`, string(echoed["command"]))

	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		current := &apiv2.ProjectProcess{}
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), current); getErr != nil {
			return false, getErr
		}
		debug := current.GetProjectStatus().Debug
		if debug == nil || len(debug.Sessions) != 1 || debug.Sessions[0].Progress == nil {
			return false, nil
		}
		progress := debug.Sessions[0].Progress
		return progress.AttachRequested && !progress.LaunchRequested && !progress.LaunchSucceeded, nil
	}))
	closeDebugServing(t, connection)
}

// Verifies that ProjectDebugStorage refuses a debug request for an adapter-mode ProjectContainer whose primary adapter
// has exited the container, instead of waiting for readiness that cannot return, and starts no adapter.
func TestProjectDebugServingRefusesExitedAdapterContainer(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	containerExec := &containerAdapterExecutor{created: true}
	apiClient, config, _ := startDebugServingTest(t, ctx,
		func(string) (containerAdapterRuntime, error) { return containerExec, nil })
	project := createDebugServingContainerProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
	project.Status.Phase = apiv2.ProjectPhaseExited
	project.Status.Conditions = []metav1.Condition{{Type: string(apiv2.ConditionReady), Status: metav1.ConditionFalse,
		Reason: string(apiv2.ProjectReasonCompleted), ObservedGeneration: project.Generation, LastTransitionTime: metav1.Now()}}
	require.NoError(t, apiClient.Status().Update(ctx, project))

	connection, connectErr := connectDebugServing(ctx, config, project)
	if connection != nil {
		_ = connection.Close()
	}
	require.ErrorContains(t, connectErr, "project run has exited")
	require.Empty(t, containerExec.attachedStarts())
	containerExec.mu.Lock()
	defer containerExec.mu.Unlock()
	require.Empty(t, containerExec.options)
}

// Verifies that ProjectDebugStorage execs direct-mode container adapters beside the running application, substituting
// the in-container TCP port and connecting through its published mapping, without ever starting the container itself.
func TestProjectDebugServingDirectContainerAdaptersExec(t *testing.T) {
	for _, mode := range []apiv2.DebugAdapterMode{apiv2.DebugAdapterModeStdio, apiv2.DebugAdapterModeTCPConnect, apiv2.DebugAdapterModeTCPConnectShared} {
		t.Run(string(mode), func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, time.Minute)
			defer cancel()
			containerExec := &containerAdapterExecutor{}
			if mode.IsTCPConnect() {
				listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, listenErr)
				defer listener.Close()
				containerExec.tcpListener, containerExec.tcpComplete = listener, make(chan int32, 1)
			}
			apiClient, config, _ := startDebugServingTest(t, ctx,
				func(string) (containerAdapterRuntime, error) { return containerExec, nil })
			project := createDebugServingContainerProject(t, ctx, apiClient, mode, "listen")
			require.NoError(t, apiClient.Delete(ctx, project))
			project.ResourceVersion, project.UID = "", ""
			project.Spec.LaunchMode = apiv2.ProjectLaunchModeDirect
			project.Status = apiv2.ProjectContainerStatus{}
			require.NoError(t, apiClient.Create(ctx, project))
			project.Status.Phase = apiv2.ProjectPhaseActive
			project.Status.Conditions = []metav1.Condition{{Type: string(apiv2.ConditionReady), Status: metav1.ConditionTrue,
				Reason: string(apiv2.ProjectReasonApplicationRunning), ObservedGeneration: project.Generation, LastTransitionTime: metav1.Now()}}
			project.Status.ContainerID, project.Status.ContainerRuntime = "container-id", "test-runtime"
			require.NoError(t, apiClient.Status().Update(ctx, project))

			connection, connectErr := connectDebugServing(ctx, config, project)
			require.NoError(t, connectErr)
			defer connection.Close()
			exchangeDebugBytes(t, ctx, connection)
			require.Empty(t, containerExec.attachedStarts(), "a direct-mode container already runs its application")
			containerExec.mu.Lock()
			invocations := slices.Clone(containerExec.options)
			containerExec.mu.Unlock()
			require.Len(t, invocations, 1)
			require.Equal(t, "container-id", invocations[0].Container)
			require.Equal(t, "test-adapter", invocations[0].Command)
			require.Equal(t, apiv2.DefaultContainerDebugAdapterDirectory, invocations[0].WorkingDirectory)
			if mode.IsTCPConnect() {
				require.Equal(t, []string{"listen", strconv.Itoa(int(apiv2.DefaultContainerDebugAdapterPort))}, invocations[0].Args)
				require.Nil(t, invocations[0].StdInStream)
			} else {
				require.NotNil(t, invocations[0].StdInStream)
			}
			closeDebugServing(t, connection)
		})
	}
}

type containerAdapterExecutor struct {
	mu       sync.Mutex
	options  []containers.ExecContainerOptions
	attached []containers.StartAttachedContainerOptions
	// created reports each container as created, so the first session starts it attached to its primary adapter.
	created      bool
	statuses     map[string]containers.ContainerStatus
	fail         bool
	noCompletion bool
	tcpListener  net.Listener
	tcpComplete  <-chan int32
	run          func(context.Context, containers.ExecContainerOptions) (<-chan int32, error)
	// inspected runs before each inspection with the caller's context, so tests can hold or fail session setup.
	inspected func(context.Context) error
	// exitDelay models the runtime CLI's exit latency after its stdio adapter's input closes.
	exitDelay time.Duration
	// attachedStartFailure, when nonzero, is the CLI exit code an attached start reports without starting the container.
	attachedStartFailure int32
}

// Verifies that container tcp-connect-shared streams share one provider started as the container's attached primary adapter, keep sibling
// connections independent, connect through the published port mapping, retain an idle adapter for reuse, abandon it for a
// replaced container, report setup failures of the primary adapter, refuse sessions immediately while a failed provider
// is fenced, and refuse a relaunch after the one-shot primary has exited.
func TestProjectDebugServingContainerTCPProvider(t *testing.T) {
	for _, scenario := range []string{"shared", "confirmed-exit", "failed-connect", "replaced-container"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, time.Minute)
			defer cancel()
			listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, listenErr)
			defer listener.Close()
			completion := make(chan int32, 1)
			containerExec := &containerAdapterExecutor{tcpListener: listener, tcpComplete: completion, created: true}
			apiClient, config, hostExecutor := startDebugServingTest(t, ctx,
				func(string) (containerAdapterRuntime, error) { return containerExec, nil })
			project := createDebugServingContainerProject(t, ctx, apiClient, apiv2.DebugAdapterModeTCPConnectShared, "listen")
			if scenario == "failed-connect" {
				completion <- process.UnknownExitCode
				require.NoError(t, listener.Close())
				connection, connectErr := connectDebugServing(ctx, config, project)
				if connection != nil {
					_ = connection.Close()
				}
				require.Error(t, connectErr)
			} else {
				var connections []*websocket.Conn
				results := make(chan *websocket.Conn, 2)
				errorsCh := make(chan error, 2)
				for range 2 {
					go func() {
						connection, connectErr := connectDebugServing(ctx, config, project)
						results <- connection
						errorsCh <- connectErr
					}()
				}
				for range 2 {
					connection := <-results
					require.NoError(t, <-errorsCh)
					require.NotNil(t, connection)
					defer connection.Close()
					connections = append(connections, connection)
					exchangeDebugBytes(t, ctx, connection)
				}
				closeDebugServing(t, connections[0])
				exchangeDebugBytes(t, ctx, connections[1])
				if scenario == "confirmed-exit" {
					completion <- 0
					require.NoError(t, wait.PollUntilContextCancel(ctx, time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
						if getErr := apiClient.Get(pollCtx, project.NamespacedName(), project); getErr != nil {
							return false, getErr
						}
						return project.GetProjectStatus().Debug.Executions[0].Phase == apiv2.ProjectDebugPhaseExited, nil
					}))
				}
				_ = connections[1].Close()
			}
			require.NoError(t, wait.PollUntilContextCancel(ctx, time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
				if getErr := apiClient.Get(pollCtx, project.NamespacedName(), project); getErr != nil {
					return false, getErr
				}
				if len(project.GetProjectStatus().Debug.Sessions) == 0 {
					return false, nil
				}
				for _, session := range project.GetProjectStatus().Debug.Sessions {
					if session.Phase == apiv2.ProjectDebugPhasePending || session.Phase == apiv2.ProjectDebugPhaseRunning {
						return false, nil
					}
				}
				return true, nil
			}))
			starts := containerExec.attachedStarts()
			require.Len(t, starts, 1)
			require.Equal(t, "container-id", starts[0].Container)
			require.Nil(t, starts[0].StdInStream)
			containerExec.mu.Lock()
			require.Empty(t, containerExec.options, "the TCP provider is the container's primary process, not an exec")
			containerExec.mu.Unlock()
			require.Empty(t, hostExecutor.FindAll([]string{"test-adapter"}, "", nil))
			require.Len(t, project.GetProjectStatus().Debug.Executions, 1)
			if scenario == "confirmed-exit" {
				restarted, reconnectErr := connectDebugServing(ctx, config, project)
				if restarted != nil {
					_ = restarted.Close()
				}
				require.ErrorContains(t, reconnectErr, `container status is "exited"`)
				require.Len(t, containerExec.attachedStarts(), 1, "an exited one-shot primary container is not restarted")
			} else if scenario == "failed-connect" {
				failed := project.GetProjectStatus().Debug.Executions[0]
				require.Equal(t, apiv2.ProjectDebugPhaseFailed, failed.Phase)
				require.True(t, failed.Primary, "the controller ends the run when the attached primary adapter fails")
				refused, refusedErr := connectDebugServing(ctx, config, project)
				if refused != nil {
					_ = refused.Close()
				}
				require.ErrorContains(t, refusedErr, "termination could not be confirmed",
					"a fenced provider refuses new sessions instead of waiting for their setup timeout")
				require.Len(t, containerExec.attachedStarts(), 1)
			} else {
				require.Equal(t, apiv2.ProjectDebugPhaseRunning, project.GetProjectStatus().Debug.Executions[0].Phase,
					"final release must not cancel an attached container adapter execution")
				require.True(t, project.GetProjectStatus().Debug.Executions[0].Primary)
				retainedID := project.GetProjectStatus().Debug.Executions[0].ID
				nextCompletion := make(chan int32, 1)
				expectedStarts := 1
				if scenario == "replaced-container" {
					movedListener, moveErr := net.Listen("tcp", "127.0.0.1:0")
					require.NoError(t, moveErr)
					defer movedListener.Close()
					containerExec.mu.Lock()
					containerExec.tcpListener, containerExec.tcpComplete = movedListener, nextCompletion
					containerExec.mu.Unlock()
					require.NoError(t, apiClient.Status().Patch(ctx, project, ctrlclient.RawPatch(types.MergePatchType,
						[]byte(`{"status":{"containerID":"replacement"}}`))))
					expectedStarts = 2
				}
				reused, reuseErr := connectDebugServing(ctx, config, project)
				require.NoError(t, reuseErr)
				defer reused.Close()
				exchangeDebugBytes(t, ctx, reused)
				starts = containerExec.attachedStarts()
				require.Len(t, starts, expectedStarts)
				if scenario == "replaced-container" {
					require.Equal(t, "replacement", starts[1].Container)
				}
				require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
				if scenario == "shared" {
					require.Len(t, project.GetProjectStatus().Debug.Executions, 1, "an idle container adapter is reused by a later session")
					for _, session := range project.GetProjectStatus().Debug.Sessions {
						require.Equal(t, retainedID, session.ExecutionID)
					}
					completion <- 0
				} else {
					require.NoError(t, wait.PollUntilContextCancel(ctx, time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
						if getErr := apiClient.Get(pollCtx, project.NamespacedName(), project); getErr != nil {
							return false, getErr
						}
						for _, execution := range project.GetProjectStatus().Debug.Executions {
							if execution.ID == retainedID {
								return execution.Phase == apiv2.ProjectDebugPhaseFailed, nil
							}
						}
						return false, nil
					}))
					require.Len(t, project.GetProjectStatus().Debug.Executions, 2, "a replaced container launches a new adapter")
					nextCompletion <- 0
				}
			}
		})
	}
}

// Verifies that a direct-mode container with non-shared tcp-connect allows one adapter instance at a time, rejecting a
// concurrent stream and any stream while an earlier exec'd adapter is still running after its session ended, then
// launching a fresh exec'd adapter once the earlier adapter has exited or the container ID is replaced.
func TestProjectDebugServingContainerNonSharedTCPConnect(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, listenErr)
	defer listener.Close()
	firstComplete := make(chan int32, 1)
	containerExec := &containerAdapterExecutor{tcpListener: listener, tcpComplete: firstComplete}
	apiClient, config, _ := startDebugServingTest(t, ctx,
		func(string) (containerAdapterRuntime, error) { return containerExec, nil })
	project := createDebugServingContainerProject(t, ctx, apiClient, apiv2.DebugAdapterModeTCPConnect, "listen")
	require.NoError(t, apiClient.Delete(ctx, project))
	project.ResourceVersion, project.UID = "", ""
	project.Spec.LaunchMode = apiv2.ProjectLaunchModeDirect
	project.Status = apiv2.ProjectContainerStatus{}
	require.NoError(t, apiClient.Create(ctx, project))
	project.Status.Phase = apiv2.ProjectPhaseActive
	project.Status.Conditions = []metav1.Condition{{Type: string(apiv2.ConditionReady), Status: metav1.ConditionTrue,
		Reason: string(apiv2.ProjectReasonApplicationRunning), ObservedGeneration: project.Generation, LastTransitionTime: metav1.Now()}}
	project.Status.ContainerID, project.Status.ContainerRuntime = "container-id", "test-runtime"
	require.NoError(t, apiClient.Status().Update(ctx, project))

	first, firstErr := connectDebugServing(ctx, config, project)
	require.NoError(t, firstErr)
	defer first.Close()
	exchangeDebugBytes(t, ctx, first)

	concurrent, concurrentErr := connectDebugServing(ctx, config, project)
	if concurrent != nil {
		_ = concurrent.Close()
	}
	require.ErrorContains(t, concurrentErr, "only one active debug session")
	containerExec.mu.Lock()
	require.Len(t, containerExec.options, 1)
	containerExec.mu.Unlock()
	exchangeDebugBytes(t, ctx, first)

	closeDebugServing(t, first)
	require.NoError(t, wait.PollUntilContextCancel(ctx, time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), project); getErr != nil {
			return false, getErr
		}
		return !slices.ContainsFunc(project.Status.Debug.Sessions, debugSessionActive), nil
	}))
	// The first exec'd adapter has not exited yet, so port 4711 inside the container is still occupied.
	leftover, leftoverErr := connectDebugServing(ctx, config, project)
	if leftover != nil {
		_ = leftover.Close()
	}
	require.ErrorContains(t, leftoverErr, "still running")
	containerExec.mu.Lock()
	require.Len(t, containerExec.options, 1)
	containerExec.mu.Unlock()

	secondListener, secondListenErr := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, secondListenErr)
	defer secondListener.Close()
	secondComplete := make(chan int32, 1)
	containerExec.mu.Lock()
	containerExec.tcpListener, containerExec.tcpComplete = secondListener, secondComplete
	containerExec.mu.Unlock()
	firstComplete <- 0
	require.NoError(t, wait.PollUntilContextCancel(ctx, time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		if getErr := apiClient.Get(pollCtx, project.NamespacedName(), project); getErr != nil {
			return false, getErr
		}
		return len(project.Status.Debug.Executions) == 1 &&
			project.Status.Debug.Executions[0].Phase == apiv2.ProjectDebugPhaseExited, nil
	}))

	sequential, sequentialErr := connectDebugServing(ctx, config, project)
	require.NoError(t, sequentialErr)
	defer sequential.Close()
	exchangeDebugBytes(t, ctx, sequential)
	containerExec.mu.Lock()
	require.Len(t, containerExec.options, 2)
	containerExec.mu.Unlock()
	closeDebugServing(t, sequential)

	// Replacing the container abandons a still-running leftover adapter on the old container.
	thirdListener, thirdListenErr := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, thirdListenErr)
	defer thirdListener.Close()
	thirdComplete := make(chan int32, 1)
	containerExec.mu.Lock()
	containerExec.tcpListener, containerExec.tcpComplete = thirdListener, thirdComplete
	containerExec.mu.Unlock()
	require.NoError(t, apiClient.Status().Patch(ctx, project, ctrlclient.RawPatch(types.MergePatchType,
		[]byte(`{"status":{"containerID":"replacement"}}`))))
	replaced, replacedErr := connectDebugServing(ctx, config, project)
	require.NoError(t, replacedErr)
	defer replaced.Close()
	exchangeDebugBytes(t, ctx, replaced)
	containerExec.mu.Lock()
	require.Len(t, containerExec.options, 3)
	require.Equal(t, "replacement", containerExec.options[2].Container)
	containerExec.mu.Unlock()
	thirdComplete <- 0
	closeDebugServing(t, replaced)
}

func (executor *containerAdapterExecutor) InspectContainers(ctx context.Context, options containers.InspectContainersOptions) ([]containers.InspectedContainer, error) {
	if executor.inspected != nil {
		if inspectErr := executor.inspected(ctx); inspectErr != nil {
			return nil, inspectErr
		}
	}
	executor.mu.Lock()
	defer executor.mu.Unlock()
	inspected := make([]containers.InspectedContainer, 0, len(options.Containers))
	for _, id := range options.Containers {
		status, found := executor.statuses[id]
		if !found {
			status = containers.ContainerStatusRunning
			if executor.created {
				status = containers.ContainerStatusCreated
			}
		}
		container := containers.InspectedContainer{Id: id, Status: status}
		if executor.tcpListener != nil && status == containers.ContainerStatusRunning {
			host, port, splitErr := net.SplitHostPort(executor.tcpListener.Addr().String())
			if splitErr != nil {
				return nil, splitErr
			}
			container.Ports = containers.InspectedContainerPortMapping{
				fmt.Sprintf("%d/tcp", apiv2.DefaultContainerDebugAdapterPort): {{HostIp: host, HostPort: port}},
			}
		}
		inspected = append(inspected, container)
	}
	return inspected, nil
}

func (executor *containerAdapterExecutor) StartContainers(context.Context, containers.StartContainersOptions) ([]string, error) {
	return nil, errors.ErrUnsupported
}

func (executor *containerAdapterExecutor) StartAttachedContainer(ctx context.Context, options containers.StartAttachedContainerOptions) (<-chan int32, error) {
	executor.mu.Lock()
	executor.attached = append(executor.attached, options)
	if executor.attachedStartFailure != 0 {
		executor.mu.Unlock()
		failed := make(chan int32, 1)
		failed <- executor.attachedStartFailure
		close(failed)
		return failed, nil
	}
	if executor.statuses == nil {
		executor.statuses = make(map[string]containers.ContainerStatus)
	}
	executor.statuses[options.Container] = containers.ContainerStatusRunning
	executor.mu.Unlock()
	exits, startErr := executor.serve(ctx, containers.ExecContainerOptions{
		Container: options.Container, StdInStream: options.StdInStream, StreamCommandOptions: options.StreamCommandOptions,
	})
	if startErr != nil || exits == nil {
		return exits, startErr
	}
	containerExits := make(chan int32, 1)
	go func() {
		defer close(containerExits)
		code, open := <-exits
		// A known exit code models the container exiting with its primary adapter; an attachment that ends without
		// one leaves the container running.
		if open && code != process.UnknownExitCode {
			executor.mu.Lock()
			executor.statuses[options.Container] = containers.ContainerStatusExited
			executor.mu.Unlock()
		}
		if open {
			containerExits <- code
		}
	}()
	return containerExits, nil
}

func (executor *containerAdapterExecutor) attachedStarts() []containers.StartAttachedContainerOptions {
	executor.mu.Lock()
	defer executor.mu.Unlock()
	return slices.Clone(executor.attached)
}

func (executor *containerAdapterExecutor) ExecContainer(ctx context.Context, options containers.ExecContainerOptions) (<-chan int32, error) {
	executor.mu.Lock()
	executor.options = append(executor.options, options)
	executor.mu.Unlock()
	return executor.serve(ctx, options)
}

// serve runs the fake adapter behind an exec'd command or an attached container start.
func (executor *containerAdapterExecutor) serve(ctx context.Context, options containers.ExecContainerOptions) (<-chan int32, error) {
	executor.mu.Lock()
	listener, complete := executor.tcpListener, executor.tcpComplete
	executor.mu.Unlock()
	if executor.fail {
		return nil, errors.New("injected container adapter launch failure")
	}
	if executor.noCompletion {
		return nil, nil
	}
	if executor.run != nil {
		return executor.run(ctx, options)
	}
	exits := make(chan int32, 1)
	if listener != nil {
		var connectionsMu sync.Mutex
		var connections []net.Conn
		stop := func() {
			_ = listener.Close()
			connectionsMu.Lock()
			defer connectionsMu.Unlock()
			for _, connection := range connections {
				_ = connection.Close()
			}
		}
		go func() {
			for {
				connection, acceptErr := listener.Accept()
				if acceptErr != nil {
					return
				}
				connectionsMu.Lock()
				if ctx.Err() != nil {
					_ = connection.Close()
				} else {
					connections = append(connections, connection)
					go serveTestDebugAdapter(connection, connection, func() { _ = connection.Close() })
				}
				connectionsMu.Unlock()
			}
		}()
		go func() {
			defer stop()
			select {
			case code, open := <-complete:
				if open {
					exits <- code
				}
			case <-ctx.Done():
				exits <- process.UnknownExitCode
			}
			close(exits)
		}()
		return exits, nil
	}
	go func() {
		code := int32(process.UnknownExitCode)
		serveTestDebugAdapter(options.StdInStream, options.StdOutStream, func() { code = 0 })
		if executor.exitDelay > 0 {
			select {
			case <-time.After(executor.exitDelay):
			case <-ctx.Done():
			}
		}
		// A stdio adapter exits on its own when its input closes; only a cancelled attachment leaves completion unknown.
		if ctx.Err() == nil {
			code = 0
		}
		exits <- code
		close(exits)
	}()
	return exits, nil
}

// Verifies that container adapters execute through the selected runtime against a pinned container,
// keep host handles separate, derive execution from the Project template, record exec'd adapters that exit after
// their session ends as Exited, and report uncertain setup outcomes explicitly, including a primary adapter start
// without a completion channel, which is reported as the primary execution and releases its primary claim, and a
// primary adapter start whose CLI exits without starting the container, which is reported as a failed primary execution.
func TestProjectDebugServingContainerAdapters(t *testing.T) {
	for _, scenario := range []string{"stdio", "host", "disconnect", "replace-live", "replace-before-exec", "lookup-failure", "setup-timeout", "start-failure", "no-completion", "primary-no-completion", "primary-start-failure"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, time.Minute)
			defer cancel()
			containerExec := &containerAdapterExecutor{fail: scenario == "start-failure",
				noCompletion: scenario == "no-completion" || scenario == "primary-no-completion",
				created:      scenario == "primary-no-completion" || scenario == "primary-start-failure", exitDelay: 100 * time.Millisecond}
			if scenario == "primary-start-failure" {
				containerExec.attachedStartFailure = 125
			}
			var apiClient ctrlclient.WithWatch
			var project apiv2.ProjectObject
			lookup := func(name string) (containerAdapterRuntime, error) {
				if name != "test-runtime" {
					return nil, fmt.Errorf("wrong selected runtime %q", name)
				}
				if scenario == "lookup-failure" {
					return nil, errors.New("injected runtime lookup failure")
				}
				return containerExec, nil
			}
			containerExec.inspected = func(setupCtx context.Context) error {
				if scenario == "setup-timeout" {
					<-setupCtx.Done()
					return setupCtx.Err()
				}
				if scenario == "replace-before-exec" {
					if patchErr := apiClient.Status().Patch(setupCtx, project, ctrlclient.RawPatch(types.MergePatchType,
						[]byte(`{"status":{"containerID":"replacement"}}`))); patchErr != nil {
						return patchErr
					}
					<-setupCtx.Done()
					require.ErrorContains(t, context.Cause(setupCtx), "prepared container identity changed")
					return setupCtx.Err()
				}
				return nil
			}
			var config *clientrest.Config
			var hostExecutor *adapterServingExecutor
			apiClient, config, hostExecutor = startDebugServingTest(t, ctx, lookup)
			if scenario == "host" {
				project = createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
			} else {
				project = createDebugServingContainerProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
			}
			connection, connectErr := connectDebugServing(ctx, config, project)
			if scenario == "lookup-failure" || scenario == "setup-timeout" || scenario == "replace-before-exec" || scenario == "start-failure" ||
				scenario == "no-completion" || scenario == "primary-no-completion" || scenario == "primary-start-failure" {
				if connection != nil {
					_ = connection.Close()
				}
				require.Error(t, connectErr)
				require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
				require.Nil(t, project.GetProjectStatus().Debug.Executions[0].PID)
				require.Equal(t, apiv2.ProjectDebugPhaseFailed, project.GetProjectStatus().Debug.Executions[0].Phase)
				if scenario == "replace-before-exec" || scenario == "lookup-failure" {
					require.Empty(t, containerExec.options)
				}
				if scenario == "primary-start-failure" {
					// The CLI exit code did not come from the adapter; the container never started, so nothing is left running.
					failed := project.GetProjectStatus().Debug.Executions[0]
					require.True(t, failed.Primary)
					require.False(t, failed.FinishedAt.IsZero())
					require.Nil(t, failed.ExitCode)
				}
				if scenario == "primary-no-completion" {
					require.Len(t, containerExec.attachedStarts(), 1)
					require.True(t, project.GetProjectStatus().Debug.Executions[0].Primary)
					// A released primary claim lets the next session exec its adapter instead of waiting out setup.
					retry, retryErr := connectDebugServing(ctx, config, project)
					if retry != nil {
						_ = retry.Close()
					}
					require.Error(t, retryErr)
					require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
					executions := project.GetProjectStatus().Debug.Executions
					require.Len(t, executions, 2)
					require.Contains(t, executions[1].Conditions[0].Message, "no completion channel")
				}
				return
			}
			require.NoError(t, connectErr)
			defer connection.Close()
			exchangeDebugBytes(t, ctx, connection)
			require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
			execution := project.GetProjectStatus().Debug.Executions[0]
			if scenario == "host" {
				require.NotNil(t, execution.PID)
				require.Empty(t, containerExec.options)
				closeDebugServing(t, connection)
				return
			}
			require.Nil(t, execution.PID)
			require.False(t, execution.Primary, "an exec'd adapter is not the container's primary process")
			require.True(t, execution.IdentityTimestamp.IsZero())
			encodedExecution, encodeErr := json.Marshal(execution)
			require.NoError(t, encodeErr)
			require.NotContains(t, string(encodedExecution), "containerID")
			require.NotContains(t, string(encodedExecution), "containerRuntime")
			require.Equal(t, "container-id", project.(*apiv2.ProjectContainer).Status.ContainerID)
			require.Equal(t, "test-runtime", project.(*apiv2.ProjectContainer).Status.ContainerRuntime)
			require.Empty(t, hostExecutor.FindAll([]string{"test-adapter"}, "", nil))
			containerExec.mu.Lock()
			options := containerExec.options[0]
			containerExec.mu.Unlock()
			require.Equal(t, "container-id", options.Container)
			require.Equal(t, "test-adapter", options.Command)
			require.Equal(t, []string{"stdio", "{{port}}"}, options.Args)
			require.Equal(t, []containers.EnvVar{{Name: "ADAPTER_SETTING", Value: "kept"}}, options.Env,
				"container adapters receive only declared variables, without DCP-only variables or host environment")
			require.NoError(t, dap.WriteMessage(options.StdOutStream, dap.Message{
				"seq": json.RawMessage("50"), "type": json.RawMessage(`"event"`), "event": json.RawMessage(`"process"`),
				"body": json.RawMessage(`{"name":"container-target","systemProcessId":1,"isLocalProcess":true}`),
			}))
			_, _, eventErr := connection.ReadMessage()
			require.NoError(t, eventErr)
			// Process registrations are published asynchronously to forwarding.
			require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
				if getErr := apiClient.Get(pollCtx, project.NamespacedName(), project); getErr != nil {
					return false, getErr
				}
				return len(project.GetProjectStatus().Debug.Sessions[0].Processes) != 0, nil
			}))
			target := project.GetProjectStatus().Debug.Sessions[0].Processes[0]
			require.Equal(t, "container-id", target.ContainerID)
			require.True(t, target.IdentityTimestamp.IsZero())
			require.NotEmpty(t, target.TrackingError)
			if scenario == "stdio" {
				require.NoError(t, apiClient.Patch(ctx, project, ctrlclient.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
			} else if scenario == "replace-live" {
				require.NoError(t, apiClient.Status().Patch(ctx, project, ctrlclient.RawPatch(types.MergePatchType,
					[]byte(`{"status":{"containerID":"replacement"}}`))))
			} else {
				closeDebugServing(t, connection)
			}
			require.NoError(t, wait.PollUntilContextCancel(ctx, time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
				if getErr := apiClient.Get(pollCtx, project.NamespacedName(), project); getErr != nil {
					return false, getErr
				}
				return !slices.ContainsFunc(project.GetProjectStatus().Debug.Sessions, debugSessionActive), nil
			}))
			if executions := project.GetProjectStatus().Debug.Executions; len(executions) != 0 {
				completed := executions[0]
				require.Equal(t, apiv2.ProjectDebugPhaseExited, completed.Phase, "an exec'd adapter that exits after its session ends is not unconfirmed cleanup")
				require.NotNil(t, completed.ExitCode)
			} else {
				// Only a successfully finished execution is pruned, and only once no session references it.
				require.Equal(t, "stdio", scenario, "only the session that stop shut down gracefully is pruned with its adapter")
			}
			containerExec.mu.Lock()
			invocations := append([]containers.ExecContainerOptions(nil), containerExec.options...)
			containerExec.mu.Unlock()
			require.Len(t, invocations, 1)
			require.Equal(t, "container-id", invocations[0].Container, "an execution must never retarget the replacement")
		})
	}
}
