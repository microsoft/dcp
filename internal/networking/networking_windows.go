//go:build windows

/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package networking

import (
	"bytes"
	"context"
	"os/exec"
	"strconv"
	"strings"
)

const (
	// Default ephemeral port range on Windows is 49152-65535.
	DefaultEphemeralPortRangeStart = 49152
	DefaultEphemeralPortRangeEnd   = 65535
)

// getEphemeralPortRange returns one range covering the TCP and UDP dynamic port ranges, which Windows configures
// separately, because port allocation uses a single range for both protocols.
func getEphemeralPortRange() (portRange, bool) {
	tcpRange, tcpMatched := getDynamicPortRange("tcp")
	udpRange, udpMatched := getDynamicPortRange("udp")
	return coveringPortRange(tcpRange, tcpMatched, udpRange, udpMatched)
}

// coveringPortRange returns the smallest range containing both ranges, which also excludes any ports between them.
// A range that could not be discovered is the Windows default, so the result is matched if either range was discovered.
func coveringPortRange(first portRange, firstMatched bool, second portRange, secondMatched bool) (portRange, bool) {
	return portRange{Start: min(first.Start, second.Start), End: max(first.End, second.End)}, firstMatched || secondMatched
}

// getDynamicPortRange returns the dynamic port range Windows configures for protocol ("tcp" or "udp").
func getDynamicPortRange(protocol string) (portRange, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), NetworkOpTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "netsh", "interface", "ip", "show", "dynamicportrange", protocol)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout

	err := cmd.Run()
	if err != nil {
		return portRange{DefaultEphemeralPortRangeStart, DefaultEphemeralPortRangeEnd}, false
	}

	return parseEphemeralPortRange(stdout.Bytes())
}

// parseEphemeralPortRange parses the output of 'netsh interface ip show dynamicportrange tcp|udp'
// and returns the start and end port.
func parseEphemeralPortRange(buf []byte) (portRange, bool) {
	lines := strings.Split(string(buf), "\n")
	var startPort, numPorts int
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Start Port") {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) == 2 {
				val := strings.TrimSpace(parts[1])
				if n, err := strconv.Atoi(val); err == nil {
					startPort = n
				}
			}
		}
		if strings.HasPrefix(line, "Number of Ports") {
			parts := strings.Split(line, ":")
			if len(parts) == 2 {
				val := strings.TrimSpace(parts[1])
				if n, err := strconv.Atoi(val); err == nil {
					numPorts = n
				}
			}
		}
	}
	if startPort > 0 && numPorts > 0 {
		return portRange{startPort, startPort + numPorts - 1}, true
	}

	return portRange{DefaultEphemeralPortRangeStart, DefaultEphemeralPortRangeEnd}, false
}
