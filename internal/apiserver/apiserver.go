/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"

	"github.com/go-logr/logr"
	"github.com/spf13/pflag"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	kubeapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/server/dynamiccertificates"
	kubeserverfilters "k8s.io/apiserver/pkg/server/filters"
	clientgorest "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	tiltapiserver "github.com/tilt-dev/tilt-apiserver/pkg/server/apiserver"
	tiltserverbuilder "github.com/tilt-dev/tilt-apiserver/pkg/server/builder"
	tiltresource "github.com/tilt-dev/tilt-apiserver/pkg/server/builder/resource"
	tiltstart "github.com/tilt-dev/tilt-apiserver/pkg/server/start"

	apiv1 "github.com/microsoft/dcp/api/v1"
	apiv2 "github.com/microsoft/dcp/api/v2"
	"github.com/microsoft/dcp/internal/dcpclient"
	"github.com/microsoft/dcp/internal/logs/containerlogs"
	"github.com/microsoft/dcp/internal/logs/stdiologs"
	"github.com/microsoft/dcp/internal/logs/v2resourcelogs"
	"github.com/microsoft/dcp/internal/networking"
	"github.com/microsoft/dcp/internal/notifications"
	"github.com/microsoft/dcp/internal/projectdebug"
	"github.com/microsoft/dcp/internal/telemetry/startupspans"
	"github.com/microsoft/dcp/internal/version"
	"github.com/microsoft/dcp/pkg/generated/openapi"
	"github.com/microsoft/dcp/pkg/kubeconfig"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/slices"
)

const (
	msgApiServerStartupFailed          = "API server could not be started"
	dataFolderPath                     = "data" // Not really used for in-memory storage, but needs to be consistent between CRDs.
	DCP_RESOURCE_WATCH_TIMEOUT_SECONDS = "DCP_RESOURCE_WATCH_TIMEOUT_SECONDS"
)

// Provides additional dependencies that the API server may need during its execution.
type ApiServerRunConfig struct {
	// RequestShutdown() is a function that can be called to indicate that the API server should shut down.
	// It should NOT be assumed that this is identical to the cancellation function for the API server run context.
	// The API server will be shut down by cancelling the run context, but that in general
	// happens asynchronously to the call to RequestShutdown().
	// It must not wait for API server shutdown, since it can be called from an active HTTP request.
	// Mandatory, must not be nil.
	RequestShutdown func(ApiServerResourceCleanup)

	// The NotificationSource for sending notifications to clients of the API server (such as the controllers process).
	// NotificationSource is optional.
	NotificationSource notifications.NotificationSource

	// CollectPerfTrace is a function that can be called to collect performance trace data.
	// The duration of the trace is controlled by the passed (cancellable) context.
	// CollectPerfTrace is optional.
	CollectPerfTrace func(context.Context, context.CancelFunc, logr.Logger) error
}

type ApiServer struct {
	name         string
	config       *kubeconfig.Kubeconfig
	logger       logr.Logger
	runCompleted bool
	builder      *tiltserverbuilder.Server
}

func NewApiServer(name string, config *kubeconfig.Kubeconfig, logger logr.Logger) *ApiServer {
	apiServer := &ApiServer{
		name:         name,
		config:       config,
		logger:       logger,
		runCompleted: false,
		builder:      tiltserverbuilder.NewServerBuilder(),
	}

	// The two constants below are just metadata for Swagger UI
	const openApiConfigrationName = "DCP"
	var openApiConfigurationVersion = version.Version().Version

	for _, o := range apiv1.PersistentTypes {
		apiServer.builder = apiServer.builder.WithResourceMemoryStorage(o, dataFolderPath)
	}
	for _, o := range apiv2.PersistentTypes {
		apiServer.builder = apiServer.builder.WithResourceMemoryStorage(o, dataFolderPath)
	}
	for _, o := range apiv1.AddtionalTypes {
		apiServer.builder = apiServer.builder.WithResource(o)
	}
	for _, o := range apiv2.AdditionalTypes {
		apiServer.builder = apiServer.builder.WithResource(o)
	}
	apiServer.builder = apiServer.builder.WithOpenAPIDefinitions(openApiConfigrationName, openApiConfigurationVersion, openapi.GetOpenAPIDefinitions)

	return apiServer
}

func (s *ApiServer) Name() string {
	return s.name
}

// Runs the API server. Canceling runCtx starts graceful shutdown and cancels long-running requests.
// The returned channel closes after finite requests finish or the server shutdown timeout elapses, and API storage,
// including debug sessions and their adapters, has been destroyed.
func (s *ApiServer) Run(runCtx context.Context, runConfig ApiServerRunConfig) (<-chan struct{}, error) {
	log := s.logger.WithName(s.name)

	log.Info("Starting API server...")

	if s.runCompleted {
		err := fmt.Errorf("API server has already been run")
		log.Error(err, msgApiServerStartupFailed)
		return nil, err
	}
	defer func() {
		s.runCompleted = true
	}()

	// Aspire-driven startup profiling: instrument the API server bring-up phases
	// so downstream profiling can attribute the gap between process spawn and
	// "kubeconfig readable" to specific costs (server options, OpenAPI/scheme
	// prep, kubeconfig save, listener start). All span names and attributes are
	// constants on the startupspans package; the helpers return no-op spans
	// when profiling is disabled, so this path has zero observable overhead in
	// the default case.

	_, optsSpan := startupspans.Begin(runCtx, startupspans.SpanApiServerComputeOptions)
	options, err := s.computeServerOptions(log)
	optsSpan.End()
	if err != nil {
		return nil, err
	}

	_, cfgSpan := startupspans.Begin(runCtx, startupspans.SpanApiServerBuildConfig)
	config, err := options.Config()
	cfgSpan.End()
	if err != nil {
		err = fmt.Errorf("unable to create API server configuration: %w", err)
		log.Error(err, msgApiServerStartupFailed)
		return nil, err
	}

	watchTimeout, watchTimeoutProvided := osutil.EnvVarIntVal(DCP_RESOURCE_WATCH_TIMEOUT_SECONDS)
	if watchTimeoutProvided && watchTimeout > 0 {
		// The K8s config option is called MinRequestTimeout, but it really only applies to watch requests.
		config.GenericConfig.MinRequestTimeout = watchTimeout
	}

	namespaceWatchClientConfig, namespaceWatchClientConfigErr := clientcmd.NewDefaultClientConfig(
		*s.config.Config,
		&clientcmd.ConfigOverrides{},
	).ClientConfig()
	if namespaceWatchClientConfigErr != nil {
		return nil, fmt.Errorf("create V2 Namespace watch client configuration: %w", namespaceWatchClientConfigErr)
	}
	dcpclient.ApplyDcpOptions(namespaceWatchClientConfig)

	handlerConfigErr := addDcpHttpHandlers(config, runCtx, namespaceWatchClientConfig, log)
	if handlerConfigErr != nil {
		return nil, handlerConfigErr
	}

	err = configureForLogServing(config, log)
	if err != nil {
		return nil, err
	}

	// Save the kubeconfig file so that clients can use it to connect to the API
	// server. This is the moment Aspire's `aspire.dcp.kubeconfig.file_wait_ms`
	// ends, so it is the single most useful span for diagnosing startup latency.
	_, saveSpan := startupspans.BeginApiServerKubeconfigSave(runCtx, s.config.Path())
	err = s.config.Save()
	saveSpan.End()
	if err != nil {
		return nil, err
	}

	log.V(1).Info("kubeconfig saved successfully")

	completedConfig := config.Complete()

	runServerCtx, runServerSpan := startupspans.Begin(runCtx, startupspans.SpanApiServerRunServer)
	stoppedCh, err := runServerFromCompletedConfig(completedConfig, runCtx, runConfig, log)
	if err == nil {
		// Emit the readiness event from inside the span context so it is attached to
		// run_server in the exported trace. Aspire consumers key off this event to
		// know the listener is up before they try to connect.
		startupspans.RecordApiServerReady(runServerCtx,
			options.ServingOptions.BindAddress.String(),
			options.ServingOptions.BindPort,
		)
	}
	runServerSpan.End()
	if err != nil {
		log.Error(err, "API server execution error")
		return nil, err
	}

	log.Info("API server started", "Address", options.ServingOptions.BindAddress.String(), "Port", options.ServingOptions.BindPort)

	return stoppedCh, nil
}

func (s *ApiServer) Dispose() error {
	var allErrors error
	apiv1.ResourceLogStreamers.Range(func(_ schema.GroupVersionResource, rls apiv1.ResourceLogStreamer) bool {
		allErrors = errors.Join(allErrors, rls.Dispose())
		return true // Continue iteration
	})
	apiv2.ResourceLogStreamers.Range(func(_ schema.GroupVersionResource, streamer apiv2.ResourceLogStreamer) bool {
		allErrors = errors.Join(allErrors, streamer.Dispose())
		return true
	})

	// Remove the kubeconfig file (best effort)
	_ = os.Remove(s.config.Path())

	return allErrors
}

func (s *ApiServer) computeServerOptions(log logr.Logger) (*tiltstart.TiltServerOptions, error) {
	options, err := s.builder.ToServerOptions()
	if err != nil {
		err = fmt.Errorf("unable to create API server options: %w", err)
		log.Error(err, msgApiServerStartupFailed)
		return nil, err
	}

	fs := pflag.NewFlagSet("DCP API server", pflag.ContinueOnError)
	fs.ParseErrorsWhitelist.UnknownFlags = true
	fs.AddGoFlagSet(flag.CommandLine) // Adds flags defined by standard K8s packages, which put them in flag.CommandLine flag set.
	err = fs.Parse(os.Args[1:])
	if err != nil {
		err = fmt.Errorf("invalid API server invocation options: %w", err)
		log.Error(err, msgApiServerStartupFailed)
		return nil, err
	}

	address, port, token, certificateData, err := s.config.GetData()
	if err != nil {
		err = fmt.Errorf("could not obtain address, port and security token information from Kubeconfig file: %w", err)
		log.Error(err, msgApiServerStartupFailed)
		return nil, err
	}

	options.ServingOptions.BindAddress = address

	configuredToken, _ := os.LookupEnv(kubeconfig.DCP_SECURE_TOKEN)
	if configuredToken != "" {
		// If a token was supplied, use it to secure the API server
		options.ServingOptions.BearerToken = configuredToken
	}

	// If --secure-port and/or DCP_SECURE_TOKEN were not specified, figure them out from Kubeconfig file
	havePort := networking.IsValidPort(options.ServingOptions.BindPort)
	haveToken := options.ServingOptions.BearerToken != ""
	if !havePort || !haveToken {
		if !havePort {
			options.ServingOptions.BindPort = port
		}

		if !haveToken {
			if token == "" || token == kubeconfig.PlaceholderToken {
				// If DCP_SECURE_TOKEN isn't provided, the kubeconfig needs to include one.
				return nil, fmt.Errorf("kubeconfig file is invalid; an auth token was expected, but no valid token was provided")
			}

			options.ServingOptions.BearerToken = token
		}
	}

	if certificateData != nil {
		cert := certificateData.CertChainPEM
		key := certificateData.ServerKeyPEM
		options.ServingOptions.ServerCert.GeneratedCert, err = dynamiccertificates.NewStaticCertKeyContent("DCP server certificate", cert, key)
		if err != nil {
			return nil, fmt.Errorf("unable to create static certificate: %w", err)
		}
		options.ServingOptions.ServerCert.PregeneratedCert = true
	}

	err = options.Validate(nil)
	if err != nil {
		err = fmt.Errorf("unable to validate API server options: %w", err)
		log.Error(err, msgApiServerStartupFailed)
		return nil, err
	}

	return options, nil
}

// Configures various API serving options so that requests for logs are handled correctly,
// including body and options serialization/deserialization and marking long requests
// as long-running, so they do not time out prematurely.
func configureForLogServing(config *tiltapiserver.Config, log logr.Logger) error {
	// The following is necessary for the API server to correctly deserialize log request parameters into LogOptions instance.
	// (the scheme in ExtraConfig contains DCP type definitions, including LogOptions).
	disableOpenApiForLogsSubresource(config.GenericConfig, apiv1.PersistentTypes)
	disableOpenApiForLogsSubresource(config.GenericConfig, apiv2.PersistentTypes)

	err := apiv1.RegisterLogOptionsConversions(config.ExtraConfig.Scheme)
	if err != nil {
		return err
	}
	if v2ConversionErr := apiv2.RegisterLogOptionsConversions(config.ExtraConfig.Scheme); v2ConversionErr != nil {
		return v2ConversionErr
	}
	config.ExtraConfig.ParameterCodec = apiruntime.NewParameterCodec(config.ExtraConfig.Scheme)

	config.GenericConfig.LongRunningFunc = kubeserverfilters.BasicLongRunningRequestCheck(
		sets.NewString("watch"),
		sets.NewString(apiv1.LogSubresourceName, apiv2.DebugSubresourceName),
	)

	apiv1.ResourceLogStreamers.Store(
		(&apiv1.Executable{}).GetGroupVersionResource(),
		stdiologs.LogStreamer(),
	)
	apiv1.ResourceLogStreamers.Store(
		(&apiv1.Container{}).GetGroupVersionResource(),
		containerlogs.NewLogStreamer(log.WithName("container-logstreamer")),
	)
	apiv1.ResourceLogStreamers.Store(
		(&apiv1.ContainerExec{}).GetGroupVersionResource(),
		stdiologs.LogStreamer(),
	)
	v2ResourceStreamer := v2resourcelogs.NewLogStreamer(log.WithName("v2-resource-logstreamer"))
	apiv2.ResourceLogStreamers.Store((&apiv2.LogicalContainer{}).GetGroupVersionResource(), v2ResourceStreamer)
	apiv2.ResourceLogStreamers.Store((&apiv2.PhysicalContainer{}).GetGroupVersionResource(), v2ResourceStreamer)
	apiv2.ResourceLogStreamers.Store((&apiv2.PhysicalContainerImage{}).GetGroupVersionResource(), v2ResourceStreamer)
	apiv2.ResourceLogStreamers.Store((&apiv2.LogicalContainerNetwork{}).GetGroupVersionResource(), v2ResourceStreamer)
	apiv2.ResourceLogStreamers.Store((&apiv2.LogicalContainerTunnelProxy{}).GetGroupVersionResource(), v2ResourceStreamer)
	apiv2.ResourceLogStreamers.Store((&apiv2.PhysicalContainerNetwork{}).GetGroupVersionResource(), v2ResourceStreamer)
	apiv2.ResourceLogStreamers.Store((&apiv2.PhysicalProcess{}).GetGroupVersionResource(), v2ResourceStreamer)
	apiv2.ResourceLogStreamers.Store((&apiv2.LogicalProcess{}).GetGroupVersionResource(), v2ResourceStreamer)
	apiv2.ResourceLogStreamers.Store((&apiv2.PhysicalContainerExec{}).GetGroupVersionResource(), v2ResourceStreamer)
	apiv2.ResourceLogStreamers.Store((&apiv2.LogicalContainerExec{}).GetGroupVersionResource(), v2ResourceStreamer)
	apiv2.ResourceLogStreamers.Store((&apiv2.ProjectProcess{}).GetGroupVersionResource(), v2ResourceStreamer)
	apiv2.ResourceLogStreamers.Store((&apiv2.ProjectContainer{}).GetGroupVersionResource(), v2ResourceStreamer)

	return nil
}

// By default the API server expects that subresources have a structure, but logs do not have any,
// they are just a stream of text. We need to tell the API server that OpenAPI definitions are not available for logs.
func disableOpenApiForLogsSubresource(config *kubeapiserver.RecommendedConfig, objects []tiltresource.Object) {
	objectsWithLogs := slices.Select(objects, func(o tiltresource.Object) bool {
		owgs, hasSubresource := o.(tiltresource.ObjectWithGenericSubResource)
		if !hasSubresource {
			return false
		}

		hasLogs := slices.Any(owgs.GenericSubResources(), func(sr tiltresource.GenericSubResource) bool {
			return sr.Name() == apiv1.LogSubresourceName
		})
		return hasLogs
	})

	for _, o := range objectsWithLogs {
		if config.OpenAPIConfig == nil {
			panic("OpenAPIConfig should be set at this point, did you forget to call github.com/tilt-dev/tilt-apiserver/pkg/server/builder.Server.WithOpenAPIDefinitions()?")
		}

		gvr := o.GetGroupVersionResource()
		config.OpenAPIConfig.IgnorePrefixes = append(config.OpenAPIConfig.IgnorePrefixes, fmt.Sprintf(
			"/apis/%s/%s/%s/%s", gvr.Group, gvr.Version, gvr.Resource, apiv1.LogSubresourceName,
		))
	}
}

func addDcpHttpHandlers(
	config *tiltapiserver.Config,
	ctx context.Context,
	namespaceWatchClientConfig *clientgorest.Config,
	log logr.Logger,
) error {
	originalChainBuilder := config.GenericConfig.BuildHandlerChainFunc
	namespaceLifecycleGate := newV2NamespaceLifecycleGate()
	if storageErr := disableV1CollectionDeletion(config); storageErr != nil {
		return storageErr
	}
	if storageErr := decorateV2NamespaceStorageProviders(config, namespaceLifecycleGate); storageErr != nil {
		return storageErr
	}
	if debugServingErr := projectdebug.Configure(config, ctx, log.WithName("ProjectDebug")); debugServingErr != nil {
		return debugServingErr
	}
	namespaceWatchSource, namespaceWatchSourceErr := newV2NamespaceWatchSource(namespaceWatchClientConfig)
	if namespaceWatchSourceErr != nil {
		return namespaceWatchSourceErr
	}
	config.GenericConfig.BuildHandlerChainFunc = func(handler http.Handler, c *kubeapiserver.Config) http.Handler {
		handler = withLongRunningRequestCancellation(handler, ctx, c.LongRunningFunc, log)
		handler = originalChainBuilder(handler, c)
		handler = withDcpContextValues(handler, ctx, log)
		return handler
	}

	hookErr := config.GenericConfig.AddPostStartHook(
		"watch-v2-namespace-finalization",
		func(hookContext kubeapiserver.PostStartHookContext) error {
			go runV2NamespaceLifecycleWatcher(
				hookContext,
				namespaceWatchSource,
				namespaceLifecycleGate,
				log.WithName("V2NamespaceLifecycleWatcher"),
				v2NamespaceWatcherRestartInterval,
				v2NamespaceWatcherRetryInterval,
			)
			return nil
		},
	)
	if hookErr != nil {
		return fmt.Errorf("register V2 Namespace lifecycle watcher: %w", hookErr)
	}
	return nil
}

func runServerFromCompletedConfig(
	config tiltapiserver.CompletedConfig,
	ctx context.Context,
	runConfig ApiServerRunConfig,
	log logr.Logger,
) (<-chan struct{}, error) {
	server, err := config.New()
	if err != nil {
		return nil, err
	}

	adminHandler := NewAdminHttpHandler(ctx, runConfig, log)
	server.GenericAPIServer.Handler.NonGoRestfulMux.HandlePrefix(AdminPathPrefix, adminHandler)

	server.GenericAPIServer.AddPostStartHookOrDie("start-tilt-server-informers", func(context kubeapiserver.PostStartHookContext) error {
		if config.GenericConfig.SharedInformerFactory != nil {
			config.GenericConfig.SharedInformerFactory.Start(context.Done())
		}
		return nil
	})

	prepared := server.GenericAPIServer.PrepareRun()
	serving := config.ExtraConfig.ServingInfo

	tlsConfig, err := tiltstart.TLSConfig(ctx, serving)
	if err != nil {
		return nil, err
	}

	stopCh := ctx.Done()
	httpStoppedCh, _, err := kubeapiserver.RunServer(&http.Server{
		Addr:           serving.Listener.Addr().String(),
		Handler:        prepared.Handler,
		MaxHeaderBytes: 1 << 20,
		TLSConfig:      tlsConfig,
	}, serving.Listener, prepared.ShutdownTimeout, stopCh)
	if err != nil {
		return nil, err
	}

	server.GenericAPIServer.RunPostStartHooks(ctx)

	stoppedCh := make(chan struct{})
	go func() {
		<-httpStoppedCh
		// Like GenericAPIServer.RunWithContext, destroy storage after serving stops; hijacked connections such as
		// debug sessions outlive HTTP shutdown and release their resources only when their storage is destroyed.
		server.GenericAPIServer.Destroy()
		close(stoppedCh)
	}()
	return stoppedCh, nil
}

func RequestApiServerShutdown(ctx context.Context, restClient *clientgorest.RESTClient) error {
	stopRequestData := ApiServerExecutionData{
		Status:                  ApiServerStopping,
		ShutdownResourceCleanup: ApiServerResourceCleanupNone,
	}
	bodyBytes, err := json.Marshal(stopRequestData)
	if err != nil {
		return fmt.Errorf("failed to serialize API server shutdown request: %w", err)
	}

	res := restClient.Patch(types.MergePatchType).
		RequestURI(AdminPathPrefix + ExecutionDocument).
		Body(bodyBytes).
		Do(ctx)
	if res.Error() != nil {
		return fmt.Errorf("API server shutdown request failed: %w", res.Error())
	}
	return nil
}
