/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package projectdebug

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"sync"
	"testing"
	"time"

	tiltapiserver "github.com/tilt-dev/tilt-apiserver/pkg/server/apiserver"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/dap"
	"github.com/microsoft/dcp/internal/dcppaths"
	internaltest "github.com/microsoft/dcp/internal/testutil"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that network adapter buffering fails independently of downstream reads on overflow,
// joins its reader on close, and preserves ordinary buffered output through EOF.
func TestProjectDebugNetworkOutputBuffer(t *testing.T) {
	for _, overflow := range []bool{false, true} {
		t.Run(fmt.Sprint(overflow), func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, 0)
			defer cancel()
			source, upstream := net.Pipe()
			transport := bufferProjectDebugTransport(&projectDebugTransport{
				Reader: source, Writer: source, close: source.Close,
			})
			defer transport.Close()
			defer upstream.Close()
			stopCancellation := context.AfterFunc(ctx, func() { _ = transport.Close() })
			defer stopCancellation()
			written := make(chan error, 1)
			go func() {
				if overflow {
					chunk := bytes.Repeat([]byte("x"), 64*1024)
					for total := 0; total <= projectDebugOutputLimit; total += len(chunk) {
						if _, writeErr := upstream.Write(chunk); writeErr != nil {
							written <- writeErr
							return
						}
					}
					written <- nil
				} else {
					_, writeErr := upstream.Write([]byte("final output"))
					_ = upstream.Close()
					written <- writeErr
				}
			}()
			if overflow {
				select {
				case <-transport.failure.Done():
					require.ErrorIs(t, context.Cause(transport.failure), usvc_io.ErrBufferFull)
				case <-ctx.Done():
					t.Fatal("network buffer overflow did not signal session failure")
				}
				require.NoError(t, transport.Close())
				<-written
			} else {
				payload, readErr := io.ReadAll(transport)
				require.NoError(t, readErr)
				require.Equal(t, "final output", string(payload))
				require.NoError(t, <-written)
				require.NoError(t, transport.Close())
				require.NoError(t, transport.failure.Err())
			}
		})
	}
}

type blockedDebugForwardingWriter struct {
	entered chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func (writer *blockedDebugForwardingWriter) Write([]byte) (int, error) {
	writer.once.Do(func() { close(writer.entered) })
	<-writer.closed
	return 0, io.ErrClosedPipe
}

// Verifies that the common stdio/TCP buffer bounds blocked final-output forwarding on upstream
// EOF even while the adapter execution remains live.
func TestProjectDebugConnectionEOFFinishesBlockedSession(t *testing.T) {
	t.Parallel()
	for _, stdio := range []bool{false, true} {
		t.Run(fmt.Sprintf("stdio=%t", stdio), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, 0)
			defer cancel()
			var source io.ReadCloser
			var upstream io.WriteCloser
			if stdio {
				source, upstream = io.Pipe()
			} else {
				source, upstream = net.Pipe()
			}
			transport := bufferProjectDebugTransport(&projectDebugTransport{
				Reader: source, Writer: io.Discard, close: source.Close,
			})
			defer transport.Close()
			defer upstream.Close()
			executionDone := make(chan struct{})
			input, inputWriter := io.Pipe()
			defer inputWriter.Close()
			blocked := &blockedDebugForwardingWriter{entered: make(chan struct{}), closed: make(chan struct{})}
			client := &projectDebugTransport{Reader: input, Writer: blocked, close: func() error {
				close(blocked.closed)
				return input.Close()
			}}
			defer client.Close()
			completed := make(chan error, 1)
			go func() {
				completed <- dap.Bridge(ctx,
					&debugDAPTransport{reader: bufio.NewReader(client), writer: client, close: client.Close},
					&debugDAPTransport{reader: bufio.NewReader(transport), writer: transport, close: transport.Close},
					executionDone, transport.readDone, apiv2.ProjectDebugShutdownGrace, nil, nil, nil)
			}()
			require.NoError(t, dap.WriteMessage(upstream, dap.Message{
				"seq": json.RawMessage("1"), "type": json.RawMessage(`"event"`),
				"event": json.RawMessage(`"terminated"`),
			}))
			select {
			case <-blocked.entered:
			case <-ctx.Done():
				t.Fatal("final output did not reach blocked client")
			}
			require.NoError(t, upstream.Close())
			select {
			case bridgeErr := <-completed:
				require.ErrorContains(t, bridgeErr, "output drain timed out")
			case <-ctx.Done():
				t.Fatal("connection EOF left final output blocked")
			}
			select {
			case <-executionDone:
				t.Fatal("session completion ended its shared execution")
			default:
			}
		})
	}
}

// Verifies that host and container-exec output allows independent completion under backpressure,
// and that overflow fails a blocked session and permits execution cleanup without client reads.
// The childless echo fixture may exit during tree enumeration; its captured identity must still be gone.
func TestProjectDebugCompletionDoesNotWaitForForwarding(t *testing.T) {
	// Windows host adapters stop through dcp stop-process-tree, so the test build of dcp must be resolvable.
	dcppaths.EnableTestPathProbing()
	for _, placement := range []string{"host", "container"} {
		for _, overflow := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/overflow=%t", placement, overflow), func(t *testing.T) {
				t.Setenv("DCP_DISABLE_MONITOR_PROCESS", "true")
				ctx, cancel := testutil.GetTestContext(t, 0)
				t.Cleanup(cancel)
				var containerStatusWriter *projectDebugStatusWriter
				apiClient, statusWriter := startProjectDebugStatusServer(t, ctx, func(_ *tiltapiserver.Config, writer *projectDebugStatusWriter) {
					if _, isContainer := writer.prototype.(*apiv2.ProjectContainer); isContainer {
						containerStatusWriter = writer
					}
				})
				executor := process.NewOSExecutor(logr.Discard())
				t.Cleanup(executor.Dispose)
				tool, toolErr := internaltest.GetTestToolPath("delay")
				require.NoError(t, toolErr)
				adapterConfig := apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{tool, "--dap-stdio"}}
				if overflow {
					adapterConfig.Args[1] = "--echo-stdio"
				}
				meta := metav1.ObjectMeta{Name: "project", Namespace: "blocked-forwarding"}
				common := apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}
				var project apiv2.ProjectObject = &apiv2.ProjectProcess{ObjectMeta: meta, Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: common,
					Process: apiv2.ProjectProcessTemplate{LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "unused"}}, DebugAdapter: &adapterConfig}}
				if placement == "container" {
					statusWriter = containerStatusWriter
					project = &apiv2.ProjectContainer{ObjectMeta: meta, Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: common,
						Container:    apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{ImageRef: "unused"}},
						DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: adapterConfig}}}
				}
				require.NoError(t, apiClient.Create(ctx, project))
				debugRuntime := newProjectDebugRuntime(ctx, executor, statusWriter, logr.Discard())
				var adapterHandle process.ProcessHandle
				if placement == "container" {
					containerProject := project.(*apiv2.ProjectContainer)
					containerProject.Status.ContainerID, containerProject.Status.ContainerRuntime = "native-cli-target", "native-cli-runtime"
					require.NoError(t, apiClient.Status().Update(ctx, project))
					containerExec := &containerAdapterExecutor{run: func(execCtx context.Context, options containers.ExecContainerOptions) (<-chan int32, error) {
						require.IsType(t, detachedOutputWriter{}, options.StdOutStream)
						cmd := exec.Command(options.Command, options.Args...)
						cmd.Stdin, cmd.Stdout, cmd.Stderr = options.StdInStream, options.StdOutStream, options.StdErrStream
						exits := make(chan int32, 1)
						handle, startWait, startErr := executor.StartProcess(execCtx, cmd, process.ProcessExitHandlerFunc(func(_ process.Pid_t, code int32, _ error) {
							exits <- code
							close(exits)
						}), process.CreationFlagEnsureKillOnDispose, nil)
						if startErr != nil {
							return nil, startErr
						}
						adapterHandle = handle
						startWait()
						return exits, nil
					}}
					debugRuntime.findContainerRuntime = func(string) (containerAdapterRuntime, error) {
						return containerExec, nil
					}
				}
				execution, adapterStream, launchErr := debugRuntime.launch(ctx, project, apiv2.DebugAdapterModeStdio)
				require.NoError(t, launchErr)
				// As in serving, a session references the execution, so its completion stays in debug history.
				_, sessionErr := statusWriter.update(ctx, project.NamespacedName(), project.GetUID(), nil,
					&apiv2.ProjectDebugSessionStatus{ID: "session", ExecutionID: execution.status.ID, Phase: apiv2.ProjectDebugPhaseRunning})
				require.NoError(t, sessionErr)
				adapterStream = bufferProjectDebugTransport(adapterStream)
				if placement == "host" {
					adapterHandle = execution.handle
				}
				t.Cleanup(func() {
					require.NoError(t, adapterStream.Close())
					stopErr := execution.stop()
					if overflow && errors.Is(stopErr, process.ErrIncompleteProcessTree) {
						require.True(t, process.IsProcessGoneErr(executor.CheckProcessRunning(adapterHandle)))
					} else {
						require.NoError(t, stopErr)
					}
				})
				input, inputWriter := io.Pipe()
				defer inputWriter.Close()
				blocked := &blockedDebugForwardingWriter{entered: make(chan struct{}), closed: make(chan struct{})}
				clientStream := &projectDebugTransport{Reader: input, Writer: blocked, close: func() error {
					close(blocked.closed)
					return input.Close()
				}}
				client := &debugDAPTransport{reader: bufio.NewReader(input), writer: blocked, close: clientStream.Close}
				adapter := &debugDAPTransport{reader: bufio.NewReader(adapterStream.Reader), writer: adapterStream.Writer, close: adapterStream.Close}
				completed := make(chan error, 1)
				bridgeCtx, cancelBridge := context.WithCancelCause(ctx)
				defer cancelBridge(nil)
				stopOutputFailure := context.AfterFunc(adapterStream.failure, func() {
					cancelBridge(context.Cause(adapterStream.failure))
				})
				defer stopOutputFailure()
				go func() {
					defer close(completed)
					completed <- dap.Bridge(bridgeCtx, client, adapter, execution.done, adapterStream.readDone, apiv2.ProjectDebugShutdownGrace, nil, nil, nil)
				}()
				t.Cleanup(func() {
					_ = clientStream.Close()
					_ = adapterStream.Close()
					cancel()
					<-completed
				})
				require.NoError(t, dap.WriteMessage(inputWriter, dap.Message{
					"seq": json.RawMessage("1"), "type": json.RawMessage(`"request"`), "command": json.RawMessage(`"reportProcess"`),
					"arguments": json.RawMessage(`{"isLocalProcess":false}`),
				}))
				select {
				case <-blocked.entered:
				case <-ctx.Done():
					t.Fatal("adapter output did not reach the blocked forwarder")
				}
				if overflow {
					floodDone := make(chan struct{})
					payload, encodeErr := json.Marshal(string(bytes.Repeat([]byte("x"), 64*1024)))
					require.NoError(t, encodeErr)
					go func() {
						defer close(floodDone)
						for sequence := int64(2); ; sequence++ {
							message := dap.Message{
								"type": json.RawMessage(`"event"`), "event": json.RawMessage(`"output"`),
								"body": payload,
							}
							message["seq"] = json.RawMessage(fmt.Sprint(sequence))
							if floodErr := dap.WriteMessage(inputWriter, message); floodErr != nil {
								return
							}
						}
					}()
					select {
					case bridgeErr := <-completed:
						require.ErrorIs(t, bridgeErr, dap.ErrQueueOverflow)
					case <-ctx.Done():
						t.Fatal("overflow did not release blocked forwarding")
					}
					require.NoError(t, inputWriter.Close())
					<-floodDone
					require.NoError(t, adapterStream.Close())
					stopErr := execution.stop()
					if errors.Is(stopErr, process.ErrIncompleteProcessTree) {
						require.True(t, process.IsProcessGoneErr(executor.CheckProcessRunning(adapterHandle)))
					} else {
						require.NoError(t, stopErr)
					}
					require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
						return process.IsProcessGoneErr(executor.CheckProcessRunning(adapterHandle)), nil
					}))
					return
				}
				require.NoError(t, dap.WriteMessage(inputWriter, dap.Message{
					"seq": json.RawMessage("2"), "type": json.RawMessage(`"request"`), "command": json.RawMessage(`"disconnect"`),
					"arguments": json.RawMessage(`{}`),
				}))
				require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
					return process.IsProcessGoneErr(executor.CheckProcessRunning(adapterHandle)), nil
				}))
				select {
				case bridgeErr := <-completed:
					require.ErrorContains(t, bridgeErr, "output drain timed out")
				case <-ctx.Done():
					t.Fatal("process exit did not release blocked forwarding")
				}
				require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
				require.Equal(t, apiv2.ProjectDebugPhaseExited, project.GetProjectStatus().Debug.Executions[0].Phase)
				require.NotNil(t, project.GetProjectStatus().Debug.Executions[0].ExitCode)
				require.Zero(t, *project.GetProjectStatus().Debug.Executions[0].ExitCode)
			})
		}
	}
}

// Verifies that host and container stdio adapters which write after their session stopped reading are recorded as
// Exited with their exit code, instead of failing on the closed output pipe.
func TestProjectDebugAdapterOutputAfterDetach(t *testing.T) {
	for _, placement := range []string{"host", "container"} {
		t.Run(placement, func(t *testing.T) {
			t.Setenv("DCP_DISABLE_MONITOR_PROCESS", "true")
			ctx, cancel := testutil.GetTestContext(t, 0)
			t.Cleanup(cancel)
			var containerStatusWriter *projectDebugStatusWriter
			apiClient, statusWriter := startProjectDebugStatusServer(t, ctx, func(_ *tiltapiserver.Config, writer *projectDebugStatusWriter) {
				if _, isContainer := writer.prototype.(*apiv2.ProjectContainer); isContainer {
					containerStatusWriter = writer
				}
			})
			executor := process.NewOSExecutor(logr.Discard())
			t.Cleanup(executor.Dispose)
			tool, toolErr := internaltest.GetTestToolPath("delay")
			require.NoError(t, toolErr)
			adapterConfig := apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{tool, "--dap-stdio"}}
			meta := metav1.ObjectMeta{Name: "project", Namespace: "detached-output"}
			common := apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}
			var project apiv2.ProjectObject = &apiv2.ProjectProcess{ObjectMeta: meta, Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: common,
				Process: apiv2.ProjectProcessTemplate{LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "unused"}}, DebugAdapter: &adapterConfig}}
			if placement == "container" {
				statusWriter = containerStatusWriter
				project = &apiv2.ProjectContainer{ObjectMeta: meta, Spec: apiv2.ProjectContainerSpec{ProjectCommonSpec: common,
					Container:    apiv2.ProjectContainerTemplate{LogicalContainerConfig: apiv2.LogicalContainerConfig{ImageRef: "unused"}},
					DebugAdapter: &apiv2.ContainerDebugAdapterConfig{DebugAdapterConfig: adapterConfig}}}
			}
			require.NoError(t, apiClient.Create(ctx, project))
			debugRuntime := newProjectDebugRuntime(ctx, executor, statusWriter, logr.Discard())
			if placement == "container" {
				containerProject := project.(*apiv2.ProjectContainer)
				containerProject.Status.ContainerID, containerProject.Status.ContainerRuntime = "native-cli-target", "native-cli-runtime"
				require.NoError(t, apiClient.Status().Update(ctx, project))
				containerExec := &containerAdapterExecutor{run: func(execCtx context.Context, options containers.ExecContainerOptions) (<-chan int32, error) {
					cmd := exec.Command(options.Command, options.Args...)
					cmd.Stdin, cmd.Stdout, cmd.Stderr = options.StdInStream, options.StdOutStream, options.StdErrStream
					exits := make(chan int32, 1)
					_, startWait, startErr := executor.StartProcess(execCtx, cmd, process.ProcessExitHandlerFunc(func(_ process.Pid_t, code int32, _ error) {
						exits <- code
						close(exits)
					}), process.CreationFlagEnsureKillOnDispose, nil)
					if startErr != nil {
						return nil, startErr
					}
					startWait()
					return exits, nil
				}}
				debugRuntime.findContainerRuntime = func(string) (containerAdapterRuntime, error) {
					return containerExec, nil
				}
			}
			execution, adapterStream, launchErr := debugRuntime.launch(ctx, project, apiv2.DebugAdapterModeStdio)
			require.NoError(t, launchErr)

			// The adapter answers disconnect only after the session has stopped reading its output.
			require.NoError(t, dap.WriteMessage(adapterStream.Writer, dap.Message{
				"seq": json.RawMessage("1"), "type": json.RawMessage(`"request"`), "command": json.RawMessage(`"disconnect"`),
			}))
			require.NoError(t, adapterStream.Close())
			select {
			case <-execution.done:
			case <-ctx.Done():
				t.Fatal("adapter did not exit after disconnect")
			}
			require.NoError(t, execution.stop())

			execution.statusMu.Lock()
			status := execution.status.DeepCopy()
			execution.statusMu.Unlock()
			require.Equal(t, apiv2.ProjectDebugPhaseExited, status.Phase)
			require.NotNil(t, status.ExitCode)
			require.Equal(t, int32(0), *status.ExitCode)
		})
	}
}
