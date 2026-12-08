/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package ctrlutil

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	stdproto "google.golang.org/protobuf/proto"

	dcptunproto "github.com/microsoft/dcp/internal/dcptun/proto"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that FailPrepareTunnel counts and persistently fails only matching preparation attempts without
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
			require.Equal(t, 2, tunnelClient.PrepareTunnelCallCount("blocked-tunnel"))
			unrelatedRequest := stdproto.CloneOf(request)
			unrelatedRequest.TunnelName = stdproto.String("unrelated-tunnel")
			unrelated, unrelatedErr := tunnelClient.PrepareTunnel(ctx, unrelatedRequest)
			require.NoError(t, unrelatedErr)
			require.Equal(t, 1, tunnelClient.PrepareTunnelCallCount("unrelated-tunnel"))
			reset()
			reset()
			prepared, recoveryErr := tunnelClient.PrepareTunnel(ctx, request)
			require.NoError(t, recoveryErr)
			require.True(t, tunnelClient.HasPreparedTunnel("blocked-tunnel"))
			require.Equal(t, unrelated.GetTunnelRef().GetTunnelId()+1, prepared.GetTunnelRef().GetTunnelId())
			require.Equal(t, 3, tunnelClient.PrepareTunnelCallCount("blocked-tunnel"))
		})
	}
}
