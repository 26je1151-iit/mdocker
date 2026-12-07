package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// SetupRootFS isolates mount propagation, switches root via pivot_root,
// mounts pseudo-filesystems (/proc, /sys, /tmp, /dev), and detaches the old host root.
func SetupRootFS(rootfs string, rootless bool) error {
	// 1. Prevent mount events from propagating back to the host
	if err := syscall.Mount("", "/", "", syscall.MS_PRIVATE|syscall.MS_REC, ""); err != nil {
		return fmt.Errorf("remount / private: %w", err)
	}

	// 2. Bind-mount rootfs onto itself (pivot_root requires new_root to be a mount point)
	if err := syscall.Mount(rootfs, rootfs, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		return fmt.Errorf("bind mount rootfs: %w", err)
	}

	// 3. Create staging directory for the old host root
	putOld := filepath.Join(rootfs, ".pivot_old")
	if err := os.MkdirAll(putOld, 0700); err != nil {
		return fmt.Errorf("mkdir .pivot_old: %w", err)
	}

	// 4. Pivot the root filesystem and switch working directory to new /
	if err := syscall.PivotRoot(rootfs, putOld); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}
	if err := os.Chdir("/"); err != nil {
		return fmt.Errorf("chdir /: %w", err)
	}

	// 5. Mount /proc so tools like ps/top reflect the container's PID namespace
	if err := os.MkdirAll("/proc", 0555); err != nil {
		return fmt.Errorf("mkdir /proc: %w", err)
	}
	if err := syscall.Mount("proc", "/proc", "proc", 0, ""); err != nil {
		return fmt.Errorf("mount /proc: %w", err)
	}

	// 6. Mount /sys (read-only) and /tmp (tmpfs)
	_ = os.MkdirAll("/sys", 0555)
	if !rootless {
		_ = syscall.Mount("sysfs", "/sys", "sysfs",
			syscall.MS_RDONLY|syscall.MS_NOSUID|syscall.MS_NOEXEC|syscall.MS_NODEV, "")
	}

	_ = os.MkdirAll("/tmp", 01777)
	_ = syscall.Mount("tmpfs", "/tmp", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=1777")

	// 7. Create a minimal /dev with essential character devices
	if !rootless {
		if err := setupMinimalDev(); err != nil {
			return fmt.Errorf("setup /dev: %w", err)
		}
	}

	// 8. Unmount and remove the old host root so the container cannot escape
	if err := syscall.Unmount("/.pivot_old", syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("unmount old root: %w", err)
	}
	if err := os.RemoveAll("/.pivot_old"); err != nil {
		return fmt.Errorf("remove /.pivot_old: %w", err)
	}

	// Ensure basic DNS resolver exists if empty
	if info, err := os.Stat("/etc/resolv.conf"); err != nil || info.Size() == 0 {
		_ = os.MkdirAll("/etc", 0755)
		_ = os.WriteFile("/etc/resolv.conf", []byte("nameserver 8.8.8.8\n"), 0644)
	}

	return nil
}

func setupMinimalDev() error {
	if err := os.MkdirAll("/dev", 0755); err != nil {
		return err
	}
	if err := syscall.Mount("tmpfs", "/dev", "tmpfs", syscall.MS_NOSUID|syscall.MS_STRICTATIME, "mode=755,size=65536k"); err != nil {
		return err
	}

	devices := []struct {
		path  string
		major uint32
		minor uint32
		mode  uint32
	}{
		{"/dev/null", 1, 3, syscall.S_IFCHR | 0666},
		{"/dev/zero", 1, 5, syscall.S_IFCHR | 0666},
		{"/dev/random", 1, 8, syscall.S_IFCHR | 0666},
		{"/dev/urandom", 1, 9, syscall.S_IFCHR | 0666},
		{"/dev/tty", 5, 0, syscall.S_IFCHR | 0666},
	}

	for _, d := range devices {
		devNum := mkdev(d.major, d.minor)
		if err := syscall.Mknod(d.path, d.mode, devNum); err != nil {
			return fmt.Errorf("mknod %s: %w", d.path, err)
		}
		_ = os.Chmod(d.path, 0666)
	}

	// Standard fd symlinks
	_ = os.Symlink("/proc/self/fd", "/dev/fd")
	_ = os.Symlink("/proc/self/fd/0", "/dev/stdin")
	_ = os.Symlink("/proc/self/fd/1", "/dev/stdout")
	_ = os.Symlink("/proc/self/fd/2", "/dev/stderr")
	return nil
}

func mkdev(major, minor uint32) int {
	return int(((major & 0xfff) << 8) | (minor & 0xff) | ((minor & 0xfff00) << 12))
}