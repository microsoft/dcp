/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package projectdebug

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/containers"
	container_runtimes "github.com/microsoft/dcp/internal/containers/runtimes"
	"github.com/microsoft/dcp/internal/dap"
	"github.com/microsoft/dcp/internal/dcp"
	"github.com/microsoft/dcp/internal/dcpproc"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/pkg/commonapi"
	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/randdata"
	"github.com/microsoft/dcp/pkg/resiliency"
)

// projectDebugRuntime owns adapter processes across requests; tcp-connect-shared providers and container tcp-connect
// slots are tracked by Project UID.
type projectDebugRuntime struct {
	ctx                  context.Context
	executor             process.Executor
	writer               *projectDebugStatusWriter
	log                  logr.Logger
	mu                   sync.Mutex
	providers            map[types.UID]*projectDebugProvider
	primaries            map[string]*containerAdapterPrimary
	containerRuntimes    map[string]containerAdapterRuntime
	findContainerRuntime func(string) (containerAdapterRuntime, error)
	// background tracks goroutines that can outlive the debug request that started them, such as the completion
	// observation of a retained adapter, so shutdown can wait for them before disposing the executor.
	background sync.WaitGroup
	// adapterRetainable reports whether an idle shared host adapter may outlive its last stream; nil permits it. An
	// adapter that its Project does not track for termination, or whose Project is ending, is stopped instead, because
	// nothing else would stop it or no new stream can use it.
	adapterRetainable func(name types.NamespacedName, uid types.UID, executionID string, pid process.Pid_t) bool
}

// containerAdapterRuntime starts a prepared container attached to its primary adapter or execs additional adapters.
type containerAdapterRuntime interface {
	containers.ExecContainers
	containers.StartContainers
	containers.InspectContainers
}

// containerAdapterPrimary claims the attached start of a created container; running closes once the start settles.
type containerAdapterPrimary struct {
	running chan struct{}
	once    sync.Once
}

func (primary *containerAdapterPrimary) settle() {
	primary.once.Do(func() { close(primary.running) })
}

type projectDebugProvider struct {
	shared bool
	ready  chan struct{}
	// stopped closes once the provider is stopped or fenced, so waiting acquisitions re-evaluate it.
	stopped  chan struct{}
	stopOnce sync.Once
	refs     int
	// reserved counts admitted streams that have not acquired the provider yet; they keep a running provider from
	// being stopped by final release.
	reserved  int
	stopping  bool
	fenced    bool
	execution *projectDebugExecution
	initial   *projectDebugTransport
	err       error
	cancel    context.CancelFunc
}

type projectDebugExecution struct {
	runtime     *projectDebugRuntime
	projectName types.NamespacedName
	projectUID  types.UID
	generation  int64
	cancel      context.CancelFunc
	handle      process.ProcessHandle
	address     string
	done        chan struct{}
	statusMu    sync.Mutex
	status      apiv2.ProjectDebugExecutionStatus
	containerID string
	// primary reports whether the adapter is the container's primary process rather than an exec'd command.
	primary bool
	// stopRequested reports that DCP initiated termination of a host adapter process that was still running.
	stopRequested atomic.Bool
	// stopPublished reports that the requested termination published its outcome, so a later exit callback publishes
	// its own. Guarded by statusMu.
	stopPublished bool
	stopOnce      sync.Once
	stopErr       error
}

type projectDebugTransport struct {
	io.Reader
	io.Writer
	close    func() error
	failure  context.Context
	readDone <-chan struct{}
	once     sync.Once
	err      error
}

func (transport *projectDebugTransport) Close() error {
	transport.once.Do(func() {
		transport.err = transport.close()
		if errors.Is(transport.err, os.ErrClosed) || errors.Is(transport.err, net.ErrClosed) || errors.Is(transport.err, io.ErrClosedPipe) {
			transport.err = nil
		}
	})
	return transport.err
}

// detachedOutputWriter discards adapter output written after the session stopped reading, so late shutdown
// output does not turn a normal adapter exit into a failed output copy.
type detachedOutputWriter struct{ *io.PipeWriter }

func (writer detachedOutputWriter) Write(payload []byte) (int, error) {
	written, writeErr := writer.PipeWriter.Write(payload)
	if errors.Is(writeErr, io.ErrClosedPipe) {
		return len(payload), nil
	}
	return written, writeErr
}

func newProjectDebugRuntime(ctx context.Context, executor process.Executor, writer *projectDebugStatusWriter, log logr.Logger) *projectDebugRuntime {
	runtime := &projectDebugRuntime{
		ctx: ctx, executor: executor, writer: writer, log: log,
		providers: make(map[types.UID]*projectDebugProvider), primaries: make(map[string]*containerAdapterPrimary),
		containerRuntimes: make(map[string]containerAdapterRuntime),
	}
	// The controller already selected and checked the runtime; its operations report an unhealthy runtime.
	runtime.findContainerRuntime = func(name string) (containerAdapterRuntime, error) {
		runtime.mu.Lock()
		defer runtime.mu.Unlock()
		if orchestrator, found := runtime.containerRuntimes[name]; found {
			return orchestrator, nil
		}
		orchestrator, runtimeErr := container_runtimes.NewContainerRuntime(name, log, executor)
		if runtimeErr != nil {
			return nil, runtimeErr
		}
		runtime.containerRuntimes[name] = orchestrator
		return orchestrator, nil
	}
	return runtime
}

func (runtime *projectDebugRuntime) publish(
	name types.NamespacedName, uid types.UID, execution *apiv2.ProjectDebugExecutionStatus, session *apiv2.ProjectDebugSessionStatus,
) error {
	publishCtx, cancel := process.WithDetachedStopTimeout(runtime.ctx)
	defer cancel()
	_, updateErr := runtime.writer.update(publishCtx, name, uid, execution, session)
	return updateErr
}

func (execution *projectDebugExecution) stop() error {
	execution.stopOnce.Do(func() {
		execution.stopErr = execution.stopExecution()
	})
	return execution.stopErr
}

func (execution *projectDebugExecution) stopExecution() error {
	if execution.containerID != "" {
		return execution.stopContainer()
	}
	var cleanupCtx context.Context
	var cancel context.CancelFunc
	var stopErr error
	// An adapter that already exited ended on its own, even if its asynchronous exit callback has not run yet.
	if !process.IsProcessGoneErr(execution.runtime.executor.CheckProcessRunning(execution.handle)) {
		execution.stopRequested.Store(true)
	}
	if osutil.IsWindows() {
		// Windows stops through an out-of-process monitor so it can attach to the adapter's console.
		cleanupCtx, cancel = process.WithDetachedMonitoredProcessStopTimeout(execution.runtime.ctx)
		defer cancel()
		stopErr = dcpproc.StopProcessTree(cleanupCtx, execution.runtime.executor, execution.handle, execution.runtime.log)
	} else {
		cleanupCtx, cancel = process.WithDetachedStopTimeout(execution.runtime.ctx)
		defer cancel()
		stopErr = execution.runtime.executor.StopProcess(cleanupCtx, execution.handle)
	}
	if process.IsProcessGoneErr(stopErr) && !errors.Is(stopErr, process.ErrIncompleteProcessTree) {
		stopErr = nil
	}
	// Like PhysicalProcess, any failed tree stop leaves descendant cleanup unconfirmed, even once the root has exited.
	treeStopErr := stopErr
	execution.cancel()
	select {
	case <-execution.done:
	case <-cleanupCtx.Done():
		stopErr = errors.Join(stopErr, cleanupCtx.Err())
	}
	runningErr := execution.runtime.executor.CheckProcessRunning(execution.handle)
	if runningErr == nil || !process.IsProcessGoneErr(runningErr) {
		stopErr = errors.Join(stopErr, runningErr, fmt.Errorf("adapter termination could not be confirmed"))
		execution.statusMu.Lock()
		execution.status.Phase, execution.status.FinishedAt = apiv2.ProjectDebugPhaseFailed, metav1.MicroTime{}
		apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition("StopFailed", stopErr.Error(), false, execution.generation))
		execution.stopPublished = true
		publishErr := execution.runtime.publish(execution.projectName, execution.projectUID, execution.status.DeepCopy(), nil)
		execution.statusMu.Unlock()
		stopErr = errors.Join(stopErr, publishErr)
	} else {
		execution.statusMu.Lock()
		// The exit callback leaves publishing a requested termination to this stop, which has now stopped the process tree.
		publishCompletion := execution.status.FinishedAt.IsZero() || execution.stopRequested.Load()
		if execution.status.FinishedAt.IsZero() {
			execution.status.FinishedAt = metav1.NowMicro()
		}
		if treeStopErr != nil {
			execution.status.Phase = apiv2.ProjectDebugPhaseExited
			apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition(string(apiv2.PhysicalProcessReasonDescendantCleanupUnconfirmed),
				fmt.Sprintf("The adapter root exited, but descendant cleanup could not be confirmed: %v", treeStopErr),
				false, execution.generation))
			publishCompletion = true
		}
		if publishCompletion {
			execution.stopPublished = true
			publishErr := execution.runtime.publish(execution.projectName, execution.projectUID, execution.status.DeepCopy(), nil)
			// As for an exit the callback publishes, the Project may be gone or recreated once its adapter's stop completes.
			if publishErr != nil && !apierrors.IsNotFound(publishErr) {
				stopErr = errors.Join(stopErr, publishErr)
			}
		}
		execution.statusMu.Unlock()
	}
	return stopErr
}

// launch leaves process lifetime separate from the caller's transport setup deadline.
func (runtime *projectDebugRuntime) launch(
	setupCtx context.Context, project apiv2.ProjectObject, mode apiv2.DebugAdapterMode,
) (*projectDebugExecution, *projectDebugTransport, error) {
	id, idErr := randdata.MakeRandomString(16)
	if idErr != nil {
		return nil, nil, idErr
	}
	executionCtx, cancel := context.WithCancel(runtime.ctx)
	execution := &projectDebugExecution{
		runtime: runtime, cancel: cancel, done: make(chan struct{}),
		projectName: project.NamespacedName(), projectUID: project.GetUID(), generation: project.GetGeneration(),
		status: apiv2.ProjectDebugExecutionStatus{ID: string(id), Phase: apiv2.ProjectDebugPhasePending},
	}
	container, isContainer := project.(*apiv2.ProjectContainer)
	if isContainer {
		execution.containerID = container.Status.ContainerID
	}
	if _, publishErr := runtime.writer.update(setupCtx, project.NamespacedName(), project.GetUID(), execution.status.DeepCopy(), nil); publishErr != nil {
		cancel()
		return nil, nil, publishErr
	}
	stopSetup := context.AfterFunc(setupCtx, cancel)
	defer stopSetup()
	if isContainer {
		return runtime.launchContainer(setupCtx, executionCtx, container, execution)
	}
	var listener net.Listener
	var transport *projectDebugTransport
	var cmd *exec.Cmd
	var stdout *io.PipeWriter
	fail := func(launchErr error) (*projectDebugExecution, *projectDebugTransport, error) {
		if listener != nil {
			_ = listener.Close()
		}
		if transport != nil {
			launchErr = errors.Join(launchErr, transport.Close())
		} else if stdout != nil {
			launchErr = errors.Join(launchErr, stdout.Close())
		}
		if execution.handle.Pid > 0 {
			launchErr = errors.Join(launchErr, execution.stop())
		} else {
			cancel()
		}
		execution.statusMu.Lock()
		execution.status.Phase, execution.status.FinishedAt = apiv2.ProjectDebugPhaseFailed, metav1.NowMicro()
		if execution.handle.Pid > 0 && !process.IsProcessGoneErr(runtime.executor.CheckProcessRunning(execution.handle)) {
			execution.status.FinishedAt = metav1.MicroTime{}
		}
		apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition(string(apiv2.PhysicalProcessReasonLaunchFailed), launchErr.Error(), false, project.GetGeneration()))
		publishErr := runtime.publish(project.NamespacedName(), project.GetUID(), execution.status.DeepCopy(), nil)
		execution.statusMu.Unlock()
		if execution.handle.Pid > 0 {
			return execution, nil, errors.Join(launchErr, publishErr)
		}
		return nil, nil, errors.Join(launchErr, publishErr)
	}
	directoryInfo, directoryErr := os.Stat(project.GetDebugAdapter().Directory)
	if directoryErr != nil {
		return fail(fmt.Errorf("inspect adapter directory: %w", directoryErr))
	}
	if !directoryInfo.IsDir() {
		return fail(fmt.Errorf("adapter directory %q is not a directory", project.GetDebugAdapter().Directory))
	}
	args := project.GetDebugAdapterArgs()
	switch mode {
	case apiv2.DebugAdapterModeTCPConnect, apiv2.DebugAdapterModeTCPConnectShared:
		reservations := &networking.PortReservationSet{}
		port, portErr := reservations.GetFreePort(setupCtx, commonapi.PortProtocolTCP, "127.0.0.1", runtime.log)
		if portErr != nil {
			return fail(portErr)
		}
		// The execution context ends when the adapter exits, its launch fails, or DCP stops it. Tracking the release lets
		// storage destruction wait for it before the state store closes.
		runtime.background.Go(func() {
			<-executionCtx.Done()
			reservations.Release(context.WithoutCancel(runtime.ctx), runtime.log)
		})
		execution.address = net.JoinHostPort("127.0.0.1", strconv.FormatInt(int64(port), 10))
	case apiv2.DebugAdapterModeTCPCallback:
		var listenErr error
		listener, listenErr = net.Listen("tcp", "127.0.0.1:0")
		if listenErr != nil {
			return fail(listenErr)
		}
		execution.address = listener.Addr().String()
	}
	if mode != apiv2.DebugAdapterModeStdio {
		_, portText, portErr := net.SplitHostPort(execution.address)
		if portErr != nil {
			return fail(portErr)
		}
		for i := range args {
			args[i] = strings.ReplaceAll(args[i], "{{port}}", portText)
		}
	}
	cmd = exec.Command(args[0], args[1:]...)
	cmd.Dir = project.GetDebugAdapter().Directory
	cmd.Env = debugAdapterEnvironment(project.GetDebugAdapter())
	if osutil.IsWindows() {
		// A separate console keeps console control events sent by the adapter or its debuggees away from DCP.
		process.ForkFromParent(cmd)
	}
	cmd.WaitDelay = 2 * time.Second
	if mode == apiv2.DebugAdapterModeStdio {
		stdin, stdinErr := cmd.StdinPipe()
		if stdinErr != nil {
			return fail(stdinErr)
		}
		reader, output := io.Pipe()
		stdout = output
		cmd.Stdout = detachedOutputWriter{stdout}
		transport = &projectDebugTransport{Reader: reader, Writer: stdin, close: func() error {
			var closeErrors error
			closeErrors = errors.Join(closeErrors, stdout.Close(), reader.Close())
			// Executor admission can fail before exec.Cmd.Start takes ownership of its child-side pipe.
			for _, closer := range []io.Closer{stdin, cmd.Stdin.(io.Closer)} {
				closeErr := closer.Close()
				if !errors.Is(closeErr, os.ErrClosed) && !errors.Is(closeErr, io.ErrClosedPipe) {
					closeErrors = errors.Join(closeErrors, closeErr)
				}
			}
			return closeErrors
		}}
	}
	onExit := process.ProcessExitHandlerFunc(func(_ process.Pid_t, code int32, exitErr error) {
		defer cancel()
		if stdout != nil {
			if closeErr := stdout.Close(); closeErr != nil {
				runtime.log.Error(closeErr, "Failed to close adapter output pipe", "Project", project.NamespacedName())
			}
		}
		execution.statusMu.Lock()
		defer execution.statusMu.Unlock()
		// Record the exit code even when exitErr is non-nil (for example, context.Canceled during shutdown).
		if code != process.UnknownExitCode {
			execution.status.ExitCode = &code
		}
		// A launch or stop that gave up waiting for this callback has already recorded its outcome, which the
		// cancellation reported here must not replace.
		existing := apimeta.FindStatusCondition(execution.status.Conditions, string(apiv2.ConditionReady))
		preserveOutcome := execution.status.Phase == apiv2.ProjectDebugPhaseFailed ||
			(existing != nil && existing.Reason == string(apiv2.PhysicalProcessReasonDescendantCleanupUnconfirmed))
		if !preserveOutcome {
			execution.status.Phase, execution.status.FinishedAt = apiv2.ProjectDebugPhaseExited, metav1.NowMicro()
			reason, message := adapterExitedReason, "The adapter process exited."
			if execution.stopRequested.Load() {
				reason, message = adapterStoppedReason, "The adapter process exited after DCP requested its termination."
			}
			if exitErr != nil && !errors.Is(exitErr, context.Canceled) {
				if code == process.UnknownExitCode {
					execution.status.Phase, execution.status.FinishedAt = apiv2.ProjectDebugPhaseFailed, metav1.MicroTime{}
				}
				message = exitErr.Error()
			}
			apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition(reason, message, false, project.GetGeneration()))
		} else if execution.status.Phase == apiv2.ProjectDebugPhaseExited && execution.status.FinishedAt.IsZero() {
			execution.status.FinishedAt = metav1.NowMicro()
		}
		close(execution.done)
		// A termination DCP requested publishes the completion once the adapter's process tree is stopped, so the execution
		// is not reported finished while its descendants are still stopping.
		if execution.stopRequested.Load() && !execution.stopPublished {
			return
		}
		publishErr := runtime.publish(project.NamespacedName(), project.GetUID(), execution.status.DeepCopy(), nil)
		// The Project terminates retained adapters before its deletion completes, but their completion can be observed after
		// it, including after the Project is recreated under the same name.
		if publishErr != nil && !apierrors.IsNotFound(publishErr) {
			runtime.log.Error(publishErr, "Failed to publish debug adapter completion")
		}
	})
	handle, wait, startErr := runtime.executor.StartProcess(executionCtx, cmd, onExit, process.CreationFlagEnsureKillOnDispose, nil)
	if startErr != nil {
		return fail(startErr)
	}
	execution.handle = handle
	dcpproc.RunProcessWatcher(runtime.executor, handle, runtime.log)
	pid := int64(handle.Pid)
	execution.statusMu.Lock()
	execution.status.PID, execution.status.IdentityTimestamp = &pid, metav1.NewMicroTime(handle.IdentityTime)
	if execution.status.Phase == apiv2.ProjectDebugPhasePending {
		execution.status.Phase = apiv2.ProjectDebugPhaseRunning
		apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition("AdapterRunning", "The adapter process was launched.", true, project.GetGeneration()))
	}
	_, publishErr := runtime.writer.update(setupCtx, project.NamespacedName(), project.GetUID(), execution.status.DeepCopy(), nil)
	execution.statusMu.Unlock()
	wait()
	if publishErr != nil {
		return fail(publishErr)
	}
	if mode == apiv2.DebugAdapterModeTCPCallback {
		callbackListener := listener
		closeOnCancel := context.AfterFunc(setupCtx, func() { _ = callbackListener.Close() })
		closeOnExit := context.AfterFunc(executionCtx, func() { _ = callbackListener.Close() })
		connection, acceptErr := listener.Accept()
		closeOnCancel()
		closeOnExit()
		_ = listener.Close()
		listener = nil
		if acceptErr != nil {
			return fail(errors.Join(setupCtx.Err(), acceptErr))
		}
		transport = &projectDebugTransport{Reader: connection, Writer: connection, close: connection.Close}
	} else if mode.IsTCPConnect() {
		connection, dialErr := execution.connect(setupCtx)
		if dialErr != nil {
			return fail(dialErr)
		}
		transport = &projectDebugTransport{Reader: connection, Writer: connection, close: connection.Close}
	}
	if setupErr := setupCtx.Err(); setupErr != nil {
		return fail(setupErr)
	}
	return execution, transport, nil
}

func (runtime *projectDebugRuntime) launchContainer(
	setupCtx, executionCtx context.Context, project *apiv2.ProjectContainer, execution *projectDebugExecution,
) (*projectDebugExecution, *projectDebugTransport, error) {
	var transport *projectDebugTransport
	var stdout *io.PipeWriter
	started := false
	fail := func(launchErr error) (*projectDebugExecution, *projectDebugTransport, error) {
		if transport != nil {
			launchErr = errors.Join(launchErr, transport.Close())
		} else if stdout != nil {
			launchErr = errors.Join(launchErr, stdout.Close())
		}
		if started {
			// A failed setup has no session that could end the adapter, so release the attachment immediately.
			execution.cancel()
			launchErr = errors.Join(launchErr, execution.stop())
		} else {
			execution.cancel()
		}
		execution.statusMu.Lock()
		if !started || execution.status.Phase != apiv2.ProjectDebugPhaseExited {
			execution.status.Phase = apiv2.ProjectDebugPhaseFailed
		}
		if !started {
			execution.status.FinishedAt = metav1.NowMicro()
		}
		apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition(string(apiv2.PhysicalProcessReasonLaunchFailed), launchErr.Error(), false, project.GetGeneration()))
		publishErr := runtime.publish(project.NamespacedName(), project.GetUID(), execution.status.DeepCopy(), nil)
		execution.statusMu.Unlock()
		if started {
			return execution, nil, errors.Join(launchErr, publishErr)
		}
		return nil, nil, errors.Join(launchErr, publishErr)
	}
	orchestrator, runtimeErr := runtime.findContainerRuntime(project.Status.ContainerRuntime)
	if runtimeErr != nil {
		return fail(fmt.Errorf("resolve prepared container runtime: %w", runtimeErr))
	}
	if orchestrator == nil {
		return fail(fmt.Errorf("selected container runtime returned no container adapter implementation"))
	}
	var environment []containers.EnvVar
	for _, entry := range project.Spec.DebugAdapter.Env {
		if !dcp.IsSuppressedEnvVar(entry.Name, false) {
			environment = append(environment, containers.EnvVar{Name: entry.Name, Value: entry.Value})
		}
	}
	args := project.GetDebugAdapterArgs()
	adapterPort := project.Spec.DebugAdapter.GetTCPPort()
	if adapterPort != 0 {
		for index := range args {
			args[index] = strings.ReplaceAll(args[index], "{{port}}", strconv.Itoa(int(adapterPort)))
		}
	}
	options := containers.ExecContainerOptions{
		Container: execution.containerID, Env: environment, WorkingDirectory: project.Spec.DebugAdapter.GetContainerDirectory(),
	}
	if project.GetDebugAdapter().EffectiveMode() == apiv2.DebugAdapterModeStdio {
		stdin, input, pipeErr := os.Pipe()
		if pipeErr != nil {
			return fail(fmt.Errorf("create container adapter input pipe: %w", pipeErr))
		}
		reader, output := io.Pipe()
		stdout = output
		options.StdInStream, options.StdOutStream = stdin, detachedOutputWriter{stdout}
		transport = &projectDebugTransport{Reader: reader, Writer: input, close: func() error {
			closeErrors := errors.Join(stdout.Close(), reader.Close())
			for _, closer := range []io.Closer{stdin, input} {
				closeErr := closer.Close()
				if !errors.Is(closeErr, os.ErrClosed) && !errors.Is(closeErr, io.ErrClosedPipe) {
					closeErrors = errors.Join(closeErrors, closeErr)
				}
			}
			return closeErrors
		}}
	}
	options.Command, options.Args = args[0], args[1:]
	if setupErr := setupCtx.Err(); setupErr != nil {
		return fail(setupErr)
	}
	primary, owned := runtime.claimContainerPrimary(execution.containerID)
	if !owned {
		select {
		case <-primary.running:
		case <-setupCtx.Done():
			return fail(setupCtx.Err())
		}
	}
	inspected, inspectErr := inspectAdapterContainer(setupCtx, orchestrator, execution.containerID)
	if inspectErr != nil {
		if owned {
			runtime.releaseContainerPrimary(execution.containerID, primary)
		}
		return fail(inspectErr)
	}
	var exits <-chan int32
	var startErr error
	switch {
	case owned && inspected.Status == containers.ContainerStatusCreated:
		execution.primary = true
		exits, startErr = orchestrator.StartAttachedContainer(executionCtx, containers.StartAttachedContainerOptions{
			Container: execution.containerID, StdInStream: options.StdInStream, StreamCommandOptions: options.StreamCommandOptions,
		})
		if startErr != nil {
			runtime.releaseContainerPrimary(execution.containerID, primary)
		}
	case inspected.Status == containers.ContainerStatusRunning && project.GetDebugAdapter().EffectiveMode() == apiv2.DebugAdapterModeStdio:
		// A running container already has a primary adapter, so additional stdio sessions exec their own adapter.
		if owned {
			runtime.releaseContainerPrimary(execution.containerID, primary)
		}
		exits, startErr = orchestrator.ExecContainer(executionCtx, options)
	default:
		if owned {
			runtime.releaseContainerPrimary(execution.containerID, primary)
		}
		return fail(fmt.Errorf("container adapter cannot be launched while the container status is %q", inspected.Status))
	}
	if startErr != nil {
		return fail(startErr)
	}
	started = true
	if exits == nil {
		if execution.primary {
			// The container was started with this adapter as its primary process, so its failure ends the run.
			execution.statusMu.Lock()
			execution.status.Primary = true
			execution.statusMu.Unlock()
			runtime.releaseContainerPrimary(execution.containerID, primary)
		}
		close(execution.done)
		return fail(fmt.Errorf("container adapter execution returned no completion channel"))
	}
	runningReason, runningMessage := "AdapterExecRunning", "The container adapter's attached execution was started."
	if execution.primary {
		runningReason, runningMessage = "AdapterContainerStarted", "The container was started with the adapter as its attached primary process."
	}
	execution.statusMu.Lock()
	execution.status.Phase, execution.status.Primary = apiv2.ProjectDebugPhaseRunning, execution.primary
	apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition(runningReason, runningMessage, true, project.GetGeneration()))
	_, publishErr := runtime.writer.update(setupCtx, project.NamespacedName(), project.GetUID(), execution.status.DeepCopy(), nil)
	execution.statusMu.Unlock()
	runtime.background.Go(func() {
		defer execution.cancel()
		if execution.primary {
			defer runtime.releaseContainerPrimary(execution.containerID, primary)
		}
		var code int32
		var open bool
		select {
		case code, open = <-exits:
		case <-executionCtx.Done():
			settlementCtx, settlementCancel := process.WithDetachedStopTimeout(executionCtx)
			select {
			case code, open = <-exits:
			case <-settlementCtx.Done():
			}
			settlementCancel()
		}
		if stdout != nil {
			if closeErr := stdout.Close(); closeErr != nil {
				runtime.log.Error(closeErr, "Failed to close container adapter output pipe", "Project", project.NamespacedName())
			}
		}
		var completed *containers.InspectedContainer
		var completionInspectErr error
		if execution.primary {
			// The attached start's CLI result can reflect a start or attach failure, so the container reports the
			// primary adapter's state.
			inspectCtx, inspectCancel := process.WithDetachedStopTimeout(executionCtx)
			completed, completionInspectErr = inspectAdapterContainer(inspectCtx, orchestrator, execution.containerID)
			inspectCancel()
		}
		execution.statusMu.Lock()
		if execution.primary {
			recordPrimaryAdapterCompletion(execution, completed, completionInspectErr, code, open, project.GetGeneration())
		} else if !open || code == process.UnknownExitCode || executionCtx.Err() != nil {
			execution.status.Phase, execution.status.FinishedAt = apiv2.ProjectDebugPhaseFailed, metav1.MicroTime{}
			apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition("ContainerAdapterCleanupUnconfirmed",
				"The attached execution ended without confirming in-container adapter termination.", false, project.GetGeneration()))
		} else {
			execution.status.Phase, execution.status.FinishedAt = apiv2.ProjectDebugPhaseExited, metav1.NowMicro()
			execution.status.ExitCode = &code
			apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition(adapterExecExitedReason,
				"The runtime reported completion of the container adapter command.", false, project.GetGeneration()))
		}
		close(execution.done)
		// The container's teardown can complete the adapter after its Project was deleted or recreated under the same name.
		if completionErr := runtime.publish(project.NamespacedName(), project.GetUID(), execution.status.DeepCopy(), nil); completionErr != nil &&
			!apierrors.IsNotFound(completionErr) {
			runtime.log.Error(completionErr, "Failed to publish container adapter completion", "Project", project.NamespacedName())
		}
		execution.statusMu.Unlock()
	})
	if publishErr != nil {
		return fail(publishErr)
	}
	if execution.primary {
		runningErr := runtime.awaitPrimaryContainerAdapter(setupCtx, orchestrator, project, execution)
		primary.settle()
		if runningErr != nil {
			return fail(runningErr)
		}
	}
	if setupErr := setupCtx.Err(); setupErr != nil {
		return fail(setupErr)
	}
	if project.GetDebugAdapter().EffectiveMode().IsTCPConnect() {
		connection, connectErr := execution.connect(setupCtx)
		if connectErr != nil {
			return fail(connectErr)
		}
		transport = &projectDebugTransport{Reader: connection, Writer: connection, close: connection.Close}
	}
	if setupErr := setupCtx.Err(); setupErr != nil {
		return fail(setupErr)
	}
	return execution, transport, nil
}

func (execution *projectDebugExecution) stopContainer() error {
	// Ending the attachment does not reliably stop an in-container adapter, so give it a chance to exit after its session ends.
	graceCtx, cancelGrace := context.WithTimeout(context.WithoutCancel(execution.runtime.ctx), apiv2.ProjectDebugShutdownGrace)
	select {
	case <-execution.done:
	case <-graceCtx.Done():
	}
	cancelGrace()
	execution.cancel()
	cleanupCtx, cancel := process.WithDetachedStopTimeout(execution.runtime.ctx)
	defer cancel()
	select {
	case <-execution.done:
	case <-cleanupCtx.Done():
	}
	execution.statusMu.Lock()
	defer execution.statusMu.Unlock()
	// A recorded finish time confirms that no adapter is running, including a primary start that never started the container.
	if !execution.status.FinishedAt.IsZero() {
		return nil
	}
	stopErr := errors.Join(cleanupCtx.Err(), fmt.Errorf("in-container adapter termination is unconfirmed"))
	execution.status.Phase, execution.status.FinishedAt = apiv2.ProjectDebugPhaseFailed, metav1.MicroTime{}
	apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition("ContainerAdapterCleanupUnconfirmed", stopErr.Error(), false, execution.generation))
	return errors.Join(stopErr, execution.runtime.publish(execution.projectName, execution.projectUID, execution.status.DeepCopy(), nil))
}

// recordPrimaryAdapterCompletion records the outcome of a container's primary adapter from the inspected container,
// because the attached start's CLI result does not establish it; callers must hold execution.statusMu.
func recordPrimaryAdapterCompletion(
	execution *projectDebugExecution, inspected *containers.InspectedContainer, inspectErr error, code int32, open bool, generation int64,
) {
	cliResult := "without an exit code"
	if open && code != process.UnknownExitCode {
		cliResult = fmt.Sprintf("with exit code %d", code)
	}
	switch {
	case inspectErr != nil:
		execution.status.Phase, execution.status.FinishedAt = apiv2.ProjectDebugPhaseFailed, metav1.MicroTime{}
		apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition("ContainerAdapterCleanupUnconfirmed",
			fmt.Sprintf("The attached start ended %s and the container could not be inspected: %v", cliResult, inspectErr), false, generation))
	case inspected.Status == containers.ContainerStatusExited || inspected.Status == containers.ContainerStatusDead:
		exitCode := inspected.ExitCode
		execution.status.Phase, execution.status.FinishedAt, execution.status.ExitCode = apiv2.ProjectDebugPhaseExited, metav1.NowMicro(), &exitCode
		apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition("AdapterContainerExited",
			"The container's primary adapter exited.", false, generation))
	case inspected.Status == containers.ContainerStatusCreated:
		// The container never started, so no adapter is running.
		execution.status.Phase, execution.status.FinishedAt = apiv2.ProjectDebugPhaseFailed, metav1.NowMicro()
		apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition("AdapterContainerStartFailed",
			fmt.Sprintf("The attached start ended %s without starting the container.", cliResult), false, generation))
	default:
		execution.status.Phase, execution.status.FinishedAt = apiv2.ProjectDebugPhaseFailed, metav1.MicroTime{}
		apimeta.SetStatusCondition(&execution.status.Conditions, debugCondition("ContainerAdapterCleanupUnconfirmed",
			fmt.Sprintf("The attached start ended %s while the container is %s.", cliResult, inspected.Status), false, generation))
	}
}

// claimContainerPrimary returns the primary claim for a container and whether the caller now owns it.
func (runtime *projectDebugRuntime) claimContainerPrimary(containerID string) (*containerAdapterPrimary, bool) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if primary, found := runtime.primaries[containerID]; found {
		return primary, false
	}
	primary := &containerAdapterPrimary{running: make(chan struct{})}
	runtime.primaries[containerID] = primary
	return primary, true
}

func (runtime *projectDebugRuntime) releaseContainerPrimary(containerID string, primary *containerAdapterPrimary) {
	runtime.mu.Lock()
	if runtime.primaries[containerID] == primary {
		delete(runtime.primaries, containerID)
	}
	runtime.mu.Unlock()
	primary.settle()
}

func inspectAdapterContainer(ctx context.Context, orchestrator containerAdapterRuntime, containerID string) (*containers.InspectedContainer, error) {
	inspected, inspectErr := orchestrator.InspectContainers(ctx, containers.InspectContainersOptions{Containers: []string{containerID}})
	if inspectErr != nil {
		return nil, fmt.Errorf("inspect adapter container: %w", inspectErr)
	}
	if len(inspected) != 1 {
		return nil, fmt.Errorf("inspect adapter container: expected one container, got %d", len(inspected))
	}
	return &inspected[0], nil
}

// awaitPrimaryContainerAdapter waits for the started container to run and, for TCP adapters, resolves the published adapter address.
func (runtime *projectDebugRuntime) awaitPrimaryContainerAdapter(
	ctx context.Context, orchestrator containerAdapterRuntime, project *apiv2.ProjectContainer, execution *projectDebugExecution,
) error {
	port := project.Spec.DebugAdapter.GetTCPPort()
	return resiliency.RetryExponential(ctx, func() error {
		select {
		case <-execution.done:
			return resiliency.Permanent(fmt.Errorf("container adapter exited before the container was observed running"))
		default:
		}
		inspected, inspectErr := inspectAdapterContainer(ctx, orchestrator, execution.containerID)
		if inspectErr != nil {
			return inspectErr
		}
		if inspected.Status != containers.ContainerStatusRunning {
			return fmt.Errorf("container status is %q", inspected.Status)
		}
		if port == 0 {
			return nil
		}
		address, addressErr := containerAdapterAddress(inspected, port)
		if addressErr != nil {
			return addressErr
		}
		execution.address = address
		return nil
	})
}

// containerAdapterAddress resolves the loopback host binding published for the in-container adapter port.
func containerAdapterAddress(inspected *containers.InspectedContainer, port int32) (string, error) {
	portKey := fmt.Sprintf("%d/%s", port, strings.ToLower(string(commonapi.PortProtocolTCP)))
	for _, binding := range inspected.Ports[portKey] {
		if binding.HostIp == "127.0.0.1" && binding.HostPort != "" && binding.HostPort != "0" {
			return net.JoinHostPort(binding.HostIp, binding.HostPort), nil
		}
	}
	return "", fmt.Errorf("container adapter port %s is not published", portKey)
}

func (execution *projectDebugExecution) connect(ctx context.Context) (io.ReadWriteCloser, error) {
	dial := func(dialCtx context.Context) (net.Conn, error) {
		select {
		case <-execution.done:
			return nil, resiliency.Permanent(fmt.Errorf("adapter exited before connection"))
		default:
		}
		return (&net.Dialer{}).DialContext(dialCtx, "tcp", execution.address)
	}
	var connection net.Conn
	dialErr := resiliency.RetryExponential(ctx, func() error {
		var connectErr error
		connection, connectErr = dial(ctx)
		return connectErr
	})
	if dialErr != nil || execution.containerID == "" {
		return connection, dialErr
	}
	// Container runtime port proxies accept connections before the in-container adapter listens,
	// so the connection remains redialable until the adapter's first output proves it reached the adapter.
	// Adapters stay silent until the client's first request, so the redial window lasts for the session, not setup.
	redialCtx, redialCancel := context.WithCancel(execution.runtime.ctx)
	return newRedialingAdapterConnection(redialCtx, redialCancel, dial, connection), nil
}

// redialingAdapterConnection queues client output in a bounded pipe and forwards it to the adapter connection,
// retaining forwarded output until the adapter's first output arrives. If the connection ends before then, it dials
// again and replays the retained output, as a runtime port proxy may accept and then close a connection that has
// no in-container listener behind it.
type redialingAdapterConnection struct {
	ctx    context.Context
	cancel context.CancelFunc
	dial   func(context.Context) (net.Conn, error)

	pendingReader io.ReadCloser
	pendingWriter io.WriteCloser
	forwarded     chan struct{}

	// mu guards the fields below; a redial holds it until the replacement connection has received the replay.
	mu         sync.Mutex
	connection net.Conn
	// replay holds forwarded output that must be resent if the connection ends before the adapter responds,
	// because reads from the pending pipe consume its data.
	replay []byte
	proven bool
	// forwardErr records why forwarding ended permanently, so reads and writes report it.
	forwardErr error
}

func newRedialingAdapterConnection(
	ctx context.Context, cancel context.CancelFunc, dial func(context.Context) (net.Conn, error), connection net.Conn,
) *redialingAdapterConnection {
	pendingReader, pendingWriter := usvc_io.NewBufferedPipeWithMaxSize(dap.MaxFramedMessageSize)
	redialing := &redialingAdapterConnection{
		ctx: ctx, cancel: cancel, dial: dial,
		pendingReader: pendingReader, pendingWriter: pendingWriter, forwarded: make(chan struct{}),
		connection: connection,
	}
	go redialing.forward()
	return redialing
}

func (connection *redialingAdapterConnection) forward() {
	defer close(connection.forwarded)
	chunk := make([]byte, 32*1024)
	for {
		count, readErr := connection.pendingReader.Read(chunk)
		if count > 0 {
			connection.mu.Lock()
			current, proven := connection.connection, connection.proven
			if !proven {
				if len(connection.replay)+count > dap.MaxFramedMessageSize {
					connection.mu.Unlock()
					// Replaying a truncated message would corrupt the stream, so end the connection instead of redialing.
					connection.fail(fmt.Errorf("container adapter connection buffered more than %d bytes before the adapter responded", dap.MaxFramedMessageSize))
					connection.cancel()
					_ = current.Close()
					return
				}
				connection.replay = append(connection.replay, chunk[:count]...)
			}
			connection.mu.Unlock()
			if _, writeErr := current.Write(chunk[:count]); writeErr != nil {
				// A failed write to an unproven connection is replayed by the redial that the ended read triggers,
				// unless the adapter responded on that same connection in the meantime and cleared the replay.
				connection.mu.Lock()
				failedProven := connection.proven && connection.connection == current
				connection.mu.Unlock()
				if failedProven {
					connection.fail(writeErr)
					return
				}
			}
		}
		if readErr != nil {
			return
		}
	}
}

func (connection *redialingAdapterConnection) Read(payload []byte) (int, error) {
	connection.mu.Lock()
	current, proven := connection.connection, connection.proven
	connection.mu.Unlock()
	if proven {
		return current.Read(payload)
	}

	var count int
	var readErr error
	first := true
	retryErr := resiliency.RetryExponential(connection.ctx, func() error {
		if !first {
			replacement, redialErr := connection.redial(current)
			if redialErr != nil {
				return redialErr
			}
			current = replacement
		}
		first = false
		reading := current
		stopClose := context.AfterFunc(connection.ctx, func() { _ = reading.Close() })
		count, readErr = reading.Read(payload)
		stopClose()
		if count > 0 {
			connection.mu.Lock()
			connection.proven, connection.replay = true, nil
			connection.mu.Unlock()
			return nil
		}
		return readErr
	})
	if retryErr != nil {
		if forwardErr := connection.failure(); forwardErr != nil {
			return 0, forwardErr
		}
		return 0, fmt.Errorf("container adapter connection closed before the adapter responded: %w", retryErr)
	}
	return count, readErr
}

// fail records the first permanent forwarding error and closes the pending pipe with it.
func (connection *redialingAdapterConnection) fail(forwardErr error) {
	connection.mu.Lock()
	if connection.forwardErr == nil {
		connection.forwardErr = forwardErr
	}
	connection.mu.Unlock()
	_ = connection.pendingReader.(*usvc_io.BufferedPipeReader).CloseWithError(forwardErr)
}

func (connection *redialingAdapterConnection) failure() error {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	return connection.forwardErr
}

func (connection *redialingAdapterConnection) redial(stale net.Conn) (net.Conn, error) {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	_ = stale.Close()
	candidate, dialErr := connection.dial(connection.ctx)
	if dialErr != nil {
		return nil, dialErr
	}
	stopCancellation := context.AfterFunc(connection.ctx, func() { _ = candidate.Close() })
	_, writeErr := candidate.Write(connection.replay)
	stopCancellation()
	if writeErr != nil {
		return nil, errors.Join(writeErr, candidate.Close())
	}
	connection.connection = candidate
	return candidate, nil
}

func (connection *redialingAdapterConnection) Write(payload []byte) (int, error) {
	count, writeErr := connection.pendingWriter.Write(payload)
	if writeErr != nil {
		if forwardErr := connection.failure(); forwardErr != nil {
			return count, forwardErr
		}
	}
	return count, writeErr
}

func (connection *redialingAdapterConnection) Close() error {
	connection.cancel()
	_ = connection.pendingWriter.Close()
	_ = connection.pendingReader.Close()
	connection.mu.Lock()
	current := connection.connection
	connection.mu.Unlock()
	closeErr := current.Close()
	<-connection.forwarded
	return closeErr
}

func (runtime *projectDebugRuntime) acquire(
	ctx context.Context, project apiv2.ProjectObject,
) (*projectDebugExecution, *projectDebugTransport, func() error, error) {
	mode := project.GetDebugAdapter().EffectiveMode()
	_, isContainer := project.(*apiv2.ProjectContainer)
	shared := mode == apiv2.DebugAdapterModeTCPConnectShared
	// Host tcp-connect launches a separate adapter on its own port per stream, while a container exposes one internal
	// adapter port and therefore tracks single-instance occupancy through providers even when not shared.
	if !shared && !(isContainer && mode == apiv2.DebugAdapterModeTCPConnect) {
		execution, transport, launchErr := runtime.launch(ctx, project, mode)
		if launchErr != nil {
			return nil, nil, nil, launchErr
		}
		return execution, transport, execution.stop, nil
	}
	containerID := preparedContainerID(project)
	for {
		runtime.mu.Lock()
		provider := runtime.providers[project.GetUID()]
		if provider != nil && provider.refs == 0 && !provider.stopping && !provider.fenced && provider.executionEnded() {
			runtime.mu.Unlock()
			runtime.settleExitedProvider(project.GetUID(), provider)
			continue
		}
		if provider != nil && provider.refs == 0 && (provider.fenced && provider.execution.containerID != "" || !provider.stopping && provider.retained()) &&
			provider.execution.containerID != containerID {
			// A retained adapter belongs to a superseded container, so it cannot collide with a new launch.
			runtime.forget(project.GetUID(), provider)
			provider.execution.cancel()
			provider = nil
		}
		if provider != nil && provider.fenced {
			sharedProvider := provider.shared
			runtime.mu.Unlock()
			description := "the debug adapter"
			if sharedProvider {
				description = "the shared debug adapter"
			}
			return nil, nil, nil, apierrors.NewConflict(project.GetGroupVersionResource().GroupResource(), project.GetName(),
				fmt.Errorf("%s failed and its termination could not be confirmed; recreate the Project", description))
		}
		if provider != nil && provider.stopping {
			runtime.mu.Unlock()
			select {
			case <-provider.stopped:
				continue
			case <-ctx.Done():
				return nil, nil, nil, ctx.Err()
			}
		}
		if !shared && provider != nil {
			runtime.mu.Unlock()
			return nil, nil, nil, singleDebugSessionError(project)
		}
		if provider != nil && provider.executionEnded() {
			// A shared adapter that exited while a stream still holds it is settled by the release of its last stream,
			// whose bridge ends with the adapter; a new session must not join it.
			runtime.mu.Unlock()
			select {
			case <-provider.stopped:
				continue
			case <-ctx.Done():
				return nil, nil, nil, ctx.Err()
			}
		}
		first := provider == nil
		if first {
			startCtx, startCancel := context.WithTimeout(runtime.ctx, project.GetDebugAdapterConnectionTimeout())
			provider = &projectDebugProvider{shared: shared, ready: make(chan struct{}), stopped: make(chan struct{}), cancel: startCancel}
			runtime.providers[project.GetUID()] = provider
			active := provider
			runtime.background.Go(func() {
				active.execution, active.initial, active.err = runtime.launch(startCtx, project, mode)
				close(active.ready)
				startCancel()
				if active.err == nil {
					runtime.background.Go(func() { runtime.forgetOnExit(project.GetUID(), active) })
				}
			})
		}
		provider.refs++
		runtime.mu.Unlock()
		release := func() error { return runtime.release(project.NamespacedName(), project.GetUID(), provider) }
		select {
		case <-provider.ready:
		case <-ctx.Done():
			return nil, nil, nil, errors.Join(ctx.Err(), release())
		}
		if provider.err != nil {
			return nil, nil, nil, errors.Join(provider.err, release())
		}
		if provider.execution.containerID != "" && provider.execution.containerID != containerID {
			return nil, nil, nil, errors.Join(fmt.Errorf("prepared container changed"), release())
		}
		runtime.mu.Lock()
		initial := provider.initial
		provider.initial = nil
		runtime.mu.Unlock()
		if initial != nil {
			return provider.execution, initial, release, nil
		}
		connection, connectErr := provider.execution.connect(ctx)
		if connectErr != nil {
			return nil, nil, nil, errors.Join(connectErr, release())
		}
		return provider.execution, &projectDebugTransport{Reader: connection, Writer: connection, close: connection.Close}, release, nil
	}
}

// reserve keeps the Project's current shared provider running for an admitted stream until the returned function is
// called, after the stream's acquisition, so a child stream does not lose its parent's adapter when the parent stream
// ends first. Releasing the last reservation of an unused provider makes the final release decision. Only the first
// call of the returned function releases the reservation and reports its error.
func (runtime *projectDebugRuntime) reserve(name types.NamespacedName, uid types.UID) func() error {
	runtime.mu.Lock()
	provider := runtime.providers[uid]
	if provider == nil || !provider.shared || provider.stopping || provider.fenced {
		runtime.mu.Unlock()
		return func() error { return nil }
	}
	provider.reserved++
	runtime.mu.Unlock()
	var once sync.Once
	return func() error {
		var releaseErr error
		once.Do(func() {
			runtime.mu.Lock()
			provider.reserved--
			if provider.reserved != 0 || provider.refs != 0 || provider.stopping {
				runtime.mu.Unlock()
				return
			}
			provider.refs++
			runtime.mu.Unlock()
			releaseErr = runtime.release(name, uid, provider)
		})
		return releaseErr
	}
}

func (runtime *projectDebugRuntime) release(name types.NamespacedName, uid types.UID, provider *projectDebugProvider) error {
	// The Project is observed before taking the lock, so no storage read happens while holding it. A ready provider's
	// execution does not change. A provider that is not ready yet is not retainable, even if its launch completes before
	// the lock is taken, because its Project was not checked.
	retainable := false
	select {
	case <-provider.ready:
		retainable = true
		if provider.err == nil && provider.execution.containerID == "" && runtime.adapterRetainable != nil {
			provider.execution.statusMu.Lock()
			executionID := provider.execution.status.ID
			provider.execution.statusMu.Unlock()
			retainable = runtime.adapterRetainable(name, uid, executionID, provider.execution.handle.Pid)
		}
	default:
	}
	runtime.mu.Lock()
	provider.refs--
	if provider.refs != 0 {
		runtime.mu.Unlock()
		return nil
	}
	if provider.retained() && (retainable || provider.reserved != 0) {
		// A shared host adapter that its Project tracks outlives its streams so clients can reconnect to it; it stays
		// available until it exits on its own or its Project terminates it on stop or deletion. DCP does not stop a
		// container adapter when its last stream ends, so the adapter stays tracked until it exits on its own. A
		// reserved adapter is kept for the admitted stream about to join it, which decides its retention on release.
		initial := provider.initial
		provider.initial = nil
		runtime.mu.Unlock()
		if initial != nil {
			return initial.Close()
		}
		return nil
	}
	provider.stopping = true
	provider.cancel()
	runtime.mu.Unlock()
	<-provider.ready
	var stopErr error
	if provider.initial != nil {
		stopErr = provider.initial.Close()
	}
	if provider.execution != nil {
		stopErr = errors.Join(stopErr, provider.execution.stop())
		confirmed := false
		if provider.execution.containerID != "" {
			provider.execution.statusMu.Lock()
			confirmed = provider.execution.status.Phase == apiv2.ProjectDebugPhaseExited && !provider.execution.status.FinishedAt.IsZero()
			provider.execution.statusMu.Unlock()
		} else {
			confirmed = process.IsProcessGoneErr(runtime.executor.CheckProcessRunning(provider.execution.handle))
		}
		if !confirmed {
			// Keep the provider fenced when termination is unconfirmed; a new request must not launch a duplicate.
			runtime.mu.Lock()
			provider.fenced = true
			provider.markStopped()
			runtime.mu.Unlock()
			if provider.shared {
				return errors.Join(stopErr, fmt.Errorf("shared adapter provider termination is unconfirmed"))
			}
			return errors.Join(stopErr, fmt.Errorf("adapter termination is unconfirmed"))
		}
	}
	runtime.mu.Lock()
	runtime.forget(uid, provider)
	runtime.mu.Unlock()
	return stopErr
}

// executionEnded reports whether a ready provider's execution has finished; callers must hold runtime.mu.
func (provider *projectDebugProvider) executionEnded() bool {
	select {
	case <-provider.ready:
	default:
		return false
	}
	if provider.err != nil || provider.execution == nil {
		return false
	}
	select {
	case <-provider.execution.done:
		return true
	default:
		return false
	}
}

// retained reports whether an idle provider has a still-running shared host adapter or container adapter; callers must
// hold runtime.mu. A provider whose launch is still in flight is not retained, so abandoning its only acquisition stops it.
func (provider *projectDebugProvider) retained() bool {
	select {
	case <-provider.ready:
	default:
		return false
	}
	if provider.err != nil {
		return false
	}
	select {
	case <-provider.execution.done:
		return false
	default:
		return true
	}
}

// forget removes a provider and unblocks waiting acquisitions; callers must hold runtime.mu.
func (runtime *projectDebugRuntime) forget(uid types.UID, provider *projectDebugProvider) {
	provider.stopping = true
	if runtime.providers[uid] == provider {
		delete(runtime.providers, uid)
	}
	provider.markStopped()
}

func (provider *projectDebugProvider) markStopped() {
	provider.stopOnce.Do(func() { close(provider.stopped) })
}

// settleExitedProvider removes or fences an idle provider whose execution has ended.
func (runtime *projectDebugRuntime) settleExitedProvider(uid types.UID, provider *projectDebugProvider) {
	provider.execution.statusMu.Lock()
	confirmed := provider.execution.status.Phase == apiv2.ProjectDebugPhaseExited && !provider.execution.status.FinishedAt.IsZero()
	provider.execution.statusMu.Unlock()
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.providers[uid] != provider || provider.refs != 0 || provider.stopping {
		return
	}
	if confirmed {
		runtime.forget(uid, provider)
	} else {
		// Unconfirmed termination keeps the provider fenced, matching final release of an active provider.
		provider.stopping, provider.fenced = true, true
		provider.markStopped()
	}
}

// forgetOnExit removes an idle provider once its adapter completes on its own or is terminated by its Project.
func (runtime *projectDebugRuntime) forgetOnExit(uid types.UID, provider *projectDebugProvider) {
	<-provider.execution.done
	runtime.settleExitedProvider(uid, provider)
}

// adapterStoppedReason marks a host adapter execution that exited after DCP requested its termination, so a nonzero
// exit code it reports is not an adapter failure.
const adapterStoppedReason = "AdapterStopped"

// adapterExitedReason marks a host adapter execution that exited without DCP's runtime requesting its termination.
const adapterExitedReason = "AdapterExited"

// adapterExecExitedReason marks an attached container adapter command whose completion the container runtime reported.
const adapterExecExitedReason = "AdapterExecExited"

// debugCondition describes debug entry readiness; apply it with apimeta.SetStatusCondition so the transition
// time changes only when readiness changes.
func debugCondition(reason, message string, ready bool, generation int64) metav1.Condition {
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	return metav1.Condition{Type: string(apiv2.ConditionReady), Status: status, Reason: reason,
		Message: message, ObservedGeneration: generation}
}

func debugAdapterEnvironment(config *apiv2.DebugAdapterConfig) []string {
	var environment []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !dcp.IsSuppressedEnvVar(name, osutil.IsWindows()) {
			environment = append(environment, entry)
		}
	}
	for _, entry := range config.Env {
		if !dcp.IsSuppressedEnvVar(entry.Name, osutil.IsWindows()) {
			environment = append(environment, entry.Name+"="+entry.Value)
		}
	}
	return environment
}

// preparedContainerID returns the selected container, which is empty for host targets.
func preparedContainerID(project apiv2.ProjectObject) string {
	if container, isContainer := project.(*apiv2.ProjectContainer); isContainer {
		return container.Status.ContainerID
	}
	return ""
}
