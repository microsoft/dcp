/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package v2

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Verifies that LogicalContainerTunnelStatus.Equal matches a status against its serialized form,
// and symmetrically reports a difference in any field or a timestamp beyond microsecond tolerance.
func TestLogicalContainerTunnelStatusEqual(t *testing.T) {
	t.Parallel()
	original := LogicalContainerTunnelStatus{
		Name: "http", TunnelID: 7, State: LogicalContainerTunnelStateReady,
		ClientProxyAddresses: []ServiceAddress{{Address: "127.0.0.1", Port: 5000}},
		// Sub-microsecond precision does not survive serialization.
		Timestamp: metav1.NewMicroTime(time.Unix(1_700_000_000, 123_456_789)),
	}
	encoded, encodeErr := json.Marshal(original)
	require.NoError(t, encodeErr)
	var stored LogicalContainerTunnelStatus
	require.NoError(t, json.Unmarshal(encoded, &stored))

	for _, testCase := range []struct {
		name   string
		change func(*LogicalContainerTunnelStatus)
		equal  bool
	}{
		{"serialized", func(*LogicalContainerTunnelStatus) {}, true},
		{"timestamp within tolerance", func(status *LogicalContainerTunnelStatus) {
			status.Timestamp = metav1.NewMicroTime(status.Timestamp.Add(time.Microsecond))
		}, true},
		{"timestamp beyond tolerance", func(status *LogicalContainerTunnelStatus) {
			status.Timestamp = metav1.NewMicroTime(status.Timestamp.Add(3 * time.Microsecond))
		}, false},
		{"name", func(status *LogicalContainerTunnelStatus) { status.Name = "https" }, false},
		{"tunnel ID", func(status *LogicalContainerTunnelStatus) { status.TunnelID++ }, false},
		{"state", func(status *LogicalContainerTunnelStatus) { status.State = LogicalContainerTunnelStateNotReady }, false},
		{"error message", func(status *LogicalContainerTunnelStatus) { status.ErrorMessage = "unavailable" }, false},
		{"client proxy addresses", func(status *LogicalContainerTunnelStatus) {
			status.ClientProxyAddresses = []ServiceAddress{{Address: "127.0.0.1", Port: 5001}}
		}, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			changed := *stored.DeepCopy()
			testCase.change(&changed)
			require.Equal(t, testCase.equal, original.Equal(changed))
			require.Equal(t, testCase.equal, changed.Equal(original))
		})
	}
}

// Verifies that LogicalContainerTunnelProxy validates namespace-local references and unique tunnel names.
func TestLogicalContainerTunnelProxyValidation(t *testing.T) {
	valid := &LogicalContainerTunnelProxy{ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: "application"},
		Spec: LogicalContainerTunnelProxySpec{NetworkRef: "network", Tunnels: []LogicalContainerTunnel{
			{Name: "http", ServerServiceRef: "host", ClientServiceRef: "application/client"},
		}}}
	require.Empty(t, valid.Validate(t.Context()))
	cases := map[string]func(*LogicalContainerTunnelProxy){
		"missing network": func(proxy *LogicalContainerTunnelProxy) { proxy.Spec.NetworkRef = "" },
		"foreign network": func(proxy *LogicalContainerTunnelProxy) { proxy.Spec.NetworkRef = "other/network" },
		"foreign server":  func(proxy *LogicalContainerTunnelProxy) { proxy.Spec.Tunnels[0].ServerServiceRef = "other/host" },
		"foreign client":  func(proxy *LogicalContainerTunnelProxy) { proxy.Spec.Tunnels[0].ClientServiceRef = "other/client" },
		"duplicate name": func(proxy *LogicalContainerTunnelProxy) {
			proxy.Spec.Tunnels = append(proxy.Spec.Tunnels, proxy.Spec.Tunnels[0])
		},
		"invalid name":    func(proxy *LogicalContainerTunnelProxy) { proxy.Spec.Tunnels[0].Name = "not valid" },
		"image injection": func(proxy *LogicalContainerTunnelProxy) { proxy.Spec.BaseImage = "base\nRUN dangerous" },
	}
	for name, modify := range cases {
		t.Run(name, func(t *testing.T) {
			proxy := valid.DeepCopy()
			modify(proxy)
			require.NotEmpty(t, proxy.Validate(t.Context()))
		})
	}
}

// Verifies that LogicalContainerTunnelProxy allows tunnel additions and removals but rejects redefinitions and immutable-field changes.
func TestLogicalContainerTunnelProxyUpdates(t *testing.T) {
	old := &LogicalContainerTunnelProxy{ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: "application"},
		Spec: LogicalContainerTunnelProxySpec{NetworkRef: "network", Aliases: []string{"a", "b"},
			Tunnels: []LogicalContainerTunnel{{Name: "http", ServerServiceRef: "host", ClientServiceRef: "client"}}}}
	for _, field := range []string{"network", "image", "aliases", "tunnel"} {
		t.Run(field, func(t *testing.T) {
			updated := old.DeepCopy()
			switch field {
			case "network":
				updated.Spec.NetworkRef = "different"
			case "image":
				updated.Spec.BaseImage = "different"
			case "aliases":
				updated.Spec.Aliases = nil
			case "tunnel":
				updated.Spec.Tunnels[0].ClientServiceRef = "different"
			}
			require.NotEmpty(t, updated.ValidateUpdate(t.Context(), old))
		})
	}
	added := old.DeepCopy()
	added.Spec.Tunnels = append(added.Spec.Tunnels, LogicalContainerTunnel{Name: "https", ServerServiceRef: "secure-host", ClientServiceRef: "secure-client"})
	require.Empty(t, added.ValidateUpdate(t.Context(), old))
	removed := old.DeepCopy()
	removed.Spec.Tunnels = nil
	require.Empty(t, removed.ValidateUpdate(t.Context(), old))
	reordered := old.DeepCopy()
	reordered.Spec.Aliases = []string{"b", "a"}
	require.Empty(t, reordered.ValidateUpdate(t.Context(), old))
}
