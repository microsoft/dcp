/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package projectdebug

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that bridge-owned progress survives controller and stale session writes, remains
// separate from sibling sessions, and cannot reopen a completed bridge lifetime.
func TestProjectDebugSessionProgressOwnership(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	apiClient, writer := startProjectDebugStatusServer(t, ctx)
	project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "progress-ownership"},
		Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Process: apiv2.ProjectProcessTemplate{
			LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "unused"},
		}, DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}
	require.NoError(t, apiClient.Create(ctx, project))
	session := &apiv2.ProjectDebugSessionStatus{ID: "first", Phase: apiv2.ProjectDebugPhaseRunning}
	_, registerErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, session)
	require.NoError(t, registerErr)
	sibling := &apiv2.ProjectDebugSessionStatus{ID: "second", Phase: apiv2.ProjectDebugPhaseRunning}
	_, siblingErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, sibling)
	require.NoError(t, siblingErr)
	progress := &apiv2.ProjectDebugSessionProgress{Phase: apiv2.ProjectDebugConnectionConnected,
		StreamsConnected: true, InitializeRequested: true, AdapterInitialized: true, LaunchRequested: true}
	_, progressErr := writer.updateProgress(ctx, project.NamespacedName(), project.UID, session.ID, progress)
	require.NoError(t, progressErr)
	stale, staleErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, session)
	require.NoError(t, staleErr)
	require.Equal(t, progress, stale.GetProjectStatus().Debug.Sessions[0].Progress)
	requireReadyCondition := func(resource apiv2.ProjectObject, ready metav1.ConditionStatus, reason string) {
		t.Helper()
		require.Equal(t, ready, resource.GetProjectStatus().Debug.Sessions[0].Conditions[0].Status)
		require.Equal(t, reason, resource.GetProjectStatus().Debug.Sessions[0].Conditions[0].Reason)
	}
	requireReadyCondition(stale, metav1.ConditionTrue, "DAPInitialized")
	require.Nil(t, stale.GetProjectStatus().Debug.Sessions[1].Progress)
	require.NoError(t, apiClient.Get(ctx, project.NamespacedName(), project))
	project.GetProjectStatus().Debug.Sessions[0].Progress = nil
	project.GetProjectStatus().Phase = apiv2.ProjectPhaseReady
	require.NoError(t, apiClient.Status().Update(ctx, project))
	require.Equal(t, progress, project.GetProjectStatus().Debug.Sessions[0].Progress)
	progress.Phase, progress.ClientTerminating = apiv2.ProjectDebugConnectionTerminating, true
	terminating, terminationErr := writer.updateProgress(ctx, project.NamespacedName(), project.UID, session.ID, progress)
	require.NoError(t, terminationErr)
	requireReadyCondition(terminating, metav1.ConditionFalse, "SessionTerminating")
	progress.Phase = apiv2.ProjectDebugConnectionDisconnected
	progress.ClientDisconnected, progress.AdapterDisconnected = true, true
	_, disconnectErr := writer.updateProgress(ctx, project.NamespacedName(), project.UID, session.ID, progress)
	require.NoError(t, disconnectErr)
	// A failed session is retained in history, so a stale write meets its completed entry.
	session.Phase, session.FinishedAt = apiv2.ProjectDebugPhaseFailed, metav1.NowMicro()
	apimeta.SetStatusCondition(&session.Conditions, debugCondition("SessionFailed", "Session failed.", false, project.Generation))
	completed, completionErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, session)
	require.NoError(t, completionErr)
	require.Equal(t, progress, completed.GetProjectStatus().Debug.Sessions[0].Progress)
	session.Phase, session.FinishedAt = apiv2.ProjectDebugPhaseRunning, metav1.MicroTime{}
	stillCompleted, oldWriteErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, session)
	require.NoError(t, oldWriteErr)
	require.Equal(t, apiv2.ProjectDebugPhaseFailed, stillCompleted.GetProjectStatus().Debug.Sessions[0].Phase)
	require.WithinDuration(t, completed.GetProjectStatus().Debug.Sessions[0].FinishedAt.Time,
		stillCompleted.GetProjectStatus().Debug.Sessions[0].FinishedAt.Time, time.Microsecond)
	require.Equal(t, progress, stillCompleted.GetProjectStatus().Debug.Sessions[0].Progress)
	_, wrongUIDErr := writer.updateProgress(ctx, project.NamespacedName(), "wrong-uid", session.ID, progress)
	require.True(t, apierrors.IsNotFound(wrongUIDErr), "%v", wrongUIDErr)
}

// Verifies that applyProjectDebugSessionProgress makes a session ready from either the adapter
// initialized event, a successful launch response, or a successful attach response, and not from a launch or
// attach request alone.
func TestProjectDebugSessionReadyFromInitializedOrStartSuccess(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name     string
		progress apiv2.ProjectDebugSessionProgress
		ready    metav1.ConditionStatus
		reason   string
	}{
		{"launch-requested", apiv2.ProjectDebugSessionProgress{InitializeRequested: true, LaunchRequested: true},
			metav1.ConditionFalse, "DAPInitializationPending"},
		{"launch-succeeded", apiv2.ProjectDebugSessionProgress{InitializeRequested: true, LaunchRequested: true, LaunchSucceeded: true},
			metav1.ConditionTrue, "LaunchSucceeded"},
		{"attach-requested", apiv2.ProjectDebugSessionProgress{InitializeRequested: true, AttachRequested: true},
			metav1.ConditionFalse, "DAPInitializationPending"},
		{"attach-succeeded", apiv2.ProjectDebugSessionProgress{InitializeRequested: true, AttachRequested: true, AttachSucceeded: true},
			metav1.ConditionTrue, "AttachSucceeded"},
		{"adapter-initialized", apiv2.ProjectDebugSessionProgress{InitializeRequested: true, AdapterInitialized: true, LaunchSucceeded: true},
			metav1.ConditionTrue, "DAPInitialized"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			progress := testCase.progress
			progress.Phase = apiv2.ProjectDebugConnectionConnected
			session := &apiv2.ProjectDebugSessionStatus{ID: "session", Phase: apiv2.ProjectDebugPhaseRunning, Progress: &progress}
			applyProjectDebugSessionProgress(session, 1)
			require.Equal(t, testCase.ready, session.Conditions[0].Status)
			require.Equal(t, testCase.reason, session.Conditions[0].Reason)
		})
	}
}

// Verifies that debug session progress and session writes keep the Ready condition's transition time while
// readiness is unchanged, and advance it when readiness changes.
func TestProjectDebugSessionConditionTransitionTime(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	apiClient, writer := startProjectDebugStatusServer(t, ctx)
	project := &apiv2.ProjectProcess{ObjectMeta: metav1.ObjectMeta{Name: "project", Namespace: "condition-transition"},
		Spec: apiv2.ProjectProcessSpec{ProjectCommonSpec: apiv2.ProjectCommonSpec{RootDirectory: t.TempDir()}, Process: apiv2.ProjectProcessTemplate{
			LogicalProcessConfig: apiv2.LogicalProcessConfig{ExecutablePath: "unused"},
		}, DebugAdapter: &apiv2.DebugAdapterConfig{Directory: t.TempDir(), Args: []string{"adapter"}}}}
	require.NoError(t, apiClient.Create(ctx, project))
	readySince := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	session := &apiv2.ProjectDebugSessionStatus{ID: "session", Phase: apiv2.ProjectDebugPhaseRunning}
	condition := debugCondition("LaunchSucceeded", "Ready.", true, project.Generation)
	condition.LastTransitionTime = readySince
	session.Conditions = []metav1.Condition{condition}
	_, registerErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, session)
	require.NoError(t, registerErr)
	readyCondition := func(resource apiv2.ProjectObject) metav1.Condition {
		t.Helper()
		found := apimeta.FindStatusCondition(resource.GetProjectStatus().Debug.Sessions[0].Conditions, string(apiv2.ConditionReady))
		require.NotNil(t, found)
		return *found
	}

	progress := &apiv2.ProjectDebugSessionProgress{Phase: apiv2.ProjectDebugConnectionConnected,
		StreamsConnected: true, InitializeRequested: true, AdapterInitialized: true}
	initialized, progressErr := writer.updateProgress(ctx, project.NamespacedName(), project.UID, session.ID, progress)
	require.NoError(t, progressErr)
	require.Equal(t, "DAPInitialized", readyCondition(initialized).Reason)
	require.True(t, readyCondition(initialized).LastTransitionTime.Time.Equal(readySince.Time))

	// A session write whose own condition is not ready still resolves to ready from the stored progress.
	session.Conditions = nil
	apimeta.SetStatusCondition(&session.Conditions, debugCondition("DAPInitializationPending", "Pending.", false, project.Generation))
	rewritten, rewriteErr := writer.update(ctx, project.NamespacedName(), project.UID, nil, session)
	require.NoError(t, rewriteErr)
	require.Equal(t, metav1.ConditionTrue, readyCondition(rewritten).Status)
	require.True(t, readyCondition(rewritten).LastTransitionTime.Time.Equal(readySince.Time))

	progress.Phase = apiv2.ProjectDebugConnectionTerminating
	terminating, terminatingErr := writer.updateProgress(ctx, project.NamespacedName(), project.UID, session.ID, progress)
	require.NoError(t, terminatingErr)
	require.Equal(t, metav1.ConditionFalse, readyCondition(terminating).Status)
	require.True(t, readyCondition(terminating).LastTransitionTime.After(readySince.Time))
}
