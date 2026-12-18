/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	clientrest "k8s.io/client-go/rest"
	clientwebsocket "k8s.io/client-go/transport/websocket"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	container_flags "github.com/microsoft/dcp/internal/containers/flags"
	"github.com/microsoft/dcp/internal/dap"
	"github.com/microsoft/dcp/internal/projectdebug"
	internaltest "github.com/microsoft/dcp/internal/testutil"
	"github.com/microsoft/dcp/internal/testutil/containertest"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that the production API-server process launches a real host adapter only on upgrade,
// reports its identity, drains graceful DAP shutdown, fails unexpected disconnect, and bounds
// ProjectProcess deletion when an adapter ignores disconnect without changing application lifetime.
func TestV2ProjectProcessDebugTransportLifecycle(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"disconnect", "graceful", "delete", "unresponsive-delete"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			t.Cleanup(cancel)
			namespace := createV2ExecNamespace(t, ctx, client, "v2-project-debug-runtime-"+name)
			tool, toolErr := internaltest.GetTestToolPath("delay")
			require.NoError(t, toolErr)
			args := []string{tool, "--dap-stdio"}
			if name == "unresponsive-delete" {
				args = args[:1]
			}
			project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
				Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Process: apiv2.ProjectProcessTemplate{LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: namespace.Name + "-application"}},
					DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: args}}}
			require.NoError(t, client.Create(ctx, project))
			running := waitProjectPhase(t, ctx, client, project, apiv2.ProjectPhaseReady)
			require.Nil(t, running.Status.Debug)
			connection, connectErr := connectProjectDebug(t, ctx, clientConfig, project)
			require.NoError(t, connectErr)
			defer connection.Close()
			if deadline, exists := ctx.Deadline(); exists {
				require.NoError(t, connection.SetReadDeadline(deadline))
			}
			active := waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
				return current.Status.Debug != nil && len(current.Status.Debug.Executions) == 1 &&
					current.Status.Debug.Executions[0].Phase == apiv2.ProjectDebugPhaseRunning &&
					len(current.Status.Debug.Sessions) == 1 && current.Status.Debug.Sessions[0].Phase == apiv2.ProjectDebugPhaseRunning, nil
			})
			adapter := active.Status.Debug.Executions[0]
			waitProjectPhase(t, ctx, client, project, apiv2.ProjectPhaseActive)
			require.NotNil(t, adapter.PID)
			pid, pidErr := process.Int64_ToPidT(*adapter.PID)
			require.NoError(t, pidErr)
			handle := process.NewHandle(pid, adapter.IdentityTimestamp.Time)
			executor := process.NewOSExecutor(logr.Discard())
			t.Cleanup(executor.Dispose)
			t.Cleanup(func() {
				cleanupCtx, cleanupCancel := process.WithDetachedStopTimeout(ctx)
				defer cleanupCancel()
				stopErr := executor.StopProcess(cleanupCtx, handle)
				require.True(t, stopErr == nil || process.IsProcessGoneErr(stopErr), "%v", stopErr)
			})
			require.NoError(t, executor.CheckProcessRunning(handle))
			switch name {
			case "delete", "unresponsive-delete":
				require.NoError(t, client.Delete(ctx, project))
				if name == "unresponsive-delete" {
					require.NoError(t, client.Get(ctx, project.NamespacedName(), project))
					require.False(t, project.DeletionTimestamp.IsZero())
				}
				if name == "delete" {
					event := readProjectDebugMessage(t, connection)
					require.JSONEq(t, `"terminated"`, string(event["event"]), "private disconnect response must not reach Aspire")
				}
				ctrl_testutil.WaitObjectDeleted(t, ctx, client, project)
				if name == "unresponsive-delete" {
					require.False(t, time.Now().Before(project.DeletionTimestamp.Add(apiv2.ProjectDebugShutdownGrace)))
				}
			case "graceful":
				body := `{"seq":93,"type":"request","command":"disconnect","arguments":{}}`
				require.NoError(t, connection.WriteMessage(websocket.BinaryMessage, []byte(fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body))))
				response := readProjectDebugMessage(t, connection)
				require.JSONEq(t, "93", string(response["request_seq"]))
				event := readProjectDebugMessage(t, connection)
				require.JSONEq(t, `"terminated"`, string(event["event"]))
				// A successfully ended session and its adapter execution are pruned; the client session record keeps the outcome.
				completed := waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
					record := current.Status.Debug.ClientSession("")
					return record != nil && record.Phase == apiv2.ProjectDebugPhaseExited &&
						len(current.Status.Debug.Sessions) == 0 && len(current.Status.Debug.Executions) == 0, nil
				})
				require.Equal(t, running.Status.EffectiveArgs, completed.Status.EffectiveArgs)
				exited := waitProjectPhase(t, ctx, client, project, apiv2.ProjectPhaseExited)
				require.Equal(t, completed.Status.Debug.ClientSession("").FinishedAt, exited.Status.FinishedAt)
				require.Nil(t, exited.Status.ExitCode)
			default:
				require.NoError(t, connection.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")))
				require.NoError(t, connection.Close())
				completed := waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
					return current.Status.Debug != nil && current.Status.Debug.Sessions[0].Phase == apiv2.ProjectDebugPhaseFailed &&
						current.Status.Debug.Executions[0].Phase == apiv2.ProjectDebugPhaseExited, nil
				})
				require.Equal(t, running.Status.EffectiveArgs, completed.Status.EffectiveArgs)
				require.True(t, reflect.DeepEqual(running.Status.EffectiveEnv, completed.Status.EffectiveEnv))
				waitProjectPhase(t, ctx, client, project, apiv2.ProjectPhaseExited)
			}
			require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
				return process.IsProcessGoneErr(executor.CheckProcessRunning(handle)), nil
			}))
		})
	}
}

func readProjectDebugMessage(t *testing.T, connection *websocket.Conn) dap.Message {
	t.Helper()
	_, payload, readErr := connection.ReadMessage()
	require.NoError(t, readErr)
	message, decodeErr := dap.ReadMessage(bufio.NewReader(bytes.NewReader(payload)))
	require.NoError(t, decodeErr)
	return message
}

// Verifies through each enabled real runtime that the first container stdio adapter session starts the prepared
// container with the adapter as its primary process, without host PIDs, and that the adapter's exit ends the run.
func TestV2ProjectContainerAdapterWithRealOrchestrator(t *testing.T) {
	t.Parallel()
	testCtx, testCancel := testutil.GetTestContext(t, 3*time.Minute)
	t.Cleanup(testCancel)
	containertest.ForEachHealthyRuntime(t, testCtx, func(t *testing.T, runtimeCtx context.Context, runtime containertest.Runtime) {
		ctx, cancel := context.WithCancel(runtimeCtx)
		defer cancel()
		tracker := containertest.NewResourceTracker(t, runtime)
		server, environment, startupErr := StartAdvancedTestEnvironmentWithOptions(ctx,
			projectTestControllers, containertest.UniqueName(t, "project-adapter-environment"), t.TempDir(),
			AdvancedTestEnvironmentOptions{ApiServerFlags: ctrl_testutil.ApiServerUseTrueContainerOrchestrator, ContainerOrchestrator: runtime.Orchestrator})
		require.NoError(t, startupErr)
		defer environment.ProcessExecutor.Dispose()
		defer shutdownAdvancedTestEnvironment(t, ctx, cancel, server)
		namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: containertest.UniqueName(t, "project-adapter-namespace")}}
		require.NoError(t, server.Client.Create(ctx, namespace))
		var labels []commonapi.Label
		for name, value := range tracker.MapLabels() {
			labels = append(labels, commonapi.Label{Key: name, Value: value})
		}
		project := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
			Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Container: apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{
				Image: &apiv2.PhysicalContainerImageConfig{Image: "busybox:latest"}, Labels: labels,
			}},
				DebugAdapter: &apiv2.ContainerDebugAdapterConfig{
					DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: writeContainerAdapterScript(t, "cat"), Args: []string{containerAdapterScript}},
					ExecutableFiles:    []string{containerAdapterScriptName},
				},
			}}
		require.NoError(t, server.Client.Create(ctx, project))
		require.NoError(t, tracker.TrackContainer("project-"+string(project.UID)))
		prepared := waitProjectPhase(t, ctx, server.Client, project, apiv2.ProjectPhaseReady)
		require.Equal(t, runtime.Orchestrator.Name(), prepared.Status.ContainerRuntime)
		require.True(t, prepared.Status.StartedAt.IsZero(), "the adapter container waits for its first debug session")
		connection, connectErr := connectProjectDebug(t, ctx, server.ClientConfig, project)
		require.NoError(t, connectErr)
		sendProjectProtocolRequest(t, connection, `{"seq":41,"type":"request","command":"initialize","arguments":{"extension":"unchanged"}}`)
		echo := readProjectDebugMessage(t, connection)
		require.JSONEq(t, `"initialize"`, string(echo["command"]))
		require.JSONEq(t, `{"extension":"unchanged"}`, string(echo["arguments"]))
		require.NoError(t, connection.Close())
		// The adapter is the container's primary process, so its exit at end of input ends the Project run.
		exited := waitObjectAssumesStateEx(t, ctx, server.Client, project.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
			return current.Status.Phase == apiv2.ProjectPhaseExited && current.Status.Debug != nil && len(current.Status.Debug.Executions) == 1 &&
				current.Status.Debug.Executions[0].Phase != apiv2.ProjectDebugPhaseRunning, nil
		})
		require.Equal(t, prepared.Status.ContainerID, exited.Status.ContainerID)
		require.False(t, exited.Status.StartedAt.IsZero())
		require.NotNil(t, exited.Status.ExitCode)
		require.Zero(t, *exited.Status.ExitCode)
		require.Nil(t, exited.Status.Debug.Executions[0].PID)
		refused, refusedErr := connectProjectDebug(t, ctx, server.ClientConfig, project)
		if refused != nil {
			_ = refused.Close()
		}
		require.Error(t, refusedErr, "an exited adapter container does not accept further sessions")
		require.NoError(t, server.Client.Delete(ctx, project))
		ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, project)
		require.NoError(t, server.Client.Delete(ctx, namespace))
		ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, namespace)
	})
}

// Verifies that ProjectContainer ends a run as Failed/DebugAdapterFailed when its primary adapter fails
// after the attached start, and that the terminal Project stops the still-running container.
func TestV2ProjectContainerPrimaryAdapterFailureEndsRunWithRealOrchestrator(t *testing.T) {
	t.Parallel()
	testCtx, testCancel := testutil.GetTestContext(t, 3*time.Minute)
	t.Cleanup(testCancel)
	containertest.ForEachHealthyRuntime(t, testCtx, func(t *testing.T, runtimeCtx context.Context, runtime containertest.Runtime) {
		if runtime.Name != "docker" {
			t.Skip("the test relies on Docker discarding published ports for a host-network container")
		}
		ctx, cancel := context.WithCancel(runtimeCtx)
		defer cancel()
		tracker := containertest.NewResourceTracker(t, runtime)
		server, environment, startupErr := StartAdvancedTestEnvironmentWithOptions(ctx,
			projectTestControllers, containertest.UniqueName(t, "project-primary-failure-environment"), t.TempDir(),
			AdvancedTestEnvironmentOptions{ApiServerFlags: ctrl_testutil.ApiServerUseTrueContainerOrchestrator, ContainerOrchestrator: runtime.Orchestrator})
		require.NoError(t, startupErr)
		defer environment.ProcessExecutor.Dispose()
		defer shutdownAdvancedTestEnvironment(t, ctx, cancel, server)
		namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: containertest.UniqueName(t, "project-primary-failure-namespace")}}
		require.NoError(t, server.Client.Create(ctx, namespace))
		var labels []commonapi.Label
		for name, value := range tracker.MapLabels() {
			labels = append(labels, commonapi.Label{Key: name, Value: value})
		}

		// Host networking leaves the adapter port unpublished, so setup fails after the container starts attached to its adapter.
		project := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
			Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Container: apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{
				Image: &apiv2.PhysicalContainerImageConfig{Image: "busybox:latest"}, Labels: labels, RunArgs: []string{"--network", "host"},
			}},
				DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: writeContainerAdapterScript(t, "sleep"),
					Mode: apiv2.DebugAdapterModeTCPConnect, Args: []string{containerAdapterScript, "300"}, ConnectionTimeout: &metav1.Duration{Duration: 5 * time.Second}},
					ExecutableFiles: []string{containerAdapterScriptName}},
			}}
		require.NoError(t, server.Client.Create(ctx, project))
		require.NoError(t, tracker.TrackContainer("project-"+string(project.UID)))
		waitProjectPhase(t, ctx, server.Client, project, apiv2.ProjectPhaseReady)

		connection, connectErr := connectProjectDebug(t, ctx, server.ClientConfig, project)
		if connection != nil {
			_ = connection.Close()
		}
		require.Error(t, connectErr)
		failed := waitProjectPhase(t, ctx, server.Client, project, apiv2.ProjectPhaseFailed)
		requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, apiv2.ProjectReasonDebugAdapterFailed)
		require.Len(t, failed.Status.Debug.Executions, 1)
		require.True(t, failed.Status.Debug.Executions[0].Primary)
		require.Equal(t, apiv2.ProjectDebugPhaseFailed, failed.Status.Debug.Executions[0].Phase)

		physical := &apiv2.PhysicalContainer{}
		require.NoError(t, server.Client.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: failed.Status.PhysicalContainerRef}, physical))
		stopped := waitObjectAssumesStateEx(t, ctx, server.Client, physical.NamespacedName(), func(current *apiv2.PhysicalContainer) (bool, error) {
			return current.Spec.Stop && current.Status.Phase == apiv2.PhysicalContainerPhaseExited, nil
		})
		require.True(t, stopped.Spec.Stop)
		final := waitObjectAssumesStateEx(t, ctx, server.Client, project.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
			return current.Status.ExitCode != nil, nil
		})
		require.Equal(t, apiv2.ProjectPhaseFailed, final.Status.Phase, "stopping the container does not replace the failure outcome")
		requireReadyCondition(t, final.Status.Conditions, metav1.ConditionFalse, apiv2.ProjectReasonDebugAdapterFailed)
	})
}

// Verifies through each enabled real runtime that overlapping container tcp-connect-shared sessions share one
// in-container adapter provider through the runtime-assigned host binding, and that the idle adapter is retained for a later session.
func TestV2ProjectContainerTCPAdapterWithRealOrchestrator(t *testing.T) {
	t.Parallel()
	testCtx, testCancel := testutil.GetTestContext(t, 3*time.Minute)
	t.Cleanup(testCancel)
	containertest.ForEachHealthyRuntime(t, testCtx, func(t *testing.T, runtimeCtx context.Context, runtime containertest.Runtime) {
		ctx, cancel := context.WithCancel(runtimeCtx)
		defer cancel()
		tracker := containertest.NewResourceTracker(t, runtime)
		server, environment, startupErr := StartAdvancedTestEnvironmentWithOptions(ctx,
			projectTestControllers, containertest.UniqueName(t, "project-tcp-adapter-environment"), t.TempDir(),
			AdvancedTestEnvironmentOptions{ApiServerFlags: ctrl_testutil.ApiServerUseTrueContainerOrchestrator, ContainerOrchestrator: runtime.Orchestrator})
		require.NoError(t, startupErr)
		defer environment.ProcessExecutor.Dispose()
		defer shutdownAdvancedTestEnvironment(t, ctx, cancel, server)
		namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: containertest.UniqueName(t, "project-tcp-adapter-namespace")}}
		require.NoError(t, server.Client.Create(ctx, namespace))
		var labels []commonapi.Label
		for name, value := range tracker.MapLabels() {
			labels = append(labels, commonapi.Label{Key: name, Value: value})
		}

		// Busybox nc with a repeated -l forks a cat echo server per accepted connection.
		project := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
			Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Container: apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{
				Image: &apiv2.PhysicalContainerImageConfig{Image: "busybox:latest"}, Labels: labels,
			}},
				DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: writeContainerAdapterScript(t, "nc"),
					Mode: apiv2.DebugAdapterModeTCPConnectShared, Args: []string{containerAdapterScript, "-ll", "-p", "{{port}}", "-e", "cat"}},
					ExecutableFiles: []string{containerAdapterScriptName}},
			}}
		require.NoError(t, server.Client.Create(ctx, project))
		require.NoError(t, tracker.TrackContainer("project-"+string(project.UID)))
		prepared := waitProjectPhase(t, ctx, server.Client, project, apiv2.ProjectPhaseReady)
		require.Equal(t, apiv2.DefaultContainerDebugAdapterPort, prepared.Status.DebugAdapterPort)
		require.Empty(t, prepared.Status.DebugAdapterAddress, "runtimes assign the host binding when the first session starts the container")

		var connections []*websocket.Conn
		for index := range 2 {
			connection, connectErr := connectProjectDebug(t, ctx, server.ClientConfig, project)
			require.NoError(t, connectErr)
			defer connection.Close()
			if deadline, exists := ctx.Deadline(); exists {
				require.NoError(t, connection.SetReadDeadline(deadline))
			}
			sendProjectProtocolRequest(t, connection, fmt.Sprintf(`{"seq":%d,"type":"request","command":"initialize","arguments":{"session":%d}}`, 41+index, index))
			echo := readProjectDebugMessage(t, connection)
			require.JSONEq(t, `"initialize"`, string(echo["command"]))
			require.JSONEq(t, fmt.Sprintf(`{"session":%d}`, index), string(echo["arguments"]))
			connections = append(connections, connection)
		}
		shared := waitObjectAssumesStateEx(t, ctx, server.Client, project.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
			if current.Status.Debug == nil || len(current.Status.Debug.Sessions) != 2 {
				return false, nil
			}
			for _, session := range current.Status.Debug.Sessions {
				if session.Phase != apiv2.ProjectDebugPhaseRunning {
					return false, nil
				}
			}
			return true, nil
		})
		require.Len(t, shared.Status.Debug.Executions, 1, "overlapping TCP-connect sessions must share one adapter provider")
		started := waitObjectAssumesStateEx(t, ctx, server.Client, project.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
			return current.Status.DebugAdapterAddress != "", nil
		})
		execution := shared.Status.Debug.Executions[0]
		require.Equal(t, apiv2.ProjectDebugPhaseRunning, execution.Phase)
		require.Nil(t, execution.PID)
		for _, session := range shared.Status.Debug.Sessions {
			require.Equal(t, execution.ID, session.ExecutionID)
		}

		for _, connection := range connections {
			require.NoError(t, connection.Close())
		}
		released := waitObjectAssumesStateEx(t, ctx, server.Client, project.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
			if current.Status.Phase != apiv2.ProjectPhaseReady || len(current.Status.Debug.Executions) != 1 {
				return false, nil
			}
			for _, session := range current.Status.Debug.Sessions {
				if session.Phase == apiv2.ProjectDebugPhasePending || session.Phase == apiv2.ProjectDebugPhaseRunning {
					return false, nil
				}
			}
			return true, nil
		})
		require.Equal(t, prepared.Status.ContainerID, released.Status.ContainerID)
		require.Equal(t, started.Status.DebugAdapterAddress, released.Status.DebugAdapterAddress)
		require.Equal(t, execution.ID, released.Status.Debug.Executions[0].ID)
		require.Equal(t, apiv2.ProjectDebugPhaseRunning, released.Status.Debug.Executions[0].Phase,
			"final release must leave the in-container adapter running")

		reused, reuseErr := connectProjectDebug(t, ctx, server.ClientConfig, project)
		require.NoError(t, reuseErr)
		defer reused.Close()
		if deadline, exists := ctx.Deadline(); exists {
			require.NoError(t, reused.SetReadDeadline(deadline))
		}
		sendProjectProtocolRequest(t, reused, `{"seq":43,"type":"request","command":"initialize","arguments":{"session":2}}`)
		reusedEcho := readProjectDebugMessage(t, reused)
		require.JSONEq(t, `{"session":2}`, string(reusedEcho["arguments"]))
		current := &apiv2.ProjectContainer{}
		require.NoError(t, server.Client.Get(ctx, project.NamespacedName(), current))
		require.Len(t, current.Status.Debug.Executions, 1, "a later session must reuse the retained adapter")
		for _, session := range current.Status.Debug.Sessions {
			require.Equal(t, execution.ID, session.ExecutionID)
		}
		require.NoError(t, reused.Close())

		require.NoError(t, server.Client.Delete(ctx, project))
		ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, project)
		require.NoError(t, server.Client.Delete(ctx, namespace))
		ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, namespace)
	})
}

// Verifies through each enabled real runtime that a container tcp-connect adapter serves only one debug session: a second
// session is rejected while the first is running and after it ended, and the end of the first session ends the run as
// Completed. An adapter that keeps running is stopped after the shutdown grace and the run reports no exit code, while an
// adapter that exits on its own when its session ends reports its own exit code, including during deletion.
func TestV2ProjectContainerTCPConnectSingleSessionWithRealOrchestrator(t *testing.T) {
	t.Parallel()
	testCtx, testCancel := testutil.GetTestContext(t, 3*time.Minute)
	t.Cleanup(testCancel)
	containertest.ForEachHealthyRuntime(t, testCtx, func(t *testing.T, runtimeCtx context.Context, runtime containertest.Runtime) {
		ctx, cancel := context.WithCancel(runtimeCtx)
		defer cancel()
		tracker := containertest.NewResourceTracker(t, runtime)
		server, environment, startupErr := StartAdvancedTestEnvironmentWithOptions(ctx,
			projectTestControllers, containertest.UniqueName(t, "project-tcp-single-environment"), t.TempDir(),
			AdvancedTestEnvironmentOptions{ApiServerFlags: ctrl_testutil.ApiServerUseTrueContainerOrchestrator, ContainerOrchestrator: runtime.Orchestrator})
		require.NoError(t, startupErr)
		defer environment.ProcessExecutor.Dispose()
		defer shutdownAdvancedTestEnvironment(t, ctx, cancel, server)
		var labels []commonapi.Label
		for name, value := range tracker.MapLabels() {
			labels = append(labels, commonapi.Label{Key: name, Value: value})
		}

		for _, scenario := range []struct {
			name string
			// listen is the busybox nc listen option: a repeated -l keeps listening after its session ends, so only DCP
			// can end the run, while a single -l exits when its session ends.
			listen  string
			ownExit bool
		}{
			{name: "stopped", listen: "-ll"},
			{name: "own-exit", listen: "-l", ownExit: true},
		} {
			t.Run(scenario.name, func(t *testing.T) {
				namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: containertest.UniqueName(t, "project-tcp-single-namespace")}}
				require.NoError(t, server.Client.Create(ctx, namespace))
				project := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
					Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Container: apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{
						Image: &apiv2.PhysicalContainerImageConfig{Image: "busybox:latest"}, Labels: labels,
					}},
						DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: writeContainerAdapterScript(t, "nc"),
							Mode: apiv2.DebugAdapterModeTCPConnect, Args: []string{containerAdapterScript, scenario.listen, "-p", "{{port}}", "-e", "cat"}},
							ExecutableFiles: []string{containerAdapterScriptName}},
					}}
				require.NoError(t, server.Client.Create(ctx, project))
				require.NoError(t, tracker.TrackContainer("project-"+string(project.UID)))
				waitProjectPhase(t, ctx, server.Client, project, apiv2.ProjectPhaseReady)

				requireRejected := func() {
					connection, connectErr := connectProjectDebug(t, ctx, server.ClientConfig, project)
					if connection != nil {
						_ = connection.Close()
					}
					require.ErrorContains(t, connectErr, "a container tcp-connect debug adapter supports only one debug session")
				}
				primary, primaryErr := connectProjectDebug(t, ctx, server.ClientConfig, project)
				require.NoError(t, primaryErr)
				defer primary.Close()
				sendProjectProtocolRequest(t, primary, `{"seq":41,"type":"request","command":"initialize","arguments":{"session":0}}`)
				echo := readProjectDebugMessage(t, primary)
				require.JSONEq(t, `{"session":0}`, string(echo["arguments"]))
				requireRejected()

				require.NoError(t, primary.Close())
				exited := waitProjectPhase(t, ctx, server.Client, project, apiv2.ProjectPhaseExited)
				requireReadyCondition(t, exited.Status.Conditions, metav1.ConditionFalse, apiv2.ProjectReasonCompleted)
				requireRejected()
				physical := &apiv2.PhysicalContainer{}
				require.NoError(t, server.Client.Get(ctx, types.NamespacedName{Namespace: namespace.Name, Name: exited.Status.PhysicalContainerRef}, physical))
				stopped := waitObjectAssumesStateEx(t, ctx, server.Client, physical.NamespacedName(), func(current *apiv2.PhysicalContainer) (bool, error) {
					return current.Spec.Stop && current.Status.Phase == apiv2.PhysicalContainerPhaseExited, nil
				})
				require.NotNil(t, stopped.Status.ExitCode)
				final := waitObjectAssumesStateEx(t, ctx, server.Client, project.NamespacedName(), func(current *apiv2.ProjectContainer) (bool, error) {
					return !current.Status.FinishedAt.IsZero() && (!scenario.ownExit || current.Status.ExitCode != nil), nil
				})
				require.Equal(t, apiv2.ProjectPhaseExited, final.Status.Phase)
				expectedExitCode := (*int32)(nil)
				if scenario.ownExit {
					expectedExitCode = stopped.Status.ExitCode
					require.Equal(t, *expectedExitCode, *final.Status.ExitCode, "an adapter that exits on its own reports its exit code")
				} else {
					require.Nil(t, final.Status.ExitCode, "the exit code of the container stopped by DCP is not the run's outcome")
				}
				require.Len(t, final.Status.Debug.Executions, 1)
				require.True(t, final.Status.Debug.Executions[0].Primary)

				// The test hold keeps the physical container after its own cleanup, so the Project's deletion-time status stays observable.
				const holdFinalizer = "test.dcp.microsoft.com/hold"
				setHold := func(update func([]string) []string) error {
					return retryOnConflictEx(ctx, server.Client, physical.NamespacedName(), func(updateCtx context.Context, current *apiv2.PhysicalContainer) error {
						current.Finalizers = update(current.Finalizers)
						return server.Client.Update(updateCtx, current)
					})
				}
				require.NoError(t, setHold(func(finalizers []string) []string { return append(finalizers, holdFinalizer) }))
				require.NoError(t, server.Client.Delete(ctx, project))
				waitObjectAssumesStateEx(t, ctx, server.Client, physical.NamespacedName(), func(current *apiv2.PhysicalContainer) (bool, error) {
					return !current.DeletionTimestamp.IsZero() && !slices.Contains(current.Finalizers, apiv2.GroupVersion.Group+"/physicalcontainer-reconciler"), nil
				})
				deleting := &apiv2.ProjectContainer{}
				require.NoError(t, server.Client.Get(ctx, project.NamespacedName(), deleting))
				require.Equal(t, expectedExitCode, deleting.Status.ExitCode, "deletion cleanup keeps the run's exit code outcome")
				require.NoError(t, setHold(func(finalizers []string) []string {
					return slices.DeleteFunc(finalizers, func(finalizer string) bool { return finalizer == holdFinalizer })
				}))
				ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, project)
				require.NoError(t, server.Client.Delete(ctx, namespace))
				ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, namespace)
			})
		}
	})
}

// Verifies through each enabled real runtime that a ProjectContainer publishes service endpoints once a
// ready session requests launch, and withdraws them when its container is paused while that session is still connected.
func TestV2ProjectContainerAdapterEndpointsWithdrawWhenPausedWithRealOrchestrator(t *testing.T) {
	t.Parallel()
	testCtx, testCancel := testutil.GetTestContext(t, 3*time.Minute)
	t.Cleanup(testCancel)
	containertest.ForEachHealthyRuntime(t, testCtx, func(t *testing.T, runtimeCtx context.Context, runtime containertest.Runtime) {
		if runtime.Name == string(container_flags.WslcRuntime) {
			t.Skip("WSLC does not support pausing containers")
		}
		ctx, cancel := context.WithCancel(runtimeCtx)
		defer cancel()
		tracker := containertest.NewResourceTracker(t, runtime)
		server, environment, startupErr := StartAdvancedTestEnvironmentWithOptions(ctx,
			projectTestControllers|LogicalServiceController, containertest.UniqueName(t, "project-pause-environment"), t.TempDir(),
			AdvancedTestEnvironmentOptions{ApiServerFlags: ctrl_testutil.ApiServerUseTrueContainerOrchestrator, ContainerOrchestrator: runtime.Orchestrator})
		require.NoError(t, startupErr)
		defer environment.ProcessExecutor.Dispose()
		defer shutdownAdvancedTestEnvironment(t, ctx, cancel, server)
		namespace := &apiv2.Namespace{ObjectMeta: metav1.ObjectMeta{Name: containertest.UniqueName(t, "project-pause-namespace")}}
		require.NoError(t, server.Client.Create(ctx, namespace))
		project := &apiv2.ProjectContainer{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
			Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Container: apiv2.ProjectContainerTemplate{
				LogicalContainerConfig: apiv2.LogicalContainerConfig{Image: &apiv2.PhysicalContainerImageConfig{Image: "busybox:latest"}, Labels: tracker.Labels()},
				Ports: []apiv2.LogicalContainerPort{{ContainerPort: 8080, LogicalServiceBinding: apiv2.LogicalServiceBinding{
					Name: "http", Service: &apiv2.LogicalServiceTemplate{Name: "http"},
				}}},
			},
				// cat echoes client messages, so the client can supply the adapter's initialized event and launch response itself.
				DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: apiv2.DebugAdapterConfig{Directory: writeContainerAdapterScript(t, "cat"),
					Args: []string{containerAdapterScript}}, ExecutableFiles: []string{containerAdapterScriptName}},
			}}
		require.NoError(t, server.Client.Create(ctx, project))
		require.NoError(t, tracker.TrackContainer("project-"+string(project.UID)))
		prepared := waitProjectPhase(t, ctx, server.Client, project, apiv2.ProjectPhaseReady)
		connection, connectErr := connectProjectDebug(t, ctx, server.ClientConfig, project)
		require.NoError(t, connectErr)
		defer connection.Close()
		if deadline, exists := ctx.Deadline(); exists {
			require.NoError(t, connection.SetReadDeadline(deadline))
		}
		for _, message := range []string{
			`{"seq":1,"type":"request","command":"initialize","arguments":{}}`,
			`{"seq":2,"type":"event","event":"initialized"}`,
			`{"seq":3,"type":"request","command":"launch","arguments":{"noDebug":true}}`,
			`{"seq":4,"type":"response","request_seq":3,"command":"launch","success":true}`,
		} {
			sendProjectProtocolRequest(t, connection, message)
			readProjectDebugMessage(t, connection)
		}
		var endpoints apiv2.ServiceEndpointList
		require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
			listErr := server.Client.List(pollCtx, &endpoints, ctrl_client.InNamespace(namespace.Name))
			return listErr == nil && len(endpoints.Items) == 1 && len(endpoints.Items[0].Spec.Addresses) != 0, nil
		}))

		pauseOutput, pauseErr := exec.CommandContext(ctx, runtime.Name, "pause", prepared.Status.ContainerID).CombinedOutput()
		require.NoError(t, pauseErr, string(pauseOutput))
		t.Cleanup(func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
			defer cleanupCancel()
			_ = exec.CommandContext(cleanupCtx, runtime.Name, "unpause", prepared.Status.ContainerID).Run()
		})
		require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
			listErr := server.Client.List(pollCtx, &endpoints, ctrl_client.InNamespace(namespace.Name))
			return listErr == nil && len(endpoints.Items) == 0, nil
		}), "a paused adapter container must not keep its endpoints published")

		unpauseOutput, unpauseErr := exec.CommandContext(ctx, runtime.Name, "unpause", prepared.Status.ContainerID).CombinedOutput()
		require.NoError(t, unpauseErr, string(unpauseOutput))
		require.NoError(t, server.Client.Delete(ctx, project))
		ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, project)
		require.NoError(t, server.Client.Delete(ctx, namespace))
		ctrl_testutil.WaitObjectDeleted(t, ctx, server.Client, namespace)
	})
}

func sendProjectProtocolRequest(t *testing.T, connection *websocket.Conn, body string) {
	t.Helper()
	require.NoError(t, connection.WriteMessage(websocket.BinaryMessage, []byte(fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body))))
}

// Verifies that a real adapter's DAP messages establish session milestones without request history, publish debuggee
// exit independently, retain terminal connection observations of a session that failed when its client disconnected, and
// prune a session that DCP shut down gracefully when the Project was stopped or deleted.
func TestV2ProjectProcessProtocolProgress(t *testing.T) {
	t.Parallel()
	for _, ending := range []string{"disconnect", "stop", "delete"} {
		t.Run(ending, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			t.Cleanup(cancel)
			namespace := createV2ExecNamespace(t, ctx, client, "v2-project-protocol-"+ending)
			tool, toolErr := internaltest.GetTestToolPath("delay")
			require.NoError(t, toolErr)
			project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace.Name},
				Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Process: apiv2.ProjectProcessTemplate{LogicalProcessConfig: apiv2.LogicalProcessConfig{
					ExecutablePath: "adapter-started", AmbientEnvironment: apiv2.AmbientEnvironment{Behavior: apiv2.EnvironmentBehaviorDoNotInherit}}},
					DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{tool, "--dap-stdio"}},
				}}
			if ending == "delete" {
				project.Finalizers = []string{"test/inspect-target-cleanup"}
			}
			require.NoError(t, client.Create(ctx, project))
			if ending == "delete" {
				t.Cleanup(func() {
					cleanupCtx, cleanupCancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
					defer cleanupCancel()
					releaseProjectInspection(t, cleanupCtx, client, project)
				})
			}
			waitProjectPhase(t, ctx, client, project, apiv2.ProjectPhaseReady)
			connection, connectErr := connectProjectDebug(t, ctx, clientConfig, project)
			require.NoError(t, connectErr)
			defer connection.Close()
			connected := waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
				return current.Status.Debug != nil && len(current.Status.Debug.Sessions) != 0 &&
					current.Status.Debug.Sessions[0].Progress != nil &&
					current.Status.Debug.Sessions[0].Progress.StreamsConnected, nil
			})
			require.Equal(t, apiv2.ProjectDebugPhaseRunning, connected.Status.Debug.Sessions[0].Phase)
			require.Equal(t, metav1.ConditionFalse, connected.Status.Debug.Sessions[0].Conditions[0].Status)
			for index, request := range []string{
				`{"seq":22,"type":"request","command":"initialize","arguments":{"_testResponse":"reject"}}`,
				`{"seq":23,"type":"request","command":"initialize","arguments":{"futureCapability":true}}`,
				`{"seq":24,"type":"request","command":"launch","arguments":{"_testResponse":"reject","env":{"TOKEN":"not-a-real-secret"}}}`,
				`{"seq":25,"type":"request","command":"launch","arguments":{"noDebug":true,"extension":{"keep":true}}}`,
			} {
				sendProjectProtocolRequest(t, connection, request)
				response := readProjectDebugMessage(t, connection)
				require.JSONEq(t, fmt.Sprint(22+index), string(response["request_seq"]))
				require.JSONEq(t, fmt.Sprint(index%2 == 1), string(response["success"]))
				if index%2 == 0 {
					rejected := waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
						return current.Status.Debug != nil && len(current.Status.Debug.Sessions) != 0 &&
							current.Status.Debug.Sessions[0].Progress != nil &&
							current.Status.Debug.Sessions[0].Progress.Message != "", nil
					})
					require.Contains(t, rejected.Status.Debug.Sessions[0].Progress.Message, "test adapter rejected request")
				}
			}
			sendProjectProtocolRequest(t, connection, `{"seq":26,"type":"request","command":"reportInitialized","arguments":{}}`)
			initialized := readProjectDebugMessage(t, connection)
			require.JSONEq(t, `"initialized"`, string(initialized["event"]))
			readProjectDebugMessage(t, connection)
			sendProjectProtocolRequest(t, connection, `{"seq":27,"type":"request","command":"reportExit","arguments":{"exitCode":7}}`)
			exited := readProjectDebugMessage(t, connection)
			require.JSONEq(t, `"exited"`, string(exited["event"]))
			readProjectDebugMessage(t, connection)
			sendProjectProtocolRequest(t, connection, `{"seq":28,"type":"request","command":"reportProcess","arguments":{"name":"reported-target"}}`)
			reported := readProjectDebugMessage(t, connection)
			require.JSONEq(t, `"process"`, string(reported["event"]))
			readProjectDebugMessage(t, connection)
			sendProjectProtocolRequest(t, connection, `{"seq":29,"type":"request","command":"attach","arguments":{"_testResponse":"defer"}}`)
			active := waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
				if current.Status.Debug == nil || len(current.Status.Debug.Sessions) == 0 {
					return false, nil
				}
				progress := current.Status.Debug.Sessions[0].Progress
				return current.Status.Phase == apiv2.ProjectPhaseActive && progress != nil &&
					progress.InitializeRequested && progress.LaunchRequested && progress.AttachRequested &&
					progress.AdapterInitialized && progress.DebuggeeExited && progress.ProcessReported &&
					len(current.Status.Debug.Sessions[0].Processes) == 1, nil
			})
			progress := active.Status.Debug.Sessions[0].Progress
			require.Equal(t, apiv2.ProjectDebugConnectionConnected, progress.Phase)
			require.True(t, progress.StreamsConnected)
			require.EqualValues(t, 7, *progress.DebuggeeExitCode)
			require.Equal(t, metav1.ConditionTrue, active.Status.Debug.Sessions[0].Conditions[0].Status)
			require.Equal(t, apiv2.ProjectDebugPhaseRunning, active.Status.Debug.Sessions[0].Phase)
			require.True(t, active.Status.Debug.Sessions[0].ProcessTrackingUnconfirmed)
			encoded, encodeErr := json.Marshal(active.Status.Debug.Sessions[0])
			require.NoError(t, encodeErr)
			require.NotContains(t, string(encoded), "not-a-real-secret")
			require.NotContains(t, string(encoded), "futureCapability")
			require.NotContains(t, string(encoded), "protocolRequests")
			require.Equal(t, "reported-target", active.Status.Debug.Sessions[0].Processes[0].Name)
			require.Nil(t, active.Status.Debug.Sessions[0].Processes[0].PID)
			if ending == "disconnect" {
				require.NoError(t, connection.Close())
			} else {
				if ending == "stop" {
					require.NoError(t, client.Patch(ctx, project, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
				} else {
					require.NoError(t, client.Delete(ctx, project))
				}
				event := readProjectDebugMessage(t, connection)
				require.JSONEq(t, `"terminated"`, string(event["event"]))
			}
			switch ending {
			case "disconnect":
				completed := waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
					session := current.Status.Debug.Sessions[0]
					return session.Phase == apiv2.ProjectDebugPhaseFailed &&
						session.Progress != nil && session.Progress.Phase == apiv2.ProjectDebugConnectionDisconnected &&
						session.Progress.ClientDisconnected && session.Progress.AdapterDisconnected, nil
				})
				retained := completed.Status.Debug.Sessions[0].Progress
				require.True(t, retained.InitializeRequested)
				require.True(t, retained.AdapterInitialized)
				require.True(t, retained.LaunchRequested)
				require.True(t, retained.AttachRequested)
				require.Equal(t, progress.DebuggeeExitCode, retained.DebuggeeExitCode)
				require.NotEmpty(t, retained.ClientDisconnectMessage)
				require.NotEmpty(t, retained.AdapterDisconnectMessage)
				waitProjectPhase(t, ctx, client, project, apiv2.ProjectPhaseExited)
			case "stop":
				waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
					return current.Status.Phase == apiv2.ProjectPhaseStopped && len(current.Status.Debug.Sessions) == 0, nil
				})
			case "delete":
				releaseProjectInspection(t, ctx, client, project)
				ctrl_testutil.WaitObjectDeleted(t, ctx, client, project)
			}
		})
	}
}

// Verifies that debug sessions remain usable when Projects with the same name in different
// namespaces are created, updated, and disconnected.
func TestV2ProjectProcessDebugSessionsAcrossNamespaces(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	firstNamespace := createV2ExecNamespace(t, ctx, client, "v2-project-debug-watch-first")
	secondNamespace := createV2ExecNamespace(t, ctx, client, "v2-project-debug-watch-second")
	tool, toolErr := internaltest.GetTestToolPath("delay")
	require.NoError(t, toolErr)

	startSession := func(namespace string) (*apiv2.ProjectProcess, *websocket.Conn) {
		project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: namespace},
			Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Process: apiv2.ProjectProcessTemplate{LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: namespace + "-application"}},
				DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{tool, "--dap-stdio"}}}}
		require.NoError(t, client.Create(ctx, project))
		waitProjectPhase(t, ctx, client, project, apiv2.ProjectPhaseReady)
		connection, connectErr := connectProjectDebug(t, ctx, clientConfig, project)
		require.NoError(t, connectErr)
		t.Cleanup(func() { _ = connection.Close() })
		sendProjectProtocolRequest(t, connection, `{"seq":1,"type":"request","command":"initialize","arguments":{}}`)
		readProjectDebugMessage(t, connection)
		sendProjectProtocolRequest(t, connection, `{"seq":2,"type":"request","command":"launch","arguments":{"noDebug":true}}`)
		readProjectDebugMessage(t, connection)
		waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
			return current.Status.Debug != nil && len(current.Status.Debug.Sessions) == 1 &&
				current.Status.Debug.Sessions[0].Progress != nil && current.Status.Debug.Sessions[0].Progress.LaunchSucceeded &&
				current.Status.Debug.Sessions[0].Phase == apiv2.ProjectDebugPhaseRunning, nil
		})
		return project, connection
	}

	first, firstConnection := startSession(firstNamespace.Name)
	second, secondConnection := startSession(secondNamespace.Name)
	require.NoError(t, secondConnection.Close())
	waitProjectPhase(t, ctx, client, second, apiv2.ProjectPhaseExited)

	sendProjectProtocolRequest(t, firstConnection, `{"seq":3,"type":"request","command":"reportProcess","arguments":{"name":"target"}}`)
	event := readProjectDebugMessage(t, firstConnection)
	require.JSONEq(t, `"process"`, string(event["event"]))
	readProjectDebugMessage(t, firstConnection)
	waitObjectAssumesStateEx(t, ctx, client, first.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
		return current.Status.Debug != nil && len(current.Status.Debug.Sessions) == 1 &&
			current.Status.Debug.Sessions[0].Progress != nil && current.Status.Debug.Sessions[0].Progress.ProcessReported &&
			current.Status.Debug.Sessions[0].Phase == apiv2.ProjectDebugPhaseRunning, nil
	})
}

// Verifies that the ProjectProcess controller publishes service endpoints only after a ready debug session's adapter
// reports a successful launch or attach, including a noDebug launch or an attach whose adapter omits initialized, never
// for a rejected launch or attach, and withdraws them when that session disconnects, ending the run, or the
// ProjectProcess is deleted.
func TestV2ProjectProcessEndpointsFollowStartedSession(t *testing.T) {
	t.Parallel()
	for _, ending := range []string{"disconnect", "delete", "attach-disconnect", "uninitialized-launch", "uninitialized-attach"} {
		t.Run(ending, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			t.Cleanup(cancel)
			namespace := createV2ExecNamespace(t, ctx, client, "v2-project-endpoints-"+ending)
			tool, toolErr := internaltest.GetTestToolPath("delay")
			require.NoError(t, toolErr)
			project := serviceProjectProcess("project", namespace.Name, t.TempDir(), nil, nil)
			project.Spec.DebugAdapter = &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{tool, "--dap-stdio"}}
			require.NoError(t, client.Create(ctx, project))
			prepared := waitProjectPhase(t, ctx, client, project, apiv2.ProjectPhaseReady)
			require.Len(t, prepared.Status.Ports, 1)
			connection, connectErr := connectProjectDebug(t, ctx, clientConfig, project)
			require.NoError(t, connectErr)
			defer connection.Close()

			sendProjectProtocolRequest(t, connection, `{"seq":1,"type":"request","command":"initialize","arguments":{}}`)
			readProjectDebugMessage(t, connection)
			expectedReady := metav1.ConditionFalse
			startCommand := "launch"
			expectedReason := "LaunchSucceeded"
			if ending == "attach-disconnect" || ending == "uninitialized-attach" {
				startCommand = "attach"
				expectedReason = "AttachSucceeded"
			}
			if ending != "uninitialized-launch" && ending != "uninitialized-attach" {
				sendProjectProtocolRequest(t, connection, `{"seq":2,"type":"request","command":"reportInitialized","arguments":{}}`)
				readProjectDebugMessage(t, connection)
				readProjectDebugMessage(t, connection)
				expectedReady = metav1.ConditionTrue
				expectedReason = "DAPInitialized"
			}
			waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
				return current.Status.Phase == apiv2.ProjectPhaseActive && current.Status.Debug != nil && len(current.Status.Debug.Sessions) == 1 &&
					current.Status.Debug.Sessions[0].Progress != nil && current.Status.Debug.Sessions[0].Progress.InitializeRequested &&
					len(current.Status.Debug.Sessions[0].Conditions) == 1 && current.Status.Debug.Sessions[0].Conditions[0].Status == expectedReady, nil
			})
			var endpoints apiv2.ServiceEndpointList
			require.NoError(t, client.List(ctx, &endpoints, ctrl_client.InNamespace(namespace.Name)))
			require.Empty(t, endpoints.Items, "endpoints must not be published before "+startCommand)

			sendProjectProtocolRequest(t, connection, `{"seq":3,"type":"request","command":"`+startCommand+`","arguments":{"noDebug":true,"_testResponse":"reject"}}`)
			readProjectDebugMessage(t, connection)
			waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
				if current.Status.Debug == nil || len(current.Status.Debug.Sessions) != 1 || current.Status.Debug.Sessions[0].Progress == nil {
					return false, nil
				}
				progress := current.Status.Debug.Sessions[0].Progress
				if startCommand == "attach" {
					return progress.AttachRequested && !progress.AttachSucceeded && progress.Message != "", nil
				}
				return progress.LaunchRequested && !progress.LaunchSucceeded && progress.Message != "", nil
			})
			require.NoError(t, client.List(ctx, &endpoints, ctrl_client.InNamespace(namespace.Name)))
			require.Empty(t, endpoints.Items, "endpoints must not be published after a rejected "+startCommand)

			sendProjectProtocolRequest(t, connection, `{"seq":4,"type":"request","command":"`+startCommand+`","arguments":{"noDebug":true}}`)
			readProjectDebugMessage(t, connection)
			require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
				listErr := client.List(pollCtx, &endpoints, ctrl_client.InNamespace(namespace.Name))
				return listErr == nil && len(endpoints.Items) == 1, nil
			}))
			started := &apiv2.ProjectProcess{}
			require.NoError(t, client.Get(ctx, project.NamespacedName(), started))
			startedSession := started.Status.Debug.Sessions[0]
			require.Equal(t, startCommand == "launch", startedSession.Progress.LaunchSucceeded)
			require.Equal(t, startCommand == "attach", startedSession.Progress.AttachSucceeded)
			require.Len(t, startedSession.Conditions, 1)
			require.Equal(t, metav1.ConditionTrue, startedSession.Conditions[0].Status)
			require.Equal(t, expectedReason, startedSession.Conditions[0].Reason)
			endpoint := endpoints.Items[0]
			require.True(t, metav1.IsControlledBy(&endpoint, prepared))
			require.Equal(t, prepared.Status.Ports[0].ServiceRef, endpoint.Spec.ServiceRef)
			require.Equal(t, []apiv2.ServiceAddress{{Address: "127.0.0.1", Port: prepared.Status.Ports[0].Port}}, endpoint.Spec.Addresses)

			if ending == "delete" {
				require.NoError(t, client.Delete(ctx, project))
			} else {
				require.NoError(t, connection.Close())
			}
			require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
				listErr := client.List(pollCtx, &endpoints, ctrl_client.InNamespace(namespace.Name))
				return listErr == nil && len(endpoints.Items) == 0, nil
			}))
			if ending != "delete" {
				waitProjectPhase(t, ctx, client, project, apiv2.ProjectPhaseExited)
				require.NoError(t, client.Delete(ctx, project))
			}
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, project)
		})
	}
}

// Verifies that the ProjectProcess controller keeps the run and its service endpoints while any stream of the main
// (default client session group) session runs, including after its first stream ends, and that the end of its last stream
// ends the run, withdrawing endpoints and refusing new sessions, after which stop does not rewrite the exited outcome.
func TestV2ProjectProcessMainSessionEndsRun(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	namespace := createV2ExecNamespace(t, ctx, client, "v2-project-main-session")
	tool, toolErr := internaltest.GetTestToolPath("delay")
	require.NoError(t, toolErr)
	project := serviceProjectProcess("project", namespace.Name, t.TempDir(), nil, nil)
	project.Spec.DebugAdapter = &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{tool, "--dap-stdio"}}
	require.NoError(t, client.Create(ctx, project))
	waitProjectPhase(t, ctx, client, project, apiv2.ProjectPhaseReady)

	readySessions := func(current *apiv2.ProjectProcess) (running int, ready int) {
		if current.Status.Debug == nil {
			return 0, 0
		}
		for _, session := range current.Status.Debug.Sessions {
			if session.Phase == apiv2.ProjectDebugPhaseRunning {
				running++
				if session.Progress != nil && session.Progress.LaunchSucceeded &&
					len(session.Conditions) == 1 && session.Conditions[0].Status == metav1.ConditionTrue {
					ready++
				}
			}
		}
		return running, ready
	}
	launch := func(ready int) *websocket.Conn {
		connection, connectErr := connectProjectDebug(t, ctx, clientConfig, project)
		require.NoError(t, connectErr)
		t.Cleanup(func() { _ = connection.Close() })
		sendProjectProtocolRequest(t, connection, `{"seq":1,"type":"request","command":"initialize","arguments":{}}`)
		readProjectDebugMessage(t, connection)
		sendProjectProtocolRequest(t, connection, `{"seq":2,"type":"request","command":"launch","arguments":{"noDebug":true}}`)
		readProjectDebugMessage(t, connection)
		waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
			_, readyCount := readySessions(current)
			return readyCount == ready, nil
		})
		return connection
	}
	connections := []*websocket.Conn{launch(1), launch(2), launch(3)}
	var endpoints apiv2.ServiceEndpointList
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		listErr := client.List(pollCtx, &endpoints, ctrl_client.InNamespace(namespace.Name))
		return listErr == nil && len(endpoints.Items) == 1, nil
	}))
	publishedUID := endpoints.Items[0].UID
	requireRunContinues := func(running int) {
		t.Helper()
		current := waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
			runningCount, readyCount := readySessions(current)
			return runningCount == running && readyCount == running, nil
		})
		require.Equal(t, apiv2.ProjectPhaseActive, current.Status.Phase)
		require.NoError(t, client.List(ctx, &endpoints, ctrl_client.InNamespace(namespace.Name)))
		require.Len(t, endpoints.Items, 1, "endpoints must remain while the run continues")
		require.Equal(t, publishedUID, endpoints.Items[0].UID)
	}

	require.NoError(t, connections[2].Close())
	requireRunContinues(2)
	require.NoError(t, connections[0].Close())
	requireRunContinues(1)
	// The main session admits new streams while any of its streams runs, so the run cannot have ended with its first stream.
	connections = append(connections, launch(2))
	sendProjectProtocolRequest(t, connections[1], `{"seq":3,"type":"request","command":"reportProcess","arguments":{"name":"retained"}}`)
	event := readProjectDebugMessage(t, connections[1])
	require.JSONEq(t, `"process"`, string(event["event"]), "remaining streams must continue after the first stream ends")
	readProjectDebugMessage(t, connections[1])
	require.NoError(t, connections[1].Close())
	requireRunContinues(1)

	require.NoError(t, connections[3].Close())
	exited := waitProjectPhase(t, ctx, client, project, apiv2.ProjectPhaseExited)
	require.Equal(t, apiv2.ProjectReasonCompleted, apiv2.ConditionReason(exited.Status.Conditions[0].Reason))
	require.Equal(t, exited.Status.Debug.ClientSession("").FinishedAt, exited.Status.FinishedAt,
		"the run must end with the main session's last stream")
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		listErr := client.List(pollCtx, &endpoints, ctrl_client.InNamespace(namespace.Name))
		return listErr == nil && len(endpoints.Items) == 0, nil
	}))
	_, reconnectErr := connectProjectDebug(t, ctx, clientConfig, project)
	require.Error(t, reconnectErr, "an exited Project must not accept new sessions")

	require.NoError(t, client.Patch(ctx, project, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	settled := waitObjectAssumesStateEx(t, ctx, client, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
		return current.Spec.Stop && len(current.Status.Conditions) != 0 &&
			current.Status.Conditions[0].ObservedGeneration == current.Generation, nil
	})
	require.Equal(t, apiv2.ProjectPhaseExited, settled.Status.Phase)
	require.Equal(t, exited.Status.FinishedAt, settled.Status.FinishedAt)
	require.NoError(t, client.Delete(ctx, project))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, project)
}

// Verifies that the ProjectProcess controller ends a run only when the last stream of the default client
// session group ends while all groups share one tcp-connect-shared adapter: a named group outlives its first stream and admits
// new streams while any of its streams runs, its end leaves the run available, an ended group refuses and does not record
// new streams, a named group's streams continue after the run ends until stop shuts them down, and successfully finished
// sessions, including one whose reported target is still running, are pruned while client session records keep each
// group's outcome, and that stop terminates the shared adapter.
func TestV2ProjectProcessClientSessionGroups(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	apiClient, apiConfig := startProjectAdapterTestEnvironment(t, ctx)
	namespace := createV2ExecNamespace(t, ctx, apiClient, "v2-project-session-groups")
	tool, toolErr := internaltest.GetTestToolPath("delay")
	require.NoError(t, toolErr)
	project := serviceProjectProcess("project", namespace.Name, t.TempDir(), nil, nil)
	project.Spec.DebugAdapter = &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{tool, "--dap-listen", "{{port}}"},
		Mode: apiv2.DebugAdapterModeTCPConnectShared}
	require.NoError(t, apiClient.Create(ctx, project))
	waitProjectPhase(t, ctx, apiClient, project, apiv2.ProjectPhaseReady)

	launch := func(clientSessionID ...string) *websocket.Conn {
		connection, connectErr := connectProjectDebug(t, ctx, apiConfig, project, clientSessionID...)
		require.NoError(t, connectErr)
		t.Cleanup(func() { _ = connection.Close() })
		sendProjectProtocolRequest(t, connection, `{"seq":1,"type":"request","command":"initialize","arguments":{}}`)
		readProjectDebugMessage(t, connection)
		sendProjectProtocolRequest(t, connection, `{"seq":2,"type":"request","command":"launch","arguments":{"noDebug":true}}`)
		readProjectDebugMessage(t, connection)
		return connection
	}
	disconnect := func(connection *websocket.Conn) {
		sendProjectProtocolRequest(t, connection, `{"seq":9,"type":"request","command":"disconnect","arguments":{}}`)
		readProjectDebugMessage(t, connection)
		event := readProjectDebugMessage(t, connection)
		require.JSONEq(t, `"terminated"`, string(event["event"]))
	}
	// groupLaunched reports whether a group is running with exactly the given number of running, launched streams.
	groupLaunched := func(current *apiv2.ProjectProcess, clientSessionID string, streams int) bool {
		record := current.Status.Debug.ClientSession(clientSessionID)
		if record == nil || record.Phase != apiv2.ProjectDebugPhaseRunning {
			return false
		}
		launched := 0
		for _, session := range current.Status.Debug.Sessions {
			if session.ClientSessionID == clientSessionID && session.Phase == apiv2.ProjectDebugPhaseRunning &&
				session.Progress != nil && session.Progress.LaunchSucceeded {
				launched++
			}
		}
		return launched == streams
	}

	tab := launch("tab-1")
	first := waitObjectAssumesStateEx(t, ctx, apiClient, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
		return groupLaunched(current, "tab-1", 1), nil
	})
	_, adapter := sharedProjectAdapter(t, first)
	waitSharedAdapterTracked(t, ctx, apiClient, namespace.Name)
	owner := process.NewOSExecutor(logr.Discard())
	t.Cleanup(owner.Dispose)
	target := startProjectTarget(t, ctx, owner, tool)
	for iteration := range 3 {
		child := launch("tab-1")
		if iteration == 0 {
			reportProjectTarget(t, child, target.Pid)
			waitObjectAssumesStateEx(t, ctx, apiClient, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
				sessions := current.Status.Debug.Sessions
				return len(sessions) == 2 && len(sessions[1].Processes) == 1 &&
					sessions[1].Processes[0].Observation.Phase == apiv2.ProjectDebugProcessRunning, nil
			})
		}
		disconnect(child)
		history := waitObjectAssumesStateEx(t, ctx, apiClient, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
			return len(current.Status.Debug.Sessions) == 1 && len(current.Status.Debug.Executions) == 1, nil
		})
		require.Equal(t, "tab-1", history.Status.Debug.Sessions[0].ClientSessionID)
		require.Equal(t, history.Status.Debug.Sessions[0].ExecutionID, history.Status.Debug.Executions[0].ID,
			"a finished child session must be pruned while its group's remaining stream keeps the shared adapter execution")
		require.Equal(t, apiv2.ProjectPhaseActive, history.Status.Phase)
	}

	survivor := launch("tab-1")
	waitObjectAssumesStateEx(t, ctx, apiClient, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
		return groupLaunched(current, "tab-1", 2), nil
	})
	disconnect(tab)
	waitObjectAssumesStateEx(t, ctx, apiClient, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
		return len(current.Status.Debug.Sessions) == 1 && groupLaunched(current, "tab-1", 1), nil
	})
	late := launch("tab-1")
	sendProjectProtocolRequest(t, survivor, `{"seq":3,"type":"request","command":"reportInitialized","arguments":{}}`)
	event := readProjectDebugMessage(t, survivor)
	require.JSONEq(t, `"initialized"`, string(event["event"]), "the group's remaining streams must continue after its first stream ends")
	readProjectDebugMessage(t, survivor)
	disconnect(survivor)
	disconnect(late)
	tabEnded := waitObjectAssumesStateEx(t, ctx, apiClient, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
		record := current.Status.Debug.ClientSession("tab-1")
		return record != nil && record.Phase == apiv2.ProjectDebugPhaseExited && current.Status.Phase == apiv2.ProjectPhaseReady &&
			len(current.Status.Conditions) != 0 && current.Status.Conditions[0].ObservedGeneration == current.Generation, nil
	})
	require.Empty(t, tabEnded.Status.Debug.Sessions, "ended entries are pruned while the client session record remains")
	_, reconnectErr := connectProjectDebug(t, ctx, apiConfig, project, "tab-1")
	require.Error(t, reconnectErr, "an ended client session group must not accept new streams")
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	require.Empty(t, project.Status.Debug.Sessions, "a rejected stream must not be recorded")

	remaining := launch("tab-2")
	main, attached := launch(), launch()
	waitObjectAssumesStateEx(t, ctx, apiClient, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
		return groupLaunched(current, "", 2) && groupLaunched(current, "tab-2", 1), nil
	})
	disconnect(main)
	waitObjectAssumesStateEx(t, ctx, apiClient, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
		return len(current.Status.Debug.Sessions) == 2 && groupLaunched(current, "", 1) && current.Status.Phase == apiv2.ProjectPhaseActive, nil
	})
	disconnect(attached)
	exited := waitProjectPhase(t, ctx, apiClient, project, apiv2.ProjectPhaseExited)
	require.Equal(t, apiv2.ProjectReasonCompleted, apiv2.ConditionReason(exited.Status.Conditions[0].Reason))
	// The record's finish time is that of the group's last stream, so the run ended with it rather than the first stream.
	require.Equal(t, exited.Status.Debug.ClientSession("").FinishedAt, exited.Status.FinishedAt)
	require.Equal(t, apiv2.ProjectDebugPhaseExited, exited.Status.Debug.ClientSession("tab-1").Phase)
	sendProjectProtocolRequest(t, remaining, `{"seq":3,"type":"request","command":"reportInitialized","arguments":{}}`)
	event = readProjectDebugMessage(t, remaining)
	require.JSONEq(t, `"initialized"`, string(event["event"]), "named group streams must continue after the run ends")
	readProjectDebugMessage(t, remaining)

	require.NoError(t, apiClient.Patch(ctx, project, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	event = readProjectDebugMessage(t, remaining)
	require.JSONEq(t, `"terminated"`, string(event["event"]), "stop must shut down remaining sessions")
	settled := waitObjectAssumesStateEx(t, ctx, apiClient, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
		record := current.Status.Debug.ClientSession("tab-2")
		return record != nil && record.Phase != apiv2.ProjectDebugPhaseRunning && len(current.Status.Conditions) != 0 &&
			current.Status.Conditions[0].ObservedGeneration == current.Generation, nil
	})
	require.Equal(t, apiv2.ProjectPhaseExited, settled.Status.Phase)
	require.Equal(t, exited.Status.FinishedAt, settled.Status.FinishedAt, "stop must not rewrite the exited outcome")
	require.NoError(t, wait.PollUntilContextCancel(ctx, 50*time.Millisecond, true, func(context.Context) (bool, error) {
		return process.IsProcessGoneErr(owner.CheckProcessRunning(adapter)), nil
	}), "stop must terminate the shared adapter")
	require.NoError(t, apiClient.Delete(ctx, project))
	ctrl_testutil.WaitObjectDeleted(t, ctx, apiClient, project)
}

// startProjectAdapterTestEnvironment starts an advanced test environment for a test of Project debug adapter termination.
// The shared environment's PhysicalProcess controller uses the simulated process executor, which cannot adopt the real
// adapter processes the API server launches, so these tests need the real process executor for every controller.
func startProjectAdapterTestEnvironment(t *testing.T, ctx context.Context) (ctrl_client.Client, *clientrest.Config) {
	t.Helper()
	environmentCtx, environmentCancel := context.WithCancel(ctx)
	server, environment, startupErr := StartAdvancedTestEnvironmentWithFlags(environmentCtx, projectTestControllers,
		containertest.UniqueName(t, "project-adapter-environment"), t.TempDir(), ctrl_testutil.ApiServerFlagsNone)
	require.NoError(t, startupErr)
	t.Cleanup(func() {
		shutdownAdvancedTestEnvironment(t, ctx, environmentCancel, server)
		environment.ProcessExecutor.Dispose()
	})
	return server.Client, server.ClientConfig
}

// sharedProjectAdapter returns the identity of the single tcp-connect-shared adapter execution recorded on a Project.
func sharedProjectAdapter(t *testing.T, project *apiv2.ProjectProcess) (string, process.ProcessHandle) {
	t.Helper()
	require.NotNil(t, project.Status.Debug)
	require.Len(t, project.Status.Debug.Executions, 1, "tcp-connect-shared sessions must share one adapter execution")
	execution := project.Status.Debug.Executions[0]
	require.NotNil(t, execution.PID)
	pid, pidErr := process.Int64_ToPidT(*execution.PID)
	require.NoError(t, pidErr)
	return execution.ID, process.NewHandle(pid, execution.IdentityTimestamp.Time)
}

// Verifies that the API server keeps a ProjectProcess's tcp-connect-shared adapter running after its last stream ends
// and after the run ends, reusing it for new client session groups, and that the ProjectProcess controller terminates
// it on stop only after the remaining sessions were shut down, without rewriting the exited outcome.
func TestV2ProjectProcessRetainsSharedAdapterUntilStop(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	apiClient, apiConfig := startProjectAdapterTestEnvironment(t, ctx)
	namespace := createV2ExecNamespace(t, ctx, apiClient, "v2-project-retained-adapter")
	tool, toolErr := internaltest.GetTestToolPath("delay")
	require.NoError(t, toolErr)
	observer := process.NewOSExecutor(logr.Discard())
	t.Cleanup(observer.Dispose)
	project := serviceProjectProcess("project", namespace.Name, t.TempDir(), nil, nil)
	project.Spec.DebugAdapter = &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{tool, "--dap-listen", "{{port}}"},
		Mode: apiv2.DebugAdapterModeTCPConnectShared}
	require.NoError(t, apiClient.Create(ctx, project))
	waitProjectPhase(t, ctx, apiClient, project, apiv2.ProjectPhaseReady)
	launch := func(clientSessionID ...string) *websocket.Conn {
		connection, connectErr := connectProjectDebug(t, ctx, apiConfig, project, clientSessionID...)
		require.NoError(t, connectErr)
		t.Cleanup(func() { _ = connection.Close() })
		sendProjectProtocolRequest(t, connection, `{"seq":1,"type":"request","command":"initialize","arguments":{}}`)
		readProjectDebugMessage(t, connection)
		return connection
	}
	disconnect := func(connection *websocket.Conn) {
		sendProjectProtocolRequest(t, connection, `{"seq":9,"type":"request","command":"disconnect","arguments":{}}`)
		readProjectDebugMessage(t, connection)
		event := readProjectDebugMessage(t, connection)
		require.JSONEq(t, `"terminated"`, string(event["event"]))
	}
	groupEnded := func(current *apiv2.ProjectProcess, clientSessionID string) bool {
		record := current.Status.Debug.ClientSession(clientSessionID)
		return record != nil && record.Phase != apiv2.ProjectDebugPhaseRunning
	}

	first := launch("tab-1")
	waitSharedAdapterTracked(t, ctx, apiClient, namespace.Name)
	disconnect(first)
	idle := waitObjectAssumesStateEx(t, ctx, apiClient, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
		return groupEnded(current, "tab-1") && !projectDebugSessionsPresent(current), nil
	})
	executionID, adapter := sharedProjectAdapter(t, idle)
	require.Equal(t, apiv2.ProjectDebugPhaseRunning, idle.Status.Debug.Executions[0].Phase)
	require.NoError(t, observer.CheckProcessRunning(adapter), "an idle shared adapter must not be stopped")

	// A reloaded page reconnects as a new client session group to the same adapter.
	reloaded := launch("tab-2")
	main := launch()
	shared := waitObjectAssumesStateEx(t, ctx, apiClient, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
		return len(current.Status.Debug.Sessions) == 2 && current.Status.Debug.Sessions[1].ExecutionID != "", nil
	})
	reusedID, _ := sharedProjectAdapter(t, shared)
	require.Equal(t, executionID, reusedID, "a new stream must reuse the idle adapter rather than launch another")
	for _, session := range shared.Status.Debug.Sessions {
		require.Equal(t, executionID, session.ExecutionID)
	}

	disconnect(main)
	exited := waitProjectPhase(t, ctx, apiClient, project, apiv2.ProjectPhaseExited)
	require.NoError(t, observer.CheckProcessRunning(adapter), "the end of the run must not stop the shared adapter")
	sendProjectProtocolRequest(t, reloaded, `{"seq":3,"type":"request","command":"reportInitialized","arguments":{}}`)
	event := readProjectDebugMessage(t, reloaded)
	require.JSONEq(t, `"initialized"`, string(event["event"]), "named group streams must keep using the adapter after the run ends")
	readProjectDebugMessage(t, reloaded)

	require.NoError(t, apiClient.Patch(ctx, project, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	event = readProjectDebugMessage(t, reloaded)
	require.JSONEq(t, `"terminated"`, string(event["event"]), "stop must shut down remaining sessions before the adapter")
	require.NoError(t, wait.PollUntilContextCancel(ctx, 50*time.Millisecond, true, func(context.Context) (bool, error) {
		return process.IsProcessGoneErr(observer.CheckProcessRunning(adapter)), nil
	}))
	stopped := waitObjectAssumesStateEx(t, ctx, apiClient, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
		return len(current.Status.Debug.Executions) == 0 || current.Status.Debug.Executions[0].Phase != apiv2.ProjectDebugPhaseRunning, nil
	})
	require.Equal(t, apiv2.ProjectPhaseExited, stopped.Status.Phase)
	require.Equal(t, exited.Status.FinishedAt, stopped.Status.FinishedAt, "stop must not rewrite the exited outcome")
	require.NoError(t, apiClient.Delete(ctx, project))
	ctrl_testutil.WaitObjectDeleted(t, ctx, apiClient, project)
}

// Verifies that the ProjectProcess controller tracks a registered tcp-connect-shared adapter with an owned PhysicalProcess
// and, through it, terminates the idle adapter before it reports Stopped on stop or releases the Project on deletion,
// removing the PhysicalProcess once the adapter has exited.
func TestV2ProjectProcessTerminatesIdleAdapter(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name   string
		delete bool
	}{
		{name: "stop"},
		{name: "delete", delete: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			t.Cleanup(cancel)
			apiClient, apiConfig := startProjectAdapterTestEnvironment(t, ctx)
			namespace := createV2ExecNamespace(t, ctx, apiClient, "v2-project-idle-adapter-"+scenario.name)
			tool, toolErr := internaltest.GetTestToolPath("delay")
			require.NoError(t, toolErr)
			observer := process.NewOSExecutor(logr.Discard())
			t.Cleanup(observer.Dispose)
			project := serviceProjectProcess("project", namespace.Name, t.TempDir(), nil, nil)
			project.Spec.DebugAdapter = &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{tool, "--dap-listen", "{{port}}"},
				Mode: apiv2.DebugAdapterModeTCPConnectShared}
			require.NoError(t, apiClient.Create(ctx, project))
			waitProjectPhase(t, ctx, apiClient, project, apiv2.ProjectPhaseReady)
			connection, connectErr := connectProjectDebug(t, ctx, apiConfig, project, "tab")
			require.NoError(t, connectErr)
			t.Cleanup(func() { _ = connection.Close() })
			waitSharedAdapterTracked(t, ctx, apiClient, namespace.Name)
			sendProjectProtocolRequest(t, connection, `{"seq":1,"type":"request","command":"disconnect","arguments":{}}`)
			readProjectDebugMessage(t, connection)
			idle := waitObjectAssumesStateEx(t, ctx, apiClient, project.NamespacedName(), func(current *apiv2.ProjectProcess) (bool, error) {
				record := current.Status.Debug.ClientSession("tab")
				return record != nil && record.Phase != apiv2.ProjectDebugPhaseRunning, nil
			})
			_, adapter := sharedProjectAdapter(t, idle)
			require.NoError(t, observer.CheckProcessRunning(adapter))
			// The adapter is tracked from its registration, before any stop, so stop and deletion do not create resources.
			trackers := waitObjectsAssumeTrackingState(t, ctx, apiClient, namespace.Name, func(trackers []apiv2.PhysicalProcess) bool {
				return len(trackers) == 1
			})
			require.True(t, metav1.IsControlledBy(&trackers[0], idle))
			require.Equal(t, int64(adapter.Pid), *trackers[0].Spec.PID)
			require.False(t, trackers[0].Spec.Stop)

			if scenario.delete {
				require.NoError(t, apiClient.Delete(ctx, project))
				ctrl_testutil.WaitObjectDeleted(t, ctx, apiClient, project)
			} else {
				require.NoError(t, apiClient.Patch(ctx, project, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
				waitProjectPhase(t, ctx, apiClient, project, apiv2.ProjectPhaseStopped)
			}
			require.True(t, process.IsProcessGoneErr(observer.CheckProcessRunning(adapter)),
				"the adapter must be terminated before the Project finishes stopping or is released")
			waitObjectsAssumeTrackingState(t, ctx, apiClient, namespace.Name, func(trackers []apiv2.PhysicalProcess) bool {
				return len(trackers) == 0
			})
		})
	}
}

// containerAdapterScriptName names the adapter script that writeContainerAdapterScript writes into the adapter directory.
const containerAdapterScriptName = "adapter.sh"

// containerAdapterScript is the container path of the adapter script installed from the adapter directory.
const containerAdapterScript = apiv2.DefaultContainerDebugAdapterDirectory + "/" + containerAdapterScriptName

// writeContainerAdapterScript writes an adapter directory whose adapter script runs command with the adapter's arguments,
// so real-runtime tests provide their adapter through the adapter directory as Projects do. Execute permission comes
// from ExecutableFiles.
func writeContainerAdapterScript(t *testing.T, command string) string {
	t.Helper()
	directory := t.TempDir()
	script := []byte("#!/bin/sh\nexec " + command + " \"$@\"\n")
	require.NoError(t, usvc_io.WriteFile(filepath.Join(directory, containerAdapterScriptName), script, 0600))
	return directory
}

// waitSharedAdapterTracked waits until the Project tracks its shared adapter through a PhysicalProcess that adopted the
// adapter process, which the API server requires before it retains the idle adapter after its last stream ends.
func waitSharedAdapterTracked(t *testing.T, ctx context.Context, apiClient ctrl_client.Client, namespace string) {
	t.Helper()
	waitObjectsAssumeTrackingState(t, ctx, apiClient, namespace, func(trackers []apiv2.PhysicalProcess) bool {
		return len(trackers) == 1 && trackers[0].Status.Phase == apiv2.PhysicalProcessPhaseRunning
	})
}

// waitObjectsAssumeTrackingState waits until the PhysicalProcesses in a namespace satisfy the condition and returns them.
func waitObjectsAssumeTrackingState(
	t *testing.T, ctx context.Context, apiClient ctrl_client.Client, namespace string, condition func([]apiv2.PhysicalProcess) bool,
) []apiv2.PhysicalProcess {
	t.Helper()
	var trackers apiv2.PhysicalProcessList
	require.NoError(t, wait.PollUntilContextCancel(ctx, 50*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
		if listErr := apiClient.List(pollCtx, &trackers, ctrl_client.InNamespace(namespace)); listErr != nil {
			return false, listErr
		}
		return condition(trackers.Items), nil
	}))
	return trackers.Items
}

// projectDebugSessionsPresent reports whether any debug session entry is still pending or running.
func projectDebugSessionsPresent(project *apiv2.ProjectProcess) bool {
	if project.Status.Debug == nil {
		return false
	}
	for _, session := range project.Status.Debug.Sessions {
		if session.Phase == apiv2.ProjectDebugPhasePending || session.Phase == apiv2.ProjectDebugPhaseRunning {
			return true
		}
	}
	return false
}

// connectProjectDebug opens a debug stream, naming the optional client session group.
func connectProjectDebug(
	t *testing.T, ctx context.Context, config *clientrest.Config, project apiv2.ProjectObject, clientSessionID ...string,
) (*websocket.Conn, error) {
	t.Helper()
	transport, holder, transportErr := clientwebsocket.RoundTripperFor(config)
	if transportErr != nil {
		return nil, transportErr
	}
	plural := "projectprocesses"
	if _, container := project.(*apiv2.ProjectContainer); container {
		plural = "projectcontainers"
	}
	location := config.Host + "/apis/" + apiv2.GroupVersion.String() + "/namespaces/" + project.GetNamespace() + "/" + plural + "/" + project.GetName() + "/debug"
	if len(clientSessionID) != 0 {
		location += "?" + url.Values{"clientSessionID": clientSessionID}.Encode()
	}
	request, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if requestErr != nil {
		return nil, requestErr
	}
	if token := os.Getenv(projectdebug.DCP_DEBUG_SESSION_TOKEN); token != "" {
		request.Header.Set("X-DCP-Debug-Session-Token", token)
	}
	connection, connectionErr := clientwebsocket.Negotiate(transport, holder, request, "dap")
	if connectionErr == nil {
		if deadline, exists := ctx.Deadline(); exists {
			if deadlineErr := connection.SetReadDeadline(deadline); deadlineErr != nil {
				_ = connection.Close()
				return nil, deadlineErr
			}
		}
	}
	return connection, connectionErr
}
