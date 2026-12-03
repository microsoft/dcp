/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package commands

import (
	"sync"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
)

// handleSigpipeSignalsAnnotation marks commands that handle SIGPIPE instead of being terminated
// when their stdout or stderr pipe is broken.
const handleSigpipeSignalsAnnotation = "dcp.microsoft.com/handle-sigpipe-signals"

var applyCommandSigpipeSignalHandlingOnce sync.Once

// HandleSigpipeSignals marks a command to handle SIGPIPE for the process lifetime, so writes to broken
// stdout or stderr pipes return EPIPE instead of terminating the process.
// Use it for commands that must complete cleanup after their owner (and the reader of their output) exits.
// Output written before the command starts executing (for example, logger setup diagnostics) is covered
// only if the program calls HandleSigpipeSignalsDuringStartup() at the beginning of main().
func HandleSigpipeSignals(cmd *cobra.Command) {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[handleSigpipeSignalsAnnotation] = "true"
}

// IsSigpipeSignalHandlingEnabled reports whether the command was marked with HandleSigpipeSignals.
func IsSigpipeSignalHandlingEnabled(cmd *cobra.Command) bool {
	return cmd != nil && cmd.Annotations[handleSigpipeSignalsAnnotation] == "true"
}

// ApplyCommandSigpipeSignalHandling ends the SIGPIPE handling started by HandleSigpipeSignalsDuringStartup()
// and applies the SIGPIPE handling of the executing command. Commands marked with HandleSigpipeSignals() handle SIGPIPE
// for the rest of the process lifetime. Other commands get the default behavior: they are terminated by SIGPIPE
// when they write to a broken stdout or stderr pipe.
// Only the first call has an effect. Call it when the command starts executing, and again after command execution
// returns, to also cover command lines that fail before the command starts executing.
func ApplyCommandSigpipeSignalHandling(cmd *cobra.Command) {
	applyCommandSigpipeSignalHandlingOnce.Do(func() {
		// Lifetime handling starts before startup handling ends, so that the default SIGPIPE behavior
		// never takes effect in between.
		if IsSigpipeSignalHandlingEnabled(cmd) {
			handleSigpipeSignalsForProcessLifetime()
		}
		stopHandlingSigpipeSignalsDuringStartup()
	})
}

// PrepareCommandExecution returns a root PersistentPreRun function that applies process-wide settings
// requested by the executing command, then logs program start information.
// Settings are applied before the command writes any output, so that the startup log line is already covered.
func PrepareCommandExecution(log logr.Logger, programStartMsg string) func(cmd *cobra.Command, args []string) {
	logVersion := LogVersion(log, programStartMsg)
	return func(cmd *cobra.Command, args []string) {
		ApplyCommandSigpipeSignalHandling(cmd)
		logVersion(cmd, args)
	}
}
