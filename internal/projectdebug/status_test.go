/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package projectdebug

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	tiltapiserver "github.com/tilt-dev/tilt-apiserver/pkg/server/apiserver"
	"github.com/tilt-dev/tilt-apiserver/pkg/server/builder"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	kubeserverfilters "k8s.io/apiserver/pkg/server/filters"
	clientrest "k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/dcpclient"
	"github.com/microsoft/dcp/internal/logs/v2resourcelogs"
	"github.com/microsoft/dcp/pkg/generated/openapi"
	"github.com/microsoft/dcp/pkg/testutil"
)

// startProjectDebugStatusServer serves both Project kinds, applying each configure function once per kind's
// status writer, and returns the ProjectProcess writer.
func startProjectDebugStatusServer(
	t *testing.T, ctx context.Context, configure ...func(*tiltapiserver.Config, *projectDebugStatusWriter),
) (ctrlclient.WithWatch, *projectDebugStatusWriter) {
	t.Helper()
	serverBuilder := builder.NewServerBuilder().
		WithResourceMemoryStorage(&apiv2.ProjectProcess{}, "data").
		WithResourceMemoryStorage(&apiv2.ProjectContainer{}, "data").
		WithResourceMemoryStorage(&apiv2.Namespace{}, "data").
		WithResourceMemoryStorage(&apiv2.PhysicalProcess{}, "data").
		WithOpenAPIDefinitions("debug-status-test", "1", openapi.GetOpenAPIDefinitions).
		WithBearerToken("debug-status-test-token")
	for _, additional := range apiv2.AdditionalTypes {
		serverBuilder.WithResource(additional)
	}
	options, optionsErr := serverBuilder.ToServerOptions()
	require.NoError(t, optionsErr)
	listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, listenErr)
	t.Cleanup(func() { _ = listener.Close() })
	options.ServingOptions.Listener = listener
	options.ServingOptions.BindAddress = net.ParseIP("127.0.0.1")
	options.ServingOptions.BindPort = listener.Addr().(*net.TCPAddr).Port
	config, configErr := options.Config()
	require.NoError(t, configErr)
	config.GenericConfig.LongRunningFunc = kubeserverfilters.BasicLongRunningRequestCheck(
		sets.NewString("watch"), sets.NewString(apiv2.DebugSubresourceName))
	require.NoError(t, apiv2.RegisterProjectDebugOptionsConversions(config.ExtraConfig.Scheme))
	config.ExtraConfig.ParameterCodec = runtime.NewParameterCodec(config.ExtraConfig.Scheme)
	// PhysicalProcess is registered for the adapter trackers that permit idle shared adapters to be retained.
	physicalProcessGVR := (&apiv2.PhysicalProcess{}).GetGroupVersionResource()
	config.GenericConfig.OpenAPIConfig.IgnorePrefixes = append(config.GenericConfig.OpenAPIConfig.IgnorePrefixes,
		"/apis/"+apiv2.GroupVersion.String()+"/"+physicalProcessGVR.Resource+"/"+apiv2.LogSubresourceName)
	apiv2.ResourceLogStreamers.Store(physicalProcessGVR, v2resourcelogs.NewLogStreamer(testutil.NewLogForTesting(t.Name())))
	writers := []*projectDebugStatusWriter{{prototype: &apiv2.ProjectProcess{}}, {prototype: &apiv2.ProjectContainer{}}}
	for _, writer := range writers {
		gvr := writer.prototype.GetGroupVersionResource()
		config.GenericConfig.OpenAPIConfig.IgnorePrefixes = append(config.GenericConfig.OpenAPIConfig.IgnorePrefixes,
			"/apis/"+apiv2.GroupVersion.String()+"/"+gvr.Resource+"/"+apiv2.LogSubresourceName)
		apiv2.ResourceLogStreamers.Store(gvr, v2resourcelogs.NewLogStreamer(testutil.NewLogForTesting(t.Name())))
		require.NoError(t, configureProjectDebugStatus(config, writer))
		for _, apply := range configure {
			apply(config, writer)
		}
	}
	serverCtx, cancelServer := context.WithCancel(ctx)
	t.Cleanup(cancelServer)
	stopped, startErr := options.RunTiltServerFromConfig(config.Complete(), serverCtx)
	require.NoError(t, startErr)
	t.Cleanup(func() {
		cancelServer()
		<-stopped
	})
	apiClient, clientErr := ctrlclient.NewWithWatch(clientrest.CopyConfig(config.GenericConfig.LoopbackClientConfig),
		ctrlclient.Options{Scheme: dcpclient.NewScheme()})
	require.NoError(t, clientErr)
	return apiClient, writers[0]
}

// Verifies that Project debug observations are server-owned, survive ordinary status/parent writes,
// preserve application status and sibling entries, and retain normal resource-version conflicts
// while HTTP status responses and watch events are serialized concurrently.
func TestProjectDebugStatusIsolatesWriterOwnership(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, writer := startProjectDebugStatusServer(t, ctx)
	project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "debug-status"},
		Spec:   apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Process: apiv2.ProjectProcessTemplate{LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "unused"}}, DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}},
		Status: apiv2.ProjectProcessStatus{ProjectCommonStatus: apiv2.ProjectCommonStatus{Debug: &apiv2.ProjectDebugStatus{Sessions: []apiv2.ProjectDebugSessionStatus{{ID: "forged"}}}}}}
	require.NoError(t, apiClient.Create(ctx, project))
	require.Nil(t, project.GetProjectStatus().Debug)
	project.GetProjectStatus().Phase = apiv2.ProjectPhaseReady
	require.NoError(t, apiClient.Status().Update(ctx, project))
	stale := project.DeepCopy()
	watcher, watchErr := apiClient.Watch(ctx, &apiv2.ProjectProcessList{}, ctrlclient.InNamespace(project.Namespace))
	require.NoError(t, watchErr)
	defer watcher.Stop()
	first := &apiv2.ProjectDebugSessionStatus{ID: "first", Phase: apiv2.ProjectDebugPhasePending}
	execution := &apiv2.ProjectDebugExecutionStatus{ID: "provider", Phase: apiv2.ProjectDebugPhaseRunning}
	updated, publishErr := writer.update(ctx, project.NamespacedName(), project.UID, execution, first)
	require.NoError(t, publishErr)
	require.Equal(t, apiv2.ProjectPhaseReady, updated.GetProjectStatus().Phase)
	for observedUpdate := false; !observedUpdate; {
		select {
		case event, open := <-watcher.ResultChan():
			require.True(t, open)
			observed, isProject := event.Object.(*apiv2.ProjectProcess)
			require.True(t, isProject, "%T", event.Object)
			if observed.ResourceVersion == updated.GetResourceVersion() {
				require.Equal(t, updated.GetProjectStatus().Debug, observed.GetProjectStatus().Debug)
				observedUpdate = true
			}
		case <-ctx.Done():
			t.Fatal("debug observation update did not reach the resource watch")
		}
	}
	stale.GetProjectStatus().Phase = apiv2.ProjectPhaseStopped
	require.True(t, apierrors.IsConflict(apiClient.Status().Update(ctx, stale)))
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	project.GetProjectStatus().Phase = apiv2.ProjectPhasePending
	project.GetProjectStatus().Debug = nil
	require.NoError(t, apiClient.Status().Update(ctx, project))
	require.Len(t, project.GetProjectStatus().Debug.Executions, 1)
	require.Len(t, project.GetProjectStatus().Debug.Sessions, 1)
	require.Equal(t, apiv2.ProjectPhasePending, project.GetProjectStatus().Phase)
	second := &apiv2.ProjectDebugSessionStatus{ID: "second", ExecutionID: "provider", Phase: apiv2.ProjectDebugPhaseRunning}
	_, secondErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, second)
	require.NoError(t, secondErr)
	require.NoError(t, apiClient.Status().Patch(ctx, project, ctrlclient.RawPatch(types.MergePatchType,
		[]byte(`{"status":{"phase":"Ready","debug":{"sessions":[{"id":"forged","phase":"Running"}]}}}`))))
	require.Equal(t, apiv2.ProjectPhaseReady, project.GetProjectStatus().Phase)
	require.Len(t, project.GetProjectStatus().Debug.Sessions, 2)
	// Use the status client for a patch so that the normal HTTP /status handler and wrapper execute.
	require.NoError(t, apiClient.Status().Patch(ctx, project, ctrlclient.RawPatch(types.MergePatchType,
		[]byte(`{"status":{"phase":"Ready","debug":null}}`))))
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	require.Equal(t, apiv2.ProjectPhaseReady, project.GetProjectStatus().Phase)
	require.Len(t, project.GetProjectStatus().Debug.Sessions, 2)
	require.Equal(t, "first", project.GetProjectStatus().Debug.Sessions[0].ID)
	require.Equal(t, "second", project.GetProjectStatus().Debug.Sessions[1].ID)
	first.Phase, first.FinishedAt = apiv2.ProjectDebugPhaseFailed, metav1.NowMicro()
	first.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "ConnectionFailed",
		Message: "injected connection failure", LastTransitionTime: metav1.Now()}}
	_, failedErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, first)
	require.NoError(t, failedErr)
	_, repeatedErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, first)
	require.NoError(t, repeatedErr)
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	require.Len(t, project.GetProjectStatus().Debug.Sessions, 2)
	require.Equal(t, apiv2.ProjectDebugPhaseFailed, project.GetProjectStatus().Debug.Sessions[0].Phase)
	require.Equal(t, apiv2.ProjectDebugPhaseRunning, project.GetProjectStatus().Debug.Sessions[1].Phase)
	require.Equal(t, apiv2.ProjectPhaseReady, project.GetProjectStatus().Phase)
	launchFailure := &apiv2.ProjectDebugExecutionStatus{
		ID: "failed-launch", Phase: apiv2.ProjectDebugPhaseFailed, FinishedAt: metav1.NowMicro(),
		Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "LaunchFailed",
			Message: "injected adapter launch failure", LastTransitionTime: metav1.Now()}},
	}

	_, launchFailureErr := writer.update(ctx, project.NamespacedName(), project.UID, launchFailure, nil)
	require.NoError(t, launchFailureErr)
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	require.Len(t, project.GetProjectStatus().Debug.Executions, 2)
	require.Nil(t, project.GetProjectStatus().Debug.Executions[1].PID)
	require.Nil(t, project.GetProjectStatus().Debug.Executions[1].ExitCode)
	require.Equal(t, apiv2.ProjectPhaseReady, project.GetProjectStatus().Phase)
	project.GetProjectSpec().Stop = true
	project.GetProjectStatus().Debug = nil
	require.NoError(t, apiClient.Update(ctx, project))
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	require.Len(t, project.GetProjectStatus().Debug.Sessions, 2)
}

// Verifies that internal API-owned observation updates are published through the normal Project API watch.
func TestProjectDebugStatusPublishesWatchEvents(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, writer := startProjectDebugStatusServer(t, ctx)
	project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "debug-watch"},
		Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Process: apiv2.ProjectProcessTemplate{LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "unused"}}, DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}
	require.NoError(t, apiClient.Create(ctx, project))
	watcher, watchErr := apiClient.Watch(ctx, &apiv2.ProjectProcessList{}, ctrlclient.InNamespace(project.Namespace))
	require.NoError(t, watchErr)
	defer watcher.Stop()
	updated, publishErr := writer.update(ctx, project.NamespacedName(), project.UID, nil,
		&apiv2.ProjectDebugSessionStatus{ID: "first", Phase: apiv2.ProjectDebugPhasePending})
	require.NoError(t, publishErr)
	for {
		select {
		case event, open := <-watcher.ResultChan():
			require.True(t, open)
			observed, isProject := event.Object.(*apiv2.ProjectProcess)
			require.True(t, isProject, "%T", event.Object)
			if observed.ResourceVersion == updated.GetResourceVersion() {
				require.Equal(t, updated.GetProjectStatus().Debug, observed.GetProjectStatus().Debug)
				return
			}
		case <-ctx.Done():
			t.Fatal("debug observation update did not reach the resource watch")
		}
	}
}

// Verifies that concurrent debug-entry and controller status updates merge at the actual storage boundary,
// without lost siblings or debug history erased by full controller status replacement.
func TestProjectDebugStatusConcurrentUpdates(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, writer := startProjectDebugStatusServer(t, ctx)
	project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "debug-concurrent"},
		Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Process: apiv2.ProjectProcessTemplate{LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "unused"}}, DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}
	require.NoError(t, apiClient.Create(ctx, project))
	const sessions = 12
	outcomes := make(chan error, sessions+1)
	var work sync.WaitGroup
	for i := range sessions {
		work.Add(1)
		go func(index int) {
			defer work.Done()
			_, publishErr := writer.update(ctx, project.NamespacedName(), project.UID, nil,
				&apiv2.ProjectDebugSessionStatus{ID: fmt.Sprintf("session-%d", index), Phase: apiv2.ProjectDebugPhaseRunning})
			outcomes <- publishErr
		}(i)
	}
	work.Add(1)
	go func() {
		defer work.Done()
		statusErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &apiv2.ProjectProcess{}
			getErr := apiClient.Get(ctx, project.NamespacedName(), current)
			if getErr != nil {
				return getErr
			}
			current.Status = apiv2.ProjectProcessStatus{ProjectCommonStatus: apiv2.ProjectCommonStatus{Phase: apiv2.ProjectPhaseReady}}
			return apiClient.Status().Update(ctx, current)
		})
		outcomes <- statusErr
	}()
	work.Wait()
	close(outcomes)
	for updateErr := range outcomes {
		require.NoError(t, updateErr)
	}
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	require.Len(t, project.GetProjectStatus().Debug.Sessions, sessions)
	require.Equal(t, apiv2.ProjectPhaseReady, project.GetProjectStatus().Phase)
}

// Verifies that deleting Projects accept completion of existing debug history but reject new entries, and that delayed
// observations report the deleted Project as not found rather than mutating a same-name replacement Project.
func TestProjectDebugStatusDeletionAndReplacement(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, writer := startProjectDebugStatusServer(t, ctx)
	project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "debug-delete", Finalizers: []string{"test/retain"}},
		Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Process: apiv2.ProjectProcessTemplate{LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "unused"}}, DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}
	require.NoError(t, apiClient.Create(ctx, project))
	oldUID := project.UID
	session := &apiv2.ProjectDebugSessionStatus{ID: "existing", Phase: apiv2.ProjectDebugPhaseRunning}
	_, initialErr := writer.update(ctx, project.NamespacedName(), oldUID, nil, session)
	require.NoError(t, initialErr)
	require.NoError(t, apiClient.Delete(ctx, project))
	_, admissionErr := writer.update(ctx, project.NamespacedName(), oldUID, nil,
		&apiv2.ProjectDebugSessionStatus{ID: "new", Phase: apiv2.ProjectDebugPhasePending})
	require.True(t, apierrors.IsForbidden(admissionErr), "%v", admissionErr)
	session.Phase, session.FinishedAt = apiv2.ProjectDebugPhaseExited, metav1.NowMicro()
	_, completionErr := writer.update(ctx, project.NamespacedName(), oldUID, nil, session)
	require.NoError(t, completionErr)
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	project.Finalizers = nil
	require.NoError(t, apiClient.Update(ctx, project))
	_, missingErr := writer.update(ctx, project.NamespacedName(), oldUID, nil, session)
	require.True(t, apierrors.IsNotFound(missingErr), "%v", missingErr)
	replacement := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: project.Name, Namespace: project.Namespace}, Spec: *project.Spec.DeepCopy()}
	require.NoError(t, apiClient.Create(ctx, replacement))
	_, staleErr := writer.update(ctx, replacement.NamespacedName(), oldUID, nil, session)
	require.True(t, apierrors.IsNotFound(staleErr), "a replacement is not the Project the observation belongs to: %v", staleErr)
	require.NoError(t, apiClient.Get(ctx, replacement.NamespacedName(), replacement))
	require.Nil(t, replacement.GetProjectStatus().Debug)
}

// Verifies that projectDebugStatusWriter attributes the exit of a running host adapter or attached container adapter
// command recorded while its Project is stopping to DCP, so its nonzero exit code is pruned like other DCP-initiated
// terminations, while an adapter that exits before stop keeps its own outcome.
func TestProjectDebugStatusAttributesProjectAdapterTermination(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, writer := startProjectDebugStatusServer(t, ctx)
	project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "debug-attribution"},
		Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Process: apiv2.ProjectProcessTemplate{LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "unused"}}, DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}
	require.NoError(t, apiClient.Create(ctx, project))
	pid, code := int64(1234), int32(1)
	run := func(id string, host bool) *apiv2.ProjectDebugExecutionStatus {
		t.Helper()
		execution := &apiv2.ProjectDebugExecutionStatus{ID: id, Phase: apiv2.ProjectDebugPhaseRunning}
		if host {
			execution.PID, execution.IdentityTimestamp = &pid, metav1.NowMicro()
		}
		_, runErr := writer.update(ctx, project.NamespacedName(), project.UID, execution, nil)
		require.NoError(t, runErr)
		return execution
	}
	exit := func(execution *apiv2.ProjectDebugExecutionStatus) {
		t.Helper()
		execution.Phase, execution.FinishedAt, execution.ExitCode = apiv2.ProjectDebugPhaseExited, metav1.NowMicro(), &code
		reason := adapterExecExitedReason
		if execution.PID != nil {
			reason = adapterExitedReason
		}
		execution.Conditions = []metav1.Condition{{Type: string(apiv2.ConditionReady), Status: metav1.ConditionFalse,
			Reason: reason, Message: "The adapter exited.", LastTransitionTime: metav1.Now()}}
		_, exitErr := writer.update(ctx, project.NamespacedName(), project.UID, execution, nil)
		require.NoError(t, exitErr)
	}
	ownExit, ownExecExit := run("own-exit", true), run("own-exec-exit", false)
	terminated, execTerminated := run("terminated", true), run("exec-terminated", false)
	exit(ownExit)
	exit(ownExecExit)
	require.NoError(t, apiClient.Patch(ctx, project, ctrlclient.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	exit(terminated)
	exit(execTerminated)
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	executions := project.GetProjectStatus().Debug.Executions
	require.Len(t, executions, 2, "adapters terminated by their Project's stop are pruned despite their nonzero exit codes")
	require.Equal(t, "own-exit", executions[0].ID)
	require.Equal(t, adapterExitedReason, executions[0].Conditions[0].Reason)
	require.Equal(t, "own-exec-exit", executions[1].ID)
	require.Equal(t, adapterExecExitedReason, executions[1].Conditions[0].Reason)
}

// Verifies that pruneDebugHistory removes successfully finished sessions, including client session group streams and
// sessions holding reported processes and sessions ended by DCP-initiated shutdown, and successfully finished executions no
// remaining session references, while keeping active and failed sessions, client session records, failed, primary and referenced
// executions, exited executions reporting a failed launch, unconfirmed descendant cleanup, a nonzero exit code of their
// own or no exit code without a DCP-initiated stop, and every execution while a session may still reference one it is acquiring.
func TestProjectDebugHistoryPruning(t *testing.T) {
	t.Parallel()
	connected := &apiv2.ProjectDebugSessionProgress{Phase: apiv2.ProjectDebugConnectionDisconnected, StreamsConnected: true}
	pid := int64(1234)
	tracked := apiv2.ProjectDebugProcessStatus{ID: "tracked", PID: &pid, IdentityTimestamp: metav1.NowMicro(),
		Observation: apiv2.ProjectDebugProcessObservation{Phase: apiv2.ProjectDebugProcessRunning}}
	exited, failed, running := apiv2.ProjectDebugPhaseExited, apiv2.ProjectDebugPhaseFailed, apiv2.ProjectDebugPhaseRunning
	failureCode, stopCode, successCode := int32(3), int32(1), int32(0)
	condition := func(reason apiv2.ConditionReason) []metav1.Condition {
		return []metav1.Condition{{Type: string(apiv2.ConditionReady), Status: metav1.ConditionFalse, Reason: string(reason)}}
	}
	debug := &apiv2.ProjectDebugStatus{
		Sessions: []apiv2.ProjectDebugSessionStatus{
			{ID: "never-connected", Phase: exited, ExecutionID: "setup"},
			{ID: "main", Phase: exited, Progress: connected, ExecutionID: "main"},
			{ID: "failed", Phase: failed, Progress: connected, ExecutionID: "failed-session"},
			{ID: "running", Phase: running, Progress: connected, ExecutionID: "shared"},
			{ID: "tab-parent", ClientSessionID: "tab", Phase: exited, Progress: connected, ExecutionID: "shared"},
			{ID: "target", Phase: exited, Progress: connected, ExecutionID: "target", Processes: []apiv2.ProjectDebugProcessStatus{tracked}},
			{ID: "stopped", Phase: exited, Progress: &apiv2.ProjectDebugSessionProgress{
				Phase: apiv2.ProjectDebugConnectionDisconnected, StreamsConnected: true, ResourceTerminating: true}},
		},
		Executions: []apiv2.ProjectDebugExecutionStatus{
			{ID: "setup", Phase: exited, ExitCode: &successCode}, {ID: "main", Phase: exited, ExitCode: &successCode},
			{ID: "shared", Phase: exited, ExitCode: &successCode}, {ID: "failed-session", Phase: exited, ExitCode: &successCode},
			{ID: "target", Phase: exited, ExitCode: &successCode}, {ID: "container-primary", Phase: exited, Primary: true},
			{ID: "failed", Phase: failed}, {ID: "unreferenced", Phase: exited, ExitCode: &successCode},
			{ID: "descendants", Phase: exited, Conditions: condition(apiv2.PhysicalProcessReasonDescendantCleanupUnconfirmed)},
			{ID: "exited-launch-failure", Phase: exited, Conditions: condition(apiv2.PhysicalProcessReasonLaunchFailed)},
			{ID: "nonzero", Phase: exited, ExitCode: &failureCode, Conditions: condition("AdapterExited")},
			{ID: "stopped-nonzero", Phase: exited, ExitCode: &stopCode, Conditions: condition(adapterStoppedReason)},
			{ID: "stopped-without-code", Phase: exited, Conditions: condition(adapterStoppedReason)},
			{ID: "signaled", Phase: exited, Conditions: condition("AdapterExited")},
			{ID: "zero", Phase: exited, ExitCode: &successCode, Conditions: condition("AdapterExited")},
		},
		ClientSessions: []apiv2.ProjectDebugClientSessionStatus{
			{Phase: exited}, {ClientSessionID: "tab", Phase: exited},
		},
	}
	sessionIDs := func() []string {
		ids := make([]string, 0, len(debug.Sessions))
		for _, session := range debug.Sessions {
			ids = append(ids, session.ID)
		}
		return ids
	}
	executionIDs := func() []string {
		ids := make([]string, 0, len(debug.Executions))
		for _, execution := range debug.Executions {
			ids = append(ids, execution.ID)
		}
		return ids
	}
	retainedExecutions := []string{"shared", "failed-session", "container-primary", "failed", "descendants", "exited-launch-failure", "nonzero", "signaled"}

	pruneDebugHistory(debug)
	require.Equal(t, []string{"failed", "running"}, sessionIDs())
	require.Equal(t, retainedExecutions, executionIDs())
	require.Len(t, debug.ClientSessions, 2)

	// An adapter can finish before the session acquiring it records its execution ID.
	debug.Sessions = append(debug.Sessions, apiv2.ProjectDebugSessionStatus{ID: "acquiring", Phase: apiv2.ProjectDebugPhasePending})
	debug.Executions = append(debug.Executions, apiv2.ProjectDebugExecutionStatus{ID: "finished-early", Phase: exited, ExitCode: &successCode})
	pruneDebugHistory(debug)
	require.Equal(t, append(slices.Clone(retainedExecutions), "finished-early"), executionIDs())
	acquiring := &debug.Sessions[len(debug.Sessions)-1]
	acquiring.ExecutionID, acquiring.Phase = "finished-early", running
	pruneDebugHistory(debug)
	require.Equal(t, append(slices.Clone(retainedExecutions), "finished-early"), executionIDs())
	acquiring.Phase = exited
	pruneDebugHistory(debug)
	require.Equal(t, []string{"failed", "running"}, sessionIDs())
	require.Equal(t, retainedExecutions, executionIDs())
}

// Verifies that projectDebugStatusWriter starts a client session group's record when its first stream connects, keeps
// the group running while any of its streams is pending or running, records the outcome of its last stream to end, and
// rejects new streams for an ended named group and for the ended main session of a ProjectProcess.
func TestProjectDebugClientSessionRecords(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	apiClient, writer := startProjectDebugStatusServer(t, ctx)
	project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "client-sessions"},
		Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Process: apiv2.ProjectProcessTemplate{
			LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "unused"},
		}, DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}
	require.NoError(t, apiClient.Create(ctx, project))
	connected := &apiv2.ProjectDebugSessionProgress{Phase: apiv2.ProjectDebugConnectionConnected, StreamsConnected: true}
	register := func(id, clientSessionID string, phase apiv2.ProjectDebugPhase) *apiv2.ProjectDebugSessionStatus {
		t.Helper()
		session := &apiv2.ProjectDebugSessionStatus{ID: id, ClientSessionID: clientSessionID, Phase: phase}
		_, registerErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, session)
		require.NoError(t, registerErr)
		return session
	}
	connect := func(session *apiv2.ProjectDebugSessionStatus, progress *apiv2.ProjectDebugSessionProgress) *apiv2.ProjectDebugStatus {
		t.Helper()
		updated, progressErr := writer.updateProgress(ctx, project.NamespacedName(), project.UID, session.ID, progress)
		require.NoError(t, progressErr)
		return updated.GetProjectStatus().Debug
	}
	finish := func(session *apiv2.ProjectDebugSessionStatus, phase apiv2.ProjectDebugPhase) *apiv2.ProjectDebugStatus {
		t.Helper()
		session.Phase, session.FinishedAt = phase, metav1.NowMicro()
		updated, finishErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, session)
		require.NoError(t, finishErr)
		return updated.GetProjectStatus().Debug
	}

	running, pending := apiv2.ProjectDebugPhaseRunning, apiv2.ProjectDebugPhasePending

	parent, child := register("parent", "tab", running), register("child", "tab", pending)
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	require.Nil(t, project.Status.Debug.ClientSession("tab"), "a group starts only when one of its streams connects")
	debug := connect(parent, connected)
	require.Equal(t, []apiv2.ProjectDebugClientSessionStatus{{ClientSessionID: "tab", Phase: running}}, debug.ClientSessions)
	debug = finish(parent, apiv2.ProjectDebugPhaseExited)
	require.Equal(t, running, debug.ClientSession("tab").Phase, "a pending child stream keeps its group running")

	child.Phase = running
	_, childErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, child)
	require.NoError(t, childErr)
	connect(child, connected)
	debug = finish(child, apiv2.ProjectDebugPhaseFailed)
	record := debug.ClientSession("tab")
	require.Equal(t, apiv2.ProjectDebugPhaseFailed, record.Phase, "the group ends with its last stream's outcome")
	require.WithinDuration(t, child.FinishedAt.Time, record.FinishedAt.Time, time.Microsecond)
	_, endedErr := writer.update(ctx, project.NamespacedName(), project.UID, nil,
		&apiv2.ProjectDebugSessionStatus{ID: "late-child", ClientSessionID: "tab", Phase: pending})
	require.True(t, apierrors.IsConflict(endedErr), "%v", endedErr)

	main, attached := register("main", "", running), register("attached", "", running)
	connect(main, connected)
	connect(attached, connected)
	debug = finish(main, apiv2.ProjectDebugPhaseExited)
	require.Equal(t, running, debug.ClientSession("").Phase, "the default group runs while any of its streams runs")
	debug = finish(attached, apiv2.ProjectDebugPhaseExited)
	record = debug.ClientSession("")
	require.Equal(t, apiv2.ProjectDebugPhaseExited, record.Phase)
	require.WithinDuration(t, attached.FinishedAt.Time, record.FinishedAt.Time, time.Microsecond)

	// The end of the main session ends the run, so it admits no new stream before the controller observes the end.
	_, afterErr := writer.update(ctx, project.NamespacedName(), project.UID, nil,
		&apiv2.ProjectDebugSessionStatus{ID: "after", Phase: running})
	require.True(t, apierrors.IsConflict(afterErr), "%v", afterErr)
	require.ErrorContains(t, afterErr, "the main debug session has ended")
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	debug = project.Status.Debug
	require.Len(t, debug.ClientSessions, 2)
	require.Len(t, debug.Sessions, 1, "group records outlive their pruned session entries")
	require.Equal(t, "child", debug.Sessions[0].ID)
}

// Verifies that a ProjectContainer's status writer records named client session groups but not the default group, whose
// streams it keeps admitting after earlier ones ended because the container's run ends with its primary adapter instead.
func TestProjectDebugContainerRecordsOnlyNamedClientSessions(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	var writer *projectDebugStatusWriter
	apiClient, _ := startProjectDebugStatusServer(t, ctx, func(_ *tiltapiserver.Config, configured *projectDebugStatusWriter) {
		if _, isContainer := configured.prototype.(*apiv2.ProjectContainer); isContainer {
			writer = configured
		}
	})
	project := createDebugServingContainerProject(t, ctx, apiClient, apiv2.DebugAdapterModeTCPConnectShared, "listen")
	connected := &apiv2.ProjectDebugSessionProgress{Phase: apiv2.ProjectDebugConnectionConnected, StreamsConnected: true}
	run := func(id, clientSessionID string) *apiv2.ProjectDebugStatus {
		t.Helper()
		session := &apiv2.ProjectDebugSessionStatus{ID: id, ClientSessionID: clientSessionID, Phase: apiv2.ProjectDebugPhaseRunning}
		_, registerErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, session)
		require.NoError(t, registerErr)
		_, progressErr := writer.updateProgress(ctx, project.NamespacedName(), project.UID, id, connected)
		require.NoError(t, progressErr)
		session.Phase, session.FinishedAt = apiv2.ProjectDebugPhaseExited, metav1.NowMicro()
		updated, finishErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, session)
		require.NoError(t, finishErr)
		return updated.GetProjectStatus().Debug
	}

	debug := run("first", "")
	require.Empty(t, debug.ClientSessions)
	debug = run("second", "")
	require.Empty(t, debug.ClientSessions)
	debug = run("tab", "tab")
	require.Equal(t, []apiv2.ProjectDebugClientSessionStatus{{ClientSessionID: "tab", Phase: apiv2.ProjectDebugPhaseExited,
		FinishedAt: debug.ClientSessions[0].FinishedAt}}, debug.ClientSessions)
}
