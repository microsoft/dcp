/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package projectdebug

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/dap"
	internaltest "github.com/microsoft/dcp/internal/testutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that process registration deduplicates captured identities across API precision loss, preserves PID reuse,
// merges repeated reports without a captured identity, isolates controller observations from session completion,
// and accepts late reports during stop.
func TestProjectDebugProcessFieldOwnership(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, writer := startProjectDebugStatusServer(t, ctx)
	project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "process-ownership"},
		Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Process: apiv2.ProjectProcessTemplate{
			LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "unused"},
		}, DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}
	require.NoError(t, apiClient.Create(ctx, project))
	session := &apiv2.ProjectDebugSessionStatus{ID: "session", Phase: apiv2.ProjectDebugPhaseRunning}
	_, sessionErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, session)
	require.NoError(t, sessionErr)
	// A connected session is its group's primary, which history pruning retains after completion.
	_, progressErr := writer.updateProgress(ctx, project.NamespacedName(), project.UID, session.ID,
		&apiv2.ProjectDebugSessionProgress{Phase: apiv2.ProjectDebugConnectionConnected, StreamsConnected: true})
	require.NoError(t, progressErr)
	unconfirmed, unconfirmedErr := writer.registerProcess(ctx, project.NamespacedName(), project.UID, session.ID, nil)
	require.NoError(t, unconfirmedErr)
	require.True(t, unconfirmed.GetProjectStatus().Debug.Sessions[0].ProcessTrackingUnconfirmed)
	pid := int64(123)
	first := &apiv2.ProjectDebugProcessStatus{ID: "first", PID: &pid,
		IdentityTimestamp: metav1.NewMicroTime(time.Unix(1_700_000_000, 123_456_789)), Name: "target"}
	registered, registrationErr := writer.registerProcess(ctx, project.NamespacedName(), project.UID, session.ID, first)
	require.NoError(t, registrationErr)
	require.False(t, registered.GetProjectStatus().Debug.Sessions[0].ProcessTrackingUnconfirmed)
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), registered))
	require.False(t, registered.GetProjectStatus().Debug.Sessions[0].Processes[0].IdentityTimestamp.Equal(&first.IdentityTimestamp))
	duplicate := first.DeepCopy()
	duplicate.ID = "duplicate"
	deduplicated, duplicateErr := writer.registerProcess(ctx, project.NamespacedName(), project.UID, session.ID, duplicate)
	require.NoError(t, duplicateErr)
	require.Len(t, deduplicated.GetProjectStatus().Debug.Sessions[0].Processes, 1)
	reused := first.DeepCopy()
	reused.ID = "reused"
	reused.IdentityTimestamp = metav1.NewMicroTime(first.IdentityTimestamp.Add(3 * time.Microsecond))
	registered, registrationErr = writer.registerProcess(ctx, project.NamespacedName(), project.UID, session.ID, reused)
	require.NoError(t, registrationErr)
	require.Len(t, registered.GetProjectStatus().Debug.Sessions[0].Processes, 2)
	registered.GetProjectStatus().Debug.Sessions[0].Processes[0].Name = "forged"
	registered.GetProjectStatus().Debug.Sessions[0].Processes[0].Observation = apiv2.ProjectDebugProcessObservation{Phase: apiv2.ProjectDebugProcessRunning}
	require.NoError(t, apiClient.Status().Update(ctx, registered))
	session.Phase = apiv2.ProjectDebugPhaseExited
	completed, completionErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, session)
	require.NoError(t, completionErr)
	require.Len(t, completed.GetProjectStatus().Debug.Sessions[0].Processes, 2)
	require.Equal(t, "target", completed.GetProjectStatus().Debug.Sessions[0].Processes[0].Name)
	require.Equal(t, apiv2.ProjectDebugProcessRunning, completed.GetProjectStatus().Debug.Sessions[0].Processes[0].Observation.Phase)
	completed.GetProjectSpec().Stop = true
	require.NoError(t, apiClient.Update(ctx, completed))
	late := &apiv2.ProjectDebugProcessStatus{ID: "late", TrackingError: "local PID unavailable"}
	stopping, stoppingErr := writer.registerProcess(ctx, project.NamespacedName(), project.UID, session.ID, late)
	require.NoError(t, stoppingErr)
	require.Len(t, stopping.GetProjectStatus().Debug.Sessions[0].Processes, 3)
	require.True(t, stopping.GetProjectStatus().Debug.Sessions[0].ProcessTrackingUnconfirmed)
	repeated := late.DeepCopy()
	repeated.ID = "late-repeated"
	merged, mergeErr := writer.registerProcess(ctx, project.NamespacedName(), project.UID, session.ID, repeated)
	require.NoError(t, mergeErr)
	require.Len(t, merged.GetProjectStatus().Debug.Sessions[0].Processes, 3)
	containerTarget := &apiv2.ProjectDebugProcessStatus{ID: "container", PID: &pid, ContainerID: "container-id", Name: "target",
		TrackingError: "Container-scoped target identity and liveness are unconfirmed."}
	for _, id := range []string{"container", "container-repeated"} {
		containerTarget.ID = id
		_, containerErr := writer.registerProcess(ctx, project.NamespacedName(), project.UID, session.ID, containerTarget)
		require.NoError(t, containerErr)
	}
	otherPID := pid + 1
	containerTarget.ID, containerTarget.PID = "container-other", &otherPID
	distinct, distinctErr := writer.registerProcess(ctx, project.NamespacedName(), project.UID, session.ID, containerTarget)
	require.NoError(t, distinctErr)
	require.Len(t, distinct.GetProjectStatus().Debug.Sessions[0].Processes, 5)
	_, wrongUIDErr := writer.registerProcess(ctx, project.NamespacedName(), "replacement-uid", session.ID, late)
	require.True(t, apierrors.IsConflict(wrongUIDErr))
}

// Verifies that failed process registration never stops reported targets, regardless of the adapter's start method.
func TestProjectDebugRegistrationFailurePreservesTargets(t *testing.T) {
	for _, method := range []string{"", "launch", "attach", "attachForSuspendedLaunch"} {
		t.Run(method, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, 0)
			defer cancel()
			apiClient, writer := startProjectDebugStatusServer(t, ctx)
			project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "registration-failure"},
				Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Process: apiv2.ProjectProcessTemplate{
					LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "unused"},
				}, DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}
			require.NoError(t, apiClient.Create(ctx, project))
			session := &apiv2.ProjectDebugSessionStatus{ID: "session", Phase: apiv2.ProjectDebugPhaseRunning}
			_, sessionErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, session)
			require.NoError(t, sessionErr)
			executor := internaltest.NewTestProcessExecutor(ctx)
			defer executor.Dispose()
			handle, startWait, startErr := executor.StartProcess(ctx, exec.Command("reported-target"), nil, 0, nil)
			require.NoError(t, startErr)
			startWait()
			debugRuntime := newProjectDebugRuntime(ctx, executor, writer, logr.Discard())
			project.UID = "stale-project-uid"
			var message dap.Message
			require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(
				`{"type":"event","event":"process","body":{"systemProcessId":%d,"startMethod":%q}}`, handle.Pid, method)), &message))
			publication, observationErr := debugRuntime.observeProcessMessage(project, session.ID, message)
			require.NoError(t, observationErr)
			require.True(t, apierrors.IsConflict(publication()))
			require.NoError(t, executor.CheckProcessRunning(handle))
		})
	}
}

// Verifies that process events capture all local targets before forwarding, publish them to session status,
// deduplicate repeated events and retain unconfirmed remote/missing identities without failing a live debug session.
func TestProjectDebugServingProcessEvents(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, config, executor := startDebugServingTest(t, ctx)
	project := createDebugServingProject(t, ctx, apiClient, apiv2.DebugAdapterModeStdio, "stdio")
	connection, connectionErr := connectDebugServing(ctx, config, project)
	require.NoError(t, connectionErr)
	defer connection.Close()
	executions := executor.FindAll([]string{"test-adapter"}, "", nil)
	require.Len(t, executions, 1)
	body := `{"seq":42,"type":"request","command":"launch","arguments":{}}`
	require.NoError(t, connection.WriteMessage(websocket.BinaryMessage, []byte(fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body))))
	_, _, echoErr := connection.ReadMessage()
	require.NoError(t, echoErr)
	require.NoError(t, dap.WriteMessage(executions[0].Cmd.Stdout, dap.Message{
		"seq": json.RawMessage("1"), "type": json.RawMessage(`"response"`),
		"command": json.RawMessage(`"launch"`), "request_seq": json.RawMessage("1"), "success": json.RawMessage("true"),
	}))
	_, _, launchReadErr := connection.ReadMessage()
	require.NoError(t, launchReadErr)
	// Status publication is asynchronous to forwarding.
	waitSession := func(ready func(apiv2.ProjectDebugSessionStatus) bool) {
		t.Helper()
		require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(pollCtx context.Context) (bool, error) {
			if getErr := apiClient.Get(pollCtx, project.NamespacedName(), project); getErr != nil {
				return false, getErr
			}
			return ready(project.GetProjectStatus().Debug.Sessions[0]), nil
		}))
	}
	waitSession(func(session apiv2.ProjectDebugSessionStatus) bool { return session.ProcessTrackingUnconfirmed })
	var handles []process.ProcessHandle
	for range 2 {
		handle, wait, startErr := executor.TestProcessExecutor.StartProcess(ctx, exec.Command("reported-target"), nil, 0, nil)
		require.NoError(t, startErr)
		wait()
		handles = append(handles, handle)
	}
	sendEvent := func(body string) {
		var event dap.Message
		require.NoError(t, json.Unmarshal([]byte(`{"seq":50,"type":"event","event":"process","body":`+body+`}`), &event))
		require.NoError(t, dap.WriteMessage(executions[0].Cmd.Stdout, event))
		_, _, readErr := connection.ReadMessage()
		require.NoError(t, readErr)
	}
	sendEvent(fmt.Sprintf(`{"name":"first","systemProcessId":%d}`, handles[0].Pid))
	waitSession(func(session apiv2.ProjectDebugSessionStatus) bool { return !session.ProcessTrackingUnconfirmed })
	sendEvent(fmt.Sprintf(`{"name":"duplicate","systemProcessId":%d}`, handles[0].Pid))
	sendEvent(fmt.Sprintf(`{"name":"fork","systemProcessId":%d}`, handles[1].Pid))
	sendEvent(`{"name":"remote","systemProcessId":999,"isLocalProcess":false}`)
	sendEvent(`{"name":"unknown"}`)
	sendEvent(`{"name":"unavailable","systemProcessId":999}`)
	waitSession(func(session apiv2.ProjectDebugSessionStatus) bool { return len(session.Processes) == 5 })
	require.Equal(t, apiv2.ProjectDebugPhaseRunning, project.GetProjectStatus().Debug.Sessions[0].Phase)
	require.True(t, project.GetProjectStatus().Debug.Sessions[0].ProcessTrackingUnconfirmed)
	require.WithinDuration(t, handles[0].IdentityTime, project.GetProjectStatus().Debug.Sessions[0].Processes[0].IdentityTimestamp.Time, time.Microsecond)
	closeDebugServing(t, connection)
	require.NoError(t, executor.CheckProcessRunning(handles[0]), "ending an adapter session must not stop reported targets")
}

// Verifies that observeProcessMessage ignores messages whose observed fields are missing or malformed, so they are
// forwarded without ending the session or publishing a target observation.
func TestProjectDebugIgnoresMalformedProcessMessages(t *testing.T) {
	t.Parallel()
	for _, payload := range []string{
		`{"type":true}`,
		`{"type":"response"}`,
		`{"type":"response","command":true}`,
		`{"type":"response","command":"launch","success":"yes"}`,
		`{"type":"event","event":true}`,
		`{"type":"event","event":"process"}`,
		`{"type":"event","event":"process","body":{"systemProcessId":"invalid"}}`,
		`{"type":"event","event":"process","body":{"startMethod":true}}`,
	} {
		var message dap.Message
		require.NoError(t, json.Unmarshal([]byte(payload), &message))
		debugRuntime := &projectDebugRuntime{}
		publication, observationErr := debugRuntime.observeProcessMessage(&apiv2.ProjectProcess{}, "session", message)
		require.NoError(t, observationErr, payload)
		require.Nil(t, publication, payload)
	}
}
