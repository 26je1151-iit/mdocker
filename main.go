package main

import (
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
)

type runConfig struct {
	id        string
	rootfs    string
	hostname  string
	memory    string
	cpus      float64
	pids      int
	enableNet bool
	rootless  bool
	cmdArgs   []string
}

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "run":
		if err := runParent(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "mdocker error: %v\n", err)
			os.Exit(1)
		}
	case "child":
		if err := runChild(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "mdocker child error: %v\n", err)
			os.Exit(1)
		}
	default:
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `Usage:
  mdocker run [flags] <command> [args...]

Flags:
  --rootfs <path>     Path to container rootfs (default "./rootfs")
  --hostname <name>   Container hostname (default "mdocker-<id>")
  --memory <limit>    Memory limit, e.g. 64M, 256M, 1G
  --cpus <cores>      CPU core limit, e.g. 0.5, 1.0
  --pids <max>        Maximum number of processes/threads
  --net               Enable isolated network namespace with veth bridge
  --rootless          Use user namespace (CLONE_NEWUSER) for unprivileged execution
`)
}

func runParent(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfg := runConfig{id: generateID()}

	fs.StringVar(&cfg.rootfs, "rootfs", "./rootfs", "Path to container rootfs")
	fs.StringVar(&cfg.hostname, "hostname", "mdocker-"+cfg.id[:6], "Container hostname")
	fs.StringVar(&cfg.memory, "memory", "", "Memory limit (e.g. 64M, 512M, 1G)")
	fs.Float64Var(&cfg.cpus, "cpus", 0, "CPU core limit (e.g. 0.5)")
	fs.IntVar(&cfg.pids, "pids", 0, "Max PIDs limit")
	fs.BoolVar(&cfg.enableNet, "net", false, "Enable isolated veth networking")
	fs.BoolVar(&cfg.rootless, "rootless", false, "Run with user namespaces")

	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg.cmdArgs = fs.Args()
	if len(cfg.cmdArgs) == 0 {
		return fmt.Errorf("missing command (example: mdocker run /bin/sh)")
	}

	absRootfs, err := filepath.Abs(cfg.rootfs)
	if err != nil {
		return fmt.Errorf("resolve rootfs path: %w", err)
	}
	if _, err := os.Stat(absRootfs); err != nil {
		return fmt.Errorf("rootfs %q not found (run 'make rootfs' first): %w", absRootfs, err)
	}
	cfg.rootfs = absRootfs

	if !cfg.rootless && os.Geteuid() != 0 {
		return fmt.Errorf("root privileges required (run with sudo, or pass --rootless)")
	}

	// Sync pipe: child blocks on read end (fd 3) until parent finishes cgroup & net setup.
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create sync pipe: %w", err)
	}

	var containerIP string
	if cfg.enableNet {
		containerIP = containerIPForID(cfg.id)
	}

	childArgs := []string{
		"child",
		"--id", cfg.id,
		"--rootfs", cfg.rootfs,
		"--hostname", cfg.hostname,
		"--net=" + strconv.FormatBool(cfg.enableNet),
		"--ip", containerIP,
		"--rootless=" + strconv.FormatBool(cfg.rootless),
		"--",
	}
	childArgs = append(childArgs, cfg.cmdArgs...)

	cmd := exec.Command("/proc/self/exe", childArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{rPipe} // Becomes fd 3 in child

	cloneFlags := uintptr(syscall.CLONE_NEWUTS | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS)
	if cfg.enableNet {
		cloneFlags |= syscall.CLONE_NEWNET
	}

	sysProcAttr := &syscall.SysProcAttr{
		Cloneflags: cloneFlags,
	}

	if cfg.rootless {
		sysProcAttr.Cloneflags |= syscall.CLONE_NEWUSER
		sysProcAttr.UidMappings = []syscall.SysProcIDMap{
			{ContainerID: 0, HostID: os.Getuid(), Size: 1},
		}
		sysProcAttr.GidMappings = []syscall.SysProcIDMap{
			{ContainerID: 0, HostID: os.Getgid(), Size: 1},
		}
	}
	cmd.SysProcAttr = sysProcAttr

	if err := cmd.Start(); err != nil {
		rPipe.Close()
		wPipe.Close()
		return fmt.Errorf("start container process: %w", err)
	}
	rPipe.Close() // Parent only needs the write end

	// Configure cgroups v2 (requires root or delegated cgroup subtree)
	var cg *CgroupManager
	if cfg.memory != "" || cfg.cpus > 0 || cfg.pids > 0 {
		if cfg.rootless && os.Geteuid() != 0 {
			fmt.Fprintln(os.Stderr, "warning: skipping cgroup limits in rootless mode")
		} else {
			cg, err = SetupCgroup(cfg.id, cmd.Process.Pid, CgroupConfig{
				Memory: cfg.memory,
				CPUs:   cfg.cpus,
				Pids:   cfg.pids,
			})
			if err != nil {
				wPipe.Close()
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				return fmt.Errorf("setup cgroups: %w", err)
			}
			defer cg.Cleanup()
		}
	}

	// Configure host-side virtual networking
	var netMgr *NetworkManager
	if cfg.enableNet {
		if cfg.rootless && os.Geteuid() != 0 {
			wPipe.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return fmt.Errorf("--net requires root privileges to create veth pairs and bridge")
		}
		netMgr, err = SetupHostNetwork(cfg.id, cmd.Process.Pid)
		if err != nil {
			wPipe.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return fmt.Errorf("setup host network: %w", err)
		}
		defer netMgr.Cleanup()
	}

	// Unblock child to finish container initialization and exec payload
	if _, err := wPipe.Write([]byte("OK")); err != nil {
		wPipe.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("signal child: %w", err)
	}
	wPipe.Close()

	// Forward termination signals to container PID 1 so deferred cleanup always runs
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	go func() {
		for sig := range sigCh {
			_ = cmd.Process.Signal(sig)
		}
	}()

	if err := cmd.Wait(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			os.Exit(exitErr.ExitCode())
		}
		return err
	}
	return nil
}

func runChild(args []string) error {
	fs := flag.NewFlagSet("child", flag.ExitOnError)
	var id, rootfs, hostname, ipCIDR string
	var enableNet, rootless bool

	fs.StringVar(&id, "id", "", "Container ID")
	fs.StringVar(&rootfs, "rootfs", "", "Container rootfs")
	fs.StringVar(&hostname, "hostname", "mdocker", "Container hostname")
	fs.BoolVar(&enableNet, "net", false, "Enable container networking")
	fs.StringVar(&ipCIDR, "ip", "", "Container IP in CIDR format")
	fs.BoolVar(&rootless, "rootless", false, "Running in user namespace")

	if err := fs.Parse(args); err != nil {
		return err
	}
	cmdArgs := fs.Args()
	if len(cmdArgs) == 0 {
		return fmt.Errorf("no command provided to child")
	}

	// Wait for parent to finish cgroup and network namespace configuration
	syncPipe := os.NewFile(3, "sync-pipe")
	msg, err := io.ReadAll(syncPipe)
	syncPipe.Close()
	if err != nil {
		return fmt.Errorf("read sync pipe: %w", err)
	}
	if string(msg) != "OK" {
		return fmt.Errorf("parent aborted initialization")
	}

	// Set UTS hostname
	if err := syscall.Sethostname([]byte(hostname)); err != nil {
		return fmt.Errorf("sethostname: %w", err)
	}

	// Configure container-side network interface BEFORE pivot_root (uses host `ip` tool)
	if enableNet {
		if err := SetupContainerNetwork(id, ipCIDR); err != nil {
			return fmt.Errorf("setup container network: %w", err)
		}
	}

	// Isolate mount namespace and pivot into the new root filesystem
	if err := SetupRootFS(rootfs, rootless); err != nil {
		return fmt.Errorf("setup rootfs: %w", err)
	}

	// Resolve command inside the new rootfs
	defaultPath := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	_ = os.Setenv("PATH", defaultPath)

	binPath, err := exec.LookPath(cmdArgs[0])
	if err != nil {
		return fmt.Errorf("command %q not found in container rootfs: %w", cmdArgs[0], err)
	}

	term := os.Getenv("TERM")
	if term == "" {
		term = "xterm-256color"
	}
	env := []string{
		"PATH=" + defaultPath,
		"TERM=" + term,
		"HOME=/root",
		"HOSTNAME=" + hostname,
	}

	// Replace this process with the target command so it runs as PID 1
	if err := syscall.Exec(binPath, cmdArgs, env); err != nil {
		return fmt.Errorf("exec %s: %w", binPath, err)
	}
	return nil
}

func generateID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}