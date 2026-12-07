package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	cgroupRoot    = "/sys/fs/cgroup"
	mdockerParent = "/sys/fs/cgroup/mdocker"
)

type CgroupConfig struct {
	Memory string
	CPUs   float64
	Pids   int
}

type CgroupManager struct {
	path string
}

// SetupCgroup creates a cgroup v2 leaf under /sys/fs/cgroup/mdocker/<id>,
// applies CPU, memory, and PID limits, and attaches the container's host PID.
func SetupCgroup(containerID string, pid int, cfg CgroupConfig) (*CgroupManager, error) {
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		return nil, fmt.Errorf("cgroup v2 unified hierarchy not found at %s", cgroupRoot)
	}

	// Create parent group (kept empty of processes to satisfy cgroup v2 no-internal-processes rule)
	if err := os.MkdirAll(mdockerParent, 0755); err != nil {
		return nil, fmt.Errorf("create parent cgroup: %w", err)
	}

	// Enable controllers in root and mdocker parent subtree_control
	controllers := []string{"+cpu", "+memory", "+pids"}
	for _, ctrl := range controllers {
		_ = os.WriteFile(filepath.Join(cgroupRoot, "cgroup.subtree_control"), []byte(ctrl), 0644)
		_ = os.WriteFile(filepath.Join(mdockerParent, "cgroup.subtree_control"), []byte(ctrl), 0644)
	}

	containerPath := filepath.Join(mdockerParent, containerID)
	if err := os.MkdirAll(containerPath, 0755); err != nil {
		return nil, fmt.Errorf("create container cgroup: %w", err)
	}

	mgr := &CgroupManager{path: containerPath}

	if cfg.Memory != "" {
		bytes, err := parseMemory(cfg.Memory)
		if err != nil {
			mgr.Cleanup()
			return nil, err
		}
		if err := writeCgroupFile(containerPath, "memory.max", strconv.FormatInt(bytes, 10)); err != nil {
			mgr.Cleanup()
			return nil, err
		}
		// Disable swap so memory limit triggers cleanly during tests
		_ = writeCgroupFile(containerPath, "memory.swap.max", "0")
	}

	if cfg.CPUs > 0 {
		const period = 100000 // 100ms in microseconds
		quota := int(cfg.CPUs * float64(period))
		if quota < 1000 {
			quota = 1000
		}
		val := fmt.Sprintf("%d %d", quota, period)
		if err := writeCgroupFile(containerPath, "cpu.max", val); err != nil {
			mgr.Cleanup()
			return nil, err
		}
	}

	if cfg.Pids > 0 {
		if err := writeCgroupFile(containerPath, "pids.max", strconv.Itoa(cfg.Pids)); err != nil {
			mgr.Cleanup()
			return nil, err
		}
	}

	// Attach child process to this cgroup
	if err := writeCgroupFile(containerPath, "cgroup.procs", strconv.Itoa(pid)); err != nil {
		mgr.Cleanup()
		return nil, fmt.Errorf("assign pid %d to cgroup: %w", pid, err)
	}

	return mgr, nil
}

func (cm *CgroupManager) Cleanup() {
	if cm != nil && cm.path != "" {
		_ = os.Remove(cm.path)
	}
}

func writeCgroupFile(dir, file, value string) error {
	p := filepath.Join(dir, file)
	if err := os.WriteFile(p, []byte(value), 0644); err != nil {
		return fmt.Errorf("write %s=%q: %w", p, value, err)
	}
	return nil
}

func parseMemory(input string) (int64, error) {
	s := strings.ToUpper(strings.TrimSpace(input))
	s = strings.TrimSuffix(s, "B")

	var multiplier int64 = 1
	switch {
	case strings.HasSuffix(s, "K"):
		multiplier = 1024
		s = strings.TrimSuffix(s, "K")
	case strings.HasSuffix(s, "M"):
		multiplier = 1024 * 1024
		s = strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "G"):
		multiplier = 1024 * 1024 * 1024
		s = strings.TrimSuffix(s, "G")
	}

	val, err := strconv.ParseInt(s, 10, 64)
	if err != nil || val <= 0 {
		return 0, fmt.Errorf("invalid memory limit %q (expected e.g. 64M, 1G)", input)
	}
	return val * multiplier, nil
}