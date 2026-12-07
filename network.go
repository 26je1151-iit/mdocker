package main

import (
	"fmt"
	"os/exec"
	"strconv"
)

const (
	bridgeName = "mdocker0"
	bridgeCIDR = "10.10.0.1/24"
	bridgeGW   = "10.10.0.1"
)

type NetworkManager struct {
	hostVeth string
}

func vethNames(containerID string) (hostVeth, contVeth string) {
	short := containerID
	if len(short) > 6 {
		short = short[:6]
	}
	return "veth-" + short, "ceth-" + short
}

func containerIPForID(containerID string) string {
	// Derive deterministic host octet in [2, 254] from container ID
	octet := 2
	if len(containerID) >= 2 {
		if v, err := strconv.ParseUint(containerID[:2], 16, 8); err == nil {
			octet = int(v%253) + 2
		}
	}
	return fmt.Sprintf("10.10.0.%d/24", octet)
}

// SetupHostNetwork ensures bridge mdocker0 exists, creates a veth pair,
// attaches the host side to mdocker0, and moves the peer into the child's netns.
func SetupHostNetwork(containerID string, childPID int) (*NetworkManager, error) {
	hostVeth, contVeth := vethNames(containerID)

	// Create mdocker0 bridge if it does not already exist
	if err := exec.Command("ip", "link", "show", bridgeName).Run(); err != nil {
		if err := runIP("link", "add", "name", bridgeName, "type", "bridge"); err != nil {
			return nil, fmt.Errorf("create bridge: %w", err)
		}
		if err := runIP("addr", "add", bridgeCIDR, "dev", bridgeName); err != nil {
			return nil, fmt.Errorf("assign bridge ip: %w", err)
		}
		if err := runIP("link", "set", bridgeName, "up"); err != nil {
			return nil, fmt.Errorf("bring up bridge: %w", err)
		}
	}

	// Create veth pair
	if err := runIP("link", "add", hostVeth, "type", "veth", "peer", "name", contVeth); err != nil {
		return nil, fmt.Errorf("create veth pair: %w", err)
	}

	// Attach host end to bridge and bring up
	if err := runIP("link", "set", hostVeth, "master", bridgeName); err != nil {
		_ = runIP("link", "delete", hostVeth)
		return nil, fmt.Errorf("attach veth to bridge: %w", err)
	}
	if err := runIP("link", "set", hostVeth, "up"); err != nil {
		_ = runIP("link", "delete", hostVeth)
		return nil, fmt.Errorf("bring up host veth: %w", err)
	}

	// Move container end into child's network namespace
	if err := runIP("link", "set", contVeth, "netns", strconv.Itoa(childPID)); err != nil {
		_ = runIP("link", "delete", hostVeth)
		return nil, fmt.Errorf("move veth to netns %d: %w", childPID, err)
	}

	return &NetworkManager{hostVeth: hostVeth}, nil
}

// SetupContainerNetwork runs inside the child's netns before pivot_root.
func SetupContainerNetwork(containerID, ipCIDR string) error {
	_, contVeth := vethNames(containerID)

	if err := runIP("link", "set", "lo", "up"); err != nil {
		return fmt.Errorf("bring up lo: %w", err)
	}
	if err := runIP("link", "set", contVeth, "name", "eth0"); err != nil {
		return fmt.Errorf("rename %s to eth0: %w", contVeth, err)
	}
	if err := runIP("addr", "add", ipCIDR, "dev", "eth0"); err != nil {
		return fmt.Errorf("assign %s to eth0: %w", ipCIDR, err)
	}
	if err := runIP("link", "set", "eth0", "up"); err != nil {
		return fmt.Errorf("bring up eth0: %w", err)
	}
	if err := runIP("route", "add", "default", "via", bridgeGW); err != nil {
		return fmt.Errorf("add default route: %w", err)
	}
	return nil
}

func (nm *NetworkManager) Cleanup() {
	if nm != nil && nm.hostVeth != "" {
		_ = runIP("link", "delete", nm.hostVeth)
	}
}

func runIP(args ...string) error {
	cmd := exec.Command("ip", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ip %v failed: %w (%s)", args, err, string(out))
	}
	return nil
}