/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package integration_test

import (
	"bufio"
	"bytes"
	"context"

	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	std_slices "slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	clientgorest "k8s.io/client-go/rest"
	ctrl_cache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stretchr/testify/require"

	apiv1 "github.com/microsoft/dcp/api/v1"
	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/dcpclient"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/internal/projectdebug"
	"github.com/microsoft/dcp/internal/statestore"
	internal_testutil "github.com/microsoft/dcp/internal/testutil"
	"github.com/microsoft/dcp/internal/testutil/containertest"
	ctrl_testutil "github.com/microsoft/dcp/internal/testutil/ctrlutil"
	"github.com/microsoft/dcp/pkg/commonapi"
	"github.com/microsoft/dcp/pkg/concurrency"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/kubeconfig"
	"github.com/microsoft/dcp/pkg/maps"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/resiliency"
	"github.com/microsoft/dcp/pkg/slices"
)

var (
	testProcessExecutor              *internal_testutil.TestProcessExecutor
	testProcessExecutableRunner      *ctrl_testutil.TestProcessExecutableRunner
	terminalProcessFactoryDispatcher *ctrl_testutil.TerminalProcessFactoryDispatcher
	containerAttachFactoryDispatcher *ctrl_testutil.ContainerAttachFactoryDispatcher
	ideRunner                        *ctrl_testutil.TestIdeRunner
	client                           ctrl_client.Client
	restClient                       *clientgorest.RESTClient
	clientConfig                     *clientgorest.Config
	containerOrchestrator            *ctrl_testutil.TestContainerOrchestrator
	testStateStore                   *statestore.Store
	testResourceLeaseOwner           process.ProcessHandle
	// testOutputCleanupQueue is the shared environment's output cleanup queue.
	testOutputCleanupQueue *resiliency.WorkQueue
	// testTunnelControlClient is the shared environment's tunnel control client.
	testTunnelControlClient *ctrl_testutil.TestTunnelControlClient
	// testSessionFolder is the shared environment's session folder.
	testSessionFolder string
	// testLog is the shared environment's logger.
	testLog logr.Logger
	// testCache is the shared manager's cache for registering informer event handlers.
	testCache ctrl_cache.Cache
)

const pollImmediately = true // Don't wait before polling for the first time

// monotonicClockStart anchors monotonicNow.
var monotonicClockStart = time.Now()

// monotonicNow returns the time elapsed since the test binary started, in nanoseconds, from the monotonic clock.
// Use it to stamp observations: unlike wall-clock stamps, these stay ordered and measure idle time correctly
// when the system clock is adjusted, which virtual machines can do by more than a second at a time.
func monotonicNow() int64 {
	return int64(time.Since(monotonicClockStart))
}

func logicalServiceReady(service *apiv2.LogicalService) bool {
	return service.Status.Phase == apiv2.LogicalServicePhaseRunning &&
		apimeta.IsStatusConditionTrue(service.Status.Conditions, string(apiv2.ConditionReady))
}

func createContainerOptionsFromV1Spec(spec apiv1.ContainerSpec) containers.CreateContainerOptions {
	return containers.CreateContainerOptions{
		Image:          spec.Image,
		Entrypoint:     spec.Command,
		Command:        spec.Args,
		Env:            spec.Env,
		EnvFiles:       spec.EnvFiles,
		Ports:          v1PortsToCreateContainerPorts(spec.Ports),
		VolumeMounts:   v1VolumeMountsToCreateContainerVolumeMounts(spec.VolumeMounts),
		Labels:         v1LabelsToMap(spec.Labels),
		RestartPolicy:  containers.ContainerRestartPolicy(spec.RestartPolicy),
		PullPolicy:     containers.ImagePullPolicy(spec.PullPolicy),
		RunArgs:        spec.RunArgs,
		AttachTerminal: spec.Terminal != nil,
	}
}

func v1LabelsToMap(labels []apiv1.ContainerLabel) map[string]string {
	return maps.SliceToMap(labels, func(label apiv1.ContainerLabel) (string, string) {
		return label.Key, label.Value
	})
}

func v1PortsToCreateContainerPorts(ports []apiv1.ContainerPort) []containers.CreateContainerPort {
	retval := make([]containers.CreateContainerPort, len(ports))
	for i, port := range ports {
		retval[i] = containers.CreateContainerPort{
			HostPort:      port.HostPort,
			ContainerPort: port.ContainerPort,
			Protocol:      string(port.Protocol),
			HostIP:        port.HostIP,
		}
	}
	return retval
}

func v1VolumeMountsToCreateContainerVolumeMounts(mounts []apiv1.VolumeMount) []containers.CreateContainerVolumeMount {
	retval := make([]containers.CreateContainerVolumeMount, len(mounts))
	for i, mount := range mounts {
		retval[i] = containers.CreateContainerVolumeMount{
			Type:     containers.VolumeMountType(mount.Type),
			Source:   mount.Source,
			Target:   mount.Target,
			ReadOnly: mount.ReadOnly,
		}
	}
	return retval
}

func TestMain(m *testing.M) {
	if os.Getenv(kubeconfig.DCP_SECURE_TOKEN) == "" && os.Getenv(projectdebug.DCP_DEBUG_SESSION_TOKEN) == "" {
		if tokenErr := os.Setenv(projectdebug.DCP_DEBUG_SESSION_TOKEN, "integration-debug-session-token"); tokenErr != nil {
			panic(tokenErr)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())

	serverInfo, teInfo, envStartErr := StartTestEnvironment(nil, ctx, AllControllers, "IntegrationTests", "")
	if envStartErr != nil {
		cancel()
		panic(envStartErr)
	}
	log := teInfo.Log
	client = serverInfo.Client
	restClient = serverInfo.RestClient
	clientConfig = serverInfo.ClientConfig
	containerOrchestrator = serverInfo.ContainerOrchestrator.(*ctrl_testutil.TestContainerOrchestrator)
	testProcessExecutor = teInfo.TestProcessExecutor
	testProcessExecutableRunner = teInfo.TestProcessExecutableRunner
	terminalProcessFactoryDispatcher = teInfo.TerminalProcessFactoryDispatcher
	containerAttachFactoryDispatcher = teInfo.ContainerAttachFactoryDispatcher
	ideRunner = teInfo.TestIdeRunner
	testStateStore = teInfo.StateStore
	testResourceLeaseOwner = teInfo.ResourceLeaseOwner
	testOutputCleanupQueue = teInfo.OutputCleanupQueue
	testTunnelControlClient = teInfo.TestTunnelControlClient
	testSessionFolder = teInfo.SessionFolder
	testLog = teInfo.Log
	testCache = teInfo.Cache

	networking.EnableStrictMruPortHandling(log)

	var code int = 0
	defer func() {
		cancel()

		// Wait for the API server cleanup to complete. This is mostly about deleting temporary files,
		// so should be relatively quick.
		select {
		case <-serverInfo.ApiServerDisposalComplete.Wait():
		case <-time.After(5 * time.Second):
		}

		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		if cleanupErr := containertest.CleanupActiveResources(cleanupCtx); cleanupErr != nil {
			log.Error(cleanupErr, "Could not clean active true-runtime test resources")
			code = 1
		}
		cleanupCancel()

		os.Exit(code)
	}()

	code = m.Run()
}

func waitObjectAssumesState[T commonapi.ObjectStruct, PT commonapi.PObjectStruct[T]](
	t *testing.T,
	ctx context.Context,
	name types.NamespacedName,
	isInState func(*T) (bool, error),
) *T {
	return waitObjectAssumesStateEx[T, PT](t, ctx, client, name, isInState)
}

func waitObjectAssumesStateEx[T commonapi.ObjectStruct, PT commonapi.PObjectStruct[T]](
	t *testing.T,
	ctx context.Context,
	apiClient ctrl_client.Client,
	name types.NamespacedName,
	isInState func(*T) (bool, error),
) *T {
	updatedObject, err := commonapi.WaitObjectAssumesState[T, PT](ctx, apiClient, name, isInState)
	if err != nil {
		t.Fatal(err)
	}
	return updatedObject
}

func requireReadyCondition(t *testing.T, conditions []metav1.Condition, status metav1.ConditionStatus, reason apiv2.ConditionReason) {
	t.Helper()

	readyCondition := apimeta.FindStatusCondition(conditions, string(apiv2.ConditionReady))
	require.NotNil(t, readyCondition)
	require.Equal(t, status, readyCondition.Status)
	require.Equal(t, string(reason), readyCondition.Reason)
}

func waitServiceReady(t *testing.T, ctx context.Context, svcName types.NamespacedName) *apiv1.Service {
	return waitServiceReadyEx(t, ctx, client, svcName)
}

func waitServiceReadyEx(t *testing.T, ctx context.Context, apiClient ctrl_client.Client, svcName types.NamespacedName) *apiv1.Service {
	updatedSvc := waitObjectAssumesStateEx(t, ctx, apiClient, svcName, func(svc *apiv1.Service) (bool, error) {
		return svc.Status.State == apiv1.ServiceStateReady, nil
	})
	return updatedSvc
}

func waitResourceLeaseReleased(t *testing.T, ctx context.Context, resource statestore.LeasableResource) {
	t.Helper()
	waitResourceLeaseReleasedEx(t, ctx, testStateStore, testResourceLeaseOwner, resource)
}

func waitResourceLeaseReleasedEx(
	t *testing.T, ctx context.Context, store *statestore.Store, owner process.ProcessHandle, resource statestore.LeasableResource,
) {
	t.Helper()

	err := wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(ctx context.Context) (bool, error) {
		verifyErr := store.VerifyResourceLeaseHeld(ctx, resource, owner)
		if errors.Is(verifyErr, statestore.ErrResourceLeaseNotHeld) {
			return true, nil
		}
		return false, verifyErr
	})
	require.NoError(t, err)
}

func retryOnConflict[T commonapi.ObjectStruct, PT commonapi.PObjectStruct[T]](
	ctx context.Context,
	name types.NamespacedName,
	action func(context.Context, PT) error,
) error {
	return retryOnConflictEx(ctx, client, name, action)
}

func retryOnConflictEx[T commonapi.ObjectStruct, PT commonapi.PObjectStruct[T]](
	ctx context.Context,
	apiServerClient ctrl_client.Client,
	name types.NamespacedName,
	action func(context.Context, PT) error,
) error {

	try := func() error {
		var apiObject PT = new(T)
		err := apiServerClient.Get(ctx, name, PT(apiObject))
		if err != nil {
			return resiliency.Permanent(fmt.Errorf("unable to fetch the object '%s' from API server: %w", name.String(), err))
		}

		err = action(ctx, apiObject)
		if apierrors.IsConflict(err) {
			return err // Retry
		} else if err != nil {
			return resiliency.Permanent(err)
		}

		return nil
	}

	return resiliency.RetryExponential(ctx, try)
}

func openLogStream[T commonapi.ObjectStruct, PT commonapi.PObjectStruct[T]](
	ctx context.Context,
	obj PT,
	opts apiv1.LogOptions,
	logStreamOpen *concurrency.AutoResetEvent,
) (io.ReadCloser, error) {
	stream, err := restClient.Get().
		NamespaceIfScoped(obj.GetObjectMeta().Namespace, obj.NamespaceScoped()).
		Resource(obj.GetGroupVersionResource().Resource).
		Name(obj.GetObjectMeta().Name).
		SubResource(apiv1.LogSubresourceName).
		VersionedParams(&opts, apiruntime.NewParameterCodec(dcpclient.NewScheme())).
		Stream(ctx)
	if logStreamOpen != nil {
		logStreamOpen.Set() // Set even if error occurs to unblock the test continuation
	}
	return stream, err
}

func waitForObjectLogs[T commonapi.ObjectStruct, PT commonapi.PObjectStruct[T]](
	ctx context.Context,
	obj PT,
	opts apiv1.LogOptions,
	expectedLines [][]byte,
	logStreamOpen *concurrency.AutoResetEvent,
) error {
	logsArrived := func(receivedLines [][]byte) (bool, error) {
		if len(receivedLines) < len(expectedLines) {
			return false, nil // Not enough data yet
		}

		for i := 0; i <= len(receivedLines)-len(expectedLines); i++ {
			var matchErr error
			allLinesMatch := std_slices.EqualFunc(receivedLines[i:i+len(expectedLines)], expectedLines, func(read, pattern []byte) bool {
				var matched bool
				matched, matchErr = regexp.Match(string(pattern), read)
				return matched
			})
			if matchErr != nil {
				return false, fmt.Errorf("error occurred while matching logs: %w", matchErr)
			}
			if allLinesMatch {
				return true, nil
			}
		}

		return false, nil
	}

	if opts.Follow {
		// In follow mode we open the log stream once and then scan for expected lines
		// until the expectation is satisfied or the context is cancelled.

		logStream, logStreamErr := openLogStream(ctx, obj, opts, logStreamOpen)
		if logStreamErr != nil {
			return fmt.Errorf("could not get log stream %s for %s '%s': %v",
				opts.String(),
				obj.GetObjectKind().GroupVersionKind().Kind,
				obj.GetObjectMeta().Name,
				logStreamErr)
		}

		scanner := bufio.NewScanner(usvc_io.NewContextReader(ctx, logStream, true /* leverageReadCloser */))
		var logLines [][]byte

		for scanner.Scan() {
			line := scanner.Bytes()
			logLines = append(logLines, line)

			arrived, err := logsArrived(logLines)
			if err != nil {
				return err
			} else if arrived {
				return nil // Expected logs arrived = success
			}
		}

		if scanner.Err() == nil && ctx.Err() == nil {
			return fmt.Errorf("log stream ended before expected logs arrived for %s '%s'. Logs written so far: %s",
				obj.GetObjectKind().GroupVersionKind().Kind,
				obj.GetObjectMeta().Name,
				string(bytes.Join(logLines, osutil.LineSep())))
		} else {
			return fmt.Errorf("an error occurred while reading logs from %s '%s': %w. Logs written so far: %s",
				obj.GetObjectKind().GroupVersionKind().Kind,
				obj.GetObjectMeta().Name,
				errors.Join(scanner.Err(), ctx.Err()),
				string(bytes.Join(logLines, osutil.LineSep())))
		}
	} else {
		// In non-follow mode we will repeatedly query the logs until we get the expected lines.
		// This deals with the issue that the log stream content may not be available immediately after
		// we simulate writing to the log.

		lastLogContents := []byte{}
		hasExpectedLogLines := func(ctx context.Context) (bool, error) {
			logStream, logStreamErr := openLogStream(ctx, obj, opts, logStreamOpen)
			if logStreamErr != nil {
				return false, fmt.Errorf("could not get log stream %s for %s '%s': %w",
					opts.String(),
					obj.GetObjectKind().GroupVersionKind().Kind,
					obj.GetObjectMeta().Name,
					logStreamErr)
			}
			defer logStream.Close()

			logContents, logReadErr := io.ReadAll(logStream)
			if logReadErr != nil {
				return false, fmt.Errorf("could not read the contents of log stream %s for %s '%s': %w",
					opts.String(),
					obj.GetObjectKind().GroupVersionKind().Kind,
					obj.GetObjectMeta().Name,
					logReadErr)
			}

			lastLogContents = logContents
			logLines := bytes.Split(logContents, osutil.LineSep())
			logLines = std_slices.DeleteFunc(logLines, func(s []byte) bool { return len(s) == 0 }) // Remove empty "lines" from Split() result.

			return logsArrived(logLines)
		}

		err := wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, hasExpectedLogLines)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("timeout occurred while waiting for expected logs from %s '%s', last log contents:\n%s\nExpected log contents:\n%s",
					obj.GetObjectKind().GroupVersionKind().Kind,
					obj.GetObjectMeta().Name,
					string(lastLogContents),
					string(bytes.Join(expectedLines, osutil.LineSep())),
				)
			} else {
				return fmt.Errorf("expected logs could not be retrieved: %w", err)
			}
		}
		return nil
	}
}

func generateLogLines(prefix []byte, count int) [][]byte {
	lines := make([][]byte, count)
	for i := 0; i < count; i++ {
		lines[i] = append(prefix, []byte(fmt.Sprintf(" line %d", i+1))...)
	}
	return lines
}

func withTimestampRegexes(lines [][]byte) [][]byte {
	return slices.Map[[]byte, []byte](lines, func(line []byte) []byte {
		return bytes.Join([][]byte{[]byte(osutil.RFC3339MiliTimestampRegex), []byte(" "), line}, nil)
	})
}

func withLineNumberRegexes(lines [][]byte) [][]byte {
	var lineNo uint64 = 1

	return slices.Map[[]byte, []byte](lines, func(line []byte) []byte {
		updated := bytes.Join([][]byte{[]byte(fmt.Sprintf("%d", lineNo)), []byte(" "), line}, nil)
		lineNo++
		return updated
	})
}

// waitReconciledObservations waits until observations() exceeds previous by two. It must count runtime observations
// made only during reconciliation of one resource: reconciliations of a resource do not overlap, so the second
// observation shows that the reconciliation which made the first one, including its status update, has finished.
func waitReconciledObservations(t *testing.T, ctx context.Context, previous int, observations func() int) {
	t.Helper()
	require.NoError(t, wait.PollUntilContextCancel(ctx, waitPollInterval, pollImmediately, func(context.Context) (bool, error) {
		return observations() >= previous+2, nil
	}))
}
