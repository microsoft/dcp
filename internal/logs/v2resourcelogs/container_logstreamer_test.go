/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package v2resourcelogs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/contextdata"
	"github.com/microsoft/dcp/internal/logs"
	"github.com/microsoft/dcp/internal/logstream"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/testutil"
)

type recordedLogSource struct{ captures int }

type liveLogSource struct {
	stopped chan error
}

type delayedLogSource struct {
	delay time.Duration
}

func (source *delayedLogSource) CaptureContainerLogs(
	ctx context.Context, _ string, stdout, stderr usvc_io.WriteSyncerCloser, _ containers.StreamContainerLogsOptions,
) error {
	go func() {
		defer func() {
			_ = stdout.Close()
			_ = stderr.Close()
		}()
		writer := usvc_io.NewTimestampWriter(stdout)
		for _, line := range []string{"delayed-first\n", "delayed-second\n"} {
			timer := time.NewTimer(source.delay)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			case <-timer.C:
			}
			if _, writeErr := writer.Write([]byte(line)); writeErr != nil {
				return
			}
		}
	}()
	return nil
}

func (source *liveLogSource) CaptureContainerLogs(
	ctx context.Context, _ string, stdout, stderr usvc_io.WriteSyncerCloser, _ containers.StreamContainerLogsOptions,
) error {
	_, writeErr := usvc_io.NewTimestampWriter(stdout).Write([]byte("captured-output\n"))
	if writeErr != nil {
		return writeErr
	}
	go func() {
		<-ctx.Done()
		source.stopped <- errors.Join(stdout.Close(), stderr.Close())
	}()
	return nil
}

// Verifies that a logical-only deletion notification cancels its runtime capture and finishes
// the client stream without waiting for the scavenger.
func TestLogicalDeletionReleasesRuntimeCapture(t *testing.T) {
	t.Parallel()
	// Allow the normal follower-drain delay, but not the scavenger's 30-second interval.
	ctx, cancel := testutil.GetTestContext(t, 2*logs.FollowStreamCancellationDelay)
	defer cancel()
	ctx = context.WithValue(ctx, contextdata.HostLifetimeContextKey, ctx)
	folder := t.TempDir()
	source := &liveLogSource{stopped: make(chan error, 1)}
	streamer := &resourceLogStreamer{
		sessions: make(map[types.UID]map[uint64]*logSession), source: source,
		captures: logs.NewLogDescriptorSet(ctx, folder, logr.Discard()), log: logr.Discard(),
	}
	defer func() { require.NoError(t, streamer.Dispose()) }()
	logical := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "logical", Namespace: "namespace", UID: "logical-uid"},
		Status: apiv2.LogicalContainerStatus{
			Phase: apiv2.LogicalContainerPhaseRunning,
			RuntimeLogs: &apiv2.LogSource{
				Name: "physical", UID: "physical-uid", ContainerID: "runtime-id", Available: true,
			},
		},
	}
	reader, writer := io.Pipe()
	defer func() { require.NoError(t, reader.Close()) }()
	defer func() { require.NoError(t, writer.Close()) }()
	status, done, streamErr := streamer.StreamLogs(ctx, writer, logical,
		&apiv2.ResourceLogOptions{Follow: true}, logr.Discard())
	require.NoError(t, streamErr)
	require.Equal(t, logstream.ResourceStreamStatusStreaming, status)
	output := make([]byte, len("captured-output\n"))
	_, readErr := io.ReadFull(reader, output)
	require.NoError(t, readErr)
	require.Equal(t, "captured-output\n", string(output))
	streamer.OnResourceUpdated(apiv2.ResourceWatcherEvent{Type: watch.Deleted, Object: logical}, logr.Discard())
	select {
	case stopErr := <-source.stopped:
		require.NoError(t, stopErr)
		require.NoError(t, ctx.Err(), "capture must stop before the test context expires")
	case <-ctx.Done():
		t.Fatal("logical deletion did not cancel its runtime capture")
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("logical log stream did not finish")
	}
}

// Verifies that Pending logical containers with external image references finish startup requests
// empty, while inline image startup requests remain pending until their owned capture is available.
func TestLogicalStartupLogsRequireOwnedImage(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	streamer := NewLogStreamer(logr.Discard())
	defer func() { require.NoError(t, streamer.Dispose()) }()
	logical := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "logical", Namespace: "namespace", UID: "logical-uid"},
		Spec:       apiv2.LogicalContainerSpec{Container: &apiv2.LogicalContainerConfig{ImageRef: "external"}},
		Status:     apiv2.LogicalContainerStatus{Phase: apiv2.LogicalContainerPhasePending},
	}
	for _, source := range []string{"startup_stdout", "startup_stderr"} {
		var output bytes.Buffer
		status, done, streamErr := streamer.StreamLogs(ctx, &output, logical,
			&apiv2.ResourceLogOptions{Source: source, Follow: true}, logr.Discard())
		require.NoError(t, streamErr)
		require.Equal(t, logstream.ResourceStreamStatusDone, status)
		require.Nil(t, done)
		require.Empty(t, output.String())
	}
	logical.Spec.Container = &apiv2.LogicalContainerConfig{Image: &apiv2.PhysicalContainerImageConfig{Image: "owned"}}
	status, _, streamErr := streamer.StreamLogs(ctx, io.Discard, logical,
		&apiv2.ResourceLogOptions{Source: "startup_stdout", Follow: true}, logr.Discard())
	require.NoError(t, streamErr)
	require.Equal(t, logstream.ResourceStreamStatusNotReady, status)
}

type observedPipeWriter struct {
	*io.PipeWriter
	entered chan struct{}
	once    sync.Once
}

func (writer *observedPipeWriter) Write(contents []byte) (int, error) {
	writer.once.Do(func() { close(writer.entered) })
	return writer.PipeWriter.Write(contents)
}

func (source *recordedLogSource) CaptureContainerLogs(
	_ context.Context, _ string, stdout, stderr usvc_io.WriteSyncerCloser, _ containers.StreamContainerLogsOptions,
) error {
	source.captures++
	_, writeErr := usvc_io.NewTimestampWriter(stdout).Write([]byte("shared-output\n"))
	return errors.Join(writeErr, stdout.Close(), stderr.Close())
}

// Verifies that logical and physical consumers share one capture and that logical Pending
// does not hide output from a runtime container that has already started.
func TestContainerStreamersSharePhysicalCapture(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	ctx = context.WithValue(ctx, contextdata.HostLifetimeContextKey, ctx)
	source := &recordedLogSource{}
	streamer := &resourceLogStreamer{
		sessions: make(map[types.UID]map[uint64]*logSession), source: source,
		captures: logs.NewLogDescriptorSet(ctx, t.TempDir(), logr.Discard()), log: logr.Discard(),
	}
	defer func() { require.NoError(t, streamer.Dispose()) }()
	started := metav1.NowMicro()
	physical := &apiv2.PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "physical", Namespace: "namespace", UID: "physical-uid"},
		Status:     apiv2.PhysicalContainerStatus{ContainerID: "runtime-id", StartedAt: started, Phase: apiv2.PhysicalContainerPhaseRunning},
	}
	logical := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "logical", Namespace: physical.Namespace, UID: "logical-uid"},
		Status: apiv2.LogicalContainerStatus{
			PhysicalContainerRef: physical.Name, RuntimeLogs: physical.GetLogSource(),
			ContainerID: physical.Status.ContainerID, StartedAt: started, Phase: apiv2.LogicalContainerPhasePending,
		},
	}
	var logicalOutput, physicalOutput bytes.Buffer
	status, logicalDone, logicalErr := streamer.StreamLogs(ctx, &logicalOutput, logical, &apiv2.ResourceLogOptions{}, logr.Discard())
	require.NoError(t, logicalErr)
	require.Equal(t, logstream.ResourceStreamStatusStreaming, status)
	select {
	case <-logicalDone:
	case <-ctx.Done():
		require.FailNow(t, "logical stream did not finish")
	}
	_, physicalDone, physicalErr := streamer.StreamLogs(ctx, &physicalOutput, physical, &apiv2.ResourceLogOptions{}, logr.Discard())
	require.NoError(t, physicalErr)
	select {
	case <-physicalDone:
	case <-ctx.Done():
		require.FailNow(t, "physical stream did not finish")
	}
	require.Equal(t, "shared-output\n", logicalOutput.String())
	require.Equal(t, logicalOutput.String(), physicalOutput.String())
	require.Equal(t, 1, source.captures)
}

// Verifies that preflight rejects unsafe observed capture identities before opening files
// while keeping system diagnostics available for the resource.
func TestContainerLogPreflightRejectsUnsafeCaptureIdentity(t *testing.T) {
	streamer := NewLogStreamer(logr.Discard())
	defer func() { require.NoError(t, streamer.Dispose()) }()
	logical := &apiv2.LogicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "logical", Namespace: "namespace", UID: "logical-uid"},
		Status: apiv2.LogicalContainerStatus{
			RuntimeLogs:          &apiv2.LogSource{Name: "physical", UID: "../outside", ContainerID: "runtime-id", Available: true},
			PhysicalContainerRef: "physical",
			ContainerID:          "runtime-id", StartedAt: metav1.NowMicro(),
		},
	}

	require.True(t, apierrors.IsInternalError(streamer.Preflight(logical, &apiv2.ResourceLogOptions{})))
	require.NoError(t, streamer.Preflight(logical, &apiv2.ResourceLogOptions{Source: "system"}))
}

// Verifies that terminal startup failures with a runtime identity can still expose runtime output
// even when no successful start timestamp was observed.
func TestContainerLogsRemainAvailableAfterFailedStart(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	ctx = context.WithValue(ctx, contextdata.HostLifetimeContextKey, ctx)
	source := &recordedLogSource{}
	streamer := &resourceLogStreamer{
		sessions: make(map[types.UID]map[uint64]*logSession), source: source,
		captures: logs.NewLogDescriptorSet(ctx, t.TempDir(), logr.Discard()), log: logr.Discard(),
	}
	defer func() { require.NoError(t, streamer.Dispose()) }()
	physical := &apiv2.PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "physical", Namespace: "namespace", UID: "failed-uid"},
		Status:     apiv2.PhysicalContainerStatus{ContainerID: "runtime-id", Phase: apiv2.PhysicalContainerPhaseFailed},
	}
	var output bytes.Buffer
	status, done, streamErr := streamer.StreamLogs(ctx, &output, physical, &apiv2.ResourceLogOptions{}, logr.Discard())
	require.NoError(t, streamErr)
	require.Equal(t, logstream.ResourceStreamStatusStreaming, status)
	select {
	case <-done:
	case <-ctx.Done():
		require.FailNow(t, "failed container log stream did not finish")
	}
	require.Equal(t, "shared-output\n", output.String())
	require.Equal(t, 1, source.captures)
}

// Verifies that following a completed container capture allows delayed output and gaps between chunks to drain.
func TestCompletedContainerCaptureAllowsGracefulDrain(t *testing.T) {
	t.Parallel()
	hostCtx, cancelHost := testutil.GetTestContext(t, time.Minute)
	defer cancelHost()
	hostCtx = context.WithValue(hostCtx, contextdata.HostLifetimeContextKey, hostCtx)
	streamCtx, cancelStream := context.WithCancel(hostCtx)
	source := &delayedLogSource{delay: logs.FollowStreamCancellationDelay / 4}
	streamer := &resourceLogStreamer{
		sessions: make(map[types.UID]map[uint64]*logSession), source: source,
		captures: logs.NewLogDescriptorSet(hostCtx, t.TempDir(), logr.Discard()), log: logr.Discard(),
	}
	defer func() { require.NoError(t, streamer.Dispose()) }()
	physical := &apiv2.PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "physical", Namespace: "namespace", UID: "completed-uid"},
		Status: apiv2.PhysicalContainerStatus{
			ContainerID: "runtime-id", Phase: apiv2.PhysicalContainerPhaseExited,
		},
	}
	reader, writer := io.Pipe()
	defer func() { require.NoError(t, reader.Close()) }()
	defer func() { require.NoError(t, writer.Close()) }()
	status, done, streamErr := streamer.StreamLogs(streamCtx, writer, physical,
		&apiv2.ResourceLogOptions{Follow: true}, logr.Discard())
	require.NoError(t, streamErr)
	require.Equal(t, logstream.ResourceStreamStatusStreaming, status)
	output := make([]byte, len("delayed-first\ndelayed-second\n"))
	_, readErr := io.ReadFull(reader, output)
	require.NoError(t, readErr)
	require.Equal(t, "delayed-first\ndelayed-second\n", string(output))
	cancelStream()
	select {
	case <-done:
	case <-hostCtx.Done():
		t.Fatal("completed container stream did not stop after cancellation")
	}
}

// Verifies that a one-shot read of a completed container capture returns all output written before the capture
// closes, including output arriving after a gap, and completes once the capture closes.
func TestCompletedContainerCaptureOneShotReadWaitsForCaptureClose(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	ctx = context.WithValue(ctx, contextdata.HostLifetimeContextKey, ctx)
	streamer := &resourceLogStreamer{
		sessions: make(map[types.UID]map[uint64]*logSession), source: &delayedLogSource{delay: logs.FollowStreamCancellationDelay / 10},
		captures: logs.NewLogDescriptorSet(ctx, t.TempDir(), logr.Discard()), log: logr.Discard(),
	}
	defer func() { require.NoError(t, streamer.Dispose()) }()
	physical := &apiv2.PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "physical", Namespace: "namespace", UID: "one-shot-uid"},
		Status:     apiv2.PhysicalContainerStatus{ContainerID: "runtime-id", Phase: apiv2.PhysicalContainerPhaseExited},
	}
	var output bytes.Buffer
	start := time.Now()
	status, done, streamErr := streamer.StreamLogs(ctx, &output, physical, &apiv2.ResourceLogOptions{}, logr.Discard())
	require.NoError(t, streamErr)
	require.Equal(t, logstream.ResourceStreamStatusStreaming, status)
	select {
	case <-done:
	case <-ctx.Done():
		require.FailNow(t, "one-shot container log stream did not finish")
	}
	require.Equal(t, "delayed-first\ndelayed-second\n", output.String())
	require.Less(t, time.Since(start), logs.FollowStreamCancellationDelay)
}

// Verifies that a one-shot read of a running container's capture returns output the capture writes after a pause in
// its history, and ends once the capture stops growing rather than at the first end of the capture file.
func TestRunningContainerCaptureOneShotReadWaitsForQuietCapture(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	ctx = context.WithValue(ctx, contextdata.HostLifetimeContextKey, ctx)
	// The gap exceeds the follow reader's retry interval, so the reader reaches the end of the file between lines.
	streamer := &resourceLogStreamer{
		sessions: make(map[types.UID]map[uint64]*logSession), source: &delayedLogSource{delay: runningCaptureQuietDelay / 2},
		captures: logs.NewLogDescriptorSet(ctx, t.TempDir(), logr.Discard()), log: logr.Discard(),
	}
	defer func() { require.NoError(t, streamer.Dispose()) }()
	physical := &apiv2.PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "physical", Namespace: "namespace", UID: "running-one-shot-uid"},
		Status: apiv2.PhysicalContainerStatus{ContainerID: "runtime-id", Phase: apiv2.PhysicalContainerPhaseRunning,
			StartedAt: metav1.NowMicro()},
	}
	var output bytes.Buffer
	status, done, streamErr := streamer.StreamLogs(ctx, &output, physical, &apiv2.ResourceLogOptions{}, logr.Discard())
	require.NoError(t, streamErr)
	require.Equal(t, logstream.ResourceStreamStatusStreaming, status)
	select {
	case <-done:
	case <-ctx.Done():
		require.FailNow(t, "one-shot running container log stream did not finish")
	}
	require.Equal(t, "delayed-first\ndelayed-second\n", output.String())
}

// steppedLogSource writes one line, then writes a second line and closes the capture once released.
type steppedLogSource struct {
	release chan struct{}
}

func (source *steppedLogSource) CaptureContainerLogs(
	ctx context.Context, _ string, stdout, stderr usvc_io.WriteSyncerCloser, _ containers.StreamContainerLogsOptions,
) error {
	go func() {
		defer func() {
			_ = stdout.Close()
			_ = stderr.Close()
		}()
		writer := usvc_io.NewTimestampWriter(stdout)
		if _, writeErr := writer.Write([]byte("stepped-first\n")); writeErr != nil {
			return
		}
		select {
		case <-source.release:
		case <-ctx.Done():
			return
		}
		_, _ = writer.Write([]byte("stepped-second\n"))
	}()
	return nil
}

// firstWriteSignallingBuffer records output for concurrent readers and signals its first write.
type firstWriteSignallingBuffer struct {
	mu      sync.Mutex
	output  bytes.Buffer
	written chan struct{}
	once    sync.Once
}

func (buffer *firstWriteSignallingBuffer) Write(contents []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	buffer.once.Do(func() { close(buffer.written) })
	return buffer.output.Write(contents)
}

func (buffer *firstWriteSignallingBuffer) String() string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.output.String()
}

// Verifies that a one-shot read of a running container whose completion arrives after its follower is installed drains
// the capture until it closes, rather than ending after the running-capture quiet period.
func TestContainerCompletionAfterFollowerSetupWaitsForCaptureClose(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	ctx = context.WithValue(ctx, contextdata.HostLifetimeContextKey, ctx)
	source := &steppedLogSource{release: make(chan struct{})}
	streamer := &resourceLogStreamer{
		sessions: make(map[types.UID]map[uint64]*logSession), source: source,
		captures: logs.NewLogDescriptorSet(ctx, t.TempDir(), logr.Discard()), log: logr.Discard(),
	}
	defer func() { require.NoError(t, streamer.Dispose()) }()
	physical := &apiv2.PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "physical", Namespace: "namespace", UID: "later-completion-uid"},
		Status: apiv2.PhysicalContainerStatus{
			ContainerID: "runtime-id", StartedAt: metav1.NowMicro(), Phase: apiv2.PhysicalContainerPhaseRunning,
		},
	}
	output := &firstWriteSignallingBuffer{written: make(chan struct{})}
	status, done, streamErr := streamer.StreamLogs(ctx, output, physical, &apiv2.ResourceLogOptions{}, logr.Discard())
	require.NoError(t, streamErr)
	require.Equal(t, logstream.ResourceStreamStatusStreaming, status)
	select {
	case <-output.written:
	case <-ctx.Done():
		require.FailNow(t, "first capture line was not forwarded")
	}
	exited := physical.DeepCopy()
	exited.Status.Phase = apiv2.PhysicalContainerPhaseExited
	streamer.OnResourceUpdated(apiv2.ResourceWatcherEvent{Type: watch.Modified, Object: exited}, logr.Discard())
	// Final output arrives after the quiet period but within the capture drain allowance.
	time.Sleep(runningCaptureQuietDelay + runningCaptureQuietDelay/2)
	close(source.release)
	select {
	case <-done:
	case <-ctx.Done():
		require.FailNow(t, "one-shot log stream did not finish")
	}
	require.Equal(t, "stepped-first\nstepped-second\n", output.String())
}

// gatedLogSource holds capture startup until released, then writes delayed output like delayedLogSource.
type gatedLogSource struct {
	delayedLogSource
	entered chan struct{}
	release chan struct{}
}

func (source *gatedLogSource) CaptureContainerLogs(
	ctx context.Context, container string, stdout, stderr usvc_io.WriteSyncerCloser, options containers.StreamContainerLogsOptions,
) error {
	close(source.entered)
	select {
	case <-source.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return source.delayedLogSource.CaptureContainerLogs(ctx, container, stdout, stderr, options)
}

// Verifies that a one-shot read whose container completes before its follower is installed still waits
// for the capture to close instead of stopping at the first end of file.
func TestContainerCompletionBeforeFollowerSetupWaitsForCaptureClose(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	ctx = context.WithValue(ctx, contextdata.HostLifetimeContextKey, ctx)
	source := &gatedLogSource{
		delayedLogSource: delayedLogSource{delay: logs.FollowStreamCancellationDelay / 10},
		entered:          make(chan struct{}), release: make(chan struct{}),
	}
	streamer := &resourceLogStreamer{
		sessions: make(map[types.UID]map[uint64]*logSession), source: source,
		captures: logs.NewLogDescriptorSet(ctx, t.TempDir(), logr.Discard()), log: logr.Discard(),
	}
	defer func() { require.NoError(t, streamer.Dispose()) }()
	physical := &apiv2.PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "physical", Namespace: "namespace", UID: "setup-completion-uid"},
		Status: apiv2.PhysicalContainerStatus{
			ContainerID: "runtime-id", StartedAt: metav1.NowMicro(), Phase: apiv2.PhysicalContainerPhaseRunning,
		},
	}
	type streamResult struct {
		done <-chan struct{}
		err  error
	}
	var output bytes.Buffer
	started := make(chan streamResult, 1)
	go func() {
		_, done, streamErr := streamer.StreamLogs(ctx, &output, physical, &apiv2.ResourceLogOptions{}, logr.Discard())
		started <- streamResult{done: done, err: streamErr}
	}()
	select {
	case <-source.entered:
	case <-ctx.Done():
		require.FailNow(t, "capture did not start")
	}
	exited := physical.DeepCopy()
	exited.Status.Phase = apiv2.PhysicalContainerPhaseExited
	streamer.OnResourceUpdated(apiv2.ResourceWatcherEvent{Type: watch.Modified, Object: exited}, logr.Discard())
	close(source.release)
	var result streamResult
	select {
	case result = <-started:
	case <-ctx.Done():
		require.FailNow(t, "log stream did not start")
	}
	require.NoError(t, result.err)
	select {
	case <-result.done:
	case <-ctx.Done():
		require.FailNow(t, "log stream did not finish")
	}
	require.Equal(t, "delayed-first\ndelayed-second\n", output.String())
}

// Verifies that disposing a streamer unblocks an active response write and joins its client
// session even when the HTTP consumer is not reading.
func TestContainerLogDisposeUnblocksResponseWriter(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, time.Minute)
	defer cancel()
	ctx = context.WithValue(ctx, contextdata.HostLifetimeContextKey, ctx)
	streamer := &resourceLogStreamer{
		sessions: make(map[types.UID]map[uint64]*logSession), source: &recordedLogSource{},
		captures: logs.NewLogDescriptorSet(ctx, t.TempDir(), logr.Discard()), log: logr.Discard(),
	}
	defer func() { require.NoError(t, streamer.Dispose()) }()
	reader, pipe := io.Pipe()
	defer func() { require.NoError(t, reader.Close()) }()
	writer := &observedPipeWriter{PipeWriter: pipe, entered: make(chan struct{})}
	physical := &apiv2.PhysicalContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "physical", Namespace: "namespace", UID: "physical-uid"},
		Status:     apiv2.PhysicalContainerStatus{ContainerID: "runtime-id", StartedAt: metav1.NowMicro()},
	}
	_, done, streamErr := streamer.StreamLogs(ctx, writer, physical, &apiv2.ResourceLogOptions{Follow: true}, logr.Discard())
	require.NoError(t, streamErr)
	select {
	case <-writer.entered:
	case <-ctx.Done():
		require.FailNow(t, "response writer did not receive output")
	}
	disposed := make(chan error, 1)
	go func() { disposed <- streamer.Dispose() }()
	select {
	case disposeErr := <-disposed:
		require.NoError(t, disposeErr)
	case <-ctx.Done():
		require.FailNow(t, "streamer disposal did not finish")
	}
	select {
	case <-done:
	default:
		require.FailNow(t, "disposal returned before the session finished")
	}
}
