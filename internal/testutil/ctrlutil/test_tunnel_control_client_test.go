/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package ctrlutil

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	stdproto "google.golang.org/protobuf/proto"

	dcptunproto "github.com/microsoft/dcp/internal/dcptun/proto"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that FailPrepareTunnel persistently fails only matching preparation attempts without
// applying them, supplies a default error, and restores preparation after an idempotent reset.
func TestFailPrepareTunnel(t *testing.T) {
	t.Parallel()
	for _, useDefaultError := range []bool{false, true} {
		name := "specified error"
		if useDefaultError {
			name = "default error"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := testutil.GetTestContext(t, 0)
			defer cancel()
			tunnelClient := NewTestTunnelControlClient()
			template := &dcptunproto.TunnelSpec{
				ServerAddress: stdproto.String("127.0.0.1"),
				ServerPort:    stdproto.Int32(8080),
			}
			fingerprint := TestFingerprint(template)
			unpreparedTemplate := stdproto.CloneOf(template)
			tunnelClient.EnableTunnel(template)
			injectedErr := errors.New("preparation unavailable")
			if useDefaultError {
				injectedErr = nil
			}
			reset := tunnelClient.FailPrepareTunnel("blocked-tunnel", injectedErr)
			defer reset()
			request := &dcptunproto.TunnelReq{
				TunnelName:    stdproto.String("blocked-tunnel"),
				ServerAddress: stdproto.String("127.0.0.1"),
				ServerPort:    stdproto.Int32(8080),
			}
			for range 2 {
				prepared, prepareErr := tunnelClient.PrepareTunnel(ctx, request)
				if useDefaultError {
					require.ErrorContains(t, prepareErr, "simulated tunnel preparation failure")
				} else {
					require.ErrorIs(t, prepareErr, injectedErr)
				}
				require.Nil(t, prepared)
				require.False(t, tunnelClient.HasPreparedTunnel("blocked-tunnel"))
				require.True(t, stdproto.Equal(unpreparedTemplate, tunnelClient.GetTunnelSpec(fingerprint)))
			}
			unrelatedRequest := stdproto.CloneOf(request)
			unrelatedRequest.TunnelName = stdproto.String("unrelated-tunnel")
			unrelated, unrelatedErr := tunnelClient.PrepareTunnel(ctx, unrelatedRequest)
			require.NoError(t, unrelatedErr)
			reset()
			reset()
			prepared, recoveryErr := tunnelClient.PrepareTunnel(ctx, request)
			require.NoError(t, recoveryErr)
			require.True(t, tunnelClient.HasPreparedTunnel("blocked-tunnel"))
			require.Equal(t, unrelated.GetTunnelRef().GetTunnelId()+1, prepared.GetTunnelRef().GetTunnelId())
		})
	}
}

// Verifies that TestTunnelControlClient rejects reusing an active tunnel name with a different request,
// scopes tunnel names to connection endpoints, and forgets an endpoint's tunnels after ResetEndpoint.
func TestTunnelControlClientScopesTunnelNamesToEndpoints(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	tunnelClient := NewTestTunnelControlClient()
	for _, port := range []int32{8080, 8081} {
		tunnelClient.EnableTunnel(&dcptunproto.TunnelSpec{ServerAddress: stdproto.String("127.0.0.1"), ServerPort: stdproto.Int32(port)})
	}
	request := func(port int32) *dcptunproto.TunnelReq {
		return &dcptunproto.TunnelReq{
			TunnelName: stdproto.String("tunnel"), ServerAddress: stdproto.String("127.0.0.1"), ServerPort: stdproto.Int32(port),
		}
	}
	first := tunnelClient.ForConnection(endpointConnection("127.0.0.1:1000"))
	second := tunnelClient.ForConnection(endpointConnection("127.0.0.1:2000"))

	prepared, prepareErr := first.PrepareTunnel(ctx, request(8080))
	require.NoError(t, prepareErr)
	repeated, repeatErr := first.PrepareTunnel(ctx, request(8080))
	require.NoError(t, repeatErr)
	require.Equal(t, prepared.GetTunnelRef().GetTunnelId(), repeated.GetTunnelRef().GetTunnelId())
	_, conflictErr := first.PrepareTunnel(ctx, request(8081))
	require.Equal(t, codes.AlreadyExists, status.Code(conflictErr))

	_, otherEndpointErr := second.PrepareTunnel(ctx, request(8081))
	require.NoError(t, otherEndpointErr)

	tunnelClient.ResetEndpoint("127.0.0.1:1000")
	_, accepting := tunnelClient.TunnelAccepting(prepared.GetTunnelRef().GetTunnelId())
	require.False(t, accepting)
	_, afterResetErr := first.PrepareTunnel(ctx, request(8081))
	require.NoError(t, afterResetErr)
}

// Verifies that FailUpdateTunnel fails updates of the matching tunnel without applying them until an idempotent reset.
func TestFailUpdateTunnel(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	tunnelClient := NewTestTunnelControlClient()
	tunnelClient.EnableTunnel(&dcptunproto.TunnelSpec{ServerAddress: stdproto.String("127.0.0.1"), ServerPort: stdproto.Int32(8080)})
	prepared, prepareErr := tunnelClient.PrepareTunnel(ctx, &dcptunproto.TunnelReq{
		TunnelName: stdproto.String("tunnel"), ServerAddress: stdproto.String("127.0.0.1"), ServerPort: stdproto.Int32(8080),
	})
	require.NoError(t, prepareErr)
	tunnelID := prepared.GetTunnelRef().GetTunnelId()
	suspend := &dcptunproto.TunnelUpdate{TunnelRef: &dcptunproto.TunnelRef{TunnelId: stdproto.Uint32(tunnelID)}, AcceptNewStreams: stdproto.Bool(false)}

	reset := tunnelClient.FailUpdateTunnel("tunnel", nil)
	_, updateErr := tunnelClient.UpdateTunnel(ctx, suspend)
	require.Equal(t, codes.Unavailable, status.Code(updateErr))
	accepting, found := tunnelClient.TunnelAccepting(tunnelID)
	require.True(t, found)
	require.True(t, accepting)

	reset()
	reset()
	_, recoveredErr := tunnelClient.UpdateTunnel(ctx, suspend)
	require.NoError(t, recoveredErr)
	accepting, _ = tunnelClient.TunnelAccepting(tunnelID)
	require.False(t, accepting)
}

// endpointConnection is a gRPC connection stand-in that reports only its target.
type endpointConnection string

func (c endpointConnection) Target() string { return string(c) }

func (c endpointConnection) Invoke(context.Context, string, any, any, ...grpc.CallOption) error {
	return errors.New("not implemented")
}

func (c endpointConnection) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, errors.New("not implemented")
}
