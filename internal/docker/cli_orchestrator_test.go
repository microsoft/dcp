/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"

	ct "github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/pubsub"
	internal_testutil "github.com/microsoft/dcp/internal/testutil"
	"github.com/microsoft/dcp/internal/testutil/commandstreams"
	"github.com/microsoft/dcp/pkg/concurrency"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/maps"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

const (
	actionTimeout   = 5 * time.Second
	actionPoll      = 200 * time.Millisecond
	pollImmediately = true // Don't wait before polling for the first time
)

// Verifies that Docker copies tar streams to the selected container destination,
// closes the archive, and surfaces command launch failures.
func TestCopyFilesArchive(t *testing.T) {
	t.Parallel()
	commandstreams.VerifyTarCopy(t, []string{"docker"}, func(ctx context.Context, executor process.Executor, archive io.ReadCloser) error {
		orchestrator := NewDockerCliOrchestrator(testr.New(t), executor)
		return orchestrator.CopyFiles(ctx, ct.CopyFilesOptions{Container: "pinned-id", Destination: "/workspace", Archive: archive})
	})
}

// Verifies that Docker exec forwards caller-owned stdin without a TTY, preserves raw duplex IO,
// keeps stderr separate and retains its existing completion, cancellation and startup-failure behavior.
func TestExecContainerStreams(t *testing.T) {
	t.Parallel()
	commandstreams.VerifyCommandStreams(t, []string{"docker", "exec"}, true, []string{"pinned-id", "adapter", "--flag"},
		func(ctx context.Context, executor process.Executor, stdin io.Reader, stdout, stderr io.WriteCloser) (<-chan int32, error) {
			orchestrator := NewDockerCliOrchestrator(testr.New(t), executor)
			return orchestrator.ExecContainer(ctx, ct.ExecContainerOptions{
				Container: "pinned-id", Command: "adapter", Args: []string{"--flag"}, StdInStream: stdin,
				StreamCommandOptions: ct.StreamCommandOptions{StdOutStream: stdout, StdErrStream: stderr},
			})
		})
}

// Verifies that Docker attached start forwards caller-owned stdin with --interactive only when supplied, keeps stderr
// separate, and reports completion, cancellation and startup failure like other attached commands.
func TestStartAttachedContainerStreams(t *testing.T) {
	t.Parallel()
	commandstreams.VerifyCommandStreams(t, []string{"docker", "container", "start", "--attach"}, true, []string{"pinned-id"},
		func(ctx context.Context, executor process.Executor, stdin io.Reader, stdout, stderr io.WriteCloser) (<-chan int32, error) {
			orchestrator := NewDockerCliOrchestrator(testr.New(t), executor)
			return orchestrator.StartAttachedContainer(ctx, ct.StartAttachedContainerOptions{
				Container: "pinned-id", StdInStream: stdin,
				StreamCommandOptions: ct.StreamCommandOptions{StdOutStream: stdout, StdErrStream: stderr},
			})
		})
}

func TestExpectStringsSingleLine(t *testing.T) {
	b := bytes.Buffer{}

	// Empty output should produce error
	require.Error(t, ct.ExpectCliStrings(&b, []string{"foo"}))

	b.WriteString("something\n else")
	// Must expect something
	require.Error(t, ct.ExpectCliStrings(&b, []string{}))
	// Cannot expect empty string
	require.Error(t, ct.ExpectCliStrings(&b, []string{"something", ""}))
	b.Reset()

	// Just the expected string
	b.WriteString("foo")
	require.NoError(t, ct.ExpectCliStrings(&b, []string{"foo"}))
	b.Reset()

	// Expected string with some whitespace around it
	b.WriteString(" foo   ")
	require.NoError(t, ct.ExpectCliStrings(&b, []string{"foo"}))
	b.Reset()

	// Expected string ending with line feed
	b.WriteString(" foo\n\n")
	require.NoError(t, ct.ExpectCliStrings(&b, []string{"foo"}))
	b.Reset()

	// Expected string on the second line of text
	b.WriteString("  \nfoo\n")
	require.NoError(t, ct.ExpectCliStrings(&b, []string{"foo"}))
	b.Reset()

	// Expected string does not match actual data (should fail)
	b.WriteString("bar")
	require.Error(t, ct.ExpectCliStrings(&b, []string{"foo"}))
	b.Reset()
}

func TestExpectStringsMultiline(t *testing.T) {
	b := bytes.Buffer{}

	// Expected strings, exactly
	b.WriteString("foo\nbar \n  baz")
	require.NoError(t, ct.ExpectCliStrings(&b, []string{"foo", "bar", "baz"}))
	b.Reset()

	// Some, but not all strings match
	// .. mismatch at the beginning
	b.WriteString("foo\nbar \n  baz")
	require.Error(t, ct.ExpectCliStrings(&b, []string{"notFoo", "bar", "baz"}))
	b.Reset()
	// .. mismatch in the middle
	b.WriteString("foo\nbar \n  baz")
	require.Error(t, ct.ExpectCliStrings(&b, []string{"foo", "notBar", "baz"}))
	b.Reset()
	// .. mismatch at the end
	b.WriteString("foo\nbar \n  baz")
	require.Error(t, ct.ExpectCliStrings(&b, []string{"foo", "bar", "notBaz"}))
	b.Reset()

	// Less data than expected
	b.WriteString("foo\nbar")
	require.Error(t, ct.ExpectCliStrings(&b, []string{"foo", "bar", "baz"}))
	b.Reset()

	// More data than expected is OK
	b.WriteString("foo\nbar \n  baz")
	require.NoError(t, ct.ExpectCliStrings(&b, []string{"foo", "bar"}))
	b.Reset()
}

// Verifies that unmarshalContainer normalizes runtime names and preserves separate entrypoint,
// command, and environment values while retaining combined arguments for existing consumers.
func TestUnmarshalContainerPreservesLaunchConfiguration(t *testing.T) {
	t.Parallel()

	inspected := ct.InspectedContainer{}
	err := unmarshalContainer([]byte(`{"Id":"container-id","Name":"/container-name","Config":{"Entrypoint":["entrypoint","--entrypoint-arg"],"Cmd":["command","--command-arg"],"Env":["RUNTIME=value"]}}`), &inspected)

	require.NoError(t, err)
	require.Equal(t, "container-name", inspected.Name)
	require.Equal(t, []string{"entrypoint", "--entrypoint-arg"}, inspected.Entrypoint)
	require.Equal(t, []string{"command", "--command-arg"}, inspected.Command)
	require.Equal(t, []string{"entrypoint", "--entrypoint-arg", "command", "--command-arg"}, inspected.Args)
	require.Equal(t, map[string]string{"RUNTIME": "value"}, inspected.Env)
}

func TestInspectedContainerDeserialization(t *testing.T) {
	b := bytes.Buffer{}

	// Empty output should produce empty slice
	vols, err := asObjects(&b, unmarshalVolume)
	require.NoError(t, err)
	require.Empty(t, vols)

	// One record
	b.WriteString(`{"CreatedAt":"2023-01-06T23:29:43Z","Driver":"local","Labels":{},"Mountpoint":"/var/lib/docker/volumes/foo/_data","Name":"foo","Options":{},"Scope":"local"}`)
	vols, err = asObjects(&b, unmarshalVolume)
	require.NoError(t, err)
	require.Len(t, vols, 1)
	creationTime, _ := time.Parse(time.RFC3339, "2023-01-06T23:29:43Z")
	expected := ct.InspectedVolume{
		Name:       "foo",
		Driver:     "local",
		Scope:      "local",
		MountPoint: "/var/lib/docker/volumes/foo/_data",
		CreatedAt:  creationTime,
		Labels:     make(map[string]string),
	}
	require.EqualValues(t, expected, vols[0])
	b.Reset()

	// One record with whitespace around
	b.WriteString(`
	{"CreatedAt":"2023-01-06T23:29:43Z","Driver":"local","Labels":{},"Mountpoint":"/var/lib/docker/volumes/foo/_data","Name":"foo","Options":{},"Scope":"local"}

	`)
	vols, err = asObjects(&b, unmarshalVolume)
	require.NoError(t, err)
	require.Len(t, vols, 1)
	b.Reset()

	// Two records, with some whitespace
	b.WriteString(`
	{"CreatedAt":"2023-01-06T23:29:43Z","Driver":"local","Labels":{},"Mountpoint":"/var/lib/docker/volumes/foo/_data","Name":"foo","Options":{},"Scope":"local"}
	{"CreatedAt":"2022-12-22T17:45:33Z","Driver":"local","Labels":{"com.docker.compose.project":"db","com.docker.compose.version":"2.13.0","com.docker.compose.volume":"sql-data"},"Mountpoint":"/var/lib/docker/volumes/db_sql-data/_data","Name":"db_sql-data","Options":null,"Scope":"local"}

	`)
	vols, err = asObjects(&b, unmarshalVolume)
	require.NoError(t, err)
	require.Len(t, vols, 2)
	b.Reset()

	// Two records, no whitespace (but records separated by newline)
	b.WriteString(`{"CreatedAt":"2023-01-06T23:29:43Z", "Driver":"local", "Labels":{}, "Mountpoint":"/var/lib/docker/volumes/foo/_data", "Name":"foo", "Options":{}, "Scope":"local" }
	{"CreatedAt":"2022-12-22T17:45:33Z", "Driver":"local", "Labels":{"com.docker.compose.project":"db","com.docker.compose.version":"2.13.0","com.docker.compose.volume":"sql-data"}, "Mountpoint":"/var/lib/docker/volumes/db_sql-data/_data","Name":"db_sql-data","Options":null,"Scope":"local"}`)
	vols, err = asObjects(&b, unmarshalVolume)
	require.NoError(t, err)
	require.Len(t, vols, 2)
	// Make sure the labels un-marshalled properly
	require.EqualValues(t,
		map[string]string{
			"com.docker.compose.project": "db",
			"com.docker.compose.version": "2.13.0",
			"com.docker.compose.volume":  "sql-data",
		}, vols[1].Labels)
}

// Verifies that InspectVolumes recognizes local and Swarm missing-volume errors,
// preserves diagnostics, and leaves unrelated failures unmatched.
func TestInspectVolumesClassifiesMissingVolumeErrors(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		stderr   string
		notFound bool
	}{
		{
			name:     "local volume",
			stderr:   "Error response from daemon: get missing-volume: no such volume\n",
			notFound: true,
		},
		{
			name:     "Swarm volume",
			stderr:   "Error response from daemon: volume missing-volume not found\n",
			notFound: true,
		},
		{
			name:     "case insensitive",
			stderr:   "Error response from daemon: Volume missing-volume NOT FOUND\n",
			notFound: true,
		},
		{
			name:   "unrelated failure",
			stderr: "Error response from daemon: volume driver unavailable\n",
		},
		{
			name:   "unrelated missing resource",
			stderr: "Error response from daemon: network missing-network not found\n",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := testutil.GetTestContext(t, 0)
			defer cancel()
			executor := internal_testutil.NewTestProcessExecutor(ctx)
			t.Cleanup(func() {
				require.NoError(t, executor.Close())
			})
			inspectCommand := []string{"docker", "volume", "inspect", "--format", "{{json .}}", "missing-volume"}
			executor.InstallAutoExecution(internal_testutil.AutoExecution{
				Condition: internal_testutil.ProcessSearchCriteria{Command: inspectCommand},
				RunCommand: func(execution *internal_testutil.ProcessExecution) int32 {
					_, writeErr := execution.Cmd.Stderr.Write([]byte(testCase.stderr))
					require.NoError(t, writeErr)
					return 1
				},
			})
			orchestrator := NewDockerCliOrchestrator(testr.New(t), executor)

			volumes, inspectErr := orchestrator.InspectVolumes(ctx, ct.InspectVolumesOptions{Volumes: []string{"missing-volume"}})

			require.Empty(t, volumes)
			require.ErrorContains(t, inspectErr, testCase.stderr)
			require.ErrorIs(t, inspectErr, ct.ErrIncomplete)
			if testCase.notFound {
				require.ErrorIs(t, inspectErr, ct.ErrNotFound)
				require.NotErrorIs(t, inspectErr, ct.ErrUnmatched)
			} else {
				require.NotErrorIs(t, inspectErr, ct.ErrNotFound)
				require.ErrorIs(t, inspectErr, ct.ErrUnmatched)
			}
		})
	}
}

func TestReportsContainerEvents(t *testing.T) {
	t.Parallel()

	ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
	defer cancel()
	pe := internal_testutil.NewTestProcessExecutor(ctx)
	defer func() {
		require.NoError(t, pe.Close())
	}()
	dco := NewDockerCliOrchestrator(testr.New(t), pe)

	sub, evtC := subscribe(t, ctx, dco)

	// The first subscription should trigger "docker events" execution
	dockerExec := waitForDockerEventsExecution(t, ctx, pe, nil)

	// Simulate container start event
	w := dockerExec.Cmd.Stdout
	evtText := []byte(`{"status":"create","id":"f97d15","from":"nginx","Type":"container","Action":"create","Actor":{"ID":"f97d15","Attributes":{"image":"nginx","maintainer":"NGINX Docker Maintainers <docker-maint@nginx.com>","name":"dreamy_lamport"}},"scope":"local","time":1674517581,"timeNano":1674517581499098260}` + "\n")
	written, err := w.Write(evtText)
	require.NoError(t, err)
	require.Equal(t, len(evtText), written)

	evtMsg, err := waitForEvent(ctx, evtC)
	require.NoError(t, err)
	require.Equal(t, ct.EventActionCreate, evtMsg.Action)
	require.Equal(t, ct.EventSourceContainer, evtMsg.Source)
	require.Equal(t, "f97d15", evtMsg.Actor.ID)
	require.Equal(t, "nginx", evtMsg.Attributes["image"])
	require.Equal(t, "dreamy_lamport", evtMsg.Attributes["name"])

	// Simulate container destroy event
	evtText = []byte(`{"status":"destroy","id":"e14fec","from":"nginx","Type":"container","Action":"destroy","Actor":{"ID":"e14fec","Attributes":{"image":"nginx","maintainer":"NGINX Docker Maintainers <docker-maint@nginx.com>","name":"epic_jepsen"}},"scope":"local","time":1674517605,"timeNano":1674517605994948172}` + "\n")
	written, err = w.Write(evtText)
	require.NoError(t, err)
	require.Equal(t, len(evtText), written)

	evtMsg, err = waitForEvent(ctx, evtC)
	require.NoError(t, err)
	require.Equal(t, ct.EventActionDestroy, evtMsg.Action)
	require.Equal(t, ct.EventSourceContainer, evtMsg.Source)
	require.Equal(t, "e14fec", evtMsg.Actor.ID)

	sub.Cancel()
	requireChanClosed(t, evtC, "The events channel should be closed when subscription is cancelled")
}

func TestReportsNetworkEvents(t *testing.T) {
	t.Parallel()

	ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
	defer cancel()
	executor := internal_testutil.NewTestProcessExecutor(ctx)
	defer func() {
		require.NoError(t, executor.Close())
	}()
	orchestrator := NewDockerCliOrchestrator(testr.New(t), executor)

	subscription, eventChannel := subscribeToNetworkEvents(t, ctx, orchestrator)
	dockerExecution := waitForDockerEventsExecution(t, ctx, executor, nil)

	eventText := []byte(`{"Type":"network","Action":"connect","Actor":{"ID":"network-id","Attributes":{"container":"container-id","name":"network-name","type":"bridge"}},"scope":"local","time":1674517581,"timeNano":1674517581499098260}` + "\n")
	written, writeErr := dockerExecution.Cmd.Stdout.Write(eventText)
	require.NoError(t, writeErr)
	require.Equal(t, len(eventText), written)

	eventMessage, eventErr := waitForEvent(ctx, eventChannel)
	require.NoError(t, eventErr)
	require.Equal(t, ct.EventSourceNetwork, eventMessage.Source)
	require.Equal(t, ct.EventActionConnect, eventMessage.Action)
	require.Equal(t, "network-id", eventMessage.Actor.ID)
	require.Equal(t, "container-id", eventMessage.Attributes["container"])
	require.Equal(t, "network-name", eventMessage.Attributes["name"])
	require.Equal(t, "bridge", eventMessage.Attributes["type"])

	subscription.Cancel()
	requireChanClosed(t, eventChannel, "The events channel should be closed when subscription is cancelled")
}

// Stops reporting events when subscription is cancelled (but other subscriptions continue)
func TestDoesNotReportEventsWhenSubscriptionCancelled(t *testing.T) {
	t.Parallel()

	ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
	defer cancel()
	pe := internal_testutil.NewTestProcessExecutor(ctx)
	defer func() {
		require.NoError(t, pe.Close())
	}()
	dco := NewDockerCliOrchestrator(testr.New(t), pe)

	sub, evtC := subscribe(t, ctx, dco)
	sub2, evtC2 := subscribe(t, ctx, dco)

	dockerExec := waitForDockerEventsExecution(t, ctx, pe, nil)
	w := dockerExec.Cmd.Stdout

	// Write a container event
	evtText := []byte(`{"status":"create","id":"f97d15","from":"nginx","Type":"container","Action":"create","Actor":{"ID":"f97d15","Attributes":{"image":"nginx","maintainer":"NGINX Docker Maintainers <docker-maint@nginx.com>","name":"dreamy_lamport"}},"scope":"local","time":1674517581,"timeNano":1674517581499098260}` + "\n")
	written, err := w.Write(evtText)
	require.NoError(t, err)
	require.Equal(t, len(evtText), written)

	// That event should be reported to both subscriptions
	_, err = waitForEvent(ctx, evtC)
	require.NoError(t, err)
	_, err = waitForEvent(ctx, evtC2)
	require.NoError(t, err)

	// Cancel first subscription, but keep the second
	sub.Cancel()
	requireChanClosed(t, evtC, "The events channel should be closed when first subscription is cancelled")

	// Write another event
	evtText = []byte(`{"status":"destroy","id":"e14fec","from":"nginx","Type":"container","Action":"destroy","Actor":{"ID":"e14fec","Attributes":{"image":"nginx","maintainer":"NGINX Docker Maintainers <docker-maint@nginx.com>","name":"epic_jepsen"}},"scope":"local","time":1674517605,"timeNano":1674517605994948172}` + "\n")
	written, err = w.Write(evtText)
	require.NoError(t, err)
	require.Equal(t, len(evtText), written)

	// The event should be delivered to the second subscription
	_, err = waitForEvent(ctx, evtC2)
	require.NoError(t, err)

	sub2.Cancel()
	requireChanClosed(t, evtC2, "The events channel should be closed when the second subscription is cancelled")
}

// Starts the event watcher when the first subscription is created, and stops it when the last subscription is cancelled.
// This cycle can be repeated more than once.
func TestStartsAndStopsEventWatcher(t *testing.T) {
	t.Parallel()

	ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
	defer cancel()
	pe := internal_testutil.NewTestProcessExecutor(ctx)
	defer func() {
		require.NoError(t, pe.Close())
	}()
	dco := NewDockerCliOrchestrator(testr.New(t), pe)

	sub, evtC := subscribe(t, ctx, dco)

	// A subscription should trigger "docker events" execution
	waitForDockerEventsExecution(t, ctx, pe, nil)

	sub.Cancel()
	requireChanClosed(t, evtC, "The events channel should be closed when the subscription is cancelled")

	pe.ClearHistory()

	sub, evtC = subscribe(t, ctx, dco)
	waitForDockerEventsExecution(t, ctx, pe, nil)
	sub2, evtC2 := subscribe(t, ctx, dco)

	sub.Cancel()
	requireChanClosed(t, evtC, "The events channel should be closed when the first subscription is cancelled")

	sub2.Cancel()
	requireChanClosed(t, evtC2, "The events channel should be closed when the second subscription is cancelled")
}

func TestUnmarshalListedNetworks(t *testing.T) {
	t.Parallel()

	listedNetworksText := []byte(
		`{ "CreatedAt": "2024-12-18 16:46:32.448140173 +0000 UTC", "Driver": "bridge", "ID": "6fa4fe834c76", "IPv6": "false", "Internal": "false", "Labels": "", "Name": "bridge", "Scope": "local" }` +
			"\n" +
			`{ "CreatedAt": "2024-12-18 16:55:25.971924863 +0000 UTC", "Driver": "bridge", "ID": "f2eaba83b5d3", "IPv6": "false", "Internal": "false", "Labels": "com.microsoft.developer.usvc-dev.creatorProcessId=31740,com.microsoft.developer.usvc-dev.creatorProcessStartTime=2024-12-18T08:54:45.161-08:00,com.microsoft.developer.usvc-dev.persistent=false", "Name": "default-aspire-network-3fovqi40qk","Scope": "local"}`,
	)
	var buf bytes.Buffer
	buf.Write(listedNetworksText)

	nets, err := asObjects(&buf, unmarshalListedNetwork)
	require.NoError(t, err)
	require.Len(t, nets, 2)

	require.Equal(t, "6fa4fe834c76", nets[0].ID)
	require.Len(t, nets[0].Labels, 0)

	require.Equal(t, "f2eaba83b5d3", nets[1].ID)
	require.Len(t, nets[1].Labels, 3)
	require.True(t, maps.HasExactValue(nets[1].Labels, "com.microsoft.developer.usvc-dev.persistent", "false"))

	_, timestampErr := time.Parse(osutil.RFC3339MiliTimestampFormat, nets[1].Labels["com.microsoft.developer.usvc-dev.creatorProcessStartTime"])
	require.NoError(t, timestampErr)
}

func TestUnmarshalInspectedNetworkReportsIPv6(t *testing.T) {
	t.Parallel()

	var network ct.InspectedNetwork
	unmarshalErr := unmarshalNetwork([]byte(`{
		"Id": "network-id",
		"Name": "ipv6-network",
		"Created": "2025-01-02T03:04:05Z",
		"Scope": "local",
		"Driver": "bridge",
		"EnableIPv6": true,
		"IPAM": {"Config": []},
		"Labels": {},
		"Containers": {}
	}`), &network)

	require.NoError(t, unmarshalErr)
	require.True(t, network.IPv6)
}

type contextObservingExecutor struct {
	process.Executor
	deadline    time.Time
	hasDeadline bool
}

func (executor *contextObservingExecutor) StartProcess(
	ctx context.Context,
	cmd *exec.Cmd,
	handler process.ProcessExitHandler,
	flags process.ProcessCreationFlag,
	sysCreateProcess process.SysCreateProcessFunc,
) (process.ProcessHandle, func(), error) {
	executor.deadline, executor.hasDeadline = ctx.Deadline()
	return executor.Executor.StartProcess(ctx, cmd, handler, flags, sysCreateProcess)
}

// Verifies that ensureSupportedDockerCliVersion uses the ordinary command timeout without extending an earlier caller deadline.
func TestDockerVersionCheckDeadline(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name          string
		parentTimeout time.Duration
	}{
		{name: "ordinary command timeout", parentTimeout: time.Minute},
		{name: "earlier caller deadline", parentTimeout: 5 * time.Second},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			testCtx, testCancel := testutil.GetTestContext(t, 0)
			defer testCancel()
			executor := internal_testutil.NewTestProcessExecutor(testCtx)
			t.Cleanup(func() {
				require.NoError(t, executor.Close())
			})
			installDockerVersionAutoExecution(executor, "Docker version 25.0.0, build 1234567\n", 0)
			observingExecutor := &contextObservingExecutor{Executor: executor}
			orchestrator := NewDockerCliOrchestrator(testr.New(t), observingExecutor).(*DockerCliOrchestrator)
			parentCtx, parentCancel := context.WithTimeout(testCtx, testCase.parentTimeout)
			defer parentCancel()
			parentDeadline, hasParentDeadline := parentCtx.Deadline()
			require.True(t, hasParentDeadline)

			before := time.Now()
			versionErr := orchestrator.ensureSupportedDockerCliVersion(parentCtx)
			after := time.Now()

			require.NoError(t, versionErr)
			require.True(t, observingExecutor.hasDeadline)
			if parentDeadline.Before(before.Add(ordinaryDockerCommandTimeout)) {
				require.Equal(t, parentDeadline, observingExecutor.deadline)
			} else {
				require.False(t, observingExecutor.deadline.Before(before.Add(ordinaryDockerCommandTimeout)))
				require.False(t, observingExecutor.deadline.After(after.Add(ordinaryDockerCommandTimeout)))
			}
		})
	}
}

func TestGetStatusChecksDockerVersionBeforeNetworks(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
	defer cancel()
	executor := internal_testutil.NewTestProcessExecutor(ctx)
	defer func() {
		require.NoError(t, executor.Close())
	}()
	dco := NewDockerCliOrchestrator(testr.New(t), executor).(*DockerCliOrchestrator)
	installDockerVersionAutoExecution(executor, "Docker version 25.0.0, build 1234567\n", 0)
	installDockerNetworkListAutoExecution(executor)

	status := dco.getStatus(ctx)

	require.True(t, status.Installed)
	require.True(t, status.Running)
	require.Empty(t, status.Error)
	require.Len(t, executor.FindAll([]string{"docker", "--version"}, "", nil), 1)
	require.Len(t, executor.FindAll([]string{"docker", "network", "ls"}, "", nil), 1)
}

func TestGetStatusRejectsUnsupportedDockerVersion(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
	defer cancel()
	executor := internal_testutil.NewTestProcessExecutor(ctx)
	defer func() {
		require.NoError(t, executor.Close())
	}()
	dco := NewDockerCliOrchestrator(testr.New(t), executor).(*DockerCliOrchestrator)
	installDockerVersionAutoExecution(executor, "Docker version 24.0.9, build 2936816\n", 0)
	installDockerNetworkListAutoExecution(executor)

	status := dco.getStatus(ctx)

	require.True(t, status.Installed)
	require.False(t, status.Running)
	require.Contains(t, status.Error, "requires Docker CLI version 25.0.0 or newer")
	require.Len(t, executor.FindAll([]string{"docker", "--version"}, "", nil), 1)
	require.Empty(t, executor.FindAll([]string{"docker", "network", "ls"}, "", nil))
}

func TestGetStatusRejectsInvalidDockerVersionOutput(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
	defer cancel()
	executor := internal_testutil.NewTestProcessExecutor(ctx)
	defer func() {
		require.NoError(t, executor.Close())
	}()
	dco := NewDockerCliOrchestrator(testr.New(t), executor).(*DockerCliOrchestrator)
	installDockerVersionAutoExecution(executor, "podman version 5.3.1\n", 0)
	installDockerNetworkListAutoExecution(executor)

	status := dco.getStatus(ctx)

	require.False(t, status.Installed)
	require.False(t, status.Running)
	require.Contains(t, status.Error, "may not be a valid Docker installation")
	require.Len(t, executor.FindAll([]string{"docker", "--version"}, "", nil), 1)
	require.Empty(t, executor.FindAll([]string{"docker", "network", "ls"}, "", nil))
}

func TestBackgroundStatusUpdatesRefresh(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, 5*time.Second)
	defer cancel()
	executor := internal_testutil.NewTestProcessExecutor(ctx)
	t.Cleanup(func() {
		require.NoError(t, executor.Close())
	})
	installDockerVersionAutoExecution(executor, "Docker version 25.0.0, build 1234567\n", 0)
	installDockerNetworkListAutoExecution(executor)

	orchestrator := NewDockerCliOrchestrator(testr.New(t), executor)
	backgroundCtx, backgroundCancel := context.WithCancel(ctx)
	defer backgroundCancel()
	orchestrator.EnsureBackgroundStatusUpdates(backgroundCtx)

	_, refreshErr := internal_testutil.WaitForCommand(
		executor,
		ctx,
		[]string{"docker", "network", "ls"},
		"",
		nil,
	)
	require.NoError(t, refreshErr)

	status := orchestrator.CheckStatus(ctx, ct.CachedRuntimeStatusAllowed)
	require.True(t, status.IsHealthy(), "expected healthy cached status: %+v", status)
	require.Len(t, executor.FindAll([]string{"docker", "--version"}, "", nil), 1)
	require.Len(t, executor.FindAll([]string{"docker", "network", "ls"}, "", nil), 1)
}

func TestApplyListContainersOptions(t *testing.T) {
	t.Parallel()

	args := applyListContainersOptions(
		[]string{"container", "ls", "--no-trunc"},
		ct.ListContainersOptions{
			All: true,
			Filters: ct.ListContainersFilters{
				LabelFilters:   []ct.LabelFilter{{Key: "owner", Value: "dcp"}},
				NetworkFilters: []string{"network-id"},
			},
		},
	)

	require.Equal(t, []string{
		"container", "ls", "--no-trunc", "--all",
		"--filter", "label=owner=dcp",
		"--filter", "network=network-id",
	}, args)
}

func TestStopContainersUsesCompatibleTimeoutFlag(t *testing.T) {
	t.Parallel()

	ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
	defer cancel()
	executor := internal_testutil.NewTestProcessExecutor(ctx)
	t.Cleanup(func() {
		require.NoError(t, executor.Close())
	})
	executor.InstallAutoExecution(internal_testutil.AutoExecution{
		Condition: internal_testutil.ProcessSearchCriteria{
			Command: []string{"docker", "container", "stop", "-t", "5", "container-name"},
		},
		RunCommand: func(execution *internal_testutil.ProcessExecution) int32 {
			_, writeErr := execution.Cmd.Stdout.Write([]byte("container-name\n"))
			if writeErr != nil {
				return 1
			}
			return 0
		},
	})

	orchestrator := NewDockerCliOrchestrator(testr.New(t), executor)
	stopped, stopErr := orchestrator.StopContainers(ctx, ct.StopContainersOptions{
		Containers:    []string{"container-name"},
		SecondsToKill: 5,
	})

	require.NoError(t, stopErr)
	require.Equal(t, []string{"container-name"}, stopped)
	require.Len(
		t,
		executor.FindAll([]string{"docker", "container", "stop", "-t", "5", "container-name"}, "", nil),
		1,
	)
}

func TestBuildImageUsesIIDFile(t *testing.T) {
	t.Parallel()

	ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
	defer cancel()
	executor := internal_testutil.NewTestProcessExecutor(ctx)
	t.Cleanup(func() {
		require.NoError(t, executor.Close())
	})
	expectedCommand := []string{
		"docker", "build",
		"--iidfile", "image.iid",
		"-t", "image:tag",
		"--progress", "plain",
		"context",
	}
	executor.InstallAutoExecution(internal_testutil.AutoExecution{
		Condition: internal_testutil.ProcessSearchCriteria{
			Command: expectedCommand,
		},
		RunCommand: func(*internal_testutil.ProcessExecution) int32 {
			return 0
		},
	})

	orchestrator := NewDockerCliOrchestrator(testr.New(t), executor)
	buildErr := orchestrator.BuildImage(ctx, ct.BuildImageOptions{
		IidFile: "image.iid",
		ContainerBuildContext: &ct.ContainerBuildContext{
			Context: "context",
			Tags:    []string{"image:tag"},
		},
	})

	require.NoError(t, buildErr)
	require.Len(t, executor.FindAll(expectedCommand, "", nil), 1)
}

// Verifies that PullImage captures human-readable output and returns the pulled reference without inspection.
func TestPullImageStreamsOutputWithoutInspection(t *testing.T) {
	t.Parallel()

	ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
	defer cancel()
	executor := internal_testutil.NewTestProcessExecutor(ctx)
	t.Cleanup(func() {
		require.NoError(t, executor.Close())
	})
	expectedCommand := []string{
		"docker", "image", "pull", "example.test/test/image:latest",
	}
	executor.InstallAutoExecution(internal_testutil.AutoExecution{
		Condition: internal_testutil.ProcessSearchCriteria{
			Command: expectedCommand,
		},
		RunCommand: func(execution *internal_testutil.ProcessExecution) int32 {
			_, writeErr := execution.Cmd.Stdout.Write([]byte("layer: Pull complete\n"))
			require.NoError(t, writeErr)
			return 0
		},
	})
	inspectCommand := []string{"docker", "image", "inspect", "--format", "{{json .}}", "example.test/test/image:latest"}
	var output bytes.Buffer
	orchestrator := NewDockerCliOrchestrator(testr.New(t), executor)
	imageID, pullErr := orchestrator.PullImage(ctx, ct.PullImageOptions{
		Image:                "example.test/test/image:latest",
		StreamCommandOptions: ct.StreamCommandOptions{StdOutStream: usvc_io.NopWriteCloser(&output)},
	})

	require.NoError(t, pullErr)
	require.Equal(t, "example.test/test/image:latest", imageID)
	require.Equal(t, "layer: Pull complete\n", output.String())
	require.Empty(t, executor.FindAll(inspectCommand, "", nil))
	require.Len(t, executor.FindAll(expectedCommand, "", nil), 1)
}

// Verifies that PullImage preserves failed-command diagnostics, closes both output streams,
// and does not inspect or return an image identity after a failed pull.
func TestPullImageFailurePreservesDiagnosticsAndClosesStreams(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	executor := internal_testutil.NewTestProcessExecutor(ctx)
	t.Cleanup(func() { require.NoError(t, executor.Close()) })
	pullCommand := []string{"docker", "image", "pull", "example.test/image:latest"}
	executor.InstallAutoExecution(internal_testutil.AutoExecution{
		Condition: internal_testutil.ProcessSearchCriteria{Command: pullCommand},
		RunCommand: func(execution *internal_testutil.ProcessExecution) int32 {
			_, stdoutErr := execution.Cmd.Stdout.Write([]byte("Pulling layers\n"))
			require.NoError(t, stdoutErr)
			_, stderrErr := execution.Cmd.Stderr.Write([]byte("registry connection failed\n"))
			require.NoError(t, stderrErr)
			return 1
		},
	})
	stdout, stderr := testutil.NewBufferWriter(), testutil.NewBufferWriter()
	orchestrator := NewDockerCliOrchestrator(testr.New(t), executor)
	imageID, pullErr := orchestrator.PullImage(ctx, ct.PullImageOptions{
		Image:                "example.test/image:latest",
		StreamCommandOptions: ct.StreamCommandOptions{StdOutStream: stdout, StdErrStream: stderr},
	})
	require.ErrorContains(t, pullErr, "non-zero exit code 1")
	require.Empty(t, imageID)
	require.Equal(t, "Pulling layers\n", string(stdout.Bytes()))
	require.Equal(t, "registry connection failed\n", string(stderr.Bytes()))
	select {
	case <-stdout.Closed():
	default:
		require.FailNow(t, "pull did not close stdout")
	}
	select {
	case <-stderr.Closed():
	default:
		require.FailNow(t, "pull did not close stderr")
	}
	require.Len(t, executor.FindAll(pullCommand, "", nil), 1)
	require.Empty(t, executor.FindAll([]string{"docker", "image", "inspect", "--format", "{{json .}}", "example.test/image:latest"}, "", nil))
}

func TestListNetworksUsesFullIdentifiers(t *testing.T) {
	t.Parallel()

	ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
	defer cancel()
	executor := internal_testutil.NewTestProcessExecutor(ctx)
	t.Cleanup(func() {
		require.NoError(t, executor.Close())
	})
	executor.InstallAutoExecution(internal_testutil.AutoExecution{
		Condition: internal_testutil.ProcessSearchCriteria{
			Command: []string{"docker", "network", "ls", "--no-trunc"},
		},
		RunCommand: func(execution *internal_testutil.ProcessExecution) int32 {
			output := []byte(`{"Driver":"bridge","ID":"f478fcc828e8b66c148ed6ae00f9d772a103f0deb2b37fc79b12cc35af310b2a","IPv6":"true","Internal":"false","Labels":"owner=dcp","Name":"network-name"}` + "\n")
			_, writeErr := execution.Cmd.Stdout.Write(output)
			if writeErr != nil {
				return 1
			}
			return 0
		},
	})

	orchestrator := NewDockerCliOrchestrator(testr.New(t), executor)
	networks, listErr := orchestrator.ListNetworks(ctx, ct.ListNetworksOptions{
		Filters: ct.ListNetworksFilters{
			LabelFilters: []ct.LabelFilter{{
				Key:   "owner",
				Value: "dcp",
			}},
		},
	})

	require.NoError(t, listErr)
	require.Len(t, networks, 1)
	require.Equal(t, "f478fcc828e8b66c148ed6ae00f9d772a103f0deb2b37fc79b12cc35af310b2a", networks[0].ID)
	require.Len(t, executor.FindAll([]string{"docker", "network", "ls", "--no-trunc"}, "", nil), 1)
}

func TestRemoveImagesReturnsRequestedIdentifiers(t *testing.T) {
	t.Parallel()

	ctx, cancel := testutil.GetTestContext(t, 20*time.Second)
	defer cancel()
	executor := internal_testutil.NewTestProcessExecutor(ctx)
	t.Cleanup(func() {
		require.NoError(t, executor.Close())
	})
	executor.InstallAutoExecution(internal_testutil.AutoExecution{
		Condition: internal_testutil.ProcessSearchCriteria{
			Command: []string{"docker", "image", "rm", "--force"},
		},
		RunCommand: func(*internal_testutil.ProcessExecution) int32 {
			return 0
		},
	})

	orchestrator := NewDockerCliOrchestrator(testr.New(t), executor)
	requested := []string{"example.test/first:latest", "sha256:0123456789"}
	removed, removeErr := orchestrator.RemoveImages(ctx, ct.RemoveImagesOptions{
		Images: requested,
		Force:  true,
	})

	require.NoError(t, removeErr)
	require.Equal(t, requested, removed)
	require.Len(t, executor.FindAll([]string{"docker", "image", "rm", "--force"}, "", nil), len(requested))
}

func TestIsBuiltInNetwork(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		networkName string
		expected    bool
	}{
		{name: "bridge", networkName: "bridge", expected: true},
		{name: "host", networkName: "host", expected: true},
		{name: "none", networkName: "none", expected: true},
		{name: "nat", networkName: "nat", expected: false},
		{name: "user-defined network", networkName: "application", expected: false},
	}

	orchestrator := &DockerCliOrchestrator{}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, testCase.expected, orchestrator.IsBuiltInNetwork(testCase.networkName))
		})
	}
}

func TestParseDockerCliVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		output  string
		want    dockerCliVersion
		wantErr error
	}{
		{
			name:   "release version",
			output: "Docker version 25.0.0, build e758fe5\n",
			want: dockerCliVersion{
				major: 25,
				minor: 0,
				patch: 0,
			},
		},
		{
			name:   "prerelease suffix",
			output: "Docker version 25.0.0-beta.1, build e758fe5\n",
			want: dockerCliVersion{
				major: 25,
				minor: 0,
				patch: 0,
			},
		},
		{
			name:    "non docker output",
			output:  "podman version 5.3.1\n",
			wantErr: errInvalidDockerVersionOutput,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got, parseErr := parseDockerCliVersion(testCase.output)
			if testCase.wantErr != nil {
				require.True(t, errors.Is(parseErr, testCase.wantErr))
				return
			}

			require.NoError(t, parseErr)
			require.Equal(t, testCase.want, got)
		})
	}
}

func waitForDockerEventsExecution(
	t *testing.T,
	ctx context.Context,
	executor *internal_testutil.TestProcessExecutor,
	cond func(exec *internal_testutil.ProcessExecution) bool,
) *internal_testutil.ProcessExecution {
	pe, err := internal_testutil.WaitForCommand(executor, ctx, []string{"docker", "events"}, "", cond)
	require.NoError(t, err)
	return pe
}

func installDockerVersionAutoExecution(executor *internal_testutil.TestProcessExecutor, output string, exitCode int32) {
	executor.InstallAutoExecution(internal_testutil.AutoExecution{
		Condition: internal_testutil.ProcessSearchCriteria{
			Command: []string{"docker", "--version"},
		},
		RunCommand: func(execution *internal_testutil.ProcessExecution) int32 {
			_, writeErr := execution.Cmd.Stdout.Write([]byte(output))
			if writeErr != nil {
				return 1
			}

			return exitCode
		},
	})
}

func installDockerNetworkListAutoExecution(executor *internal_testutil.TestProcessExecutor) {
	executor.InstallAutoExecution(internal_testutil.AutoExecution{
		Condition: internal_testutil.ProcessSearchCriteria{
			Command: []string{"docker", "network", "ls"},
		},
		RunCommand: func(execution *internal_testutil.ProcessExecution) int32 {
			listedNetworksText := []byte(
				`{ "CreatedAt": "2024-12-18 16:46:32.448140173 +0000 UTC", "Driver": "bridge", "ID": "6fa4fe834c76", "IPv6": "false", "Internal": "false", "Labels": "", "Name": "bridge", "Scope": "local" }` + "\n",
			)
			_, writeErr := execution.Cmd.Stdout.Write(listedNetworksText)
			if writeErr != nil {
				return 1
			}

			return 0
		},
	})
}

func waitForEvent(ctx context.Context, c <-chan ct.EventMessage) (ct.EventMessage, error) {
	actionCtx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()

	var retval ct.EventMessage
	receivedEvent := func(_ context.Context) (bool, error) {
		select {
		case retval = <-c:
			return true, nil
		default:
			return false, nil
		}
	}

	err := wait.PollUntilContextCancel(actionCtx, actionPoll, pollImmediately, receivedEvent)
	if err != nil {
		return ct.EventMessage{}, fmt.Errorf("failed to receive container event message: %w", err)
	} else {
		return retval, nil
	}
}

func subscribe(t *testing.T, ctx context.Context, dco ct.ContainerOrchestrator) (*pubsub.Subscription[ct.EventMessage], <-chan ct.EventMessage) {
	evtC := concurrency.NewUnboundedChan[ct.EventMessage](ctx)
	sub, err := dco.WatchContainers(evtC.In)
	require.NoError(t, err)
	return sub, evtC.Out
}

func subscribeToNetworkEvents(
	t *testing.T,
	ctx context.Context,
	orchestrator ct.ContainerOrchestrator,
) (*pubsub.Subscription[ct.EventMessage], <-chan ct.EventMessage) {
	eventChannel := concurrency.NewUnboundedChan[ct.EventMessage](ctx)
	subscription, subscribeErr := orchestrator.WatchNetworks(eventChannel.In)
	require.NoError(t, subscribeErr)
	return subscription, eventChannel.Out
}

func requireChanClosed[ElementT any](t *testing.T, c <-chan ElementT, errMsg string) {
	require.Condition(t, func() bool {
		_, open := <-c
		return !open
	}, errMsg)
}

func TestApplyCreateContainerOptionsVolumeMounts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		mount    ct.CreateContainerVolumeMount
		wantArgs []string
	}{
		{
			name: "named volume includes src",
			mount: ct.CreateContainerVolumeMount{
				Type:   ct.NamedVolumeMount,
				Source: "myvolume",
				Target: "/data",
			},
			wantArgs: []string{"--mount", "type=volume,src=myvolume,target=/data"},
		},
		{
			name: "anonymous volume omits src",
			mount: ct.CreateContainerVolumeMount{
				Type:   ct.NamedVolumeMount,
				Source: "",
				Target: "/data",
			},
			wantArgs: []string{"--mount", "type=volume,target=/data"},
		},
		{
			name: "named volume readonly",
			mount: ct.CreateContainerVolumeMount{
				Type:     ct.NamedVolumeMount,
				Source:   "myvolume",
				Target:   "/data",
				ReadOnly: true,
			},
			wantArgs: []string{"--mount", "type=volume,src=myvolume,target=/data,readonly"},
		},
		{
			name: "anonymous volume readonly",
			mount: ct.CreateContainerVolumeMount{
				Type:     ct.NamedVolumeMount,
				Source:   "",
				Target:   "/data",
				ReadOnly: true,
			},
			wantArgs: []string{"--mount", "type=volume,target=/data,readonly"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			options := ct.CreateContainerOptions{}
			options.VolumeMounts = []ct.CreateContainerVolumeMount{tc.mount}
			args := applyCreateContainerOptions([]string{}, options)
			require.Equal(t, tc.wantArgs, args)
		})
	}
}

func TestApplyCreateContainerOptionsNetworks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		options  ct.CreateContainerOptions
		wantArgs []string
	}{
		{
			name: "single network without aliases",
			options: ct.CreateContainerOptions{
				Networks: []ct.CreateContainerNetworkOptions{
					{Name: "network-a"},
				},
			},
			wantArgs: []string{"--network", "network-a"},
		},
		{
			name: "single network with aliases",
			options: ct.CreateContainerOptions{
				Networks: []ct.CreateContainerNetworkOptions{
					{
						Name:    "network-a",
						Aliases: []string{"alias-a", "alias-b"},
					},
				},
			},
			wantArgs: []string{"--network", "name=network-a,alias=alias-a,alias=alias-b"},
		},
		{
			name: "multiple networks with aliases",
			options: ct.CreateContainerOptions{
				Networks: []ct.CreateContainerNetworkOptions{
					{
						Name:    "network-a",
						Aliases: []string{"alias-a", "alias-b"},
					},
					{
						Name:    "network-b",
						Aliases: []string{"alias-c"},
					},
				},
			},
			wantArgs: []string{
				"--network", "name=network-a,alias=alias-a,alias=alias-b",
				"--network", "name=network-b,alias=alias-c",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := applyCreateContainerOptions([]string{}, tc.options)
			require.Equal(t, tc.wantArgs, args)
		})
	}
}
