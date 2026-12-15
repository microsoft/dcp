/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package dap

import (
	"encoding/json"
	"fmt"
	"math"
	"sync"

	"github.com/microsoft/dcp/pkg/concurrency"
	"github.com/microsoft/dcp/pkg/process"
)

type ConnectionPhase int

const (
	ConnectionConnected ConnectionPhase = iota + 1
	ConnectionTerminating
	ConnectionDisconnected
)

// SessionState records bridge connection state and latched protocol observations.
// ObserveState callbacks receive immutable snapshots; correlation remains internal to the message writers.
type SessionState struct {
	Phase                    ConnectionPhase
	StreamsConnected         bool
	InitializeRequested      bool
	LaunchRequested          bool
	LaunchSucceeded          bool
	AttachRequested          bool
	AttachSucceeded          bool
	AdapterInitialized       bool
	ProcessReported          bool
	ClientTerminating        bool
	AdapterTerminating       bool
	ResourceTerminating      bool
	DebuggeeExited           bool
	DebuggeeExitCode         *int32
	ClientDisconnected       bool
	AdapterDisconnected      bool
	ClientDisconnectMessage  string
	AdapterDisconnectMessage string
	Message                  string
}

// sessionTracker records session state for forwarding goroutines and publishes it from a single publisher
// goroutine, so forwarding never waits on status writes. State snapshots coalesce to the latest state,
// while observation publications are delivered in the order they were queued.
type sessionTracker struct {
	mu           sync.Mutex
	state        SessionState
	stateChanged bool
	publications []func() error
	pending      *concurrency.AutoResetEvent
	publish      func(SessionState) error
}

func newSessionTracker(publish func(SessionState) error) *sessionTracker {
	return &sessionTracker{pending: concurrency.NewAutoResetEvent(false), publish: publish}
}

func (tracker *sessionTracker) update(change func(*SessionState) error) error {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	previous := tracker.state
	if updateErr := change(&tracker.state); updateErr != nil {
		return updateErr
	}
	if tracker.state != previous {
		tracker.stateChanged = true
		tracker.pending.Set()
	}
	return nil
}

// enqueuePublication queues an observation publication for the publisher goroutine.
func (tracker *sessionTracker) enqueuePublication(publication func() error) {
	tracker.mu.Lock()
	tracker.publications = append(tracker.publications, publication)
	tracker.mu.Unlock()
	tracker.pending.Set()
}

// publishPending delivers queued observation publications in order, followed by the latest state snapshot.
func (tracker *sessionTracker) publishPending() error {
	tracker.mu.Lock()
	publications := tracker.publications
	tracker.publications = nil
	stateChanged := tracker.stateChanged
	tracker.stateChanged = false
	snapshot := tracker.state
	tracker.mu.Unlock()
	for _, publication := range publications {
		if publicationErr := publication(); publicationErr != nil {
			return publicationErr
		}
	}
	if !stateChanged || tracker.publish == nil {
		return nil
	}
	if snapshot.DebuggeeExitCode != nil {
		code := *snapshot.DebuggeeExitCode
		snapshot.DebuggeeExitCode = &code
	}
	return tracker.publish(snapshot)
}

// runPublisher publishes pending changes until stop is closed or a publication fails.
// Changes made after stop are published by a final publishPending call.
func (tracker *sessionTracker) runPublisher(stop <-chan struct{}) error {
	for {
		select {
		case <-tracker.pending.Wait():
			if publishErr := tracker.publishPending(); publishErr != nil {
				return publishErr
			}
		case <-stop:
			return nil
		}
	}
}

func (tracker *sessionTracker) message(direction Direction, message Message) error {
	return tracker.update(func(state *SessionState) error {
		kind, command := message.text("type"), message.text("command")
		if kind == "request" {
			if direction == ClientToAdapter {
				switch command {
				case "initialize":
					state.InitializeRequested = true
					state.Message = ""
				case "launch":
					state.LaunchRequested = true
					state.Message = ""
				case "attach":
					state.AttachRequested = true
					state.Message = ""
				}
			}
			if command == "terminate" || command == "disconnect" {
				if direction == ClientToAdapter {
					state.ClientTerminating = true
				} else {
					state.AdapterTerminating = true
				}
				if state.Phase != ConnectionDisconnected {
					state.Phase = ConnectionTerminating
				}
			}
		}
		if direction != AdapterToClient {
			return nil
		}
		if kind == "response" && (command == "initialize" || command == "launch" || command == "attach") {
			var success bool
			if decodeErr := json.Unmarshal(message["success"], &success); decodeErr != nil {
				return fmt.Errorf("decode DAP response success: %w", decodeErr)
			}
			if success && command == "launch" {
				state.LaunchSucceeded = true
			}
			if success && command == "attach" {
				state.AttachSucceeded = true
			}
			if !success {
				var diagnostic string
				if raw, present := message["message"]; present {
					if decodeErr := json.Unmarshal(raw, &diagnostic); decodeErr != nil {
						return fmt.Errorf("decode DAP response message: %w", decodeErr)
					}
				}
				state.Message = fmt.Sprintf("Adapter rejected %s: %s", command, diagnostic)
			}
		}
		if kind == "event" {
			switch message.text("event") {
			case "initialized":
				state.AdapterInitialized = true
			case "process":
				state.ProcessReported = true
			case "terminated":
				state.AdapterTerminating = true
				if state.Phase != ConnectionDisconnected {
					state.Phase = ConnectionTerminating
				}
			case "exited":
				var body struct {
					ExitCode *int64 `json:"exitCode"`
				}
				exitCode := process.UnknownExitCode
				if decodeErr := json.Unmarshal(message["body"], &body); decodeErr == nil && body.ExitCode != nil &&
					*body.ExitCode >= math.MinInt32 && *body.ExitCode <= math.MaxUint32 {
					// Windows reports unsigned exit codes such as 0xC0000005; the status keeps their 32-bit pattern.
					exitCode = int32(uint32(*body.ExitCode))
				}
				if !state.DebuggeeExited {
					state.DebuggeeExited, state.DebuggeeExitCode = true, &exitCode
				}
			}
		}
		return nil
	})
}

func (tracker *sessionTracker) disconnect(client bool, cause string) error {
	return tracker.update(func(state *SessionState) error {
		state.Phase = ConnectionDisconnected
		if client && !state.ClientDisconnected {
			state.ClientDisconnected, state.ClientDisconnectMessage = true, cause
		} else if !client && !state.AdapterDisconnected {
			state.AdapterDisconnected, state.AdapterDisconnectMessage = true, cause
		}
		return nil
	})
}
