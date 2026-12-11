/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package dap

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/microsoft/dcp/pkg/process"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that Bridge publishes connected, DAP milestone, debuggee-exit and endpoint-disconnection
// observations directly from real forwarding, without confusing debuggee exit with stream closure.
func TestBridgePublishesSessionObservations(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	clientPeer, clientBridge := net.Pipe()
	adapterPeer, adapterBridge := net.Pipe()
	for _, connection := range []net.Conn{clientPeer, clientBridge, adapterPeer, adapterBridge} {
		defer connection.Close()
		if deadline, present := ctx.Deadline(); present {
			require.NoError(t, connection.SetDeadline(deadline))
		}
	}
	client := &testTransport{Conn: clientPeer, reader: bufio.NewReader(clientPeer)}
	adapter := &testTransport{Conn: adapterPeer, reader: bufio.NewReader(adapterPeer)}
	var snapshots []SessionState
	done := make(chan error, 1)
	go func() {
		done <- Bridge(ctx,
			&testTransport{Conn: clientBridge, reader: bufio.NewReader(clientBridge)},
			&testTransport{Conn: adapterBridge, reader: bufio.NewReader(adapterBridge)}, nil, nil, time.Second, nil,
			func(state SessionState) error {
				snapshots = append(snapshots, state)
				return nil
			}, nil)
	}()
	require.NoError(t, client.WriteMessage(testRequest(1, "initialize")))
	initialize, readErr := adapter.ReadMessage()
	require.NoError(t, readErr)
	require.NoError(t, adapter.WriteMessage(testResponse(1, initialize.number("seq"), "initialize")))
	_, responseErr := client.ReadMessage()
	require.NoError(t, responseErr)
	for sequence, event := range []string{"initialized", "process", "exited"} {
		message := Message{"seq": json.RawMessage("1"), "type": json.RawMessage(`"event"`),
			"event": json.RawMessage(`"` + event + `"`)}
		message.setNumber("seq", int64(sequence+2))
		if event == "exited" {
			message["body"] = json.RawMessage(`{"exitCode":7}`)
		}
		require.NoError(t, adapter.WriteMessage(message))
		_, eventErr := client.ReadMessage()
		require.NoError(t, eventErr)
	}
	require.NoError(t, client.WriteMessage(testRequest(2, "disconnect")))
	disconnect, disconnectErr := adapter.ReadMessage()
	require.NoError(t, disconnectErr)
	require.NoError(t, adapter.WriteMessage(testResponse(5, disconnect.number("seq"), "disconnect")))
	_, acknowledgedErr := client.ReadMessage()
	require.NoError(t, acknowledgedErr)
	require.NoError(t, client.Close())
	select {
	case completionErr := <-done:
		require.NoError(t, completionErr)
	case <-ctx.Done():
		t.Fatal("bridge did not complete after client disconnect")
	}
	require.True(t, snapshots[0].StreamsConnected)
	last := snapshots[len(snapshots)-1]
	require.True(t, last.InitializeRequested)
	require.True(t, last.AdapterInitialized)
	require.True(t, last.ProcessReported)
	require.True(t, last.DebuggeeExited)
	require.EqualValues(t, 7, *last.DebuggeeExitCode)
	require.True(t, last.ClientTerminating)
	require.True(t, last.ClientDisconnected)
	require.True(t, last.AdapterDisconnected)
	require.Equal(t, ConnectionDisconnected, last.Phase)
	for _, snapshot := range snapshots {
		if snapshot.DebuggeeExited && !snapshot.ClientTerminating && !snapshot.ClientDisconnected {
			require.Equal(t, ConnectionConnected, snapshot.Phase)
		}
	}
}

// Verifies that sessionTracker latches independently ordered DAP milestones, including only a successful
// launch or attach response, without request history, preserves debuggee exit separately, does not reopen a terminating or
// disconnected stream, and publishes only when the state changed.
func TestSessionTracksMonotonicObservations(t *testing.T) {
	t.Parallel()
	var snapshots []SessionState
	tracker := newSessionTracker(func(state SessionState) error {
		snapshots = append(snapshots, state)
		return nil
	})
	require.NoError(t, tracker.update(func(state *SessionState) error {
		state.Phase, state.StreamsConnected = ConnectionConnected, true
		return nil
	}))
	require.NoError(t, tracker.message(ClientToAdapter, testRequest(1, "launch")))
	rejected := testResponse(1, 1, "launch")
	rejected["success"], rejected["message"] = json.RawMessage("false"), json.RawMessage(`"bad program"`)
	require.NoError(t, tracker.message(AdapterToClient, rejected))
	require.False(t, tracker.state.LaunchSucceeded)
	require.Equal(t, "Adapter rejected launch: bad program", tracker.state.Message)
	require.NoError(t, tracker.message(AdapterToClient, testResponse(2, 1, "launch")))
	require.True(t, tracker.state.LaunchSucceeded)
	require.NoError(t, tracker.message(AdapterToClient, Message{
		"type": json.RawMessage(`"event"`), "event": json.RawMessage(`"initialized"`),
	}))
	require.NoError(t, tracker.message(ClientToAdapter, testRequest(3, "attach")))
	rejectedAttach := testResponse(3, 3, "attach")
	rejectedAttach["success"], rejectedAttach["message"] = json.RawMessage("false"), json.RawMessage(`"no target"`)
	require.NoError(t, tracker.message(AdapterToClient, rejectedAttach))
	require.False(t, tracker.state.AttachSucceeded)
	require.Equal(t, "Adapter rejected attach: no target", tracker.state.Message)
	require.NoError(t, tracker.message(AdapterToClient, testResponse(4, 3, "attach")))
	require.True(t, tracker.state.AttachSucceeded)
	require.NoError(t, tracker.message(ClientToAdapter, testRequest(2, "initialize")))
	require.NoError(t, tracker.message(AdapterToClient, Message{
		"type": json.RawMessage(`"event"`), "event": json.RawMessage(`"process"`),
	}))
	require.NoError(t, tracker.publishPending())
	snapshotCount := len(snapshots)
	for sequence := int64(4); sequence < 20; sequence++ {
		require.NoError(t, tracker.message(ClientToAdapter, testRequest(sequence, "initialize")))
	}
	require.NoError(t, tracker.publishPending())
	require.Len(t, snapshots, snapshotCount)
	require.True(t, tracker.state.LaunchRequested)
	require.True(t, tracker.state.AttachRequested)
	require.True(t, tracker.state.InitializeRequested)
	require.True(t, tracker.state.AdapterInitialized)
	require.True(t, tracker.state.ProcessReported)
	require.NoError(t, tracker.message(AdapterToClient, Message{
		"type": json.RawMessage(`"event"`), "event": json.RawMessage(`"exited"`), "body": json.RawMessage(`{"exitCode":7}`),
	}))
	require.Equal(t, ConnectionConnected, tracker.state.Phase)
	require.True(t, tracker.state.DebuggeeExited)
	require.EqualValues(t, 7, *tracker.state.DebuggeeExitCode)
	require.NoError(t, tracker.message(ClientToAdapter, testRequest(20, "terminate")))
	require.Equal(t, ConnectionTerminating, tracker.state.Phase)
	require.True(t, tracker.state.ClientTerminating)
	require.NoError(t, tracker.message(AdapterToClient, Message{
		"type": json.RawMessage(`"event"`), "event": json.RawMessage(`"terminated"`),
	}))
	require.True(t, tracker.state.AdapterTerminating)
	require.NoError(t, tracker.disconnect(true, "client closed"))
	require.NoError(t, tracker.message(ClientToAdapter, testRequest(21, "launch")))
	require.Equal(t, ConnectionDisconnected, tracker.state.Phase)
	require.Equal(t, "client closed", tracker.state.ClientDisconnectMessage)
	require.NoError(t, tracker.disconnect(false, "bridge closed adapter"))
	require.True(t, tracker.state.AdapterDisconnected)
	require.NoError(t, tracker.publishPending())
	require.True(t, snapshots[len(snapshots)-1].StreamsConnected)
	require.True(t, snapshots[len(snapshots)-1].AdapterDisconnected)
}

// Verifies that sessionTracker records exit codes from DAP exited events, keeps the bit pattern of unsigned
// 32-bit codes, and records a missing or invalid code as unknown without failing the session.
func TestSessionRecordsExitedEventExitCodes(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name     string
		body     string
		expected int32
	}{
		{name: "signed", body: `{"exitCode":-5}`, expected: -5},
		{name: "unsigned", body: `{"exitCode":3221225477}`, expected: -1073741819},
		{name: "missing", body: `{}`, expected: process.UnknownExitCode},
		{name: "out-of-range", body: `{"exitCode":4294967296}`, expected: process.UnknownExitCode},
		{name: "invalid", body: `{"exitCode":"crashed"}`, expected: process.UnknownExitCode},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			tracker := newSessionTracker(func(SessionState) error { return nil })
			require.NoError(t, tracker.message(AdapterToClient, Message{
				"type": json.RawMessage(`"event"`), "event": json.RawMessage(`"exited"`), "body": json.RawMessage(testCase.body),
			}))
			require.True(t, tracker.state.DebuggeeExited)
			require.Equal(t, testCase.expected, *tracker.state.DebuggeeExitCode)
		})
	}
}

// Verifies that Bridge answers a request refused by admission with a failed response correlated to the client's
// sequence, never forwards or tracks it as requested, records the rejection message, and keeps forwarding later requests.
func TestBridgeAdmissionRejectsRequestWithoutForwarding(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	clientPeer, clientBridge := net.Pipe()
	adapterPeer, adapterBridge := net.Pipe()
	for _, connection := range []net.Conn{clientPeer, clientBridge, adapterPeer, adapterBridge} {
		defer connection.Close()
		if deadline, present := ctx.Deadline(); present {
			require.NoError(t, connection.SetDeadline(deadline))
		}
	}
	client := &testTransport{Conn: clientPeer, reader: bufio.NewReader(clientPeer)}
	adapter := &testTransport{Conn: adapterPeer, reader: bufio.NewReader(adapterPeer)}
	var snapshots []SessionState
	rejectionPublished := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- Bridge(ctx,
			&testTransport{Conn: clientBridge, reader: bufio.NewReader(clientBridge)},
			&testTransport{Conn: adapterBridge, reader: bufio.NewReader(adapterBridge)}, nil, nil, time.Second, nil,
			func(state SessionState) error {
				snapshots = append(snapshots, state)
				if state.Message != "" {
					select {
					case rejectionPublished <- struct{}{}:
					default:
					}
				}
				return nil
			}, func(request Message) error {
				if request.text("command") == "launch" {
					return errors.New("launch is not permitted")
				}
				return nil
			})
	}()
	require.NoError(t, client.WriteMessage(testRequest(71, "launch")))
	rejected, rejectedErr := client.ReadMessage()
	require.NoError(t, rejectedErr)
	require.Equal(t, "response", rejected.text("type"))
	require.Equal(t, "launch", rejected.text("command"))
	require.EqualValues(t, 71, rejected.number("request_seq"))
	require.JSONEq(t, "false", string(rejected["success"]))
	require.Equal(t, "launch is not permitted", rejected.text("message"))
	// Status publication coalesces snapshots, so wait for the rejection before a later request clears its message.
	select {
	case <-rejectionPublished:
	case <-ctx.Done():
		t.Fatal("rejection was not published")
	}

	require.NoError(t, client.WriteMessage(testRequest(72, "attach")))
	forwarded, forwardedErr := adapter.ReadMessage()
	require.NoError(t, forwardedErr)
	require.Equal(t, "attach", forwarded.text("command"), "the rejected launch must not reach the adapter")
	require.NoError(t, adapter.WriteMessage(testResponse(1, forwarded.number("seq"), "attach")))
	attached, attachedErr := client.ReadMessage()
	require.NoError(t, attachedErr)
	require.EqualValues(t, 72, attached.number("request_seq"))
	require.NoError(t, adapter.Close())
	require.NoError(t, <-done)

	require.NotEmpty(t, snapshots)
	var rejection SessionState
	for _, snapshot := range snapshots {
		if snapshot.Message != "" {
			rejection = snapshot
			break
		}
	}
	require.False(t, rejection.LaunchRequested)
	require.Equal(t, "Rejected launch: launch is not permitted", rejection.Message)
	require.True(t, snapshots[len(snapshots)-1].AttachRequested)
}
