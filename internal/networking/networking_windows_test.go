//go:build windows

/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package networking

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Verifies that coveringPortRange spans both Windows dynamic port ranges, including the ports between separate ranges,
// and reports a match when either range was discovered.
func TestCoveringPortRangeSpansTcpAndUdpRanges(t *testing.T) {
	t.Parallel()

	defaultRange := portRange{Start: DefaultEphemeralPortRangeStart, End: DefaultEphemeralPortRangeEnd}
	for _, testCase := range []struct {
		name          string
		tcp           portRange
		tcpMatched    bool
		udp           portRange
		udpMatched    bool
		expected      portRange
		expectedMatch bool
	}{
		{"identical", defaultRange, true, defaultRange, true, defaultRange, true},
		{"separate", portRange{Start: 49152, End: 50000}, true, portRange{Start: 55000, End: 60000}, true, portRange{Start: 49152, End: 60000}, true},
		{"udp lower", defaultRange, true, portRange{Start: 30000, End: 39999}, true, portRange{Start: 30000, End: 65535}, true},
		{"udp undiscovered", portRange{Start: 10000, End: 19999}, true, defaultRange, false, portRange{Start: 10000, End: 65535}, true},
		{"none discovered", defaultRange, false, defaultRange, false, defaultRange, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			covering, matched := coveringPortRange(testCase.tcp, testCase.tcpMatched, testCase.udp, testCase.udpMatched)
			require.Equal(t, testCase.expected, covering)
			require.Equal(t, testCase.expectedMatch, matched)
		})
	}
}
