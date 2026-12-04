//go:build !windows

/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package commands

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
)

var (
	sigpipeSignalHandlingOnce sync.Once
	sigpipeCh                 chan os.Signal

	startupSigpipeLock sync.Mutex
	startupSigpipeCh   chan os.Signal
)

// HandleSigpipeSignalsDuringStartup handles SIGPIPE until ApplyCommandSigpipeSignalHandling() is called for the executing
// command, so that writes to broken stdout or stderr pipes made before the command is known (for example, logger setup
// diagnostics) return EPIPE instead of terminating the process.
// Call it at the very beginning of main(), before anything is written to stdout or stderr.
func HandleSigpipeSignalsDuringStartup() {
	startupSigpipeLock.Lock()
	defer startupSigpipeLock.Unlock()

	if startupSigpipeCh != nil {
		return
	}

	// As with the lifetime handling channel, this channel is never read.
	startupSigpipeCh = make(chan os.Signal, 1)
	signal.Notify(startupSigpipeCh, syscall.SIGPIPE)
}

// stopHandlingSigpipeSignalsDuringStartup ends the SIGPIPE handling started by HandleSigpipeSignalsDuringStartup().
// Unless SIGPIPE is also handled for the process lifetime, this restores the default SIGPIPE behavior.
func stopHandlingSigpipeSignalsDuringStartup() {
	startupSigpipeLock.Lock()
	defer startupSigpipeLock.Unlock()

	if startupSigpipeCh != nil {
		signal.Stop(startupSigpipeCh)
	}
}

// handleSigpipeSignalsForProcessLifetime handles SIGPIPE for the rest of the process lifetime, converting
// broken-pipe writes to EPIPE. A notification handler (rather than SIG_IGN) is used so that processes
// started via exec keep the default SIGPIPE disposition.
func handleSigpipeSignalsForProcessLifetime() {
	sigpipeSignalHandlingOnce.Do(func() {
		// The channel is never read; registering it is what changes how the Go runtime handles SIGPIPE.
		// A size-1 buffer is sufficient when notifying for one signal (see os/signal.Notify documentation).
		sigpipeCh = make(chan os.Signal, 1)
		signal.Notify(sigpipeCh, syscall.SIGPIPE)
	})
}
