/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/microsoft/dcp/internal/dap"
)

// Verifies that the shared subprocess tool acknowledges disconnect and emits its final terminated event.
func TestDAPModeDisconnect(t *testing.T) {
	t.Parallel()
	var input, output bytes.Buffer
	require.NoError(t, dap.WriteMessage(&input, dap.Message{
		"seq": json.RawMessage("8"), "type": json.RawMessage(`"request"`), "command": json.RawMessage(`"disconnect"`),
	}))
	require.NoError(t, serveDAP(&input, &output))
	reader := bufio.NewReader(&output)
	response, responseErr := dap.ReadMessage(reader)
	require.NoError(t, responseErr)
	require.JSONEq(t, "8", string(response["request_seq"]))
	event, eventErr := dap.ReadMessage(reader)
	require.NoError(t, eventErr)
	require.JSONEq(t, `"terminated"`, string(event["event"]))
}

// Verifies that the shared subprocess tool reports a target before acknowledging its test request.
func TestDAPModeReportsProcess(t *testing.T) {
	t.Parallel()
	var input, output bytes.Buffer
	require.NoError(t, dap.WriteMessage(&input, dap.Message{
		"seq": json.RawMessage("9"), "type": json.RawMessage(`"request"`), "command": json.RawMessage(`"reportProcess"`),
		"arguments": json.RawMessage(`{"name":"target","systemProcessId":123}`),
	}))
	require.NoError(t, serveDAP(&input, &output))
	reader := bufio.NewReader(&output)
	event, eventErr := dap.ReadMessage(reader)
	require.NoError(t, eventErr)
	require.JSONEq(t, `"process"`, string(event["event"]))
	require.JSONEq(t, `{"name":"target","systemProcessId":123}`, string(event["body"]))
	response, responseErr := dap.ReadMessage(reader)
	require.NoError(t, responseErr)
	require.JSONEq(t, "9", string(response["request_seq"]))
}

// Verifies that the shared adapter can reject or defer requests while continuing to serve shutdown.
func TestDAPModeRequestOutcomes(t *testing.T) {
	t.Parallel()
	var input, output bytes.Buffer
	for index, arguments := range []string{`{"_testResponse":"reject"}`, `{"_testResponse":"defer"}`, `{}`} {
		message := dap.Message{"seq": json.RawMessage("1"), "type": json.RawMessage(`"request"`),
			"command": json.RawMessage(`"launch"`), "arguments": json.RawMessage(arguments)}
		if index == 2 {
			message["command"] = json.RawMessage(`"disconnect"`)
		}
		require.NoError(t, dap.WriteMessage(&input, message))
	}
	require.NoError(t, serveDAP(&input, &output))
	reader := bufio.NewReader(&output)
	rejected, rejectionErr := dap.ReadMessage(reader)
	require.NoError(t, rejectionErr)
	require.JSONEq(t, "false", string(rejected["success"]))
	require.JSONEq(t, `"test adapter rejected request"`, string(rejected["message"]))
	shutdown, shutdownErr := dap.ReadMessage(reader)
	require.NoError(t, shutdownErr)
	require.JSONEq(t, `"disconnect"`, string(shutdown["command"]))
	event, eventErr := dap.ReadMessage(reader)
	require.NoError(t, eventErr)
	require.JSONEq(t, `"terminated"`, string(event["event"]))
}

// Verifies that serveDAPListener serves concurrent connections independently, ending each after its own disconnect.
func TestDAPListenerServesConcurrentSessions(t *testing.T) {
	t.Parallel()
	listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, listenErr)
	served := make(chan error, 1)
	go func() { served <- serveDAPListener(listener) }()
	first, firstErr := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, firstErr)
	defer first.Close()
	second, secondErr := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, secondErr)
	defer second.Close()
	for index, connection := range []net.Conn{first, second} {
		require.NoError(t, dap.WriteMessage(connection, dap.Message{
			"seq": json.RawMessage("1"), "type": json.RawMessage(`"request"`), "command": json.RawMessage(`"disconnect"`),
		}))
		reader := bufio.NewReader(connection)
		response, responseErr := dap.ReadMessage(reader)
		require.NoError(t, responseErr, "connection %d", index)
		require.JSONEq(t, `"disconnect"`, string(response["command"]))
		event, eventErr := dap.ReadMessage(reader)
		require.NoError(t, eventErr)
		require.JSONEq(t, `"terminated"`, string(event["event"]))
		_, closedErr := dap.ReadMessage(reader)
		require.Error(t, closedErr, "the connection must close after disconnect")
	}
	require.NoError(t, listener.Close())
	require.Error(t, <-served)
}
