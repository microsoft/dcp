/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/controllers"
	"github.com/microsoft/dcp/internal/logs"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/internal/statestore"
	internal_testutil "github.com/microsoft/dcp/internal/testutil"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"
)

// Verifies that persistent logical process leases do not share rows with containers or
// networks even when opaque process names resemble runtime resource keys.
func TestV2LogicalProcessLeaseKeysDoNotCollideWithRuntimeResources(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	for _, namespace := range []string{"containers", "containernetworks"} {
		logical := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "process-lease-cross-kind", Namespace: namespace},
			Spec: apiv2.LogicalProcessSpec{ProcessName: namespace + "/process-lease-cross-kind"}}
		var other statestore.LeasableResource = &apiv2.LogicalContainer{Spec: apiv2.LogicalContainerSpec{ContainerName: logical.Name}}
		if namespace == "containernetworks" {
			other = &apiv2.LogicalContainerNetwork{Spec: apiv2.LogicalContainerNetworkSpec{NetworkName: logical.Name}}
		}
		processLease, processLeaseErr := testStateStore.AcquireResourceLease(ctx, logical, testResourceLeaseOwner, time.Second)
		require.NoError(t, processLeaseErr)
		defer func() { require.NoError(t, processLease.Release(context.WithoutCancel(ctx))) }()
		otherLease, otherLeaseErr := testStateStore.AcquireResourceLease(ctx, other, testResourceLeaseOwner, time.Second)
		require.NoError(t, otherLeaseErr)
		require.NoError(t, otherLease.Release(ctx))
		require.NoError(t, testStateStore.VerifyResourceLeaseHeld(ctx, logical, testResourceLeaseOwner))
	}
}

// Verifies that LogicalProcess waits for namespace readiness, publishes its filtered launch configuration,
// delegates session launch, and stops the process by deleting its PhysicalProcess.
func TestV2LogicalProcessControllerDelegatesSessionLifecycle(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "process", Namespace: "v2-logical-process-session"},
		Spec: apiv2.LogicalProcessSpec{Process: &apiv2.LogicalProcessConfig{
			ExecutablePath: "v2-logical-process-session-command", Args: []string{"one"}, WorkingDirectory: "/tmp",
			AmbientEnvironment: apiv2.AmbientEnvironment{Behavior: apiv2.EnvironmentBehaviorDoNotInherit},
			Env: []commonapi.EnvVar{
				{Name: "VALUE", Value: "expected"},
				{Name: "DCP_LOGICAL_PROCESS_INTERNAL", Value: "not for child"},
				{Name: "DEBUG_SESSION_LOGICAL_PROCESS_INTERNAL", Value: "not for child"},
			},
		}}}
	require.NoError(t, client.Create(ctx, resource))
	pending := waitObjectAssumesState(t, ctx, resource.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
		condition := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return condition != nil && condition.Reason == string(apiv2.LogicalProcessReasonStarting), nil
	})
	require.Empty(t, pending.Status.PhysicalProcessRef)
	require.Contains(t, pending.Status.Conditions[0].Message, resource.Namespace)
	require.Empty(t, pending.Status.EffectiveArgs)
	require.Empty(t, pending.Status.EffectiveEnv)
	createActiveV2Namespace(t, ctx, resource.Namespace)
	running := waitLogicalProcessPhase(t, ctx, resource.NamespacedName(), apiv2.LogicalProcessPhaseRunning)
	require.Equal(t, resource.Spec.Process.Args, running.Status.EffectiveArgs)
	require.Equal(t, []commonapi.EnvVar{{Name: "VALUE", Value: "expected"}}, running.Status.EffectiveEnv)
	physical := &apiv2.PhysicalProcess{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: resource.Namespace, Name: running.Status.PhysicalProcessRef}, physical))
	require.True(t, metav1.IsControlledBy(physical, resource))
	require.False(t, physical.Spec.Process.RetainRuntimeProcess)
	require.Equal(t, resource.Spec.Process.AmbientEnvironment, physical.Spec.Process.AmbientEnvironment)
	executions := testProcessExecutor.FindAll([]string{resource.Spec.Process.ExecutablePath}, "", nil)
	require.Len(t, executions, 1)
	require.Equal(t, []string{"v2-logical-process-session-command", "one"}, executions[0].Cmd.Args)
	require.Equal(t, []string{"VALUE=expected"}, executions[0].Cmd.Env)
	pid, pidErr := process.Int64_ToPidT(*running.Status.PID)
	require.NoError(t, pidErr)
	handle := process.NewHandle(pid, running.Status.IdentityTimestamp.Time)
	require.NoError(t, client.Delete(ctx, resource))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, resource)
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, physical)
	require.True(t, process.IsProcessGoneErr(testProcessExecutor.CheckProcessRunning(handle)))
}

// Verifies that LogicalProcess deletion before namespace admission does not prepare lifecycle policy,
// acquire a persistent lease, or create a PhysicalProcess.
func TestV2LogicalProcessControllerDeletesBeforeNamespaceAdmission(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "process", Namespace: "v2-process-delete-before-admission"},
		Spec: apiv2.LogicalProcessSpec{Mode: apiv2.LogicalProcessModePersistent, ProcessName: "v2-process-delete-before-admission",
			Process: &apiv2.LogicalProcessConfig{ExecutablePath: "v2-process-delete-before-admission-command"}}}
	require.NoError(t, client.Create(ctx, resource))
	pending := waitObjectAssumesState(t, ctx, resource.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return ready != nil && ready.Reason == string(apiv2.LogicalProcessReasonStarting), nil
	})
	require.Empty(t, pending.Status.LifecycleKey)
	require.Contains(t, pending.Status.Conditions[0].Message, resource.Namespace)
	require.Empty(t, pending.Status.PhysicalProcessRef)
	require.NoError(t, client.Delete(ctx, resource))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, resource)
	require.ErrorIs(t, testStateStore.VerifyResourceLeaseHeld(ctx, resource, testResourceLeaseOwner), statestore.ErrResourceLeaseNotHeld)
	_, recordErr := testStateStore.GetPersistentProcess(ctx, resource.GetLeaseKey())
	require.ErrorIs(t, recordErr, statestore.ErrPersistentProcessNotFound)
	var children apiv2.PhysicalProcessList
	require.NoError(t, client.List(ctx, &children, ctrl_client.InNamespace(resource.Namespace)))
	require.Empty(t, children.Items)
}

// Verifies that LogicalProcess preserves a named persistent process, ownership, and captures across resource
// name and namespace changes. Changed lifecycle keys replace it without inheriting the retired workload association.
func TestV2LogicalProcessControllerReusesAndReplacesPersistentProcess(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-process-persistent")
	require.NoError(t, retryOnConflict(ctx, namespace.NamespacedName(), func(updateCtx context.Context, current *apiv2.Namespace) error {
		current.Annotations = map[string]string{apiv2.NamespaceWorkloadIDAnnotation: " logical-process-workload "}
		return client.Update(updateCtx, current)
	}))
	spec := apiv2.LogicalProcessSpec{Mode: apiv2.LogicalProcessModePersistent, ProcessName: namespace.Name + "/retained process",
		Process: &apiv2.LogicalProcessConfig{ExecutablePath: "v2-logical-process-persistent-command"}}
	first := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "process", Namespace: namespace.Name}, Spec: *spec.DeepCopy()}
	require.NoError(t, client.Create(ctx, first))
	created := waitLogicalProcessPhase(t, ctx, first.NamespacedName(), apiv2.LogicalProcessPhaseRunning)
	record, recordErr := testStateStore.GetPersistentProcess(ctx, first.GetLeaseKey())
	require.NoError(t, recordErr)
	outputDirectory, directoryErr := logs.PersistentProcessOutputDirectory()
	require.NoError(t, directoryErr)
	require.Equal(t, outputDirectory, filepath.Dir(record.StdOutFile))
	require.Equal(t, outputDirectory, filepath.Dir(record.StdErrFile))
	require.Equal(t, commonapi.WorkloadID("logical-process-workload"), record.WorkloadID)
	require.Equal(t, *created.Status.PID, int64(record.PID))
	require.Equal(t, created.Status.LifecycleKey, record.LifecycleKey)
	require.Equal(t, created.Status.RuntimeLogs.StdoutFile, record.StdOutFile)
	require.Equal(t, created.Status.RuntimeLogs.StderrFile, record.StdErrFile)
	stdout, stdoutErr := usvc_io.OpenOrCreateFileForAppending(record.StdOutFile, osutil.PermissionOnlyOwnerReadWrite)
	require.NoError(t, stdoutErr)
	_, writeErr := io.WriteString(stdout, "123 retained output\n")
	require.NoError(t, writeErr)
	require.NoError(t, stdout.Close())
	require.ErrorIs(t, testStateStore.VerifyResourceLeaseHeld(ctx, first, testResourceLeaseOwner), statestore.ErrResourceLeaseNotHeld)
	require.NoError(t, client.Delete(ctx, first))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, first)
	require.NoError(t, testProcessExecutor.CheckProcessRunning(record.ProcessHandle()))
	require.FileExists(t, record.StdOutFile)
	require.FileExists(t, record.StdErrFile)
	reuseNamespace := createActiveV2Namespace(t, ctx, "v2-logical-process-persistent-reused")
	second := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "renamed-process", Namespace: reuseNamespace.Name}, Spec: *spec.DeepCopy()}
	require.Equal(t, first.GetLeaseKey(), second.GetLeaseKey())
	require.NoError(t, client.Create(ctx, second))
	reused := waitLogicalProcessPhase(t, ctx, second.NamespacedName(), apiv2.LogicalProcessPhaseRunning)
	require.Equal(t, *created.Status.PID, *reused.Status.PID)
	adopted := &apiv2.PhysicalProcess{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: reuseNamespace.Name, Name: reused.Status.PhysicalProcessRef}, adopted))
	require.Equal(t, reused.Status.PID, adopted.Spec.PID)
	require.False(t, adopted.Spec.IdentityTimestamp.IsZero())
	require.Nil(t, adopted.Spec.Process)
	require.Equal(t, record.StdOutFile, adopted.Spec.StdoutFile)
	require.Equal(t, record.StdErrFile, adopted.Spec.StderrFile)
	require.Equal(t, record.StdOutFile, reused.Status.RuntimeLogs.StdoutFile)
	output, outputErr := readV2ContainerLog(ctx, second, apiv2.ResourceLogOptions{})
	require.NoError(t, outputErr)
	require.Equal(t, "123 retained output\n", output)
	reusedRecord, reusedRecordErr := testStateStore.GetPersistentProcess(ctx, second.GetLeaseKey())
	require.NoError(t, reusedRecordErr)
	require.Equal(t, record.RunID, reusedRecord.RunID)
	require.Equal(t, record.WorkloadID, reusedRecord.WorkloadID)
	require.Equal(t, record.StdOutFile, reusedRecord.StdOutFile)
	require.Equal(t, record.StdErrFile, reusedRecord.StdErrFile)
	owned, ownedErr := testStateStore.ListPersistentProcessesByWorkloadID(ctx, record.WorkloadID)
	require.NoError(t, ownedErr)
	require.Len(t, owned, 1)
	require.Equal(t, record.PID, owned[0].PID)
	require.NoError(t, client.Delete(ctx, second))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, second)
	spec.Process.Args = []string{"changed"}
	third := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "replacement-process", Namespace: reuseNamespace.Name}, Spec: *spec.DeepCopy()}
	require.NoError(t, client.Create(ctx, third))
	replaced := waitLogicalProcessPhase(t, ctx, third.NamespacedName(), apiv2.LogicalProcessPhaseRunning)
	require.NotEqual(t, *created.Status.PID, *replaced.Status.PID)
	replacedRecord, replacedRecordErr := testStateStore.GetPersistentProcess(ctx, third.GetLeaseKey())
	require.NoError(t, replacedRecordErr)
	require.Empty(t, replacedRecord.WorkloadID)
	retiredOwnerRecords, retiredOwnerErr := testStateStore.ListPersistentProcessesByWorkloadID(ctx, record.WorkloadID)
	require.NoError(t, retiredOwnerErr)
	require.Empty(t, retiredOwnerRecords)
	waitOutputFilesRemoved(t, ctx, record.StdOutFile, record.StdErrFile)
	require.True(t, process.IsProcessGoneErr(testProcessExecutor.CheckProcessRunning(record.ProcessHandle())))
	previous := &apiv2.PhysicalProcess{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: reuseNamespace.Name, Name: "logical-" + string(third.UID) + "-previous"}, previous))
	require.True(t, previous.Spec.Stop)
	require.Equal(t, *created.Status.PID, *previous.Spec.PID)
	require.Equal(t, apiv2.PhysicalProcessPhaseExited, previous.Status.Phase)
	require.NoError(t, retryOnConflict(ctx, third.NamespacedName(), func(updateCtx context.Context, current *apiv2.LogicalProcess) error {
		current.Spec.Stop = true
		return client.Update(updateCtx, current)
	}))
	waitLogicalProcessPhase(t, ctx, third.NamespacedName(), apiv2.LogicalProcessPhaseExited)
	require.NoError(t, client.Delete(ctx, third))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, third)
	waitOutputFilesRemoved(t, ctx, replaced.Status.RuntimeLogs.StdoutFile, replaced.Status.RuntimeLogs.StderrFile)
}

// Verifies that LogicalProcess existing mode binds the supplied identity and publishes owned
// endpoints without launching a process. Deletion retains the process and services, withdraws
// endpoints, and stale PID identities never stop the current process.
func TestV2LogicalProcessControllerExistingIdentity(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-process-existing")
	services := []*apiv2.LogicalService{
		{ObjectMeta: metav1.ObjectMeta{Name: "tcp", Namespace: namespace.Name},
			Spec: apiv2.LogicalServiceSpec{Protocol: commonapi.PortProtocolTCP, AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}},
		{ObjectMeta: metav1.ObjectMeta{Name: "udp", Namespace: namespace.Name},
			Spec: apiv2.LogicalServiceSpec{Protocol: commonapi.PortProtocolUDP, AddressAllocationMode: apiv2.ServiceAddressAllocationModeProxyless}},
	}
	for _, service := range services {
		require.NoError(t, client.Create(ctx, service))
	}
	handle := seedAdoptablePhysicalProcess(t, ctx, "v2-logical-process-existing-command")
	pid := int64(handle.Pid)
	existing := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: namespace.Name},
		Spec: apiv2.LogicalProcessSpec{Mode: apiv2.LogicalProcessModeExisting, PID: &pid, IdentityTimestamp: metav1.NewMicroTime(handle.IdentityTime),
			Ports: []apiv2.LogicalProcessPort{
				{LogicalServiceBinding: apiv2.LogicalServiceBinding{Name: "http", ServiceRef: services[0].Name}, Address: networking.IPv4LocalhostDefaultAddress, Port: 8080},
				{LogicalServiceBinding: apiv2.LogicalServiceBinding{Name: "udp", ServiceRef: services[1].Name}, Address: networking.IPv6LocalhostDefaultAddress, Port: 9090},
			}}}
	require.NoError(t, client.Create(ctx, existing))
	running := waitLogicalProcessPhase(t, ctx, existing.NamespacedName(), apiv2.LogicalProcessPhaseRunning)
	require.Equal(t, pid, *running.Status.PID)
	var endpoints apiv2.ServiceEndpointList
	require.NoError(t, client.List(ctx, &endpoints, ctrl_client.InNamespace(namespace.Name)))
	var endpointSpecs []apiv2.ServiceEndpointSpec
	for i := range endpoints.Items {
		endpoint := &endpoints.Items[i]
		require.True(t, metav1.IsControlledBy(endpoint, running))
		endpointSpecs = append(endpointSpecs, endpoint.Spec)
	}
	require.ElementsMatch(t, []apiv2.ServiceEndpointSpec{
		{ServiceRef: services[0].Name, Addresses: []apiv2.ServiceAddress{{Address: networking.IPv4LocalhostDefaultAddress, Port: 8080}}},
		{ServiceRef: services[1].Name, Addresses: []apiv2.ServiceAddress{{Address: networking.IPv6LocalhostDefaultAddress, Port: 9090}}},
	}, endpointSpecs)
	require.NoError(t, client.Delete(ctx, existing))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, existing)
	for i := range endpoints.Items {
		ctrl_testutil.WaitObjectDeleted(t, ctx, client, &endpoints.Items[i])
	}
	for _, service := range services {
		retained := waitObjectAssumesState(t, ctx, service.NamespacedName(), func(current *apiv2.LogicalService) (bool, error) {
			return current.Status.Phase == apiv2.LogicalServicePhasePending && !logicalServiceReady(current), nil
		})
		require.Equal(t, service.UID, retained.UID)
	}
	require.NoError(t, testProcessExecutor.CheckProcessRunning(handle))
	stale := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "stale", Namespace: namespace.Name}, Spec: *existing.Spec.DeepCopy()}
	stale.Spec.IdentityTimestamp = metav1.NewMicroTime(handle.IdentityTime.Add(-time.Hour))
	stale.Spec.Stop = true
	require.NoError(t, client.Create(ctx, stale))
	staleFailure := waitLogicalProcessPhase(t, ctx, stale.NamespacedName(), apiv2.LogicalProcessPhaseFailed)
	requireReadyCondition(t, staleFailure.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalProcessReasonFailedToStart)
	require.NoError(t, testProcessExecutor.CheckProcessRunning(handle))
	require.NoError(t, client.Delete(ctx, stale))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, stale)
	require.NoError(t, testProcessExecutor.CheckProcessRunning(handle))
	require.Len(t, testProcessExecutor.FindAll([]string{"v2-logical-process-existing-command"}, "", nil), 1)
	var remainingEndpoints apiv2.ServiceEndpointList
	require.NoError(t, client.List(ctx, &remainingEndpoints, ctrl_client.InNamespace(namespace.Name)))
	require.Empty(t, remainingEndpoints.Items)
}

// Verifies that LogicalProcess does not launch a process when created with stop requested.
func TestV2LogicalProcessControllerDoesNotLaunchStoppedProcess(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-process-stopped")
	resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "stopped", Namespace: namespace.Name},
		Spec: apiv2.LogicalProcessSpec{Stop: true, Process: &apiv2.LogicalProcessConfig{ExecutablePath: "v2-logical-process-stopped-command"}}}
	require.NoError(t, client.Create(ctx, resource))
	waitLogicalProcessPhase(t, ctx, resource.NamespacedName(), apiv2.LogicalProcessPhaseExited)
	require.Empty(t, testProcessExecutor.FindAll([]string{resource.Spec.Process.ExecutablePath}, "", nil))
}

// Verifies that LogicalProcess discards a stale PID record despite output removal failure,
// creates a new process, and does not stop the unrelated process currently using that PID.
func TestV2LogicalProcessControllerRejectsReusedPersistentPIDWithBusyOutput(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-process-stale-record")
	currentHandle := seedAdoptablePhysicalProcess(t, ctx, "v2-logical-process-reused-pid-command")
	resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "process", Namespace: namespace.Name},
		Spec: apiv2.LogicalProcessSpec{Mode: apiv2.LogicalProcessModePersistent, ProcessName: namespace.Name,
			Process: &apiv2.LogicalProcessConfig{ExecutablePath: "v2-logical-process-new-pid-command"}}}
	key, _, keyErr := resource.Spec.GetLifecycleKey()
	require.NoError(t, keyErr)
	stdoutPath, stderrPath := filepath.Join(t.TempDir(), "old-out"), filepath.Join(t.TempDir(), "old-err")
	require.NoError(t, os.Mkdir(stdoutPath, 0700))
	obstruction := filepath.Join(stdoutPath, "busy")
	require.NoError(t, usvc_io.WriteFile(obstruction, []byte("busy"), osutil.PermissionOnlyOwnerReadWrite))
	require.NoError(t, usvc_io.WriteFile(stderrPath, []byte("stale errors"), osutil.PermissionOnlyOwnerReadWrite))
	require.NoError(t, testStateStore.UpsertPersistentProcess(ctx, statestore.PersistentProcessRecord{
		ResourceKey: resource.GetLeaseKey(), LifecycleKey: key, PID: currentHandle.Pid,
		IdentityTime: currentHandle.IdentityTime.Add(-time.Hour), RunID: "stale-run",
		StdOutFile: stdoutPath, StdErrFile: stderrPath,
	}))
	require.NoError(t, client.Create(ctx, resource))
	running := waitLogicalProcessPhase(t, ctx, resource.NamespacedName(), apiv2.LogicalProcessPhaseRunning)
	require.NotEqual(t, int64(currentHandle.Pid), *running.Status.PID)
	require.NoError(t, testProcessExecutor.CheckProcessRunning(currentHandle))
	stored, storedErr := testStateStore.GetPersistentProcess(ctx, resource.GetLeaseKey())
	require.NoError(t, storedErr)
	require.Equal(t, *running.Status.PID, int64(stored.PID))
	require.FileExists(t, obstruction)
	waitOutputFilesRemoved(t, ctx, stderrPath)
}

// Verifies that LogicalProcess stops the old process and replaces its persistent record
// without waiting for retired output removal to succeed.
func TestV2LogicalProcessControllerReplacesProcessDespiteOutputRemovalFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-process-retired-output-retry")
	first := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "process", Namespace: namespace.Name},
		Spec: apiv2.LogicalProcessSpec{Mode: apiv2.LogicalProcessModePersistent, ProcessName: namespace.Name,
			Process: &apiv2.LogicalProcessConfig{ExecutablePath: "v2-process-retired-output-command"}}}
	require.NoError(t, client.Create(ctx, first))
	waitLogicalProcessPhase(t, ctx, first.NamespacedName(), apiv2.LogicalProcessPhaseRunning)
	record, recordErr := testStateStore.GetPersistentProcess(ctx, first.GetLeaseKey())
	require.NoError(t, recordErr)
	require.NoError(t, client.Delete(ctx, first))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, first)
	saved := record.StdOutFile + ".saved"
	obstruction := filepath.Join(record.StdOutFile, "busy")
	t.Cleanup(func() {
		_ = os.Remove(obstruction)
		_ = os.Remove(record.StdOutFile)
		_ = os.Remove(saved)
	})
	require.NoError(t, os.Rename(record.StdOutFile, saved))
	require.NoError(t, os.Mkdir(record.StdOutFile, 0700))
	require.NoError(t, usvc_io.WriteFile(obstruction, []byte("busy"), osutil.PermissionOnlyOwnerReadWrite))
	replacement := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: first.Name, Namespace: namespace.Name}, Spec: *first.Spec.DeepCopy()}
	replacement.Spec.Process.Args = []string{"replacement"}
	require.NoError(t, client.Create(ctx, replacement))
	replaced := waitLogicalProcessPhase(t, ctx, replacement.NamespacedName(), apiv2.LogicalProcessPhaseRunning)
	require.NotEqual(t, int64(record.PID), *replaced.Status.PID)
	require.True(t, process.IsProcessGoneErr(testProcessExecutor.CheckProcessRunning(record.ProcessHandle())))
	newRecord, newRecordErr := testStateStore.GetPersistentProcess(ctx, replacement.GetLeaseKey())
	require.NoError(t, newRecordErr)
	require.Equal(t, replaced.Status.RuntimeLogs.StdoutFile, newRecord.StdOutFile)
	require.FileExists(t, obstruction)
	waitOutputFilesRemoved(t, ctx, record.StdErrFile)
	require.NoError(t, retryOnConflict(ctx, replacement.NamespacedName(), func(updateCtx context.Context, current *apiv2.LogicalProcess) error {
		current.Spec.Stop = true
		return client.Update(updateCtx, current)
	}))
	waitLogicalProcessPhase(t, ctx, replacement.NamespacedName(), apiv2.LogicalProcessPhaseExited)
	require.NoError(t, client.Delete(ctx, replacement))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, replacement)
}

func waitLogicalProcessPhase(t *testing.T, ctx context.Context, name types.NamespacedName, phase apiv2.LogicalProcessPhase) *apiv2.LogicalProcess {
	t.Helper()
	return waitObjectAssumesState(t, ctx, name, func(current *apiv2.LogicalProcess) (bool, error) {
		return current.Status.Phase == phase, nil
	})
}

// Verifies that LogicalProcess namespace cleanup removes LogicalProcess and PhysicalProcess resources,
// stops session processes, and preserves persistent processes.
func TestV2LogicalProcessControllerNamespaceCleanup(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-process-namespace")
	handles := make(map[apiv2.LogicalProcessMode]process.ProcessHandle)
	for _, mode := range []apiv2.LogicalProcessMode{apiv2.LogicalProcessModeSession, apiv2.LogicalProcessModePersistent} {
		resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: string(mode), Namespace: namespace.Name},
			Spec: apiv2.LogicalProcessSpec{Mode: mode, ProcessName: namespace.Name + "-" + string(mode),
				Process: &apiv2.LogicalProcessConfig{ExecutablePath: "v2-logical-process-namespace-" + string(mode)}}}
		require.NoError(t, client.Create(ctx, resource))
		running := waitLogicalProcessPhase(t, ctx, resource.NamespacedName(), apiv2.LogicalProcessPhaseRunning)
		pid, pidErr := process.Int64_ToPidT(*running.Status.PID)
		require.NoError(t, pidErr)
		handles[mode] = process.NewHandle(pid, running.Status.IdentityTimestamp.Time)
	}
	require.NoError(t, client.Delete(ctx, namespace))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
	require.True(t, process.IsProcessGoneErr(testProcessExecutor.CheckProcessRunning(handles[apiv2.LogicalProcessModeSession])))
	require.NoError(t, testProcessExecutor.CheckProcessRunning(handles[apiv2.LogicalProcessModePersistent]))
}

// Verifies that LogicalProcess eventually reports Stopped after Stop is requested during an
// in-flight launch, without duplicate launches or a surviving process.
func TestV2LogicalProcessControllerStopsDuringStartup(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	t.Cleanup(cancel)
	namespace := createV2ExecNamespace(t, ctx, client, "v2-process-cancel-startup")
	command := namespace.Name + "-" + string(namespace.UID)
	started, release := testProcessExecutor.BlockStartProcess(internal_testutil.ProcessSearchCriteria{Command: []string{command}})
	t.Cleanup(release)
	resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "process", Namespace: namespace.Name},
		Spec: apiv2.LogicalProcessSpec{Process: &apiv2.LogicalProcessConfig{ExecutablePath: command}}}
	require.NoError(t, client.Create(ctx, resource))
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("physical process launch did not start")
	}
	require.NoError(t, client.Patch(ctx, resource,
		ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	release()
	stopped := waitObjectAssumesState(t, ctx, resource.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
		return current.Status.Phase == apiv2.LogicalProcessPhaseExited, nil
	})
	requireReadyCondition(t, stopped.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalProcessReasonStopped)
	require.LessOrEqual(t, len(testProcessExecutor.FindAll([]string{command}, "", nil)), 1)
	require.Empty(t, testProcessExecutor.FindAll([]string{command}, "", func(execution *internal_testutil.ProcessExecution) bool {
		return execution.Running()
	}))
	require.NoError(t, client.Delete(ctx, resource))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, resource)
	physical := &apiv2.PhysicalProcess{ObjectMeta: metav1.ObjectMeta{Name: stopped.Status.PhysicalProcessRef, Namespace: namespace.Name}}
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, physical)
}

// Verifies that LogicalProcess requests physical resource deletion during an in-flight retained launch,
// preserves its identity for ownership recording, and does not block unrelated process launches.
func TestV2LogicalProcessControllerDeletesDuringRetainedLaunch(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"logical", "namespace"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
			defer cancel()
			namespace := createV2ExecNamespace(t, ctx, client, "v2-logical-process-delete-launch-"+target)
			command := namespace.Name + "-" + string(namespace.UID)
			started, release := testProcessExecutor.BlockStartProcess(internal_testutil.ProcessSearchCriteria{Command: []string{command}})
			t.Cleanup(release)
			resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "process", Namespace: namespace.Name},
				Spec: apiv2.LogicalProcessSpec{Mode: apiv2.LogicalProcessModePersistent, ProcessName: namespace.Name,
					Process: &apiv2.LogicalProcessConfig{ExecutablePath: command}}}
			require.NoError(t, client.Create(ctx, resource))
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("physical process launch did not start")
			}
			unrelated := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: namespace.Name},
				Spec: apiv2.LogicalProcessSpec{Process: &apiv2.LogicalProcessConfig{ExecutablePath: "v2-unrelated-process-" + target}}}
			require.NoError(t, client.Create(ctx, unrelated))
			waitObjectAssumesState(t, ctx, unrelated.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
				return current.Status.Phase == apiv2.LogicalProcessPhaseRunning, nil
			})
			physical := &apiv2.PhysicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "logical-" + string(resource.UID), Namespace: namespace.Name}}
			if target == "logical" {
				require.NoError(t, client.Delete(ctx, resource))
			} else {
				require.NoError(t, client.Delete(ctx, namespace))
			}
			waitObjectAssumesState(t, ctx, resource.NamespacedName(),
				func(current *apiv2.LogicalProcess) (bool, error) { return !current.DeletionTimestamp.IsZero(), nil })
			waitObjectAssumesState(t, ctx, physical.NamespacedName(), func(current *apiv2.PhysicalProcess) (bool, error) {
				return !current.DeletionTimestamp.IsZero(), nil
			})
			require.NoError(t, client.Get(ctx, physical.NamespacedName(), physical))
			require.Contains(t, physical.Finalizers, controllers.LogicalPhysicalHoldFinalizer)
			require.Contains(t, physical.Finalizers, apiv2.GroupName+"/physicalprocess-reconciler")
			release()
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, physical)
			record, recordErr := testStateStore.GetPersistentProcess(ctx, resource.GetLeaseKey())
			require.NoError(t, recordErr)
			require.NoError(t, testProcessExecutor.CheckProcessRunning(record.ProcessHandle()))
			require.Len(t, testProcessExecutor.FindAll([]string{command}, "", nil), 1)
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, resource)
			if target == "logical" {
				require.NoError(t, client.Delete(ctx, namespace))
			}
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, namespace)
			ctrl_testutil.WaitObjectDeleted(t, ctx, client, unrelated)
			require.NoError(t, testProcessExecutor.StopProcess(ctx, record.ProcessHandle()))
			require.NoError(t, logs.RemoveOutputFiles(ctx, record.StdOutFile, record.StdErrFile))
			require.NoError(t, testStateStore.DeletePersistentProcess(ctx, resource.GetLeaseKey()))
		})
	}
}

// Verifies that a LogicalProcess whose launch failed keeps its Failed/FailedToStart outcome after a later Stop request.
func TestV2LogicalProcessControllerPreservesLaunchFailureAfterStopRequest(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createV2ExecNamespace(t, ctx, client, "v2-logical-process-failed-stop")
	command := namespace.Name + "-" + string(namespace.UID)
	criteria := internal_testutil.ProcessSearchCriteria{Command: []string{command}}
	testProcessExecutor.InstallAutoExecution(internal_testutil.AutoExecution{
		Condition: criteria,
		StartupError: func(*internal_testutil.ProcessExecution) error {
			return errors.New("simulated launch failure")
		},
	})
	t.Cleanup(func() { testProcessExecutor.RemoveAutoExecution(criteria) })
	resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "process", Namespace: namespace.Name},
		Spec: apiv2.LogicalProcessSpec{Process: &apiv2.LogicalProcessConfig{ExecutablePath: command}}}
	require.NoError(t, client.Create(ctx, resource))
	failed := waitLogicalProcessPhase(t, ctx, resource.NamespacedName(), apiv2.LogicalProcessPhaseFailed)
	requireReadyCondition(t, failed.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalProcessReasonFailedToStart)
	require.NoError(t, client.Patch(ctx, resource, ctrl_client.RawPatch(types.MergePatchType, []byte(`{"spec":{"stop":true}}`))))
	stopped := waitObjectAssumesState(t, ctx, resource.NamespacedName(), func(current *apiv2.LogicalProcess) (bool, error) {
		ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
		return ready != nil && ready.ObservedGeneration == current.Generation, nil
	})
	require.Equal(t, apiv2.LogicalProcessPhaseFailed, stopped.Status.Phase)
	requireReadyCondition(t, stopped.Status.Conditions, metav1.ConditionFalse, apiv2.LogicalProcessReasonFailedToStart)
	require.NoError(t, client.Delete(ctx, resource))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, resource)
}

func forceRemoveLogicalProcessPhysical(
	t *testing.T, ctx context.Context, apiClient ctrl_client.Client, physical *apiv2.PhysicalProcess,
) {
	t.Helper()
	// Violate the logical hold before graceful deletion can report an orderly runtime exit.
	require.NoError(t, retryOnConflictEx(ctx, apiClient, physical.NamespacedName(), func(updateCtx context.Context, current *apiv2.PhysicalProcess) error {
		patch := ctrl_client.MergeFromWithOptions(current.DeepCopy(), ctrl_client.MergeFromWithOptimisticLock{})
		current.Finalizers = slices.DeleteFunc(current.Finalizers, func(finalizer string) bool {
			return finalizer == controllers.LogicalPhysicalHoldFinalizer
		})
		return apiClient.Patch(updateCtx, current, patch)
	}))
	require.NoError(t, apiClient.Delete(ctx, physical))
}

// Verifies that LogicalProcess projects terminal PhysicalProcess launch failure and releases the
// persistent startup lease even when no process was successfully launched.
func TestV2LogicalProcessControllerDeletesAfterLaunchFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, defaultIntegrationTestTimeout)
	defer cancel()
	namespace := createActiveV2Namespace(t, ctx, "v2-logical-process-delete-failure")
	command := "v2-logical-process-delete-failure-command"
	criteria := internal_testutil.ProcessSearchCriteria{Command: []string{command}}
	testProcessExecutor.InstallAutoExecution(internal_testutil.AutoExecution{Condition: criteria,
		StartupError: func(*internal_testutil.ProcessExecution) error { return errors.New("launch unavailable") }})
	defer testProcessExecutor.RemoveAutoExecution(criteria)
	resource := &apiv2.LogicalProcess{ObjectMeta: metav1.ObjectMeta{Name: "process", Namespace: namespace.Name},
		Spec: apiv2.LogicalProcessSpec{Mode: apiv2.LogicalProcessModePersistent, ProcessName: namespace.Name,
			Process: &apiv2.LogicalProcessConfig{ExecutablePath: command}}}
	require.NoError(t, client.Create(ctx, resource))
	waitObjectAssumesState(t, ctx, types.NamespacedName{Namespace: namespace.Name, Name: "logical-" + string(resource.UID)},
		func(current *apiv2.PhysicalProcess) (bool, error) {
			ready := apimeta.FindStatusCondition(current.Status.Conditions, string(apiv2.ConditionReady))
			return ready != nil && ready.Reason == string(apiv2.PhysicalProcessReasonLaunchFailed), nil
		})
	waitLogicalProcessPhase(t, ctx, resource.NamespacedName(), apiv2.LogicalProcessPhaseFailed)
	require.NoError(t, client.Delete(ctx, resource))
	ctrl_testutil.WaitObjectDeleted(t, ctx, client, resource)
	require.ErrorIs(t, testStateStore.VerifyResourceLeaseHeld(ctx, resource, testResourceLeaseOwner), statestore.ErrResourceLeaseNotHeld)
	_, recordErr := testStateStore.GetPersistentProcess(ctx, resource.GetLeaseKey())
	require.ErrorIs(t, recordErr, statestore.ErrPersistentProcessNotFound)
}
