/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package ctrlutil

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/util/wait"
	clientgorest "k8s.io/client-go/rest"
	ctrl_client "sigs.k8s.io/controller-runtime/pkg/client"

	apiv1 "github.com/microsoft/dcp/api/v1"
	"github.com/microsoft/dcp/internal/apiserver"
	"github.com/microsoft/dcp/internal/containers"
	container_flags "github.com/microsoft/dcp/internal/containers/flags"
	"github.com/microsoft/dcp/internal/containers/runtimes"
	"github.com/microsoft/dcp/internal/dcpclient"
	"github.com/microsoft/dcp/internal/dcppaths"
	"github.com/microsoft/dcp/internal/statestore"
	"github.com/microsoft/dcp/pkg/concurrency"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/kubeconfig"
	"github.com/microsoft/dcp/pkg/logger"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/randdata"
	"github.com/microsoft/dcp/pkg/resiliency"
	"github.com/microsoft/dcp/pkg/testutil"
)

// ApiServerInfo contains data for interacting with DCP API server instance.
type ApiServerInfo struct {
	// CONTRACT MEMBERS (can be used by tests and other functions)

	// Stops the API server process and cleans up associated resources.
	Dispose func()

	// The event that will be set when the API server process exits.
	ApiServerExited *concurrency.AutoResetEvent

	// The event that will be set when the cleanup of the API server and associated resources is complete.
	ApiServerDisposalComplete *concurrency.AutoResetEvent

	// Strongly-typed client for the API server.
	Client ctrl_client.Client

	// REST client for the API server.
	RestClient *clientgorest.RESTClient

	// Configuration for the client used to connect to the API server.
	ClientConfig *clientgorest.Config

	// Container orchestrator used by the API server. Tests may replace it with a decorator;
	// Dispose still closes the test container orchestrator created for this API server.
	ContainerOrchestrator containers.ContainerOrchestrator

	// The process ID for the API server process.
	ApiServerPID process.Pid_t

	// NON-CONTRACT MEMBERS (used internally by the startApiServer function)

	// Path to the kubeconfig file used to connect to the API server.
	kubeconfigPath string

	// Test container orchestrator created for this API server, if any.
	testContainerOrchestrator *TestContainerOrchestrator

	// Lock allowing safe access from multiple goroutines.
	lock *sync.Mutex
}

type ApiServerFlag uint32

const (
	ApiServerFlagsNone                    ApiServerFlag = 0
	ApiServerUseTrueContainerOrchestrator ApiServerFlag = 1
)

// ApiServerOptions controls API server test startup and in-process container orchestration.
type ApiServerOptions struct {
	Flags ApiServerFlag
	// Container orchestrator for in-process controllers. The caller owns it and is responsible for closing it.
	ContainerOrchestrator containers.ContainerOrchestrator
}

// Starts the API server in a separate process.
func StartApiServer(
	testRunCtx context.Context,
	flags ApiServerFlag,
	log logr.Logger,
	sessionFolder string,
) (*ApiServerInfo, error) {
	return StartApiServerWithOptions(testRunCtx, ApiServerOptions{Flags: flags}, log, sessionFolder)
}

// StartApiServerWithOptions starts the API server and optionally uses a caller-supplied
// container orchestrator for in-process controllers.
func StartApiServerWithOptions(
	testRunCtx context.Context,
	options ApiServerOptions,
	log logr.Logger,
	sessionFolder string,
) (*ApiServerInfo, error) {
	info := ApiServerInfo{
		lock:                      &sync.Mutex{},
		ApiServerExited:           concurrency.NewAutoResetEvent(false),
		ApiServerDisposalComplete: concurrency.NewAutoResetEvent(false),
	}

	// Detach the API server process and test container orchestrator from testRunCtx cancellation so
	// controller managers can finish graceful shutdown draining before Dispose stops the API server.
	detachedCtx := context.WithoutCancel(testRunCtx)
	pe := process.NewOSExecutor(log)

	cleanup := func() {
		info.lock.Lock()
		defer info.lock.Unlock()
		defer info.ApiServerDisposalComplete.SetAndFreeze()

		info.ContainerOrchestrator = nil
		if info.testContainerOrchestrator != nil {
			if coCloseErr := info.testContainerOrchestrator.Close(); coCloseErr != nil {
				log.Error(coCloseErr, "Failed to close the test container orchestrator")
			}
			info.testContainerOrchestrator = nil
		}

		if info.RestClient != nil {
			rc := info.RestClient
			info.RestClient = nil

			if !info.ApiServerExited.Frozen() {
				// Do not use testRunCtx because it might be cancelled already at this point.
				// Use a short, fixed timeout instead.
				shutdownCallCtx, shutdownCallCtxCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer shutdownCallCtxCancel()
				shutdownRequestErr := apiserver.RequestApiServerShutdown(shutdownCallCtx, rc)
				if shutdownRequestErr != nil {
					log.Error(shutdownRequestErr, "Failed to request API server shutdown")
				} else {
					gracefulExitTimer := time.NewTimer(10 * time.Second)
					select {
					case <-info.ApiServerExited.Wait():
					case <-gracefulExitTimer.C:
						log.Error(context.DeadlineExceeded, "Timed out waiting for API server process exit after shutdown request; forcing termination")
					}
					gracefulExitTimer.Stop()
				}
			}
		}

		// Still dispose pe even after the REST shutdown step above: startup may have failed
		// after pe.StartProcess but before info.RestClient was initialized, the REST shutdown
		// request or graceful-exit wait may have failed, and pe may also own container-runtime
		// CLI subprocesses or executor OS handles that must be released.
		pe.Dispose()

		logger.ReleaseResourceLogsInFolder(sessionFolder)

		// Try a few times because it may not succeed immediately (e.g. AV software may be scanning the folder).
		sessionFolderRemoveErr := resiliency.RetryExponentialWithTimeout(context.Background(), 5*time.Second, func() error {
			return os.RemoveAll(sessionFolder)
		})
		if sessionFolderRemoveErr != nil {
			log.Error(sessionFolderRemoveErr, "Failed to remove the session folder of the API server instance")
		}
	}

	info.Dispose = cleanup

	dcpPath, dcpPathErr := getDcpExecutablePath()
	if dcpPathErr != nil {
		cleanup()
		return nil, fmt.Errorf("failed to find the DCP executable: %w", dcpPathErr)
	}

	suffix, randErr := randdata.MakeRandomString(8)
	if randErr != nil {
		cleanup()
		return nil, fmt.Errorf("failed to generate random string for kubeconfig file suffix: %w", randErr)
	}
	info.kubeconfigPath = filepath.Join(testutil.TestTempDir(), fmt.Sprintf("kubeconfig-test-%s", suffix))

	dcpArgs := []string{
		"start-apiserver",
		"--server-only",
		"--kubeconfig", info.kubeconfigPath,
		"--monitor", strconv.Itoa(os.Getpid()),
	}

	// From here on we need to do cleanup if something goes wrong.

	if options.ContainerOrchestrator != nil {
		info.ContainerOrchestrator = options.ContainerOrchestrator
		info.ContainerOrchestrator.EnsureBackgroundStatusUpdates(testRunCtx)
	} else if (options.Flags & ApiServerUseTrueContainerOrchestrator) != 0 {
		co, coErr := runtimes.FindAvailableContainerRuntime(testRunCtx, log.WithName("ContainerOrchestrator"), pe)
		if coErr != nil {
			cleanup()
			return nil, fmt.Errorf("failed to create a container orchestrator to use for the tests: %w", coErr)
		}
		info.ContainerOrchestrator = co
		// Start watching the status of the container orchestrator in the background
		co.EnsureBackgroundStatusUpdates(testRunCtx)
	} else {
		tco, tcoErr := NewTestContainerOrchestrator(
			detachedCtx,
			log.WithName("TestContainerOrchestrator"),
			TcoOptionEnableSocketListener,
		)
		if tcoErr != nil {
			cleanup()
			return nil, fmt.Errorf("failed to create test container orchestrator: %w", tcoErr)
		}
		info.ContainerOrchestrator = tco
		info.testContainerOrchestrator = tco
		dcpArgs = append(dcpArgs, "--test-container-orchestrator-socket", tco.GetSocketFilePath())
	}
	if (options.Flags & ApiServerUseTrueContainerOrchestrator) != 0 {
		dcpArgs = append(dcpArgs, container_flags.GetRuntimeFlag(), info.ContainerOrchestrator.Name())
	}

	// Do not use exec.CommandContext() because on Unix-like OSes it will kill the process DEAD
	// immediately after the context is cancelled, preventing dcp from cleaning up properly.
	cmd := exec.Command(dcpPath, dcpArgs...)
	env := addToEnvIfPresent(os.Environ(),
		logger.DCP_DIAGNOSTICS_LOG_FOLDER,
		logger.DCP_DIAGNOSTICS_LOG_LEVEL,
		logger.DCP_LOG_SOCKET,
		usvc_io.DCP_PRESERVE_EXECUTABLE_LOGS,
		kubeconfig.DCP_SECURE_TOKEN,
	)
	env = append(env,
		fmt.Sprintf("%s=%s", usvc_io.DCP_SESSION_FOLDER, sessionFolder),
		fmt.Sprintf("%s=%s", statestore.DCP_STATE_STORE_PATH, filepath.Join(sessionFolder, "state.sqlite3")),
	)
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	apiserverExitHandler := process.ProcessExitHandlerFunc(func(_ process.Pid_t, exitCode int32, err error) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// Expected, this is how we cancel the API server process.
		} else if err != nil {
			log.Error(err, "API server process could not be tracked")
		} else if exitCode != 0 && exitCode != process.UnknownExitCode {
			log.Error(fmt.Errorf("API server process exited with non-zero exit code: %d", exitCode), "",
				"Stdout", stdout.String(),
				"Stderr", stderr.String())
		}
		info.ApiServerExited.SetAndFreeze()
	})

	// Dispose stops the process if graceful shutdown is not possible or does not complete in time.
	apiServerHandle, startWaitForProcessExit, dcpStartErr := pe.StartProcess(detachedCtx, cmd, apiserverExitHandler, process.CreationFlagEnsureKillOnDispose, nil)
	if dcpStartErr != nil {
		info.ApiServerExited.SetAndFreeze()
		cleanup()
		return nil, fmt.Errorf("failed to start the API server process: %w", dcpStartErr)
	}
	startWaitForProcessExit()
	info.ApiServerPID = apiServerHandle.Pid

	// Using generous timeout because AzDO pipeline machines can be very slow at times.
	const configCreationTimeout = 70 * time.Second
	const clientCreationTimeout = 20 * time.Second
	configCreationCtx, configCreationCancel := context.WithTimeout(testRunCtx, configCreationTimeout)
	defer configCreationCancel()

	clientConfig, clientConfigErr := dcpclient.NewConfigFromKubeconfigFile(configCreationCtx, info.kubeconfigPath)
	if clientConfigErr != nil {
		info.Dispose()
		return nil, fmt.Errorf("failed to build client-go config: %w", clientConfigErr)
	}

	info.ClientConfig = clientConfig

	clientCreationCtx, clientCreationCancel := context.WithTimeout(testRunCtx, clientCreationTimeout)
	defer clientCreationCancel()
	client, clientErr := dcpclient.NewClientFromConfig(clientCreationCtx, info.ClientConfig)
	if clientErr != nil {
		info.Dispose()
		return nil, fmt.Errorf("failed to create controller-runtime client: %w", clientErr)
	}
	info.Client = client

	restClientConfig := clientgorest.CopyConfig(info.ClientConfig)
	restClientConfig.GroupVersion = &apiv1.GroupVersion
	restClientConfig.NegotiatedSerializer = serializer.NewCodecFactory(dcpclient.NewScheme())
	restClientConfig.APIPath = "/apis"
	restClient, restClientErr := clientgorest.RESTClientFor(restClientConfig)
	if restClientErr != nil {
		info.Dispose()
		return nil, fmt.Errorf("failed to create raw (client-go REST) Kubernetes client: %w", restClientErr)
	}
	info.RestClient = restClient

	return &info, nil
}

func getDcpExecutablePath() (string, error) {
	dcpExeName := "dcp"
	if runtime.GOOS == "windows" {
		dcpExeName += ".exe"
	}

	outputBin, found := os.LookupEnv("OUTPUT_BIN")
	if found {
		dcpPath := filepath.Join(outputBin, dcpExeName)
		file, err := os.Stat(dcpPath)
		if err != nil {
			return "", fmt.Errorf("failed to find the DCP executable: %w", err)
		}
		if file.IsDir() {
			return "", fmt.Errorf("the expected path to DCP executable is a directory: %s", dcpPath)
		}
		return dcpPath, nil
	}

	tail := []string{dcppaths.BuildOutputDir, dcpExeName}
	rootFolder, err := osutil.FindRootFor(osutil.FileTarget, tail...)
	if err != nil {
		return "", err
	}

	return filepath.Join(append([]string{rootFolder}, tail...)...), nil
}

func addToEnvIfPresent(env []string, vars ...string) []string {
	retval := env

	for _, varName := range vars {
		value, found := os.LookupEnv(varName)
		if found {
			value = strings.TrimSpace(value)
			if value != "" {
				retval = append(retval, fmt.Sprintf("%s=%s", varName, value))
			}
		}
	}

	return retval
}

func GetApiServerClient(t *testing.T, serverInfo *ApiServerInfo) *http.Client {
	client := http.Client{}

	// Mostly need to set up the client to trust the server's certificate
	block, _ := pem.Decode(serverInfo.ClientConfig.TLSClientConfig.CAData)
	require.NotNil(t, block, "Failed to decode server certificate authority data")
	require.Equal(t, "CERTIFICATE", block.Type)
	cert, certParseErr := x509.ParseCertificate(block.Bytes)
	require.NoError(t, certParseErr, "Failed to parse server certificate authority data")
	caCertPool := x509.NewCertPool()
	caCertPool.AddCert(cert)
	tlsConfig := &tls.Config{
		RootCAs: caCertPool,
	}
	client.Transport = &http.Transport{
		TLSClientConfig: tlsConfig,
	}

	return &client
}

func WaitApiServerStatus(
	ctx context.Context,
	client *http.Client,
	serverInfo *ApiServerInfo,
	expectedStatus apiserver.ApiServerExecutionStatus,
) error {
	adminDocUrl := serverInfo.ClientConfig.Host + apiserver.AdminPathPrefix + apiserver.ExecutionDocument

	waitErr := wait.PollUntilContextCancel(ctx, 500*time.Millisecond, true /* pollImmediately */, func(_ context.Context) (bool, error) {
		req, reqCreationErr := http.NewRequestWithContext(ctx, "GET", adminDocUrl, nil)
		if reqCreationErr != nil {
			return false, reqCreationErr
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+serverInfo.ClientConfig.BearerToken)

		resp, respErr := client.Do(req)
		if respErr != nil {
			return false, respErr
		}

		if resp.StatusCode != http.StatusOK {
			return false, fmt.Errorf("expected status code 200 OK, but got %d", resp.StatusCode)
		}

		body, bodyErr := io.ReadAll(resp.Body)
		if bodyErr != nil {
			return false, bodyErr
		}

		var execData apiserver.ApiServerExecutionData
		unmarshalErr := json.Unmarshal(body, &execData)
		if unmarshalErr != nil {
			return false, unmarshalErr
		}

		if execData.Status == expectedStatus {
			return true, nil
		} else {
			return false, nil
		}
	})

	return waitErr
}

func MakeResourceCleanupRequest(ctx context.Context, serverInfo *ApiServerInfo) (*http.Request, error) {
	adminDocUrl := serverInfo.ClientConfig.Host + apiserver.AdminPathPrefix + apiserver.ExecutionDocument
	req, reqCreationErr := http.NewRequestWithContext(ctx, "PATCH", adminDocUrl, nil)
	if reqCreationErr != nil {
		return nil, reqCreationErr
	}
	req.Header.Set("Content-Type", "application/merge-patch+json")
	req.Body = io.NopCloser(bytes.NewBufferString(`{"status":"CleaningResources"}`))
	req.Header.Set("Authorization", "Bearer "+serverInfo.ClientConfig.BearerToken)
	return req, nil
}
