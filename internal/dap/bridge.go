/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package dap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/microsoft/dcp/pkg/concurrency"
	"github.com/microsoft/dcp/pkg/container"
)

// ErrShutdownRequested requests bounded protocol shutdown instead of immediate transport teardown.
var ErrShutdownRequested = errors.New("debug resource shutdown requested")

// Transport exchanges complete DAP messages with one reader and one serialized writer.
// Close must unblock pending reads and writes.
type Transport interface {
	ReadMessage() (Message, error)
	WriteMessage(Message) error
	Close() error
}

// Direction identifies a message's originating peer.
type Direction int

const (
	ClientToAdapter Direction = iota + 1
	AdapterToClient
)

type requestIdentity struct {
	original int64
	local    bool
}

// maxQueuedBytes allows eight maximum-sized DAP messages to wait for a slow peer before the session fails.
const maxQueuedBytes = 8 * MaxFramedMessageSize

// outputDrainTimeout bounds delivery of final messages once forwarding has ended.
const outputDrainTimeout = 2 * time.Second

// ErrQueueOverflow reports that messages waiting for a peer that stopped reading exceeded the queue bound.
var ErrQueueOverflow = errors.New("DAP messages queued for a stalled peer exceeded the size limit")
var errWriterClosed = errors.New("DAP message writer is closed")

type queuedMessage struct {
	message Message
	size    int
}

// messageWriter delivers messages to one peer in sequence order. Senders assign wire sequences and enqueue
// messages under the same lock, so queue order matches sequence order; a single writer goroutine (run) performs
// transport I/O without holding the lock.
type messageWriter struct {
	transport   Transport
	mu          sync.Mutex
	sequence    int64
	requests    map[int64]requestIdentity
	shutdown    bool
	queue       *container.RingBuffer[queuedMessage]
	queuedBytes int
	inputClosed bool
	failure     error
	pending     *concurrency.AutoResetEvent
}

func newMessageWriter(transport Transport) *messageWriter {
	return &messageWriter{
		transport: transport, requests: make(map[int64]requestIdentity),
		queue: container.NewRingBuffer[queuedMessage](), pending: concurrency.NewAutoResetEvent(false),
	}
}

// discardsRequests reports whether a forwarded disconnect has stopped request forwarding.
func (writer *messageWriter) discardsRequests() bool {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.shutdown
}

func (writer *messageWriter) send(message Message, local bool) error {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if writer.failure != nil {
		return writer.failure
	}
	if writer.inputClosed {
		return errWriterClosed
	}
	if message.text("type") == "request" {
		if writer.shutdown {
			return nil
		}
		command := message.text("command")
		if command == "cancel" {
			if cancelErr := writer.remapRequestID(message, "arguments", true); cancelErr != nil {
				return cancelErr
			}
		}
		if command == "disconnect" {
			if !local && len(message["arguments"]) != 0 {
				var arguments map[string]json.RawMessage
				if decodeErr := json.Unmarshal(message["arguments"], &arguments); decodeErr != nil {
					return fmt.Errorf("decode DAP disconnect arguments: %w", decodeErr)
				}
				if raw, present := arguments["terminateDebuggee"]; present {
					var terminate *bool
					if decodeErr := json.Unmarshal(raw, &terminate); decodeErr != nil {
						return fmt.Errorf("decode DAP disconnect terminateDebuggee: %w", decodeErr)
					}
					if terminate != nil && !*terminate {
						delete(arguments, "terminateDebuggee")
						encoded, encodeErr := json.Marshal(arguments)
						if encodeErr != nil {
							return fmt.Errorf("encode DAP disconnect arguments: %w", encodeErr)
						}
						message["arguments"] = encoded
					}
				}
			}
			writer.shutdown = true
		}
	}
	size := 0
	for field, value := range message {
		size += len(field) + len(value)
	}
	if writer.queuedBytes+size > maxQueuedBytes {
		return ErrQueueOverflow
	}
	if message.text("type") == "request" && len(writer.requests) >= 4096 {
		return fmt.Errorf("too many outstanding DAP requests")
	}
	writer.sequence++
	original := message.number("seq")
	message.setNumber("seq", writer.sequence)
	if message.text("type") == "request" {
		writer.requests[writer.sequence] = requestIdentity{original: original, local: local}
	}
	writer.queue.Push(queuedMessage{message: message, size: size})
	writer.queuedBytes += size
	writer.pending.Set()
	return nil
}

// closeInput stops accepting messages; run returns after writing those already queued.
func (writer *messageWriter) closeInput() {
	writer.mu.Lock()
	writer.inputClosed = true
	writer.mu.Unlock()
	writer.pending.Set()
}

// run writes queued messages in order until input is closed and the queue is empty, or a write fails.
// Closing the transport releases a blocked write.
func (writer *messageWriter) run() error {
	for {
		writer.mu.Lock()
		next, found := writer.queue.Pop()
		if found {
			writer.queuedBytes -= next.size
		}
		inputClosed := writer.inputClosed
		writer.mu.Unlock()
		if !found {
			if inputClosed {
				return nil
			}
			<-writer.pending.Wait()
			continue
		}
		if writeErr := writer.transport.WriteMessage(next.message); writeErr != nil {
			writer.mu.Lock()
			writer.failure = writeErr
			writer.queue = container.NewRingBuffer[queuedMessage]()
			writer.queuedBytes = 0
			writer.mu.Unlock()
			return writeErr
		}
	}
}

// remapRequestID requires the caller to hold writer.mu.
func (writer *messageWriter) remapRequestID(message Message, field string, toWire bool) error {
	if len(message[field]) == 0 {
		return nil
	}
	var properties map[string]json.RawMessage
	if decodeErr := json.Unmarshal(message[field], &properties); decodeErr != nil {
		return fmt.Errorf("decode DAP %s request reference: %w", field, decodeErr)
	}
	if raw, exists := properties["requestId"]; exists {
		var reference int64
		if decodeErr := json.Unmarshal(raw, &reference); decodeErr != nil {
			return fmt.Errorf("decode DAP %s requestId: %w", field, decodeErr)
		}
		if reference <= 0 {
			return fmt.Errorf("invalid DAP %s requestId", field)
		}
		mapped := int64(0)
		if toWire {
			for sequence, identity := range writer.requests {
				if !identity.local && identity.original == reference {
					mapped = sequence
					break
				}
			}
		} else if identity, found := writer.requests[reference]; found && !identity.local {
			mapped = identity.original
		}
		if mapped != 0 {
			properties["requestId"] = json.RawMessage(fmt.Sprint(mapped))
		} else {
			// Cancellation without a request is a no-op; progress can be unassociated.
			delete(properties, "requestId")
		}
		encoded, encodeErr := json.Marshal(properties)
		if encodeErr != nil {
			return fmt.Errorf("encode DAP %s request reference: %w", field, encodeErr)
		}
		message[field] = encoded
	}
	return nil
}

func (writer *messageWriter) remap(message Message) (bool, bool, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if message.text("type") == "event" && message.text("event") == "progressStart" {
		return true, false, writer.remapRequestID(message, "body", false)
	}
	if message.text("type") != "response" {
		return true, false, nil
	}
	wire := message.number("request_seq")
	identity, found := writer.requests[wire]
	delete(writer.requests, wire)
	if found {
		if identity.local {
			var success bool
			if decodeErr := json.Unmarshal(message["success"], &success); decodeErr != nil || !success {
				return false, true, fmt.Errorf("adapter rejected injected disconnect: %s", message.text("message"))
			}
			return false, true, nil
		}
		message.setNumber("request_seq", identity.original)
	}
	return true, found, nil
}

type bridgeEndpoint int

const (
	bridgeClient bridgeEndpoint = iota
	bridgeAdapter
)

type bridgeResult struct {
	endpoint    bridgeEndpoint
	err         error
	progressErr error
}

type bridgeSession struct {
	client, adapter        Transport
	toAdapter, toClient    *messageWriter
	tracker                *sessionTracker
	observe                func(Direction, Message) (func() error, error)
	admit                  func(Message) error
	results                chan bridgeResult
	disconnectAcknowledged atomic.Bool
	drainTimer             *time.Timer
	drainExpired           chan struct{}
	stopPublishing         chan struct{}
	// Completion of each worker goroutine, waited on individually so close can release peers in dependency order.
	clientReaderDone, adapterReaderDone, clientWriterDone, adapterWriterDone, publisherDone chan struct{}
}

// Bridge forwards DAP while preserving extension payloads and request correlation in both directions.
// Client disconnect requests omit explicit terminateDebuggee=false, leaving termination to adapter defaults.
// On ErrShutdownRequested it injects disconnect unless disconnect was already forwarded, allowing
// final messages to drain until adapter EOF or grace expiry. Other cancellation and client loss fail.
// Requests received after disconnect are discarded; responses and events continue draining without synthetic replies.
// Client closure after the adapter acknowledges a client disconnect completes normally; earlier client loss fails.
// Execution exit or upstream read completion starts a bounded final-output drain.
// It never synthesizes application exit or terminated events.
// Messages wait for a slow peer in a bounded per-peer queue; exceeding the bound fails the session.
// Observe runs before forwarding, after response correlation, and must be bounded and leave messages unchanged.
// A publication it returns is delivered in order by the session publisher, off the forwarding path.
// Private shutdown replies and uncorrelated responses are not observed.
// ObserveState receives serialized snapshots of the latest state after connection state or DAP milestones change;
// intermediate states may be coalesced.
// Admit, when set, runs for each client request before forwarding; a non-nil error is returned to the client as a
// failed response carrying the error message, the request is not forwarded, and the session continues.
func Bridge(ctx context.Context, client, adapter Transport, exited, readDone <-chan struct{}, grace time.Duration,
	observe func(Direction, Message) (func() error, error), observeState func(SessionState) error, admit func(Message) error,
) error {
	session := &bridgeSession{
		client: client, adapter: adapter,
		toAdapter: newMessageWriter(adapter), toClient: newMessageWriter(client),
		tracker: newSessionTracker(observeState), observe: observe, admit: admit,
		results: make(chan bridgeResult, 5), drainExpired: make(chan struct{}), stopPublishing: make(chan struct{}),
		clientReaderDone: make(chan struct{}), adapterReaderDone: make(chan struct{}),
		clientWriterDone: make(chan struct{}), adapterWriterDone: make(chan struct{}), publisherDone: make(chan struct{}),
	}
	session.start()
	runErr := session.run(ctx, exited, readDone, grace)
	return errors.Join(runErr, session.close())
}

func (session *bridgeSession) start() {
	go func() {
		defer close(session.publisherDone)
		if publishErr := session.tracker.runPublisher(session.stopPublishing); publishErr != nil {
			session.results <- bridgeResult{endpoint: bridgeClient, progressErr: publishErr}
		}
	}()
	go func() {
		defer close(session.adapterWriterDone)
		if writeErr := session.toAdapter.run(); writeErr != nil {
			session.results <- bridgeResult{endpoint: bridgeAdapter, err: writeErr, progressErr: session.tracker.disconnect(false, writeErr.Error())}
		}
	}()
	go func() {
		defer close(session.clientWriterDone)
		if writeErr := session.toClient.run(); writeErr != nil {
			session.results <- bridgeResult{endpoint: bridgeClient, err: writeErr, progressErr: session.tracker.disconnect(true, writeErr.Error())}
		}
	}()
	go func() {
		defer close(session.clientReaderDone)
		session.results <- session.forwardClientToAdapter()
	}()
	go func() {
		defer close(session.adapterReaderDone)
		session.results <- session.forwardAdapterToClient()
	}()
}

func (session *bridgeSession) run(ctx context.Context, exited, readDone <-chan struct{}, grace time.Duration) error {
	if connectedErr := session.tracker.update(func(state *SessionState) error {
		state.Phase, state.StreamsConnected = ConnectionConnected, true
		return nil
	}); connectedErr != nil {
		return connectedErr
	}
	shutdownRequested, forwardingErr := session.forwardUntilShutdown(ctx, exited, readDone)
	if forwardingErr != nil || !shutdownRequested {
		return forwardingErr
	}
	return session.disconnectAndDrain(ctx, grace)
}

// observeMessage runs the observation callback and queues any publication it returns.
func (session *bridgeSession) observeMessage(direction Direction, message Message) error {
	if session.observe == nil {
		return nil
	}
	publication, observationErr := session.observe(direction, message)
	if observationErr != nil {
		return observationErr
	}
	if publication != nil {
		session.tracker.enqueuePublication(publication)
	}
	return nil
}

func (session *bridgeSession) forwardClientToAdapter() bridgeResult {
	for {
		message, readErr := session.client.ReadMessage()
		if readErr != nil {
			return bridgeResult{endpoint: bridgeClient, err: readErr, progressErr: session.tracker.disconnect(true, readErr.Error())}
		}
		forward, matched, remapErr := session.toClient.remap(message)
		if remapErr != nil {
			return bridgeResult{endpoint: bridgeClient, err: remapErr}
		}
		if !forward {
			continue
		}
		if message.text("type") == "request" && session.toAdapter.discardsRequests() {
			// After disconnect the adapter accepts no further requests, so a dropped request is neither admitted,
			// tracked nor observed.
			continue
		}
		if session.admit != nil && message.text("type") == "request" {
			if rejection := session.admit(message); rejection != nil {
				if rejectErr := session.rejectClientRequest(message, rejection); rejectErr != nil {
					return *rejectErr
				}
				continue
			}
		}
		if message.text("type") != "response" || matched {
			if progressErr := session.tracker.message(ClientToAdapter, message); progressErr != nil {
				return bridgeResult{endpoint: bridgeClient, progressErr: progressErr}
			}
			if observationErr := session.observeMessage(ClientToAdapter, message); observationErr != nil {
				return bridgeResult{endpoint: bridgeClient, err: observationErr}
			}
		}
		if writeErr := session.toAdapter.send(message, false); writeErr != nil {
			return bridgeResult{endpoint: bridgeAdapter, err: writeErr, progressErr: session.tracker.disconnect(false, writeErr.Error())}
		}
	}
}

// rejectClientRequest records the rejection of a request refused by admission, without tracking the request itself,
// and answers it with a failed response, returning a result only when the session can no longer continue.
func (session *bridgeSession) rejectClientRequest(request Message, rejection error) *bridgeResult {
	command := request.text("command")
	if progressErr := session.tracker.update(func(state *SessionState) error {
		state.Message = fmt.Sprintf("Rejected %s: %s", command, rejection.Error())
		return nil
	}); progressErr != nil {
		return &bridgeResult{endpoint: bridgeClient, progressErr: progressErr}
	}
	encodedCommand, commandErr := json.Marshal(command)
	encodedMessage, messageErr := json.Marshal(rejection.Error())
	if encodeErr := errors.Join(commandErr, messageErr); encodeErr != nil {
		return &bridgeResult{endpoint: bridgeClient, err: fmt.Errorf("encode DAP rejection response: %w", encodeErr)}
	}
	response := Message{
		"type": json.RawMessage(`"response"`), "command": encodedCommand,
		"success": json.RawMessage("false"), "message": encodedMessage,
	}
	response.setNumber("request_seq", request.number("seq"))
	if writeErr := session.toClient.send(response, false); writeErr != nil {
		return &bridgeResult{endpoint: bridgeClient, err: writeErr, progressErr: session.tracker.disconnect(true, writeErr.Error())}
	}
	return nil
}

func (session *bridgeSession) forwardAdapterToClient() bridgeResult {
	for {
		message, readErr := session.adapter.ReadMessage()
		if readErr != nil {
			return bridgeResult{endpoint: bridgeAdapter, err: readErr, progressErr: session.tracker.disconnect(false, readErr.Error())}
		}
		forward, matched, remapErr := session.toAdapter.remap(message)
		if remapErr != nil {
			return bridgeResult{endpoint: bridgeAdapter, err: remapErr}
		}
		if !forward {
			if matched {
				// Only a successful response to DCP's private disconnect is consumed without forwarding.
				session.disconnectAcknowledged.Store(true)
			}
			continue
		}
		if message.text("type") != "response" || matched {
			if progressErr := session.tracker.message(AdapterToClient, message); progressErr != nil {
				return bridgeResult{endpoint: bridgeAdapter, progressErr: progressErr}
			}
			if observationErr := session.observeMessage(AdapterToClient, message); observationErr != nil {
				return bridgeResult{endpoint: bridgeAdapter, err: observationErr}
			}
		}
		if matched && message.text("type") == "response" && message.text("command") == "disconnect" {
			var success bool
			// Publish before forwarding so immediate client closure cannot race the acknowledgement.
			session.disconnectAcknowledged.Store(json.Unmarshal(message["success"], &success) == nil && success)
		}
		if writeErr := session.toClient.send(message, false); writeErr != nil {
			return bridgeResult{endpoint: bridgeClient, err: writeErr, progressErr: session.tracker.disconnect(true, writeErr.Error())}
		}
	}
}

func (session *bridgeSession) forwardingResult(completed bridgeResult) error {
	if completed.progressErr != nil {
		return errors.Join(completed.err, completed.progressErr)
	}
	if errors.Is(completed.err, ErrQueueOverflow) {
		return completed.err
	}
	if completed.endpoint == bridgeClient {
		if session.disconnectAcknowledged.Load() {
			return nil
		}
		return fmt.Errorf("debug client disconnected: %w", completed.err)
	}
	if errors.Is(completed.err, io.EOF) {
		return nil
	}
	return fmt.Errorf("debug adapter transport failed: %w", completed.err)
}

// forwardUntilShutdown distinguishes protocol shutdown requests from completed or failed forwarding.
func (session *bridgeSession) forwardUntilShutdown(ctx context.Context, exited, readDone <-chan struct{}) (bool, error) {
	done := ctx.Done()
	for {
		select {
		case completed := <-session.results:
			select {
			case <-session.drainExpired:
				return false, fmt.Errorf("debug adapter output drain timed out")
			default:
			}
			return false, session.forwardingResult(completed)
		case <-session.drainExpired:
			return false, fmt.Errorf("debug adapter output drain timed out")
		case <-exited:
			if terminationErr := session.tracker.update(func(state *SessionState) error {
				state.AdapterTerminating = true
				if state.Phase != ConnectionDisconnected {
					state.Phase = ConnectionTerminating
				}
				return nil
			}); terminationErr != nil {
				return false, terminationErr
			}
			exited, readDone = nil, nil
			session.startOutputDrain()
		case <-readDone:
			if disconnectedErr := session.tracker.disconnect(false, "Adapter output stream ended."); disconnectedErr != nil {
				return false, disconnectedErr
			}
			exited, readDone = nil, nil
			session.startOutputDrain()
		case <-done:
			if terminationErr := session.tracker.update(func(state *SessionState) error {
				state.ResourceTerminating = true
				if state.Phase != ConnectionDisconnected {
					state.Phase = ConnectionTerminating
				}
				return nil
			}); terminationErr != nil {
				return false, errors.Join(context.Cause(ctx), terminationErr)
			}
			if !errors.Is(context.Cause(ctx), ErrShutdownRequested) {
				return false, context.Cause(ctx)
			}
			if session.drainTimer != nil {
				// The adapter has already ended; the bounded output drain delivers its final events instead of disconnect.
				done = nil
				continue
			}
			return true, nil
		}
	}
}

func (session *bridgeSession) startOutputDrain() {
	session.drainTimer = time.AfterFunc(outputDrainTimeout, func() {
		close(session.drainExpired)
		_ = session.client.Close()
		_ = session.adapter.Close()
	})
}

func (session *bridgeSession) disconnectAndDrain(ctx context.Context, grace time.Duration) error {
	// Closing on expiry also releases a writer blocked behind backpressure.
	graceCtx, graceCancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer graceCancel()
	stopExpiry := context.AfterFunc(graceCtx, func() { _ = session.client.Close(); _ = session.adapter.Close() })
	defer stopExpiry()
	if sendErr := session.toAdapter.send(Message{
		"seq": json.RawMessage("1"), "type": json.RawMessage(`"request"`),
		"command": json.RawMessage(`"disconnect"`), "arguments": json.RawMessage(`{}`),
	}, true); sendErr != nil {
		return fmt.Errorf("send debug disconnect: %w", sendErr)
	}
	select {
	case completed := <-session.results:
		if graceCtx.Err() != nil {
			return fmt.Errorf("debug graceful shutdown timed out")
		}
		return session.forwardingResult(completed)
	case <-graceCtx.Done():
		return fmt.Errorf("debug graceful shutdown timed out")
	}
}

// close stops forwarding in dependency order: the adapter side stops first, messages already queued for the client
// are delivered within the output drain bound, and only then is the client stream closed.
func (session *bridgeSession) close() error {
	if session.drainTimer != nil {
		session.drainTimer.Stop()
	}
	_ = session.adapter.Close()
	<-session.adapterReaderDone
	var drainErr error
	var flushExpired atomic.Bool
	flushExpiry := time.AfterFunc(outputDrainTimeout, func() {
		flushExpired.Store(true)
		_ = session.client.Close()
	})
	session.toClient.closeInput()
	<-session.clientWriterDone
	flushExpiry.Stop()
	if flushExpired.Load() {
		drainErr = fmt.Errorf("debug adapter output drain timed out")
	}
	_ = session.client.Close()
	<-session.clientReaderDone
	session.toAdapter.closeInput()
	<-session.adapterWriterDone
	close(session.stopPublishing)
	<-session.publisherDone
	return errors.Join(drainErr, session.tracker.disconnect(true, "Stream closed by bridge."),
		session.tracker.disconnect(false, "Stream closed by bridge."),
		session.tracker.publishPending())
}
