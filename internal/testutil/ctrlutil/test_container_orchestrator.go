/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package ctrlutil

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	std_maps "maps"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	std_slices "slices"
	"strings"
	"sync"
	"time"

	"github.com/davidwartell/go-onecontext/onecontext"
	"github.com/go-logr/logr"
	"github.com/google/uuid"

	apiv1 "github.com/microsoft/dcp/api/v1"
	"github.com/microsoft/dcp/internal/containers"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/internal/pubsub"
	"github.com/microsoft/dcp/internal/termpty"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/maps"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/randdata"
	"github.com/microsoft/dcp/pkg/slices"
	"github.com/microsoft/dcp/pkg/testutil"
)

var (
	// Base32 encoder used to generate unique postfixes for Executable replicas.
	randomNameEncoder   = base32.HexEncoding.WithPadding(base32.NoPadding)
	errRuntimeUnhealthy = errors.New("(test) container runtime is unhealthy")

	ContainerNameAttribute string = apiv1.GroupVersion.Group + ".container_name"
)

const (
	TestEventActionStopWithoutRemove containers.EventAction = "stop_without_remove"
	randomNameLength                 int                    = 20

	// Range of ports used for "host port" if container port configuration does not specify a host port.
	// (Docker/Podman assigns a random port in this case)
	// Note that these ports are not actually used during the test (no sockets are bound to them),
	// they are just for verification purposes.
	MinRandomHostPort int = 40001
	MaxRandomHostPort int = 50000
)

type testContainerOperation uint8

const (
	operationCreateContainer testContainerOperation = iota
	operationPostCreateContainer
	operationRemoveContainer
	operationPullImage
	operationInspectImage
	operationNextInspectImage
	operationBuildImage
	operationCreateNetwork
	operationPostCreateNetwork
	operationInspectNetwork
	operationCreateVolume
	operationPostCreateVolume
	operationRemoveVolume
	operationPostRemoveVolume
	operationInspectVolume
	operationExecContainer
	operationStartAttachedContainer
	operationCopyFiles
	operationInspectContainer
	operationStopContainer
)

type testContainerOperationKey struct {
	operation  testContainerOperation
	resourceID string
}

// blockedOperationFailure holds one operation attempt until released, then fails that attempt.
type blockedOperationFailure struct {
	release chan struct{}
	err     error
}

// TestContainerOrchestrator simulates container runtime operations for tests.
// Tests sharing an orchestrator must use unique runtime identifiers when configuring operation behavior.
type TestContainerOrchestrator struct {
	runtimeHealthy           bool
	volumes                  map[string]containerVolume
	networks                 map[string]*containerNetwork
	images                   []*testImage
	pullImageErr             error
	containers               map[string]*testContainer
	startupLogs              map[string]containerStartupLogs
	containersToFail         map[string]containerExit
	containersToHealthcheck  map[string]containers.ContainerHealthcheck
	execs                    map[string]*containerExec
	execExitCodes            map[string]int32
	createFiles              map[string][]*containerCreateFile
	createdContainerStatuses map[string]containers.ContainerStatus
	createdContainerEnvs     map[string]map[string]string
	operationCallCounts      map[testContainerOperationKey]int
	operationBlocks          map[testContainerOperationKey]chan struct{}
	operationErrors          map[testContainerOperationKey][]error
	blockedOperationFailures map[testContainerOperationKey]*blockedOperationFailure
	operationResultOmissions map[testContainerOperationKey]bool
	buildImageOptions        map[string]containers.BuildImageOptions
	containerEventsWatcher   *pubsub.SubscriptionSet[containers.EventMessage]
	networkEventsWatcher     *pubsub.SubscriptionSet[containers.EventMessage]
	attachHandler            ContainerAttachHandler
	socketServer             *http.Server
	socketFilePath           string
	mutex                    *sync.Mutex
	lifetimeCtx              context.Context
	cancelLifetime           context.CancelFunc
	log                      logr.Logger
}

// ContainerAttachHandler is the signature used by dispatchers/tests to provide
// terminal attach behavior for the TestContainerOrchestrator. It is invoked
// with the test container's resolved name (not its ID) to make per-test
// routing convenient.
type ContainerAttachHandler func(
	ctx context.Context,
	containerName string,
	opts containers.AttachContainerOptions,
) (*termpty.PseudoTerminalProcess, error)

type containerExit struct {
	exitCode int32
	stdErr   string
}

type containerStartupLogs struct {
	stdout []byte
	stderr []byte
}

type containerExec struct {
	options          containers.ExecContainerOptions
	stdout           io.WriteCloser
	stderr           io.WriteCloser
	exited           bool
	exitChan         chan int32
	stopCancellation func() bool
}

type containerCreateFile struct {
	Destination  string
	Umask        fs.FileMode
	DefaultOwner int32
	DefaultGroup int32
	ModTime      time.Time
	Tar          *bytes.Buffer
}

func (ccf *containerCreateFile) GetTarItems() ([]*tar.Header, error) {
	headers := []*tar.Header{}
	reader := tar.NewReader(ccf.Tar)
	for {
		header, err := reader.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return nil, err
			}

			break
		}

		headers = append(headers, header)
	}

	return headers, nil
}

type TestContainerOrchestratorOption uint32

const (
	TcoOptionNone TestContainerOrchestratorOption = 0

	// Enables communication with the test container orchestrator via a Unix domain socket.
	// Used for tests that involve calls to API server to fetch container logs (the API server is a different process
	// from the the one that runs the container controller and the test container orchestrator).
	TcoOptionEnableSocketListener = 0x01
)

func NewTestContainerOrchestrator(
	lifetimeCtx context.Context,
	log logr.Logger,
	opts TestContainerOrchestratorOption,
) (*TestContainerOrchestrator, error) {
	now := time.Now()
	orchestratorCtx, cancelLifetime := context.WithCancel(lifetimeCtx)

	to := &TestContainerOrchestrator{
		runtimeHealthy: true,
		volumes:        map[string]containerVolume{},
		networks: map[string]*containerNetwork{
			"bridge": {
				withId:    newId("bridge"),
				driver:    "bridge",
				isDefault: true,
				created:   now,
			},
			"host": {
				withId:    newId("host"),
				driver:    "host",
				isDefault: true,
				created:   now,
			},
			"none": {
				withId:    newId("none"),
				driver:    "none",
				isDefault: true,
				created:   now,
			},
		},
		containers:               map[string]*testContainer{},
		execs:                    map[string]*containerExec{},
		startupLogs:              map[string]containerStartupLogs{},
		containersToFail:         map[string]containerExit{},
		containersToHealthcheck:  map[string]containers.ContainerHealthcheck{},
		createFiles:              map[string][]*containerCreateFile{},
		createdContainerStatuses: map[string]containers.ContainerStatus{},
		createdContainerEnvs:     map[string]map[string]string{},
		operationCallCounts:      map[testContainerOperationKey]int{},
		operationBlocks:          map[testContainerOperationKey]chan struct{}{},
		operationErrors:          map[testContainerOperationKey][]error{},
		blockedOperationFailures: map[testContainerOperationKey]*blockedOperationFailure{},
		operationResultOmissions: map[testContainerOperationKey]bool{},
		buildImageOptions:        map[string]containers.BuildImageOptions{},
		mutex:                    &sync.Mutex{},
		lifetimeCtx:              orchestratorCtx,
		cancelLifetime:           cancelLifetime,
		log:                      log,
	}

	to.containerEventsWatcher = pubsub.NewSubscriptionSet(to.doWatchContainers, orchestratorCtx)
	to.networkEventsWatcher = pubsub.NewSubscriptionSet(to.doWatchNetworks, orchestratorCtx)

	var err error
	if opts&TcoOptionEnableSocketListener != 0 {
		err = setupSocketListener(to)
		if err != nil {
			cancelLifetime()
		}
	}

	return to, err
}

func setupSocketListener(to *TestContainerOrchestrator) error {
	const socketFileSuffixLength = 10
	suffix, suffixErr := randdata.MakeRandomString(socketFileSuffixLength)
	if suffixErr != nil {
		return fmt.Errorf("could not create orchestrator socket file name: %w", suffixErr)
	}
	to.socketFilePath = filepath.Join(usvc_io.DcpTempDir(), fmt.Sprintf("tco_sock_%s", string(suffix)))

	socketListener, listenErr := net.Listen("unix", to.socketFilePath)
	if listenErr != nil {
		_ = os.Remove(to.socketFilePath)
		to.socketFilePath = ""
		return fmt.Errorf("could not create orchestrator socket: %w", listenErr)
	}

	mux := http.NewServeMux()
	mux.HandleFunc(
		// Use template URL, enabling http.Request.PathValue method
		fmt.Sprintf("GET "+containers.ContainerLogsHttpPath, "{containerId}"),
		func(w http.ResponseWriter, r *http.Request) { to.handleLogRequest(w, r) },
	)
	mux.HandleFunc(
		fmt.Sprintf("GET "+containers.ContainerHttpPath, "{containerId}"),
		func(w http.ResponseWriter, r *http.Request) { to.handleContainerGetRequest(w, r) },
	)
	mux.HandleFunc(
		fmt.Sprintf("PATCH "+containers.ContainerHttpPath, "{containerId}"),
		func(w http.ResponseWriter, r *http.Request) { to.handleContainerMergePatchRequest(w, r) },
	)
	mux.HandleFunc(
		fmt.Sprintf("DELETE "+containers.ContainerHttpPath, "{containerId}"),
		func(w http.ResponseWriter, r *http.Request) { to.handleContainerRemoveRequest(w, r) },
	)
	to.socketServer = &http.Server{Handler: mux}

	go func() {
		serveErr := to.socketServer.Serve(socketListener)
		if serveErr != http.ErrServerClosed {
			to.log.Error(serveErr, "Socket server closed unexpectedly")
		}
	}()

	return nil
}

func (to *TestContainerOrchestrator) handleLogRequest(resp http.ResponseWriter, req *http.Request) {

	containerId := req.PathValue("containerId")
	if containerId == "" {
		http.Error(resp, "containerId is required", http.StatusBadRequest)
		return
	}

	to.mutex.Lock()

	if !to.runtimeHealthy {
		to.mutex.Unlock()
		http.Error(resp, errRuntimeUnhealthy.Error(), http.StatusInternalServerError)
		return
	}

	matching := slices.Select(maps.Values(to.containers), func(c *testContainer) bool { return c.matches(containerId) })

	to.mutex.Unlock()

	if len(matching) == 0 {
		http.Error(resp, "container not found", http.StatusNotFound)
		return
	}
	if len(matching) > 1 {
		http.Error(resp, "multiple containers found", http.StatusBadRequest)
		return
	}

	logOptions := apiv1.LogOptions{}
	query := req.URL.Query()
	logOptionsErr := apiv1.UrlValuesToLogOptions(&query, &logOptions, nil)
	if logOptionsErr != nil {
		http.Error(resp, logOptionsErr.Error(), http.StatusBadRequest)
		return
	}

	effectiveCtx, cancel := onecontext.Merge(req.Context(), to.lifetimeCtx)
	defer cancel()

	traceId := req.Header.Get("trace-id")
	if traceId == "" {
		http.Error(resp, "TestContainerOrchestrator endpoint requires a trace ID", http.StatusBadRequest)
		return
	}
	requestLog := to.log.WithValues(
		"ContainerId", containerId,
		"TraceId", traceId,
		"Options", logOptions.String(),
	)
	requestLog.V(1).Info("Serving container logs")
	innerWriter := NewLoggingWriteCloser(requestLog, resp)

	var stdoutWriter, stderrWriter usvc_io.NotifyWriteCloser
	switch logOptions.Source {
	case string(apiv1.LogStreamSourceStdout):
		stdoutWriter = usvc_io.NewContextWriteCloser(effectiveCtx, innerWriter)
	case string(apiv1.LogStreamSourceStderr):
		stderrWriter = usvc_io.NewContextWriteCloser(effectiveCtx, innerWriter)
	default:
		// Note that startup logs are handled entirely by the Container log streamer,
		// that is, the are read from files written by the Container controller,
		// and this endpoint/container orchestrator is not involved.
		http.Error(resp, fmt.Sprintf("invalid source '%s'", logOptions.Source), http.StatusBadRequest)
		return
	}

	var containerLogOptions containers.StreamContainerLogsOptions
	containerLogOptions.Timestamps = logOptions.Timestamps
	containerLogOptions.Follow = logOptions.Follow

	resp.Header().Set("Content-Type", "application/octet-stream")
	if flusher, ok := resp.(http.Flusher); ok {
		flusher.Flush()
	}

	capturingErr := to.CaptureContainerLogs(effectiveCtx, containerId, stdoutWriter, stderrWriter, containerLogOptions)
	if capturingErr != nil {
		requestLog.Info("Failed to serve logs for container",
			"Error", capturingErr.Error(),
		)
		http.Error(resp, capturingErr.Error(), http.StatusInternalServerError)
		return
	}

	if stdoutWriter != nil {
		<-stdoutWriter.Closed()
	} else if stderrWriter != nil {
		<-stderrWriter.Closed()
	} else {
		panic("neither stdoutWriter nor stderrWriter was set")
	}

	requestLog.Info("Finished serving container logs")
}

func (to *TestContainerOrchestrator) handleContainerGetRequest(resp http.ResponseWriter, req *http.Request) {
	containerId := req.PathValue("containerId")
	if containerId == "" {
		http.Error(resp, "containerId is required", http.StatusBadRequest)
		return
	}

	// Setting mode=inspect will return container data in containers.InspectedContainer
	mode := req.URL.Query().Get("mode")
	var payload any

	switch mode {

	case "inspect":
		// Inspect the container and return its details
		inspectOptions := containers.InspectContainersOptions{
			Containers: []string{containerId},
		}

		// InspectContainers will lock the orchestrator mutex internally, so no need to lock it here.

		result, err := to.InspectContainers(req.Context(), inspectOptions)
		if err != nil {
			if errors.Is(err, containers.ErrNotFound) {
				http.Error(resp, "container not found", http.StatusNotFound)
			} else {
				http.Error(resp, err.Error(), http.StatusInternalServerError)
			}
			return
		}

		if len(result) == 0 {
			http.Error(resp, "container not found", http.StatusNotFound)
			return
		}

		payload = result[0]

	default:
		to.mutex.Lock()
		defer to.mutex.Unlock()

		if !to.runtimeHealthy {
			http.Error(resp, errRuntimeUnhealthy.Error(), http.StatusInternalServerError)
			return
		}

		var foundContainer *testContainer
		for _, container := range to.containers {
			if container.matches(containerId) {
				foundContainer = container
			}
		}

		if foundContainer == nil {
			http.Error(resp, "container not found", http.StatusNotFound)
			return
		}

		payload = foundContainer
	}

	resp.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(resp).Encode(payload); err != nil {
		http.Error(resp, "failed to encode response", http.StatusInternalServerError)
		return
	}
}

// Implements a limited variety of patching options for updating a test container via JSON Merge Patch.
// Currently only stopping a container is supported.
func (to *TestContainerOrchestrator) handleContainerMergePatchRequest(resp http.ResponseWriter, req *http.Request) {
	containerId := req.PathValue("containerId")
	if containerId == "" {
		http.Error(resp, "containerId is required", http.StatusBadRequest)
		return
	}

	// Parse JSON Merge Patch from request body
	var body map[string]interface{}
	if req.Body != nil {
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			http.Error(resp, "invalid JSON in request body", http.StatusBadRequest)
			return
		}
	} else {
		http.Error(resp, "request body is required", http.StatusBadRequest)
		return
	}

	to.mutex.Lock()
	defer to.mutex.Unlock()

	if !to.runtimeHealthy {
		http.Error(resp, errRuntimeUnhealthy.Error(), http.StatusInternalServerError)
		return
	}

	var foundContainer *testContainer
	for _, container := range to.containers {
		if container.matches(containerId) {
			foundContainer = container
		}
	}

	if foundContainer == nil {
		http.Error(resp, "container not found", http.StatusNotFound)
		return
	}

	// CONSIDER validating the request using JSON schema if multiple types of patching are required in future.

	isValidStopRequest := func() bool {
		statusVal, exists := body["status"]
		if !exists {
			return false
		}

		statusStr, ok := statusVal.(string)
		if !ok {
			return false
		}

		return statusStr == string(containers.ContainerStatusExited)
	}

	switch {

	case isValidStopRequest():
		stopEvents, stopErr := to.doStopContainer(req.Context(), foundContainer, stoppingOnly)
		if stopErr != nil {
			if errors.Is(stopErr, containers.ErrNotFound) {
				http.Error(resp, "container not found", http.StatusNotFound)
			} else {
				http.Error(resp, stopErr.Error(), http.StatusInternalServerError)
			}
		} else {
			to.mutex.Unlock()
			to.notifyContainerEvents(stopEvents)
			to.mutex.Lock()
			resp.WriteHeader(http.StatusNoContent) // Indicating success
		}

	default:
		http.Error(resp, "invalid patch operation", http.StatusUnprocessableEntity)

	}
}

func (to *TestContainerOrchestrator) handleContainerRemoveRequest(resp http.ResponseWriter, req *http.Request) {
	containerId := req.PathValue("containerId")
	if containerId == "" {
		http.Error(resp, "containerId is required", http.StatusBadRequest)
		return
	}

	forceVal := req.URL.Query().Get("force")
	force := forceVal == "true" || forceVal == "yes"

	to.mutex.Lock()
	if !to.runtimeHealthy {
		to.mutex.Unlock()
		http.Error(resp, errRuntimeUnhealthy.Error(), http.StatusInternalServerError)
		return
	}
	to.mutex.Unlock()

	ctx := req.Context()
	removeOptions := containers.RemoveContainersOptions{
		Containers: []string{containerId},
		Force:      force,
	}

	result, err := to.RemoveContainers(ctx, removeOptions)
	if err != nil && !errors.Is(err, containers.ErrNotFound) {
		http.Error(resp, err.Error(), http.StatusInternalServerError)
	} else if len(result) != 1 {
		http.Error(resp, "container removal attempt resulted in ambiguous result", http.StatusInternalServerError)
	} else {
		resp.WriteHeader(http.StatusNoContent)
	}
}

func (to *TestContainerOrchestrator) Close() error {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if to.cancelLifetime != nil {
		to.cancelLifetime()
	}

	var allCloseErrors error = nil

	if to.socketServer != nil {
		allCloseErrors = errors.Join(allCloseErrors, to.socketServer.Close())
		to.socketServer = nil
	}

	if len(to.socketFilePath) > 0 {
		removeErr := os.Remove(to.socketFilePath)
		if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			allCloseErrors = errors.Join(allCloseErrors, os.Remove(to.socketFilePath))
		}
		to.socketFilePath = ""
	}

	return allCloseErrors
}

func (to *TestContainerOrchestrator) GetSocketFilePath() string {
	return to.socketFilePath
}

func (to *TestContainerOrchestrator) FailMatchingContainers(ctx context.Context, name string, exitCode int32, stdErr string) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	to.containersToFail[name] = containerExit{exitCode: exitCode, stdErr: stdErr}

	go func() {
		<-ctx.Done()
		to.mutex.Lock()
		defer to.mutex.Unlock()

		delete(to.containersToFail, name)
	}()
}

func (to *TestContainerOrchestrator) SetHealthcheckMatchingContainers(ctx context.Context, name string, healthcheck containers.ContainerHealthcheck) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	to.containersToHealthcheck[name] = healthcheck

	go func() {
		<-ctx.Done()
		to.mutex.Lock()
		defer to.mutex.Unlock()

		delete(to.containersToHealthcheck, name)
	}()
}

func (to *TestContainerOrchestrator) SimulateContainerStartupLogs(name string, stdout, stderr []byte) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	to.startupLogs[name] = containerStartupLogs{stdout: stdout, stderr: stderr}
}

func (to *TestContainerOrchestrator) doWatchContainers(_ context.Context, _ *pubsub.SubscriptionSet[containers.EventMessage]) {
}

func (to *TestContainerOrchestrator) doWatchNetworks(_ context.Context, _ *pubsub.SubscriptionSet[containers.EventMessage]) {
}

func (to *TestContainerOrchestrator) getRandomName() (string, error) {
	postfixBytes := make([]byte, randomNameLength)
	if read, err := rand.Read(postfixBytes); err != nil {
		return "", err
	} else if read != randomNameLength {
		return "", fmt.Errorf("could not generate %d bytes of randomness", randomNameLength)
	}

	return randomNameEncoder.EncodeToString(postfixBytes), nil
}

type withId struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

func newId(name string) withId {
	return withId{ID: getID(), Name: name}
}

func (obj withId) matches(name string) bool {
	if obj.Name == name {
		return true
	}

	if name != "" && strings.HasPrefix(obj.ID, name) {
		return true
	}

	return false
}

type containerVolume struct {
	name    string
	created time.Time
	labels  map[string]string
}

type containerNetwork struct {
	withId
	driver     string
	ipv6       bool
	gateways   []string
	subnets    []string
	containers []string
	isDefault  bool
	created    time.Time
	labels     map[string]string
}

type TestContainerPortConfig struct {
	containers.InspectedContainerHostPortConfig
	UseRandomHostPort bool
}

type testContainer struct {
	withId
	Image          string                               `json:"image"`
	CreatedAt      time.Time                            `json:"createdAt,omitempty"`
	StartedAt      time.Time                            `json:"startedAt,omitempty"`
	FinishedAt     time.Time                            `json:"finishedAt,omitempty"`
	Status         containers.ContainerStatus           `json:"status"`
	ExitCode       int32                                `json:"exitCode,omitempty"`
	Ports          map[string][]TestContainerPortConfig `json:"ports,omitempty"`
	Networks       []string                             `json:"networks,omitempty"`
	Mounts         []containers.VolumeMount             `json:"mounts,omitempty"`
	NetworkAliases map[string][]string                  `json:"networkAliases,omitempty"`
	Args           []string                             `json:"args,omitempty"`
	Entrypoint     []string                             `json:"entrypoint,omitempty"`
	Env            map[string]string                    `json:"env,omitempty"`
	Labels         map[string]string                    `json:"labels,omitempty"`
	Health         *containers.InspectedContainerHealth `json:"health,omitempty"`
	healthcheck    containers.ContainerHealthcheck
	// openStdin records whether the container was created to accept standard input from an attached start.
	openStdin bool
	stdoutLog *testutil.BufferWriter
	stderrLog *testutil.BufferWriter

	// Tracks attached terminal processes.
	terminalProcesses []*termpty.PseudoTerminalProcess

	// Tracks attached starts, which end when the container stops.
	attachedStarts []*containerExec
}

type testImage struct {
	id      string
	digest  string
	tags    []string
	secrets map[string]string
	labels  map[string]string
}

func getID() string {
	return uuid.New().String()
}

func (*TestContainerOrchestrator) Name() string {
	return "test"
}

func (*TestContainerOrchestrator) ContainerHost() string {
	return "host.test.internal"
}

func (to *TestContainerOrchestrator) EnsureBackgroundStatusUpdates(ctx context.Context) {
}

func (to *TestContainerOrchestrator) CheckStatus(_ context.Context, _ containers.CachedRuntimeStatusUsage) containers.ContainerRuntimeStatus {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	return containers.ContainerRuntimeStatus{
		Installed: true,
		Running:   to.runtimeHealthy,
	}
}

func (to *TestContainerOrchestrator) SetRuntimeHealth(healthy bool) {
	to.mutex.Lock()
	defer to.mutex.Unlock()
	to.runtimeHealthy = healthy
}

// GetDiagnostics returns an empty diagnostics object, as the test container orchestrator does not support diagnostics.
func (to *TestContainerOrchestrator) GetDiagnostics(ctx context.Context) (containers.ContainerDiagnostics, error) {
	return containers.ContainerDiagnostics{}, nil
}

func (to *TestContainerOrchestrator) CreateVolume(ctx context.Context, options containers.CreateVolumeOptions) error {
	if operationErr := to.recordOperation(ctx, operationCreateVolume, options.Name); operationErr != nil {
		return operationErr
	}

	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !to.runtimeHealthy {
		return errRuntimeUnhealthy
	}

	if _, found := to.volumes[options.Name]; found {
		return containers.ErrAlreadyExists
	}

	to.volumes[options.Name] = containerVolume{
		name:    options.Name,
		created: time.Now().UTC(),
		labels: maps.Map[string, string, string](options.Labels, func(_ string, value string) string {
			return value
		}),
	}

	key := testContainerOperationKey{operation: operationPostCreateVolume, resourceID: options.Name}
	return to.nextOperationErrorLocked(key)
}

func (to *TestContainerOrchestrator) RemoveVolumes(ctx context.Context, options containers.RemoveVolumesOptions) ([]string, error) {
	var operationErr error
	for _, name := range options.Volumes {
		operationErr = errors.Join(operationErr, to.recordOperation(ctx, operationRemoveVolume, name))
	}
	if operationErr != nil {
		return nil, operationErr
	}

	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	var removed []string

	var err error
	for _, name := range options.Volumes {
		if _, found := to.volumes[name]; !found {
			err = errors.Join(err, containers.ErrNotFound)
			continue
		}

		inUse := slices.Any(maps.Values(to.containers), func(container *testContainer) bool {
			return slices.Any(container.Mounts, func(mount containers.VolumeMount) bool {
				return mount.Type == containers.NamedVolumeMount && mount.Source == name
			})
		})
		if inUse {
			err = errors.Join(err, containers.ErrObjectInUse)
			continue
		}

		removed = append(removed, name)
	}

	for _, name := range removed {
		delete(to.volumes, name)
	}

	if len(removed) < len(options.Volumes) {
		err = errors.Join(err, errors.Join(containers.ErrIncomplete, fmt.Errorf("not all volumes were removed, expected %d but got %d", len(options.Volumes), len(removed))))
	}

	for _, volume := range options.Volumes {
		key := testContainerOperationKey{operation: operationPostRemoveVolume, resourceID: volume}
		err = errors.Join(err, to.nextOperationErrorLocked(key))
	}
	return removed, err
}

func (to *TestContainerOrchestrator) InspectVolumes(ctx context.Context, options containers.InspectVolumesOptions) ([]containers.InspectedVolume, error) {
	to.recordInspectVolumesOperation(options.Volumes)

	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	var result []containers.InspectedVolume

	var err error
	for _, name := range options.Volumes {
		volume, found := to.volumes[name]
		if !found {
			err = errors.Join(err, containers.ErrNotFound)
			continue
		}

		result = append(result, containers.InspectedVolume{
			Name:       name,
			Driver:     "local",
			MountPoint: "",
			Scope:      "local",
			Labels: maps.Map[string, string, string](volume.labels, func(_ string, value string) string {
				return value
			}),
			CreatedAt: volume.created,
		})
	}

	if len(result) < len(options.Volumes) {
		err = errors.Join(err, errors.Join(containers.ErrIncomplete, fmt.Errorf("not all volumes were inspected, expected %d but got %d", len(options.Volumes), len(result))))
	}

	return result, err
}

func (to *TestContainerOrchestrator) ListVolumes(ctx context.Context, options containers.ListVolumesOptions) ([]containers.ListedVolume, error) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	result := []containers.ListedVolume{}
	for _, volume := range to.volumes {
		matches := slices.All(options.Filters.LabelFilters, func(label containers.LabelFilter) bool {
			value, found := volume.labels[label.Key]
			return found && (label.Value == "" || value == label.Value)
		})
		if matches {
			result = append(result, containers.ListedVolume{Name: volume.name})
		}
	}
	return result, nil
}

func (to *TestContainerOrchestrator) WatchNetworks(sink chan<- containers.EventMessage) (*pubsub.Subscription[containers.EventMessage], error) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	sub := to.networkEventsWatcher.Subscribe(sink)
	return sub, nil
}

func (to *TestContainerOrchestrator) CreateNetwork(ctx context.Context, options containers.CreateNetworkOptions) (string, error) {
	if err := to.recordOperation(ctx, operationCreateNetwork, options.Name); err != nil {
		return "", err
	}

	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	if !to.runtimeHealthy {
		return "", errRuntimeUnhealthy
	}

	if options.Name == "" {
		return "", fmt.Errorf("name must not be empty")
	}

	if _, found := to.networks[options.Name]; found {
		return "", containers.ErrAlreadyExists
	}

	id := newId(options.Name)

	to.networks[options.Name] = &containerNetwork{
		withId:     id,
		driver:     "bridge",
		ipv6:       options.IPv6,
		gateways:   []string{},
		subnets:    []string{},
		containers: []string{},
		created:    time.Now(),
		labels:     options.Labels,
	}

	// Notify listeners that we've created the network
	to.containerEventsWatcher.Notify(containers.EventMessage{
		Source: containers.EventSourceNetwork,
		Action: containers.EventActionCreate,
		Actor:  containers.EventActor{ID: id.ID},
	})

	postCreateKey := testContainerOperationKey{operation: operationPostCreateNetwork, resourceID: options.Name}
	if postCreateErr := to.nextOperationErrorLocked(postCreateKey); postCreateErr != nil {
		return "", postCreateErr
	}

	return id.ID, nil
}

func (to *TestContainerOrchestrator) RemoveNetworks(ctx context.Context, options containers.RemoveNetworksOptions) ([]string, error) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	var err error
	names := []string{}
	ids := []string{}
	for _, name := range options.Networks {
		matched := false
		for _, network := range to.networks {
			if !network.matches(name) {
				continue
			}

			matched = true
			if network.isDefault {
				err = errors.Join(err, fmt.Errorf("cannot remove default network: %s", name))
				break
			}

			if len(network.containers) > 0 {
				err = errors.Join(err, fmt.Errorf("cannot remove network with containers"))
				break
			}

			names = append(names, network.Name)
			ids = append(ids, network.ID)
			break
		}

		if !matched && !options.Force {
			err = errors.Join(err, fmt.Errorf("network %s not found", name))
		}
	}

	for _, name := range names {
		id := to.networks[name].ID
		delete(to.networks, name)

		// Notify listeners that we've destroyed the network
		to.containerEventsWatcher.Notify(containers.EventMessage{
			Source: containers.EventSourceNetwork,
			Action: containers.EventActionDestroy,
			Actor:  containers.EventActor{ID: id},
		})
	}

	if len(ids) < len(options.Networks) {
		err = errors.Join(err, errors.Join(containers.ErrIncomplete, fmt.Errorf("not all networks were removed, expected %d but got %d", len(options.Networks), len(ids))))
	}

	return ids, err
}

func (to *TestContainerOrchestrator) InspectNetworks(ctx context.Context, options containers.InspectNetworksOptions) ([]containers.InspectedNetwork, error) {
	if operationErr := to.recordResourceOperations(ctx, operationInspectNetwork, options.Networks); operationErr != nil {
		return nil, operationErr
	}

	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	var result []containers.InspectedNetwork

	var err error
	for _, name := range options.Networks {
		var found bool
		for _, network := range to.networks {
			if network.matches(name) {
				found = true

				var connectedContainers []containers.InspectedNetworkContainer

				for _, id := range network.containers {
					if container, containerFound := to.containers[id]; containerFound {
						// Strange but true: network inspection will not include connected containers that are not running or paused.
						// This is the case for both Docker and Podman.
						// Container inspection for the same container will report they are connected to the network.
						if container.Status == containers.ContainerStatusRunning || container.Status == containers.ContainerStatusPaused {
							connectedContainers = append(connectedContainers, containers.InspectedNetworkContainer{
								Id:   id,
								Name: to.containers[id].Name,
							})
						}
					}
				}

				result = append(result, containers.InspectedNetwork{
					Id:         network.ID,
					Name:       network.Name,
					Driver:     network.driver,
					IPv6:       network.ipv6,
					Gateways:   network.gateways,
					Subnets:    network.subnets,
					Containers: connectedContainers,
					Labels:     maps.Map[string, string, string](network.labels, func(_ string, value string) string { return value }),
					CreatedAt:  network.created,
				})
			}
		}

		if !found {
			err = errors.Join(err, containers.ErrNotFound)
		}
	}

	if len(result) < len(options.Networks) {
		err = errors.Join(err, errors.Join(containers.ErrIncomplete, fmt.Errorf("not all networks were inspected, expected %d but got %d", len(options.Networks), len(result))))
	}

	return result, err
}

func (to *TestContainerOrchestrator) ConnectNetwork(ctx context.Context, options containers.ConnectNetworkOptions) error {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if !to.runtimeHealthy {
		return errRuntimeUnhealthy
	}

	for _, network := range to.networks {
		if network.matches(options.Network) {
			for _, container := range to.containers {
				if container.matches(options.Container) {
					return to.doConnectNetwork(ctx, network, container, options)
				}
			}

			return errors.Join(containers.ErrNotFound, fmt.Errorf("container not found"))
		}
	}

	return errors.Join(containers.ErrNotFound, fmt.Errorf("network not found"))
}

func (to *TestContainerOrchestrator) doConnectNetwork(ctx context.Context, network *containerNetwork, container *testContainer, options containers.ConnectNetworkOptions) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if !slices.Contains(network.containers, container.ID) {
		network.containers = append(network.containers, container.ID)
		container.Networks = append(container.Networks, network.Name)
		if len(options.Aliases) > 0 {
			container.NetworkAliases[network.Name] = make([]string, len(options.Aliases))
			copy(container.NetworkAliases[network.Name], options.Aliases)
		}

		// Notify listeners that we've connected the container to the network
		to.networkEventsWatcher.Notify(containers.EventMessage{
			Source:     containers.EventSourceNetwork,
			Action:     containers.EventActionConnect,
			Actor:      containers.EventActor{ID: network.ID},
			Attributes: map[string]string{"container": container.ID},
		})
	}

	return nil
}

func (to *TestContainerOrchestrator) DisconnectNetwork(ctx context.Context, options containers.DisconnectNetworkOptions) error {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if !to.runtimeHealthy {
		return errRuntimeUnhealthy
	}

	for _, network := range to.networks {
		if network.matches(options.Network) {
			for _, container := range to.containers {
				if container.matches(options.Container) {
					network.containers = slices.Select(network.containers, func(id string) bool {
						return container.ID != id
					})
					container.Networks = slices.Select(container.Networks, func(name string) bool {
						return network.Name != name
					})
					delete(container.NetworkAliases, network.Name)

					to.networks[network.Name] = network
					to.containers[container.ID] = container

					// Notify listeners that we've disconnected the container from the network
					to.networkEventsWatcher.Notify(containers.EventMessage{
						Source:     containers.EventSourceNetwork,
						Action:     containers.EventActionDisconnect,
						Actor:      containers.EventActor{ID: network.ID},
						Attributes: map[string]string{"container": container.ID},
					})

					return nil
				}
			}

			if !options.Force {
				return errors.Join(containers.ErrNotFound, fmt.Errorf("container not found"))
			}
		}
	}

	if !options.Force {
		return errors.Join(containers.ErrNotFound, fmt.Errorf("network not found"))
	}

	return nil
}

func (to *TestContainerOrchestrator) ListNetworks(ctx context.Context, options containers.ListNetworksOptions) ([]containers.ListedNetwork, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	to.mutex.Lock()
	defer to.mutex.Unlock()

	filteredNetworks := slices.Select(maps.Values(to.networks), func(network *containerNetwork) bool {
		// If there are no label filters, we can include the network as it satisfied all other filters.
		if len(options.Filters.LabelFilters) == 0 {
			return true
		}

		if slices.Any(options.Filters.LabelFilters, func(label containers.LabelFilter) bool {
			if value, found := network.labels[label.Key]; found && label.Value == "" || value == label.Value {
				// If the label is present and matches the value, we want to include the network.
				return true
			}

			return false
		}) {
			// One of the label filters matched, so we include this network.
			return true
		}

		return false
	})

	return slices.Map[containers.ListedNetwork](
		filteredNetworks,
		func(network *containerNetwork) containers.ListedNetwork {
			return containers.ListedNetwork{
				Driver:   network.driver,
				ID:       network.ID,
				IPv6:     network.ipv6,
				Internal: false,
				Labels:   network.labels,
				Name:     network.Name,
			}
		},
	), nil
}

func (to *TestContainerOrchestrator) DefaultNetworkName() string {
	return "bridge"
}

func (*TestContainerOrchestrator) IsBuiltInNetwork(networkName string) bool {
	return networkName == "bridge" || networkName == "host" || networkName == "none"
}

func (to *TestContainerOrchestrator) BlockCreateContainer(name string) func() {
	return to.blockOperation(operationCreateContainer, name)
}

func (to *TestContainerOrchestrator) FailNextCreateContainer(name string, createErr error) {
	if createErr == nil {
		createErr = errors.New("simulated container create failure")
	}

	to.queueOperationError(operationCreateContainer, name, createErr)
}

// BlockAndFailNextCreateContainer fails the next creation of the named container with the specified error, holding
// that counted attempt until the returned function is called or the attempt is cancelled. A cancelled attempt reports
// both the injected failure and the cancellation. A nil error selects a default simulated failure.
func (to *TestContainerOrchestrator) BlockAndFailNextCreateContainer(name string, createErr error) func() {
	if createErr == nil {
		createErr = errors.New("simulated container create failure")
	}

	return to.blockAndFailNextOperation(operationCreateContainer, name, createErr)
}

// ScheduleContainerCreationWithPostCreateFailure makes the next creation return the created container ID with an injected error.
// A nil error selects a default simulated failure.
func (to *TestContainerOrchestrator) ScheduleContainerCreationWithPostCreateFailure(name string, createErr error) {
	if createErr == nil {
		createErr = errors.New("simulated post-create container failure")
	}

	to.queueOperationError(operationPostCreateContainer, name, createErr)
}

// SetNextCreatedContainerStatus makes the next creation of the named container report the specified runtime status
// instead of created.
func (to *TestContainerOrchestrator) SetNextCreatedContainerStatus(name string, status containers.ContainerStatus) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	to.createdContainerStatuses[name] = status
}

// SetNextCreatedContainerEnv makes the next creation of the named container include the specified image-default
// environment variables; variables configured for the container replace same-named defaults.
func (to *TestContainerOrchestrator) SetNextCreatedContainerEnv(name string, env map[string]string) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	to.createdContainerEnvs[name] = std_maps.Clone(env)
}

func (to *TestContainerOrchestrator) CreateContainerCallCount(name string) int {
	return to.operationCallCount(operationCreateContainer, name)
}

func (to *TestContainerOrchestrator) FailNextRemoveContainer(name string, removeErr error) {
	if removeErr == nil {
		removeErr = errors.New("simulated container removal failure")
	}

	to.queueOperationError(operationRemoveContainer, name, removeErr)
}

// BlockAndFailNextRemoveContainer fails the next removal of the named container with the specified error, holding
// that counted attempt until the returned function is called or the attempt is cancelled. A cancelled attempt reports
// both the injected failure and the cancellation. A nil error selects a default simulated failure.
func (to *TestContainerOrchestrator) BlockAndFailNextRemoveContainer(name string, removeErr error) func() {
	if removeErr == nil {
		removeErr = errors.New("simulated container removal failure")
	}

	return to.blockAndFailNextOperation(operationRemoveContainer, name, removeErr)
}

// BlockRemoveContainer blocks removal of the named container until the returned function is called.
func (to *TestContainerOrchestrator) BlockRemoveContainer(name string) func() {
	return to.BlockRemoveContainerAfterFailures(name)
}

// BlockRemoveContainerAfterFailures queues the specified removal failures, then blocks subsequent attempts until released.
func (to *TestContainerOrchestrator) BlockRemoveContainerAfterFailures(name string, failures ...error) func() {
	queuedFailures := make([]error, len(failures))
	for index, failure := range failures {
		if failure == nil {
			queuedFailures[index] = errors.New("simulated container removal failure")
		} else {
			queuedFailures[index] = failure
		}
	}
	return to.blockOperation(operationRemoveContainer, name, queuedFailures...)
}

func (to *TestContainerOrchestrator) RemoveContainerCallCount(name string) int {
	return to.operationCallCount(operationRemoveContainer, name)
}

// BlockInspectContainer holds inspections including the container, by name or ID, until released or cancelled.
func (to *TestContainerOrchestrator) BlockInspectContainer(name string) func() {
	return to.blockOperation(operationInspectContainer, name)
}

// FailInspectContainer persistently fails inspection of the container by name or ID until reset.
// Other containers are still inspected, returning partial results with ErrIncomplete, as Docker and Podman do.
// A nil error selects a default simulated failure.
func (to *TestContainerOrchestrator) FailInspectContainer(name string, inspectErr error) func() {
	if inspectErr == nil {
		inspectErr = errors.New("simulated container inspection failure")
	}

	return to.failOperation(operationInspectContainer, name, inspectErr)
}

// InspectContainerCallCount reports inspection attempts including the container, by name or ID.
func (to *TestContainerOrchestrator) InspectContainerCallCount(name string) int {
	return to.operationCallCount(operationInspectContainer, name)
}

// BlockStopContainers holds stops including the container, by name or ID, until released or cancelled.
func (to *TestContainerOrchestrator) BlockStopContainers(name string) func() {
	return to.blockOperation(operationStopContainer, name)
}

// StopContainerCallCount reports stop attempts including the container, by name or ID.
func (to *TestContainerOrchestrator) StopContainerCallCount(name string) int {
	return to.operationCallCount(operationStopContainer, name)
}

func (to *TestContainerOrchestrator) FailInspectImage(image string, inspectErr error) func() {
	if inspectErr == nil {
		inspectErr = errors.New("simulated image inspection failure")
	}

	return to.failOperation(operationInspectImage, image, inspectErr)
}

// InspectImageCallCount reports inspection attempts of the image, by requested reference, ID, or tag.
func (to *TestContainerOrchestrator) InspectImageCallCount(image string) int {
	return to.operationCallCount(operationInspectImage, image)
}

func (to *TestContainerOrchestrator) recordInspectImageLocked(reference string) {
	identifiers := map[string]struct{}{reference: {}}
	if image, found := to.findImage(reference); found {
		identifiers[image.id] = struct{}{}
		for _, tag := range image.tags {
			identifiers[tag] = struct{}{}
		}
	}
	for identifier := range identifiers {
		to.operationCallCounts[testContainerOperationKey{operation: operationInspectImage, resourceID: identifier}]++
	}
}

// FailNextInspectImage fails the next inspection of the image reference, whether or not the image exists.
func (to *TestContainerOrchestrator) FailNextInspectImage(image string, inspectErr error) {
	if inspectErr == nil {
		inspectErr = errors.New("simulated image inspection failure")
	}

	to.queueOperationError(operationNextInspectImage, image, inspectErr)
}

func (to *TestContainerOrchestrator) failOperation(operation testContainerOperation, resourceID string, operationErr error) func() {
	key := testContainerOperationKey{operation: operation, resourceID: resourceID}
	to.mutex.Lock()
	to.operationErrors[key] = []error{operationErr}
	to.mutex.Unlock()

	var clearOnce sync.Once
	return func() {
		clearOnce.Do(func() {
			to.mutex.Lock()
			defer to.mutex.Unlock()

			delete(to.operationErrors, key)
		})
	}
}

func (to *TestContainerOrchestrator) inspectImageErrorLocked(imageID string, image *testImage) error {
	imageKey := testContainerOperationKey{operation: operationInspectImage, resourceID: imageID}
	if inspectErr := to.firstOperationErrorLocked(imageKey); inspectErr != nil {
		return inspectErr
	}
	for _, tag := range image.tags {
		tagKey := testContainerOperationKey{operation: operationInspectImage, resourceID: tag}
		if inspectErr := to.firstOperationErrorLocked(tagKey); inspectErr != nil {
			return inspectErr
		}
	}
	return nil
}

func (to *TestContainerOrchestrator) BlockPullImage(image string) func() {
	return to.blockOperation(operationPullImage, image)
}

func (to *TestContainerOrchestrator) OmitPullImageID(image string) func() {
	return to.omitOperationResult(operationPullImage, image)
}

func (to *TestContainerOrchestrator) FailNextPullImage(image string, pullErr error) {
	if pullErr == nil {
		pullErr = errors.New("simulated image pull failure")
	}

	to.queueOperationError(operationPullImage, image, pullErr)
}

func (to *TestContainerOrchestrator) PullImageCallCount(image string) int {
	return to.operationCallCount(operationPullImage, image)
}

func (to *TestContainerOrchestrator) BlockBuildImage(tag string) func() {
	return to.blockOperation(operationBuildImage, tag)
}

func (to *TestContainerOrchestrator) OmitBuildImageID(tag string) func() {
	return to.omitOperationResult(operationBuildImage, tag)
}

func (to *TestContainerOrchestrator) BuildImageCallCount(tag string) int {
	return to.operationCallCount(operationBuildImage, tag)
}

// BuildImageOptions returns a snapshot of the latest build attempt for tag, with live output streams omitted.
func (to *TestContainerOrchestrator) BuildImageOptions(tag string) (containers.BuildImageOptions, bool) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	options, found := to.buildImageOptions[tag]
	return cloneBuildImageOptions(options), found
}

func cloneBuildImageOptions(options containers.BuildImageOptions) containers.BuildImageOptions {
	options.StreamCommandOptions = containers.StreamCommandOptions{}
	if options.ContainerBuildContext != nil {
		buildContext := *options.ContainerBuildContext
		buildContext.Tags = std_slices.Clone(buildContext.Tags)
		buildContext.Args = std_slices.Clone(buildContext.Args)
		buildContext.Secrets = std_slices.Clone(buildContext.Secrets)
		buildContext.Labels = std_maps.Clone(buildContext.Labels)
		if buildContext.ContextArchive != nil {
			archive := *buildContext.ContextArchive
			buildContext.ContextArchive = &archive
		}
		options.ContainerBuildContext = &buildContext
	}
	return options
}

func (to *TestContainerOrchestrator) BlockCreateVolume(name string) func() {
	return to.blockOperation(operationCreateVolume, name)
}

// FailNextCreateVolumeAfterCreation simulates a runtime create whose result is uncertain to the caller.
func (to *TestContainerOrchestrator) FailNextCreateVolumeAfterCreation(name string, createErr error) {
	if createErr == nil {
		createErr = errors.New("simulated volume create failure")
	}

	to.queueOperationError(operationPostCreateVolume, name, createErr)
}

func (to *TestContainerOrchestrator) CreateVolumeCallCount(name string) int {
	return to.operationCallCount(operationCreateVolume, name)
}

func (to *TestContainerOrchestrator) InspectVolumeCallCount(volume string) int {
	return to.operationCallCount(operationInspectVolume, volume)
}

func (to *TestContainerOrchestrator) FailNextRemoveVolume(name string, removeErr error) {
	if removeErr == nil {
		removeErr = errors.New("simulated volume removal failure")
	}
	to.queueOperationError(operationRemoveVolume, name, removeErr)
}

// FailNextRemoveVolumeAfterRemoval simulates a runtime removal whose result is uncertain to the caller.
func (to *TestContainerOrchestrator) FailNextRemoveVolumeAfterRemoval(name string, removeErr error) {
	if removeErr == nil {
		removeErr = errors.New("simulated lost volume removal response")
	}

	to.queueOperationError(operationPostRemoveVolume, name, removeErr)
}

func (to *TestContainerOrchestrator) RemoveVolumeCallCount(name string) int {
	return to.operationCallCount(operationRemoveVolume, name)
}

func (to *TestContainerOrchestrator) BlockCreateNetwork(name string) func() {
	return to.blockOperation(operationCreateNetwork, name)
}

// FailNextCreateNetworkAfterCreation simulates a runtime create whose result is uncertain to the caller.
func (to *TestContainerOrchestrator) FailNextCreateNetworkAfterCreation(name string, createErr error) {
	if createErr == nil {
		createErr = errors.New("simulated network create failure")
	}

	to.queueOperationError(operationPostCreateNetwork, name, createErr)
}

func (to *TestContainerOrchestrator) CreateNetworkCallCount(name string) int {
	return to.operationCallCount(operationCreateNetwork, name)
}

// BlockInspectNetwork holds inspections including the network, by name or ID, until released or cancelled.
func (to *TestContainerOrchestrator) BlockInspectNetwork(name string) func() {
	return to.blockOperation(operationInspectNetwork, name)
}

// InspectNetworkCallCount reports how many times the network was inspected, by ID or by name.
func (to *TestContainerOrchestrator) InspectNetworkCallCount(network string) int {
	return to.operationCallCount(operationInspectNetwork, network)
}

func (to *TestContainerOrchestrator) recordResourceOperations(ctx context.Context, operation testContainerOperation, resourceIDs []string) error {
	to.mutex.Lock()
	identifiers := make(map[string]struct{})
	for _, resourceID := range resourceIDs {
		identifiers[resourceID] = struct{}{}
		if operation == operationInspectNetwork {
			for _, network := range to.networks {
				if network.matches(resourceID) {
					identifiers[network.Name] = struct{}{}
					identifiers[network.ID] = struct{}{}
				}
			}
		} else {
			for _, container := range to.containers {
				if container.matches(resourceID) {
					identifiers[container.Name] = struct{}{}
					identifiers[container.ID] = struct{}{}
				}
			}
		}
	}

	var blocks []chan struct{}
	for identifier := range identifiers {
		key := testContainerOperationKey{operation: operation, resourceID: identifier}
		to.operationCallCounts[key]++
		if block := to.operationBlocks[key]; block != nil {
			blocks = append(blocks, block)
		}
	}
	to.mutex.Unlock()

	for _, block := range blocks {
		if waitErr := waitForBlockedOperation(ctx, block); waitErr != nil {
			return waitErr
		}
	}
	return nil
}

func (to *TestContainerOrchestrator) recordInspectVolumesOperation(volumes []string) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	for _, volume := range volumes {
		key := testContainerOperationKey{operation: operationInspectVolume, resourceID: volume}
		to.operationCallCounts[key]++
	}
}

func (to *TestContainerOrchestrator) blockOperation(operation testContainerOperation, resourceID string, initialErrors ...error) func() {
	key := testContainerOperationKey{operation: operation, resourceID: resourceID}
	block := make(chan struct{})
	to.mutex.Lock()
	to.operationBlocks[key] = block
	if len(initialErrors) > 0 {
		to.operationErrors[key] = append(to.operationErrors[key], initialErrors...)
	}
	to.mutex.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			to.mutex.Lock()
			if to.operationBlocks[key] == block {
				delete(to.operationBlocks, key)
			}
			to.mutex.Unlock()
			close(block)
		})
	}
}

func (to *TestContainerOrchestrator) blockAndFailNextOperation(operation testContainerOperation, resourceID string, operationErr error) func() {
	key := testContainerOperationKey{operation: operation, resourceID: resourceID}
	failure := &blockedOperationFailure{release: make(chan struct{}), err: operationErr}
	to.mutex.Lock()
	to.blockedOperationFailures[key] = failure
	to.mutex.Unlock()

	return sync.OnceFunc(func() { close(failure.release) })
}

func (to *TestContainerOrchestrator) omitOperationResult(operation testContainerOperation, resourceID string) func() {
	key := testContainerOperationKey{operation: operation, resourceID: resourceID}
	to.mutex.Lock()
	to.operationResultOmissions[key] = true
	to.mutex.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			to.mutex.Lock()
			defer to.mutex.Unlock()

			delete(to.operationResultOmissions, key)
		})
	}
}

func (to *TestContainerOrchestrator) queueOperationError(operation testContainerOperation, resourceID string, operationErr error) {
	key := testContainerOperationKey{operation: operation, resourceID: resourceID}
	to.mutex.Lock()
	defer to.mutex.Unlock()

	to.operationErrors[key] = append(to.operationErrors[key], operationErr)
}

func (to *TestContainerOrchestrator) operationCallCount(operation testContainerOperation, resourceID string) int {
	key := testContainerOperationKey{operation: operation, resourceID: resourceID}
	to.mutex.Lock()
	defer to.mutex.Unlock()

	return to.operationCallCounts[key]
}

func (to *TestContainerOrchestrator) firstOperationErrorLocked(key testContainerOperationKey) error {
	if len(to.operationErrors[key]) == 0 {
		return nil
	}

	return to.operationErrors[key][0]
}

func (to *TestContainerOrchestrator) nextOperationErrorLocked(key testContainerOperationKey) error {
	operationErr := to.firstOperationErrorLocked(key)
	if operationErr == nil {
		return nil
	}

	to.operationErrors[key] = to.operationErrors[key][1:]
	if len(to.operationErrors[key]) == 0 {
		delete(to.operationErrors, key)
	}
	return operationErr
}

func (to *TestContainerOrchestrator) recordOperation(ctx context.Context, operation testContainerOperation, resourceID string) error {
	to.mutex.Lock()
	block, blockedFailure, operationErr := to.recordOperationLocked(testContainerOperationKey{operation: operation, resourceID: resourceID})
	to.mutex.Unlock()

	if operationErr != nil {
		return operationErr
	}
	if blockedFailure != nil {
		return waitForBlockedOperationFailure(ctx, blockedFailure)
	}
	return waitForBlockedOperation(ctx, block)
}

// Counts an operation attempt and returns what governs it. A queued error fails the attempt immediately.
// Otherwise an armed blocked failure holds and then fails the attempt; without one, an operation block holds it until released.
func (to *TestContainerOrchestrator) recordOperationLocked(key testContainerOperationKey) (chan struct{}, *blockedOperationFailure, error) {
	to.operationCallCounts[key]++
	if operationErr := to.nextOperationErrorLocked(key); operationErr != nil {
		return nil, nil, operationErr
	}
	blockedFailure := to.blockedOperationFailures[key]
	delete(to.blockedOperationFailures, key)
	return to.operationBlocks[key], blockedFailure, nil
}

func (to *TestContainerOrchestrator) recordBuildImageOperation(ctx context.Context, tags []string) error {
	to.mutex.Lock()
	var block chan struct{}
	for _, tag := range tags {
		key := testContainerOperationKey{operation: operationBuildImage, resourceID: tag}
		to.operationCallCounts[key]++
		if block == nil {
			block = to.operationBlocks[key]
		}
	}
	to.mutex.Unlock()

	return waitForBlockedOperation(ctx, block)
}

func waitForBlockedOperation(ctx context.Context, block chan struct{}) error {
	if block == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-block:
		return nil
	}
}

func waitForBlockedOperationFailure(ctx context.Context, failure *blockedOperationFailure) error {
	if waitErr := waitForBlockedOperation(ctx, failure.release); waitErr != nil {
		return errors.Join(failure.err, waitErr)
	}
	return failure.err
}

func (to *TestContainerOrchestrator) BuildImage(ctx context.Context, options containers.BuildImageOptions) error {
	to.mutex.Lock()
	for _, tag := range options.Tags {
		to.buildImageOptions[tag] = cloneBuildImageOptions(options)
	}
	to.mutex.Unlock()

	if options.StdOutStream != nil {
		defer func() { _ = options.StdOutStream.Close() }()
		if _, writeErr := fmt.Fprintln(options.StdOutStream, "Building image"); writeErr != nil {
			return writeErr
		}
	}
	if options.StdErrStream != nil {
		defer func() { _ = options.StdErrStream.Close() }()
		if _, writeErr := fmt.Fprintln(options.StdErrStream, "Preparing build context"); writeErr != nil {
			return writeErr
		}
	}
	if operationErr := to.recordBuildImageOperation(ctx, options.Tags); operationErr != nil {
		return operationErr
	}

	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if !to.runtimeHealthy {
		return errRuntimeUnhealthy
	}

	for _, existingImage := range to.images {
		remainingTags := make([]string, 0, len(existingImage.tags))
		for _, existingTag := range existingImage.tags {
			if !slices.Contains(options.Tags, existingTag) {
				remainingTags = append(remainingTags, existingTag)
			}
		}
		existingImage.tags = remainingTags
	}

	guid := uuid.New().String()
	omitImageID := slices.Any(options.Tags, func(tag string) bool {
		key := testContainerOperationKey{operation: operationBuildImage, resourceID: tag}
		return to.operationResultOmissions[key]
	})
	image := &testImage{
		id:      guid,
		digest:  toDigest(sha256.Sum256([]byte(guid))),
		tags:    std_slices.Clone(options.Tags),
		secrets: map[string]string{},
		labels:  std_maps.Clone(options.Labels),
	}

	for _, secret := range options.Secrets {
		if secret.Type == containers.EnvSecret && secret.Value != "" {
			image.secrets[secret.ID] = secret.Value
		}
	}

	to.images = append(to.images, image)

	if options.IidFile != "" && !omitImageID {
		writeErr := usvc_io.WriteFile(options.IidFile, []byte(guid), osutil.PermissionOnlyOwnerReadWrite)
		if writeErr != nil {
			return writeErr
		}
	}

	return nil
}

func (to *TestContainerOrchestrator) InspectImages(ctx context.Context, options containers.InspectImagesOptions) ([]containers.InspectedImage, error) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	var err error
	var result []containers.InspectedImage

	for _, imageId := range options.Images {
		to.recordInspectImageLocked(imageId)
		nextKey := testContainerOperationKey{operation: operationNextInspectImage, resourceID: imageId}
		if inspectErr := to.nextOperationErrorLocked(nextKey); inspectErr != nil {
			err = errors.Join(err, inspectErr)
			continue
		}
		image, found := to.findImage(imageId)
		if !found {
			err = errors.Join(err, containers.ErrNotFound)
			continue
		}
		if inspectErr := to.inspectImageErrorLocked(imageId, image); inspectErr != nil {
			err = errors.Join(err, inspectErr)
			continue
		}

		// CONSIDER: surface mock image build data via inspection

		result = append(result, containers.InspectedImage{
			Id:     image.id,
			Labels: std_maps.Clone(image.labels),
			Tags:   std_slices.Clone(image.tags),
			Digest: image.digest,
		})
	}

	if len(result) < len(options.Images) {
		err = errors.Join(err, errors.Join(containers.ErrIncomplete, fmt.Errorf("not all images were inspected, expected %d but got %d", len(options.Images), len(result))))
	}

	return result, err
}

func (to *TestContainerOrchestrator) PullImage(ctx context.Context, options containers.PullImageOptions) (string, error) {
	if options.StdOutStream != nil {
		defer func() { _ = options.StdOutStream.Close() }()
		if _, writeErr := fmt.Fprintln(options.StdOutStream, "Pulling image", options.Image); writeErr != nil {
			return "", writeErr
		}
	}
	if options.StdErrStream != nil {
		defer func() { _ = options.StdErrStream.Close() }()
		if _, writeErr := fmt.Fprintln(options.StdErrStream, "Resolving image manifest"); writeErr != nil {
			return "", writeErr
		}
	}
	if err := to.recordOperation(ctx, operationPullImage, options.Image); err != nil {
		return "", err
	}

	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	if !to.runtimeHealthy {
		return "", errRuntimeUnhealthy
	}

	if to.pullImageErr != nil {
		return "", to.pullImageErr
	}

	imageReference := options.Image
	if options.Digest != "" {
		imageReference += "@" + options.Digest
	}
	_, found := to.findImage(options.Image)
	if found {
		key := testContainerOperationKey{operation: operationPullImage, resourceID: options.Image}
		omitImageID := to.operationResultOmissions[key]
		if omitImageID {
			return "", nil
		}
		return imageReference, nil
	}

	// For now we pretend that all pulls are successful.

	guid := uuid.New().String()
	image := &testImage{
		id:      guid,
		tags:    []string{options.Image},
		secrets: map[string]string{},
	}
	if _, embeddedDigest, digested := strings.Cut(options.Image, "@"); digested && options.Digest == "" {
		image.digest = embeddedDigest
	} else if options.Digest != "" {
		image.digest = options.Digest
	} else {
		image.digest = toDigest(sha256.Sum256([]byte(guid)))
	}
	to.images = append(to.images, image)

	key := testContainerOperationKey{operation: operationPullImage, resourceID: options.Image}
	omitImageID := to.operationResultOmissions[key]
	if omitImageID {
		return "", nil
	}
	return imageReference, nil
}

func (to *TestContainerOrchestrator) RemoveImages(ctx context.Context, options containers.RemoveImagesOptions) ([]string, error) {
	return containers.RemoveImagesSequentially(ctx, options, func(ctx context.Context, imageRef string, _ bool) error {
		to.mutex.Lock()
		defer to.mutex.Unlock()

		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if !to.runtimeHealthy {
			return errRuntimeUnhealthy
		}

		imageIndex := slices.IndexFunc(to.images, func(image *testImage) bool {
			return image.id == imageRef || slices.Contains(image.tags, imageRef)
		})
		if imageIndex < 0 {
			return containers.ErrNotFound
		}

		image := to.images[imageIndex]
		if image.id == imageRef {
			to.images = std_slices.Delete(to.images, imageIndex, imageIndex+1)
			return nil
		}

		tagIndex := slices.Index(image.tags, imageRef)
		image.tags = std_slices.Delete(image.tags, tagIndex, tagIndex+1)
		if len(image.tags) == 0 {
			to.images = std_slices.Delete(to.images, imageIndex, imageIndex+1)
		}

		return nil
	})
}

func (to *TestContainerOrchestrator) FailPullImage(pullImageErr error) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if pullImageErr == nil {
		pullImageErr = errors.New("simulated image pull failure")
	}

	to.pullImageErr = pullImageErr
}

func (to *TestContainerOrchestrator) HasImage(id string) bool {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	_, found := to.findImage(id)
	return found
}

func (to *TestContainerOrchestrator) findImage(id string) (*testImage, bool) {
	name, digest, digested := strings.Cut(id, "@")
	i := slices.IndexFunc(to.images, func(img *testImage) bool {
		if digested {
			// A digest-qualified pull is recorded under the reference it was pulled by.
			return (img.digest == digest && slices.Contains(img.tags, name)) || slices.Contains(img.tags, id)
		}
		return img.id == id || slices.Contains(img.tags, id)
	})
	if i >= 0 {
		return to.images[i], true
	} else {
		return nil, false
	}
}

func (to *TestContainerOrchestrator) containerMatches(container *testContainer, name string) bool {
	if container.matches(name) || strings.HasPrefix(container.Image, name) {
		return true
	}

	image, found := to.findImage(container.Image)
	return found && slices.Any(image.tags, func(tag string) bool {
		return strings.HasPrefix(tag, name)
	})
}

func toDigest(sha [32]byte) string {
	return fmt.Sprintf("sha256:%s", hex.EncodeToString(sha[:]))
}

func (to *TestContainerOrchestrator) ImageCount() int {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	return len(to.images)
}

func (to *TestContainerOrchestrator) WatchContainers(sink chan<- containers.EventMessage) (*pubsub.Subscription[containers.EventMessage], error) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	sub := to.containerEventsWatcher.Subscribe(sink)
	return sub, nil
}

func (to *TestContainerOrchestrator) CreateContainer(ctx context.Context, options containers.CreateContainerOptions) (string, error) {
	if err := to.recordOperation(ctx, operationCreateContainer, options.Name); err != nil {
		return "", err
	}

	to.mutex.Lock()
	var events []containers.EventMessage
	defer func() {
		to.mutex.Unlock()
		to.notifyContainerEvents(events)
	}()

	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	if !to.runtimeHealthy {
		return "", errRuntimeUnhealthy
	}

	createNetworks, err := to.resolveCreateContainerNetworks(options)
	if err != nil {
		return "", err
	}

	container, createEvent, err := to.doCreateContainer(ctx, options)
	if err != nil {
		return "", err
	}
	events = append(events, createEvent)
	postCreateKey := testContainerOperationKey{operation: operationPostCreateContainer, resourceID: options.Name}
	if postCreateErr := to.nextOperationErrorLocked(postCreateKey); postCreateErr != nil {
		return container.ID, postCreateErr
	}

	for _, createNetwork := range createNetworks {
		connectOpts := containers.ConnectNetworkOptions{
			Network:   createNetwork.network.ID,
			Container: container.ID,
			Aliases:   createNetwork.aliases,
		}
		if err = to.doConnectNetwork(ctx, createNetwork.network, container, connectOpts); err != nil {
			return container.ID, err
		}
	}

	return container.ID, nil
}

type resolvedCreateContainerNetwork struct {
	network *containerNetwork
	aliases []string
}

func (to *TestContainerOrchestrator) resolveCreateContainerNetworks(options containers.CreateContainerOptions) ([]resolvedCreateContainerNetwork, error) {
	requestedNetworks := options.Networks
	if len(requestedNetworks) == 0 {
		requestedNetworks = []containers.CreateContainerNetworkOptions{
			{Name: to.DefaultNetworkName()},
		}
	}

	allNetworks := maps.Values(to.networks)
	resolvedNetworks := make([]resolvedCreateContainerNetwork, 0, len(requestedNetworks))
	for _, requestedNetwork := range requestedNetworks {
		requestedNetworkName := requestedNetwork.Name
		if len(requestedNetwork.Aliases) > 0 {
			// Docker CLI lowercases the full name=...,alias=... field when parsing long --network syntax, we mimic this behavior here
			requestedNetworkName = strings.ToLower(requestedNetworkName)
		}

		index := slices.IndexFunc(allNetworks, func(n *containerNetwork) bool {
			return n.matches(requestedNetworkName)
		})
		if index < 0 {
			return nil, errors.Join(containers.ErrNotFound, fmt.Errorf("network %s not found", requestedNetworkName))
		}

		aliases := make([]string, len(requestedNetwork.Aliases))
		copy(aliases, requestedNetwork.Aliases)
		resolvedNetworks = append(resolvedNetworks, resolvedCreateContainerNetwork{
			network: allNetworks[index],
			aliases: aliases,
		})
	}

	return resolvedNetworks, nil
}

func (to *TestContainerOrchestrator) doCreateContainer(ctx context.Context, options containers.CreateContainerOptions) (*testContainer, containers.EventMessage, error) {
	if ctx.Err() != nil {
		return nil, containers.EventMessage{}, ctx.Err()
	}

	name := options.Name
	if name != "" {
		for _, existing := range to.containers {
			if existing.Name == name {
				return nil, containers.EventMessage{}, containers.ErrAlreadyExists
			}
		}
	} else {
		if randomName, err := to.getRandomName(); err != nil {
			return nil, containers.EventMessage{}, err
		} else {
			name = randomName
		}
	}

	id := newId(name)

	container := testContainer{
		withId:         id,
		Image:          options.Image,
		CreatedAt:      time.Now().UTC(),
		Status:         containers.ContainerStatusCreated,
		Networks:       []string{},
		Mounts:         []containers.VolumeMount{},
		NetworkAliases: map[string][]string{},
		Ports:          map[string][]TestContainerPortConfig{},
		Args:           options.Command,
		Env:            map[string]string{},
		Labels:         map[string]string{},
		healthcheck:    options.Healthcheck,
		openStdin:      options.OpenStdin,
		stdoutLog:      testutil.NewBufferWriter(),
		stderrLog:      testutil.NewBufferWriter(),
	}
	if status, found := to.createdContainerStatuses[name]; found {
		container.Status = status
		delete(to.createdContainerStatuses, name)
	}
	if options.Entrypoint != "" {
		container.Entrypoint = []string{options.Entrypoint}
	}

	for _, mount := range options.VolumeMounts {
		container.Mounts = append(container.Mounts, containers.VolumeMount{
			Type:     mount.Type,
			Source:   mount.Source,
			Target:   mount.Target,
			ReadOnly: mount.ReadOnly,
		})
		if mount.Type == containers.NamedVolumeMount {
			if _, found := to.volumes[mount.Source]; !found {
				to.volumes[mount.Source] = containerVolume{name: mount.Source, created: time.Now().UTC()}
			}
		}
	}

	for ctr, healthcheck := range to.containersToHealthcheck {
		if container.matches(ctr) {
			container.healthcheck = healthcheck
			break
		}
	}

	if env, found := to.createdContainerEnvs[name]; found {
		std_maps.Copy(container.Env, env)
		delete(to.createdContainerEnvs, name)
	}
	for _, env := range options.Env {
		container.Env[env.Name] = env.Value
	}

	for _, port := range options.Ports {
		protocol := port.Protocol
		if protocol == "" {
			protocol = "tcp"
		}

		hostPort := port.HostPort
		if port.HostPort == 0 {
			i, randErr := randdata.MakeRandomInt64(int64(MaxRandomHostPort) - int64(MinRandomHostPort))
			if randErr != nil {
				return nil, containers.EventMessage{}, randErr
			}
			hostPort = int32(MinRandomHostPort) + int32(i)
		}

		hostIP := port.HostIP
		if hostIP == "" {
			hostIP = networking.IPv4LocalhostDefaultAddress
		}

		container.Ports[fmt.Sprintf("%d/%s", port.ContainerPort, protocol)] = []TestContainerPortConfig{
			{
				InspectedContainerHostPortConfig: containers.InspectedContainerHostPortConfig{
					HostIp:   hostIP,
					HostPort: fmt.Sprintf("%d", hostPort),
				},
				UseRandomHostPort: port.HostPort == 0,
			},
		}
	}

	for key, value := range options.Labels {
		container.Labels[key] = value
	}

	to.containers[id.ID] = &container

	createEvent := containers.EventMessage{
		Source: containers.EventSourceContainer,
		Action: containers.EventActionCreate,
		Actor:  containers.EventActor{ID: id.ID},
		Attributes: map[string]string{
			ContainerNameAttribute: name,
		},
	}

	return &container, createEvent, nil
}

func (to *TestContainerOrchestrator) StartContainers(ctx context.Context, options containers.StartContainersOptions) ([]string, error) {
	to.mutex.Lock()
	var events []containers.EventMessage
	defer func() {
		to.mutex.Unlock()
		to.notifyContainerEvents(events)
	}()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	var result []string

	var containersToStart []*testContainer

	var err error
	for _, name := range options.Containers {
		var found bool
		for _, container := range to.containers {
			if container.matches(name) {
				containersToStart = append(containersToStart, container)
				found = true
			}
		}

		if !found {
			err = errors.Join(err, containers.ErrNotFound)
		}
	}

	for _, container := range containersToStart {
		id, startEvent, startErr := to.doStartContainer(ctx, container, options.StreamCommandOptions)
		if startErr != nil {
			err = errors.Join(err, startErr)
			continue
		}
		if startEvent != nil {
			events = append(events, *startEvent)
		}

		result = append(result, id)
	}

	if len(result) < len(options.Containers) {
		err = errors.Join(err, errors.Join(containers.ErrIncomplete, fmt.Errorf("not all containers were started, expected %d but got %d", len(options.Containers), len(result))))
	}

	return result, err
}

func (to *TestContainerOrchestrator) doStartContainer(ctx context.Context, container *testContainer, streamOptions containers.StreamCommandOptions) (string, *containers.EventMessage, error) {
	streamIfPossible := func(err error) error {
		if streamOptions.StdErrStream != nil {
			_, writeErr := streamOptions.StdErrStream.Write([]byte(err.Error()))
			err = errors.Join(err, writeErr)
		}
		return err
	}

	if ctx.Err() != nil {
		return "", nil, streamIfPossible(ctx.Err())
	}

	if container.Status != containers.ContainerStatusCreated && container.Status != containers.ContainerStatusExited && container.Status != containers.ContainerStatusPaused {
		return "", nil, streamIfPossible(fmt.Errorf("container is not in a state to be started"))
	}

	for name, exit := range to.containersToFail {
		if to.containerMatches(container, name) {
			return container.ID, nil, streamIfPossible(fmt.Errorf("container failed to start: %s", exit.stdErr))
		}
	}

	for name, containerStartupLogs := range to.startupLogs {
		if to.containerMatches(container, name) {
			var startupLogsWriteErrors error

			if len(containerStartupLogs.stdout) > 0 && streamOptions.StdOutStream != nil {
				_, err := streamOptions.StdOutStream.Write([]byte(containerStartupLogs.stdout))
				startupLogsWriteErrors = errors.Join(startupLogsWriteErrors, err)
			}

			if len(containerStartupLogs.stderr) > 0 && streamOptions.StdErrStream != nil {
				_, err := streamOptions.StdErrStream.Write([]byte(containerStartupLogs.stderr))
				startupLogsWriteErrors = errors.Join(startupLogsWriteErrors, err)
			}

			if startupLogsWriteErrors != nil {
				return "", nil, streamIfPossible(startupLogsWriteErrors)
			} else {
				delete(to.startupLogs, name)
				break
			}
		}
	}

	container.Status = containers.ContainerStatusRunning
	container.StartedAt = time.Now().UTC()

	startEvent := containers.EventMessage{
		Source: containers.EventSourceContainer,
		Action: containers.EventActionStart,
		Actor:  containers.EventActor{ID: container.ID},
		Attributes: map[string]string{
			ContainerNameAttribute: container.Name,
		},
	}

	return container.ID, &startEvent, nil
}

func (to *TestContainerOrchestrator) StartAttachedContainer(ctx context.Context, options containers.StartAttachedContainerOptions) (<-chan int32, error) {
	if operationErr := to.recordOperation(ctx, operationStartAttachedContainer, options.Container); operationErr != nil {
		return nil, operationErr
	}
	to.mutex.Lock()
	var events []containers.EventMessage
	defer func() {
		to.mutex.Unlock()
		to.notifyContainerEvents(events)
	}()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	var foundContainer *testContainer
	for _, container := range to.containers {
		if container.matches(options.Container) {
			foundContainer = container
		}
	}
	if foundContainer == nil {
		return nil, containers.ErrNotFound
	}
	// Like WSLC, an attached start can relay input only to a container created with OpenStdin.
	if options.StdInStream != nil && !foundContainer.openStdin {
		return nil, fmt.Errorf("container %q was not created with OpenStdin, so its attached start cannot accept standard input", options.Container)
	}

	_, startEvent, startErr := to.doStartContainer(ctx, foundContainer, containers.StreamCommandOptions{})
	if startErr != nil {
		return nil, startErr
	}
	if startEvent != nil {
		events = append(events, *startEvent)
	}

	exitCodeChan := make(chan int32, 1)
	execution := &containerExec{
		options:  containers.ExecContainerOptions{Container: foundContainer.ID, StdInStream: options.StdInStream},
		stdout:   options.StdOutStream,
		stderr:   options.StdErrStream,
		exitChan: exitCodeChan,
	}
	foundContainer.attachedStarts = append(foundContainer.attachedStarts, execution)
	execution.stopCancellation = context.AfterFunc(ctx, func() {
		to.mutex.Lock()
		defer to.mutex.Unlock()
		if !execution.exited {
			execution.finish(process.UnknownExitCode)
		}
	})
	return exitCodeChan, nil
}

func (to *TestContainerOrchestrator) RunContainer(ctx context.Context, options containers.RunContainerOptions) (string, error) {
	to.mutex.Lock()
	var events []containers.EventMessage
	defer func() {
		to.mutex.Unlock()
		to.notifyContainerEvents(events)
	}()

	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	if !to.runtimeHealthy {
		return "", errRuntimeUnhealthy
	}

	createNetworks, err := to.resolveCreateContainerNetworks(options.CreateContainerOptions)
	if err != nil {
		return "", err
	}

	container, createEvent, err := to.doCreateContainer(ctx, options.CreateContainerOptions)
	if err != nil {
		return "", err
	}
	events = append(events, createEvent)

	for _, createNetwork := range createNetworks {
		connectOpts := containers.ConnectNetworkOptions{
			Network:   createNetwork.network.ID,
			Container: container.ID,
			Aliases:   createNetwork.aliases,
		}
		if err = to.doConnectNetwork(ctx, createNetwork.network, container, connectOpts); err != nil {
			return container.ID, err
		}
	}

	var startEvent *containers.EventMessage
	if _, startEvent, err = to.doStartContainer(ctx, container, options.StreamCommandOptions); err != nil {
		return container.ID, err
	}
	if startEvent != nil {
		events = append(events, *startEvent)
	}

	return container.ID, nil
}

func (to *TestContainerOrchestrator) ExecContainer(ctx context.Context, options containers.ExecContainerOptions) (<-chan int32, error) {
	if operationErr := to.recordOperation(ctx, operationExecContainer, options.Command); operationErr != nil {
		return nil, operationErr
	}
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	var foundContainer *testContainer
	for _, container := range to.containers {
		if container.matches(options.Container) {
			foundContainer = container
		}
	}

	if foundContainer == nil {
		return nil, containers.ErrNotFound
	}
	if foundContainer.Status != containers.ContainerStatusRunning {
		return nil, fmt.Errorf("container is not running")
	}

	execKey := fmt.Sprintf("%s:%s", foundContainer.ID, options.Command)
	if _, found := to.execs[execKey]; found {
		return nil, fmt.Errorf("container '%s' already has command '%s' running", foundContainer.ID, options.Command)
	}

	exitCodeChan := make(chan int32, 1)

	execution := &containerExec{
		options:  options,
		stdout:   options.StdOutStream,
		stderr:   options.StdErrStream,
		exited:   false,
		exitChan: exitCodeChan,
	}
	to.execs[execKey] = execution
	execution.stopCancellation = context.AfterFunc(ctx, func() {
		to.mutex.Lock()
		defer to.mutex.Unlock()
		if !execution.exited {
			execution.finish(-1)
		}
	})
	if exitCode, complete := to.execExitCodes[options.Command]; complete {
		delete(to.execExitCodes, options.Command)
		execution.finish(exitCode)
	}

	return exitCodeChan, nil
}

// GetContainerExecOptions returns a copy of the recorded invocation without its input/output streams.
func (to *TestContainerOrchestrator) GetContainerExecOptions(containerID, command string) (containers.ExecContainerOptions, error) {
	to.mutex.Lock()
	defer to.mutex.Unlock()
	execution, found := to.execs[containerID+":"+command]
	if !found {
		return containers.ExecContainerOptions{}, containers.ErrNotFound
	}
	options := execution.options
	options.Args = append([]string(nil), options.Args...)
	options.Env = append([]containers.EnvVar(nil), options.Env...)
	options.EnvFiles = append([]string(nil), options.EnvFiles...)
	options.StdInStream = nil
	options.StreamCommandOptions = containers.StreamCommandOptions{}
	return options, nil
}

// CompleteNextExecContainer completes the next launch before returning its exit channel.
func (to *TestContainerOrchestrator) CompleteNextExecContainer(command string, exitCode int32) {
	to.mutex.Lock()
	defer to.mutex.Unlock()
	if to.execExitCodes == nil {
		to.execExitCodes = make(map[string]int32)
	}
	to.execExitCodes[command] = exitCode
}

// BlockExecContainer blocks command launch until released or its context is cancelled.
func (to *TestContainerOrchestrator) BlockExecContainer(command string) func() {
	return to.blockOperation(operationExecContainer, command)
}

// FailNextExecContainer injects a launch failure for the command.
func (to *TestContainerOrchestrator) FailNextExecContainer(command string, launchErr error) {
	to.queueOperationError(operationExecContainer, command, launchErr)
}

// ExecContainerCallCount reports launch attempts for the command.
func (to *TestContainerOrchestrator) ExecContainerCallCount(command string) int {
	return to.operationCallCount(operationExecContainer, command)
}

func (execution *containerExec) finish(exitCode int32) {
	if execution.stopCancellation != nil {
		execution.stopCancellation()
	}
	if execution.stdout != nil {
		_ = execution.stdout.Close()
	}
	if execution.stderr != nil {
		_ = execution.stderr.Close()
	}
	execution.exited = true
	execution.exitChan <- exitCode
	close(execution.exitChan)
}

// SetContainerAttachHandler installs the handler invoked from AttachContainer.
// Tests usually wire this via the ContainerAttachFactoryDispatcher; the
// underlying setter exists separately so non-dispatcher tests can install a
// handler directly. It is safe to call concurrently with AttachContainer.
func (to *TestContainerOrchestrator) SetContainerAttachHandler(handler ContainerAttachHandler) {
	to.mutex.Lock()
	defer to.mutex.Unlock()
	to.attachHandler = handler
}

func (to *TestContainerOrchestrator) AttachContainer(
	ctx context.Context,
	options containers.AttachContainerOptions,
) (*termpty.PseudoTerminalProcess, error) {
	to.mutex.Lock()

	if ctx.Err() != nil {
		to.mutex.Unlock()
		return nil, ctx.Err()
	}

	if !to.runtimeHealthy {
		to.mutex.Unlock()
		return nil, errRuntimeUnhealthy
	}

	var foundContainer *testContainer
	for _, container := range to.containers {
		if container.matches(options.Container) {
			foundContainer = container
			break
		}
	}

	if foundContainer == nil {
		to.mutex.Unlock()
		return nil, containers.ErrNotFound
	}

	if foundContainer.Status != containers.ContainerStatusRunning {
		to.mutex.Unlock()
		return nil, fmt.Errorf("container '%s' is not running and cannot be attached to", foundContainer.Name)
	}

	handler := to.attachHandler
	containerName := foundContainer.Name
	to.mutex.Unlock()

	if handler == nil {
		return nil, fmt.Errorf("no attach handler is registered on the TestContainerOrchestrator")
	}

	ptp, err := handler(ctx, containerName, options)
	if err != nil {
		return nil, err
	}

	if ptp != nil && ptp.ExitHandler != nil {
		// Record the attached terminal process so test transitions that simulate
		// container exit / stop / removal can deliver the exit signal/code.
		to.mutex.Lock()
		if liveContainer, stillThere := to.containers[foundContainer.ID]; stillThere {
			liveContainer.terminalProcesses = append(liveContainer.terminalProcesses, ptp)
		}
		to.mutex.Unlock()
	}

	return ptp, nil
}

func (to *TestContainerOrchestrator) finishContainerExecutions(container *testContainer, execExitCode, attachExitCode int32) {
	for key, execution := range to.execs {
		if strings.HasPrefix(key, container.ID+":") && !execution.exited {
			execution.finish(execExitCode)
		}
	}
	attachedStarts := container.attachedStarts
	container.attachedStarts = nil
	for _, execution := range attachedStarts {
		if !execution.exited {
			execution.finish(attachExitCode)
		}
	}
	if len(container.terminalProcesses) == 0 {
		return
	}
	terminalProcesses := container.terminalProcesses
	container.terminalProcesses = nil
	for _, tproc := range terminalProcesses {
		select {
		case <-tproc.ExitHandler.Exited():
			// Already fired by another path (e.g. TestProcessExecutor.StopProcess).
			continue
		default:
			tproc.ExitHandler.OnProcessExited(tproc.Handle.Pid, attachExitCode, nil)
		}
	}
}

func (to *TestContainerOrchestrator) StopContainers(ctx context.Context, options containers.StopContainersOptions) ([]string, error) {
	if operationErr := to.recordResourceOperations(ctx, operationStopContainer, options.Containers); operationErr != nil {
		return nil, operationErr
	}

	to.mutex.Lock()
	var events []containers.EventMessage
	defer func() {
		to.mutex.Unlock()
		to.notifyContainerEvents(events)
	}()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	if len(options.Containers) == 0 {
		return nil, fmt.Errorf("must specify at least one container")
	}

	var err error
	var containersToStop []*testContainer
	for _, name := range options.Containers {
		var found bool
		for _, container := range to.containers {
			if container.matches(name) {
				containersToStop = append(containersToStop, container)
				found = true
			}
		}

		if !found {
			err = errors.Join(err, containers.ErrNotFound)
		}
	}

	var results []string

	for _, container := range containersToStop {
		stopEvents, stopErr := to.doStopContainer(ctx, container, stoppingOnly)
		if stopErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to stop container '%s': %w", container.ID, stopErr))
			continue
		}
		events = append(events, stopEvents...)

		results = append(results, container.ID)
	}

	if len(results) < len(options.Containers) {
		err = errors.Join(err, errors.Join(containers.ErrIncomplete, fmt.Errorf("not all containers were stopped, expected %d but got %d", len(options.Containers), len(results))))
	}

	return results, err
}

type stopContainerAction string

const stoppingOnly stopContainerAction = "stoppingOnly"
const stopAndRemove stopContainerAction = "stopAndRemove"

func (to *TestContainerOrchestrator) doStopContainer(ctx context.Context, container *testContainer, stopAction stopContainerAction) ([]containers.EventMessage, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Stop is a no-op if the container isn't running
	if container.Status != containers.ContainerStatusRunning {
		return nil, nil
	}

	container.Status = containers.ContainerStatusExited
	container.FinishedAt = time.Now().UTC()
	container.stdoutLog.Close()
	container.stderrLog.Close()

	// Mirror production: container stopping causes any attach process to exit,
	// which in turn drives the terminal bridge shutdown.
	to.finishContainerExecutions(container, -1, container.ExitCode)

	stopEvent := containers.EventMessage{
		Source: containers.EventSourceContainer,
		Action: containers.EventActionStop,
		Actor:  containers.EventActor{ID: container.ID},
		Attributes: map[string]string{
			ContainerNameAttribute: container.Name,
		},
	}
	events := []containers.EventMessage{stopEvent}

	if stopAction == stoppingOnly {
		stopWithoutRemoveEvent := containers.EventMessage{
			Source: containers.EventSourcePlugin,
			Action: TestEventActionStopWithoutRemove,
			Actor:  containers.EventActor{ID: container.ID},
			Attributes: map[string]string{
				ContainerNameAttribute: container.Name,
			},
		}
		events = append(events, stopWithoutRemoveEvent)
	}

	return events, nil
}

func (to *TestContainerOrchestrator) RemoveContainers(ctx context.Context, options containers.RemoveContainersOptions) ([]string, error) {
	return to.removeContainers(ctx, options, true)
}

func (to *TestContainerOrchestrator) RemoveContainersWithoutEvents(ctx context.Context, options containers.RemoveContainersOptions) ([]string, error) {
	return to.removeContainers(ctx, options, false)
}

func (to *TestContainerOrchestrator) removeContainers(ctx context.Context, options containers.RemoveContainersOptions, notifyEvents bool) ([]string, error) {
	to.mutex.Lock()
	var events []containers.EventMessage
	defer func() {
		to.mutex.Unlock()
		if notifyEvents {
			to.notifyContainerEvents(events)
		}
	}()

	if len(options.Containers) == 0 {
		return nil, fmt.Errorf("must specify at least one container")
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	var err error
	var containersToRemove []*testContainer
	for _, name := range options.Containers {
		var found bool
		for _, container := range to.containers {
			if container.matches(name) {
				containersToRemove = append(containersToRemove, container)
				found = true
			}
		}

		if !found {
			err = errors.Join(err, containers.ErrNotFound)
		}
	}

	var results []string

	for i := range containersToRemove {
		container := containersToRemove[i]
		if to.containers[container.ID] != container {
			err = errors.Join(err, containers.ErrNotFound)
			continue
		}
		if !to.runtimeHealthy {
			if !errors.Is(err, errRuntimeUnhealthy) {
				err = errors.Join(err, errRuntimeUnhealthy)
			}
			continue
		}
		block, blockedFailure, operationErr := to.recordOperationLocked(
			testContainerOperationKey{operation: operationRemoveContainer, resourceID: container.Name},
		)
		if operationErr != nil {
			err = errors.Join(err, operationErr)
			continue
		}
		// Other operations must remain available while a test controls removal completion.
		if blockedFailure != nil {
			to.mutex.Unlock()
			failureErr := waitForBlockedOperationFailure(ctx, blockedFailure)
			to.mutex.Lock()
			err = errors.Join(err, failureErr)
			continue
		}
		if block != nil {
			to.mutex.Unlock()
			blockErr := waitForBlockedOperation(ctx, block)
			to.mutex.Lock()
			if blockErr != nil {
				err = errors.Join(err, blockErr)
				continue
			}
			if to.containers[container.ID] != container {
				err = errors.Join(err, containers.ErrNotFound)
				continue
			}
			if !to.runtimeHealthy {
				if !errors.Is(err, errRuntimeUnhealthy) {
					err = errors.Join(err, errRuntimeUnhealthy)
				}
				continue
			}
		}
		if options.Force {
			stopEvents, stopErr := to.doStopContainer(ctx, container, stopAndRemove)
			if stopErr != nil {
				err = errors.Join(err, fmt.Errorf("failed to stop container '%s': %w", container.ID, stopErr))
				continue
			}
			events = append(events, stopEvents...)
		}

		id, removeEvent, removeErr := to.doRemoveContainer(ctx, container, options.Force)
		if removeErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to remove container '%s': %w", container.ID, removeErr))
			continue
		}
		events = append(events, removeEvent)

		results = append(results, id)
	}

	if len(results) < len(options.Containers) {
		err = errors.Join(err, errors.Join(containers.ErrIncomplete, fmt.Errorf("not all containers were removed, expected %d but got %d", len(options.Containers), len(results))))
	}

	return results, err
}

// doRemoveContainer removes a stopped container; forced removal, like the runtimes' forced removal, accepts any status.
func (to *TestContainerOrchestrator) doRemoveContainer(ctx context.Context, container *testContainer, force bool) (string, containers.EventMessage, error) {
	if ctx.Err() != nil {
		return "", containers.EventMessage{}, ctx.Err()
	}

	if !force && container.Status != containers.ContainerStatusExited && container.Status != containers.ContainerStatusCreated && container.Status != containers.ContainerStatusDead {
		return "", containers.EventMessage{}, fmt.Errorf("container is not in a state to be removed")
	}

	// Best-effort: if a test removes a container without first stopping it (or
	// while attach handlers are still recorded), still drive the bridge
	// shutdown so the terminal teardown path runs.
	to.finishContainerExecutions(container, -1, -1)

	delete(to.containers, container.ID)

	// Find all executions for the container
	execsToRemove := []string{}
	for key := range to.execs {
		if strings.HasPrefix(key, fmt.Sprintf("%s:", container.ID)) {
			execsToRemove = append(execsToRemove, key)
		}
	}

	// Remove all executions for the container
	for _, execToRemove := range execsToRemove {
		delete(to.execs, execToRemove)
	}

	// Detach the container being deleted from all networks
	for _, network := range to.networks {
		remaining, _ := slices.Diff(network.containers, []string{container.ID})
		network.containers = remaining
	}

	removeEvent := containers.EventMessage{
		Source: containers.EventSourceContainer,
		Action: containers.EventActionDestroy,
		Actor:  containers.EventActor{ID: container.ID},
		Attributes: map[string]string{
			ContainerNameAttribute: container.Name,
		},
	}

	return container.ID, removeEvent, nil
}

func (to *TestContainerOrchestrator) notifyContainerEvents(events []containers.EventMessage) {
	for _, event := range events {
		to.containerEventsWatcher.Notify(event)
	}
}

func (to *TestContainerOrchestrator) ListContainers(ctx context.Context, options containers.ListContainersOptions) ([]containers.ListedContainer, error) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	filteredContainers := slices.Select(maps.Values(to.containers), func(container *testContainer) bool {
		if !options.All &&
			container.Status != containers.ContainerStatusRunning &&
			container.Status != containers.ContainerStatusPaused &&
			container.Status != containers.ContainerStatusRestarting &&
			container.Status != containers.ContainerStatusRemoving {
			return false
		}

		if len(options.Filters.NetworkFilters) > 0 &&
			!slices.Any(options.Filters.NetworkFilters, func(networkFilter string) bool {
				return slices.Any(container.Networks, func(networkName string) bool {
					network := to.networks[networkName]
					return networkName == networkFilter || (network != nil && network.matches(networkFilter))
				})
			}) {
			return false
		}

		// If there are no label filters, we should include all containers.
		if len(options.Filters.LabelFilters) == 0 {
			return true
		}

		if slices.Any(options.Filters.LabelFilters, func(label containers.LabelFilter) bool {
			if value, found := container.Labels[label.Key]; found && label.Value == "" || value == label.Value {
				// If the label is present and matches the value, we want to include the network.
				return true
			}

			return false
		}) {
			// One of the label filters matched, so we include this network.
			return true
		}

		// We didn't match any of the label filters, so we don't include this container.
		return false
	})

	return slices.Map[containers.ListedContainer](
		filteredContainers,
		func(container *testContainer) containers.ListedContainer {
			return containers.ListedContainer{
				Id:       container.ID,
				Name:     container.Name,
				Image:    container.Image,
				Status:   container.Status,
				Labels:   container.Labels,
				Networks: container.Networks,
			}
		},
	), nil
}

func (to *TestContainerOrchestrator) InspectContainers(ctx context.Context, options containers.InspectContainersOptions) ([]containers.InspectedContainer, error) {
	if operationErr := to.recordResourceOperations(ctx, operationInspectContainer, options.Containers); operationErr != nil {
		return nil, operationErr
	}

	to.mutex.Lock()
	defer to.mutex.Unlock()

	if len(options.Containers) == 0 {
		return nil, fmt.Errorf("must specify at least one container")
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if !to.runtimeHealthy {
		return nil, errRuntimeUnhealthy
	}

	var result []containers.InspectedContainer

	var err error
	for _, name := range options.Containers {
		inspectionKey := testContainerOperationKey{operation: operationInspectContainer, resourceID: name}
		if inspectErr := to.firstOperationErrorLocked(inspectionKey); inspectErr != nil {
			err = errors.Join(err, inspectErr)
			continue
		}
		var found bool
		for _, container := range to.containers {
			if container.matches(name) {
				found = true

				nameKey := testContainerOperationKey{operation: operationInspectContainer, resourceID: container.Name}
				idKey := testContainerOperationKey{operation: operationInspectContainer, resourceID: container.ID}
				if inspectErr := errors.Join(to.firstOperationErrorLocked(nameKey), to.firstOperationErrorLocked(idKey)); inspectErr != nil {
					err = errors.Join(err, inspectErr)
					continue
				}

				inspectedContainerPorts := maps.Map[string, []TestContainerPortConfig, []containers.InspectedContainerHostPortConfig](container.Ports, func(key string, tcp []TestContainerPortConfig) []containers.InspectedContainerHostPortConfig {
					retval := make([]containers.InspectedContainerHostPortConfig, len(tcp))
					for i, value := range tcp {
						retval[i] = containers.InspectedContainerHostPortConfig{
							HostIp:   value.HostIp,
							HostPort: value.HostPort,
						}
					}
					return retval
				})

				inspectedContainer := containers.InspectedContainer{
					Id:          container.ID,
					Name:        container.Name,
					Image:       container.Image,
					CreatedAt:   container.CreatedAt,
					StartedAt:   container.StartedAt,
					FinishedAt:  container.FinishedAt,
					Status:      container.Status,
					ExitCode:    container.ExitCode,
					Ports:       inspectedContainerPorts,
					Args:        append(append([]string(nil), container.Entrypoint...), container.Args...),
					Entrypoint:  append([]string(nil), container.Entrypoint...),
					Command:     append([]string(nil), container.Args...),
					Env:         container.Env,
					Labels:      container.Labels,
					Mounts:      append([]containers.VolumeMount{}, container.Mounts...),
					Healthcheck: container.healthcheck.Command,
					Health:      container.Health,
				}

				for _, networkName := range container.Networks {
					network := to.networks[networkName]
					aliases := container.NetworkAliases[networkName]

					inspectedContainer.Networks = append(inspectedContainer.Networks, containers.InspectedContainerNetwork{
						Id:         network.ID,
						Name:       network.Name,
						IPAddress:  networking.IPv4LocalhostDefaultAddress,
						MacAddress: "00:00:00:00:00:00",
						Gateway:    networking.IPv4LocalhostDefaultAddress,
						Aliases:    aliases,
					})
				}

				result = append(result, inspectedContainer)
			}
		}

		if !found {
			err = errors.Join(err, containers.ErrNotFound)
		}
	}

	if len(result) < len(options.Containers) {
		err = errors.Join(err, errors.Join(containers.ErrIncomplete, fmt.Errorf("not all containers were inspected, expected %d but got %d", len(options.Containers), len(result))))
	}

	return result, err
}

func (to *TestContainerOrchestrator) CreateFiles(ctx context.Context, options containers.CreateFilesOptions) error {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if !to.runtimeHealthy {
		return errRuntimeUnhealthy
	}

	var foundContainer *testContainer
	for _, container := range to.containers {
		if container.matches(options.Container) {
			foundContainer = container
		}
	}

	if foundContainer == nil {
		return containers.ErrNotFound
	}

	buffer, bufferErr := containers.CreateFilesArchive(ctx, to.log, options)
	if bufferErr != nil {
		return bufferErr
	}
	if buffer == nil {
		return nil
	}

	to.createFiles[foundContainer.ID] = append(to.createFiles[foundContainer.ID], &containerCreateFile{
		Destination:  options.Destination,
		Umask:        options.Umask,
		DefaultOwner: options.DefaultOwner,
		DefaultGroup: options.DefaultGroup,
		ModTime:      options.ModTime,
		Tar:          buffer,
	})

	return nil
}

// FailNextCopyFiles fails the next file copy into the named container with the specified error.
// A nil error selects a default simulated failure.
func (to *TestContainerOrchestrator) FailNextCopyFiles(name string, copyErr error) {
	if copyErr == nil {
		copyErr = errors.New("simulated container file copy failure")
	}

	to.queueOperationError(operationCopyFiles, name, copyErr)
}

// BlockCopyFiles holds file copies into the named container until the returned function is called.
func (to *TestContainerOrchestrator) BlockCopyFiles(name string) func() {
	return to.blockOperation(operationCopyFiles, name)
}

// CopyFilesCallCount reports file copy attempts into the named container.
func (to *TestContainerOrchestrator) CopyFilesCallCount(name string) int {
	return to.operationCallCount(operationCopyFiles, name)
}

func (to *TestContainerOrchestrator) CopyFiles(ctx context.Context, options containers.CopyFilesOptions) error {
	if options.Archive == nil {
		return fmt.Errorf("container, absolute destination, and archive are required")
	}
	closeArchive := sync.OnceValue(options.Archive.Close)
	defer func() { _ = closeArchive() }()

	if options.Container == "" || !path.IsAbs(options.Destination) {
		return fmt.Errorf("container, absolute destination, and archive are required")
	}
	to.mutex.Lock()
	name := options.Container
	for _, container := range to.containers {
		if container.matches(options.Container) {
			name = container.Name
			break
		}
	}
	to.mutex.Unlock()
	if operationErr := to.recordOperation(ctx, operationCopyFiles, name); operationErr != nil {
		return operationErr
	}
	buffer := &bytes.Buffer{}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = closeArchive()
	})
	_, copyErr := io.Copy(buffer, options.Archive)
	stopCancel()
	closeErr := closeArchive()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	archiveErr := copyErr
	if archiveErr == nil {
		archiveErr = closeErr
	} else if closeErr != nil && !errors.Is(closeErr, archiveErr) {
		archiveErr = errors.Join(archiveErr, closeErr)
	}
	if archiveErr != nil {
		return archiveErr
	}
	to.mutex.Lock()
	defer to.mutex.Unlock()
	if !to.runtimeHealthy {
		return errRuntimeUnhealthy
	}
	for _, container := range to.containers {
		if container.matches(options.Container) {
			to.createFiles[container.ID] = append(to.createFiles[container.ID], &containerCreateFile{
				Destination: options.Destination, Tar: buffer,
			})
			return nil
		}
	}
	return containers.ErrNotFound
}

func (to *TestContainerOrchestrator) GetCreatedFiles(name string) ([]*containerCreateFile, error) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	var foundContainer *testContainer
	for _, container := range to.containers {
		if container.matches(name) {
			foundContainer = container
		}
	}

	if foundContainer == nil {
		return nil, containers.ErrNotFound
	}

	return to.createFiles[foundContainer.ID], nil
}

func (to *TestContainerOrchestrator) SimulateHealthcheck(ctx context.Context, name string, health *containers.InspectedContainerHealth) error {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if !to.runtimeHealthy {
		return errRuntimeUnhealthy
	}

	for _, container := range to.containers {
		if container.matches(name) {
			container.Health = health
			to.containers[container.ID] = container

			// Notify listeners that we've updated the health of the container
			to.containerEventsWatcher.Notify(containers.EventMessage{
				Source: containers.EventSourceContainer,
				Action: containers.EventActionHealthStatus,
				Actor:  containers.EventActor{ID: container.ID},
				Attributes: map[string]string{
					ContainerNameAttribute: name,
				},
			})

			return nil
		}
	}

	return containers.ErrNotFound
}

func (to *TestContainerOrchestrator) SimulateContainerExit(ctx context.Context, name string, exitCode int32) error {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if !to.runtimeHealthy {
		return errRuntimeUnhealthy
	}

	for _, container := range to.containers {
		if container.matches(name) {
			if container.Status == containers.ContainerStatusExited {
				// Container is already stopped
				return nil
			}

			container.Status = containers.ContainerStatusExited
			container.ExitCode = exitCode
			container.FinishedAt = time.Now().UTC()
			container.stdoutLog.Close()
			container.stderrLog.Close()

			// Mirror production: simulating container exit also drives
			// terminate of any attached terminal session.
			to.finishContainerExecutions(container, exitCode, exitCode)

			to.containers[container.ID] = container

			// Notify listeners that we've stopped the container
			to.containerEventsWatcher.Notify(containers.EventMessage{
				Source: containers.EventSourceContainer,
				Action: containers.EventActionStop,
				Actor:  containers.EventActor{ID: container.ID},
				Attributes: map[string]string{
					ContainerNameAttribute: name,
				},
			})

			return nil
		}
	}

	return containers.ErrNotFound
}

func (to *TestContainerOrchestrator) SimulateContainerStatus(ctx context.Context, name string, status containers.ContainerStatus) error {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !to.runtimeHealthy {
		return errRuntimeUnhealthy
	}

	for _, container := range to.containers {
		if !container.matches(name) {
			continue
		}

		container.Status = status
		to.containers[container.ID] = container
		to.containerEventsWatcher.Notify(containers.EventMessage{
			Source: containers.EventSourceContainer,
			Action: containers.EventActionUpdate,
			Actor:  containers.EventActor{ID: container.ID},
			Attributes: map[string]string{
				ContainerNameAttribute: name,
			},
		})
		return nil
	}

	return containers.ErrNotFound
}

func (to *TestContainerOrchestrator) SimulateContainerPortMappings(
	ctx context.Context,
	name string,
	portMappings containers.InspectedContainerPortMapping,
) error {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !to.runtimeHealthy {
		return errRuntimeUnhealthy
	}

	for _, container := range to.containers {
		if !container.matches(name) {
			continue
		}

		container.Ports = maps.Map[string, []containers.InspectedContainerHostPortConfig, []TestContainerPortConfig](
			portMappings,
			func(_ string, hostPorts []containers.InspectedContainerHostPortConfig) []TestContainerPortConfig {
				return slices.Map[TestContainerPortConfig](hostPorts, func(hostPort containers.InspectedContainerHostPortConfig) TestContainerPortConfig {
					return TestContainerPortConfig{InspectedContainerHostPortConfig: hostPort}
				})
			},
		)
		to.containers[container.ID] = container
		to.containerEventsWatcher.Notify(containers.EventMessage{
			Source: containers.EventSourceContainer,
			Action: containers.EventActionUpdate,
			Actor:  containers.EventActor{ID: container.ID},
			Attributes: map[string]string{
				ContainerNameAttribute: name,
			},
		})
		return nil
	}

	return containers.ErrNotFound
}

func (to *TestContainerOrchestrator) SimulateContainerRestart(ctx context.Context, name string) error {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if !to.runtimeHealthy {
		return errRuntimeUnhealthy
	}

	for _, container := range to.containers {
		if container.matches(name) {
			if container.Status != containers.ContainerStatusRunning {
				return fmt.Errorf("container is not running and cannot be restarted")
			}

			container.Status = containers.ContainerStatusRunning

			// Simulate remapping of randomly assigned ports
			newPorts := map[string][]TestContainerPortConfig{}

			for key, portConfigs := range container.Ports {
				newPortConfigs := []TestContainerPortConfig{}

				for _, portConfig := range portConfigs {
					pc := portConfig
					if portConfig.UseRandomHostPort {
						i, randErr := randdata.MakeRandomInt64(int64(MaxRandomHostPort) - int64(MinRandomHostPort))
						if randErr != nil {
							return randErr
						}
						pc.HostPort = fmt.Sprintf("%d", int32(MinRandomHostPort)+int32(i))
					}
					newPortConfigs = append(newPortConfigs, pc)
				}

				newPorts[key] = newPortConfigs
			}

			container.Ports = newPorts

			// Notify listeners that we've restarted the container
			to.containerEventsWatcher.Notify(containers.EventMessage{
				Source: containers.EventSourceContainer,
				Action: containers.EventActionRestart,
				Actor:  containers.EventActor{ID: container.ID},
				Attributes: map[string]string{
					ContainerNameAttribute: name,
				},
			})

			return nil
		}
	}

	return containers.ErrNotFound
}

func (to *TestContainerOrchestrator) SimulateContainerExecExit(ctx context.Context, container string, command string, exitCode int32) error {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if !to.runtimeHealthy {
		return errRuntimeUnhealthy
	}

	matching := slices.Select(maps.Values(to.containers), func(tc *testContainer) bool { return tc.matches(container) })
	if len(matching) == 0 {
		return containers.ErrNotFound
	}
	if len(matching) > 1 {
		return fmt.Errorf("multiple containers match the container name")
	}

	var matchingCommand *containerExec
	for key, exec := range to.execs {
		if key == fmt.Sprintf("%s:%s", matching[0].ID, command) {
			if matchingCommand != nil {
				return fmt.Errorf("multiple commands match the command name")
			}

			matchingCommand = exec
		}
	}

	if matchingCommand == nil {
		return containers.ErrNotFound
	}

	if matchingCommand.exited {
		return fmt.Errorf("command is not running; only running commands can emit logs")
	}

	matchingCommand.finish(exitCode)

	return nil
}

func (to *TestContainerOrchestrator) CaptureContainerLogs(ctx context.Context, containerNameOrId string, stdout usvc_io.WriteSyncerCloser, stderr usvc_io.WriteSyncerCloser, options containers.StreamContainerLogsOptions) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if !to.runtimeHealthy {
		return errRuntimeUnhealthy
	}

	if stdout == nil && stderr == nil {
		return fmt.Errorf("at least one of stdout or stderr must be provided")
	}

	to.mutex.Lock()
	matching := slices.Select(maps.Values(to.containers), func(tc *testContainer) bool { return tc.matches(containerNameOrId) })
	to.mutex.Unlock()
	if len(matching) == 0 {
		return containers.ErrNotFound
	}
	if len(matching) > 1 {
		return fmt.Errorf("multiple containers match the name")
	}
	tc := matching[0]

	var effectiveStdout, effectiveStderr usvc_io.WriteSyncerCloser
	if options.Timestamps {
		if stdout != nil {
			effectiveStdout = usvc_io.NewTimestampWriter(stdout)
		}
		if stderr != nil {
			effectiveStderr = usvc_io.NewTimestampWriter(stderr)
		}
	} else {
		effectiveStdout = stdout
		effectiveStderr = stderr
	}

	// Account for the possibility that the capturing context, or the orchestrator lifetime context, may be cancelled.
	if effectiveStdout != nil {
		effectiveStdout = usvc_io.NewContextWriteCloser(ctx, effectiveStdout)
	}
	if effectiveStderr != nil {
		effectiveStderr = usvc_io.NewContextWriteCloser(ctx, effectiveStderr)
	}

	var logErrors error
	if !options.Follow {
		if effectiveStdout != nil {
			if _, stdOutWriteErr := effectiveStdout.Write(tc.stdoutLog.Bytes()); stdOutWriteErr != nil {
				logErrors = errors.Join(logErrors, stdOutWriteErr)
			} else {
				logErrors = errors.Join(logErrors, effectiveStdout.Close())
			}
		}

		if effectiveStderr != nil {
			if _, stdErrWriteErr := effectiveStderr.Write(tc.stderrLog.Bytes()); stdErrWriteErr != nil {
				logErrors = errors.Join(logErrors, stdErrWriteErr)
			} else {
				logErrors = errors.Join(logErrors, effectiveStderr.Close())
			}
		}
	} else {
		if effectiveStdout != nil {
			logErrors = errors.Join(logErrors, tc.stdoutLog.AddTarget(effectiveStdout))
		}
		if effectiveStderr != nil {
			logErrors = errors.Join(logErrors, tc.stderrLog.AddTarget(effectiveStderr))
		}
	}

	return logErrors
}

func (to *TestContainerOrchestrator) SimulateContainerLogging(containerName string, target apiv1.LogStreamSource, content []byte) error {
	to.mutex.Lock()
	matching := slices.Select(maps.Values(to.containers), func(tc *testContainer) bool { return tc.matches(containerName) })
	to.mutex.Unlock()
	if len(matching) == 0 {
		return containers.ErrNotFound
	}
	if len(matching) > 1 {
		return fmt.Errorf("multiple containers match the name")
	}
	tc := matching[0]

	if tc.Status != containers.ContainerStatusRunning {
		return fmt.Errorf("container is not running; only running containers can emit logs")
	}

	var writer io.Writer
	switch target {
	case apiv1.LogStreamSourceStdout:
		writer = tc.stdoutLog
	case apiv1.LogStreamSourceStderr:
		writer = tc.stderrLog
	default:
		return fmt.Errorf("only stdout and stderr log targets are supported")
	}

	_, writeErr := writer.Write(content)
	return writeErr
}

func (to *TestContainerOrchestrator) SimulateContainerExecCommandLogging(container string, command string, target apiv1.LogStreamSource, content []byte) error {
	to.mutex.Lock()
	defer to.mutex.Unlock()
	matching := slices.Select(maps.Values(to.containers), func(tc *testContainer) bool { return tc.matches(container) })
	if len(matching) == 0 {
		return containers.ErrNotFound
	}
	if len(matching) > 1 {
		return fmt.Errorf("multiple containers match the container name")
	}

	var matchingCommand *containerExec
	for key, exec := range to.execs {
		if key == fmt.Sprintf("%s:%s", matching[0].ID, command) {
			if matchingCommand != nil {
				return fmt.Errorf("multiple commands match the command name")
			}

			matchingCommand = exec
		}
	}

	if matchingCommand == nil {
		return containers.ErrNotFound
	}

	if matchingCommand.exited {
		return fmt.Errorf("command is not running; only running commands can emit logs")
	}

	var writer io.Writer
	switch target {
	case apiv1.LogStreamSourceStdout:
		writer = matchingCommand.stdout
	case apiv1.LogStreamSourceStderr:
		writer = matchingCommand.stderr
	default:
		return fmt.Errorf("only stdout and stderr log targets are supported")
	}

	_, writeErr := writer.Write(content)
	return writeErr
}

func (to *TestContainerOrchestrator) ApplyImageLayers(ctx context.Context, options containers.ApplyImageLayersOptions) (string, error) {
	to.mutex.Lock()
	defer to.mutex.Unlock()

	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	if !to.runtimeHealthy {
		return "", errRuntimeUnhealthy
	}

	// In test mode, just return the tag without actually building anything
	if options.Tag != "" {
		return options.Tag, nil
	}

	return options.BaseImage.Id, nil
}

var _ containers.ContainerOrchestrator = (*TestContainerOrchestrator)(nil)
var _ io.Closer = (*TestContainerOrchestrator)(nil)
