/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package flags

import (
	"context"
	"fmt"
	"os"

	"github.com/go-logr/logr"
	"github.com/spf13/pflag"

	"github.com/microsoft/dcp/internal/containers"
)

const TestContainerOrchestratorSocketFlagName = "test-container-orchestrator-socket"

type TestContainerOrchestratorSocketFlagValue struct {
	SocketFilePath string
}

var testContainerOrchestratorSocketFlagValue *TestContainerOrchestratorSocketFlagValue = nil

func EnsureTestContainerOrchestratorSocketFlag(flags *pflag.FlagSet) {
	flags.Var(testContainerOrchestratorSocketFlagValue, TestContainerOrchestratorSocketFlagName, "Used to specify the path of the Unix domain socket file for the test container orchestrator.")
	_ = flags.MarkHidden(TestContainerOrchestratorSocketFlagName)
}

func (sfv *TestContainerOrchestratorSocketFlagValue) Set(val string) error {
	// If the value does not point to a valid file, that is an error
	file, err := os.Stat(val)
	if err != nil {
		return fmt.Errorf("invalid test container orchestrator socket file path: %s", err)
	}
	if file.IsDir() {
		return fmt.Errorf("test container orchestrator socket path '%s' is a directory", val)
	}

	testContainerOrchestratorSocketFlagValue = &TestContainerOrchestratorSocketFlagValue{
		SocketFilePath: val,
	}
	return nil
}

func (sfv *TestContainerOrchestratorSocketFlagValue) String() string {
	if sfv == nil {
		return ""
	} else {
		return sfv.SocketFilePath
	}
}

func (sfv *TestContainerOrchestratorSocketFlagValue) Type() string {
	return TestContainerOrchestratorSocketFlagName
}

// TryGetRemoteContainerOrchestrator returns a container orchestrator connected to the test container orchestrator socket,
// or nil if the socket was not specified. The socket serves only RemoteContainerOrchestrator operations;
// other operations return an error that wraps errors.ErrUnsupported.
func TryGetRemoteContainerOrchestrator(lifetimeCtx context.Context, log logr.Logger) containers.ContainerOrchestrator {
	socketFilePath := testContainerOrchestratorSocketFlagValue.String()
	if socketFilePath == "" {
		return nil
	}

	return containers.NewTestContainerOrchestratorClient(lifetimeCtx, log, socketFilePath)
}

// GetTestContainerOrchestratorSocketInvocationFlag returns the arguments that pass the test container orchestrator socket
// to a child DCP command, or nil if the socket was not specified.
func GetTestContainerOrchestratorSocketInvocationFlag() []string {
	socketFilePath := testContainerOrchestratorSocketFlagValue.String()
	if socketFilePath == "" {
		return nil
	}

	return []string{"--" + TestContainerOrchestratorSocketFlagName, socketFilePath}
}
