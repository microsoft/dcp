/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package containers

import (
	"context"
	"errors"
	"fmt"

	"github.com/microsoft/dcp/internal/pubsub"
	"github.com/microsoft/dcp/internal/termpty"
)

// unsupportedOperationError reports an operation that the test container orchestrator socket does not serve.
func unsupportedOperationError(operation string) error {
	return fmt.Errorf("%s is not supported by the test container orchestrator client: %w", operation, errors.ErrUnsupported)
}

func (c *TestContainerOrchestratorClient) Name() string {
	return "test"
}

func (c *TestContainerOrchestratorClient) ContainerHost() string {
	return ""
}

func (c *TestContainerOrchestratorClient) EnsureBackgroundStatusUpdates(_ context.Context) {
}

func (c *TestContainerOrchestratorClient) CheckStatus(_ context.Context, _ CachedRuntimeStatusUsage) ContainerRuntimeStatus {
	return ContainerRuntimeStatus{
		Error: unsupportedOperationError("CheckStatus").Error(),
	}
}

func (c *TestContainerOrchestratorClient) GetDiagnostics(_ context.Context) (ContainerDiagnostics, error) {
	return ContainerDiagnostics{}, unsupportedOperationError("GetDiagnostics")
}

func (c *TestContainerOrchestratorClient) CreateContainer(_ context.Context, _ CreateContainerOptions) (string, error) {
	return "", unsupportedOperationError("CreateContainer")
}

func (c *TestContainerOrchestratorClient) StartContainers(_ context.Context, _ StartContainersOptions) ([]string, error) {
	return nil, unsupportedOperationError("StartContainers")
}

func (c *TestContainerOrchestratorClient) RunContainer(_ context.Context, _ RunContainerOptions) (string, error) {
	return "", unsupportedOperationError("RunContainer")
}

func (c *TestContainerOrchestratorClient) StartAttachedContainer(_ context.Context, _ StartAttachedContainerOptions) (<-chan int32, error) {
	return nil, unsupportedOperationError("StartAttachedContainer")
}

func (c *TestContainerOrchestratorClient) ListContainers(_ context.Context, _ ListContainersOptions) ([]ListedContainer, error) {
	return nil, unsupportedOperationError("ListContainers")
}

func (c *TestContainerOrchestratorClient) ExecContainer(_ context.Context, _ ExecContainerOptions) (<-chan int32, error) {
	return nil, unsupportedOperationError("ExecContainer")
}

func (c *TestContainerOrchestratorClient) AttachContainer(_ context.Context, _ AttachContainerOptions) (*termpty.PseudoTerminalProcess, error) {
	return nil, unsupportedOperationError("AttachContainer")
}

func (c *TestContainerOrchestratorClient) CreateFiles(_ context.Context, _ CreateFilesOptions) error {
	return unsupportedOperationError("CreateFiles")
}

func (c *TestContainerOrchestratorClient) CopyFiles(_ context.Context, options CopyFilesOptions) error {
	if options.Archive != nil {
		_ = options.Archive.Close()
	}
	return unsupportedOperationError("CopyFiles")
}

func (c *TestContainerOrchestratorClient) ApplyImageLayers(_ context.Context, _ ApplyImageLayersOptions) (string, error) {
	return "", unsupportedOperationError("ApplyImageLayers")
}

func (c *TestContainerOrchestratorClient) WatchContainers(_ chan<- EventMessage) (*pubsub.Subscription[EventMessage], error) {
	return nil, unsupportedOperationError("WatchContainers")
}

func (c *TestContainerOrchestratorClient) CreateVolume(_ context.Context, _ CreateVolumeOptions) error {
	return unsupportedOperationError("CreateVolume")
}

func (c *TestContainerOrchestratorClient) InspectVolumes(_ context.Context, _ InspectVolumesOptions) ([]InspectedVolume, error) {
	return nil, unsupportedOperationError("InspectVolumes")
}

func (c *TestContainerOrchestratorClient) ListVolumes(_ context.Context, _ ListVolumesOptions) ([]ListedVolume, error) {
	return nil, unsupportedOperationError("ListVolumes")
}

func (c *TestContainerOrchestratorClient) RemoveVolumes(_ context.Context, _ RemoveVolumesOptions) ([]string, error) {
	return nil, unsupportedOperationError("RemoveVolumes")
}

func (c *TestContainerOrchestratorClient) InspectImages(_ context.Context, _ InspectImagesOptions) ([]InspectedImage, error) {
	return nil, unsupportedOperationError("InspectImages")
}

func (c *TestContainerOrchestratorClient) BuildImage(_ context.Context, _ BuildImageOptions) error {
	return unsupportedOperationError("BuildImage")
}

func (c *TestContainerOrchestratorClient) PullImage(_ context.Context, _ PullImageOptions) (string, error) {
	return "", unsupportedOperationError("PullImage")
}

func (c *TestContainerOrchestratorClient) RemoveImages(_ context.Context, _ RemoveImagesOptions) ([]string, error) {
	return nil, unsupportedOperationError("RemoveImages")
}

func (c *TestContainerOrchestratorClient) CreateNetwork(_ context.Context, _ CreateNetworkOptions) (string, error) {
	return "", unsupportedOperationError("CreateNetwork")
}

func (c *TestContainerOrchestratorClient) RemoveNetworks(_ context.Context, _ RemoveNetworksOptions) ([]string, error) {
	return nil, unsupportedOperationError("RemoveNetworks")
}

func (c *TestContainerOrchestratorClient) InspectNetworks(_ context.Context, _ InspectNetworksOptions) ([]InspectedNetwork, error) {
	return nil, unsupportedOperationError("InspectNetworks")
}

func (c *TestContainerOrchestratorClient) ConnectNetwork(_ context.Context, _ ConnectNetworkOptions) error {
	return unsupportedOperationError("ConnectNetwork")
}

func (c *TestContainerOrchestratorClient) DisconnectNetwork(_ context.Context, _ DisconnectNetworkOptions) error {
	return unsupportedOperationError("DisconnectNetwork")
}

func (c *TestContainerOrchestratorClient) ListNetworks(_ context.Context, _ ListNetworksOptions) ([]ListedNetwork, error) {
	return nil, unsupportedOperationError("ListNetworks")
}

func (c *TestContainerOrchestratorClient) WatchNetworks(_ chan<- EventMessage) (*pubsub.Subscription[EventMessage], error) {
	return nil, unsupportedOperationError("WatchNetworks")
}

func (c *TestContainerOrchestratorClient) DefaultNetworkName() string {
	return ""
}

func (c *TestContainerOrchestratorClient) IsBuiltInNetwork(_ string) bool {
	return false
}

var _ ContainerOrchestrator = (*TestContainerOrchestratorClient)(nil)
