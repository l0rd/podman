//go:build linux

// krun-init is the init of the microVM that runs a container on darwin. It is
// PID 1 in an initramfs that also holds a static crun. It stacks the image
// layers and the writable disk of the container, adapts the OCI runtime spec
// that libpod wrote to the guest, runs it with crun, and talks to krunmon on
// the host over vsock.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"go.podman.io/podman/v6/pkg/krun"
	"golang.org/x/sys/unix"
)

const (
	runDir    = "/run/krun"
	shareDir  = runDir + "/share"
	filesDir  = runDir + "/files"
	sharesDir = runDir + "/shares"
	disksDir  = runDir + "/disks"
	bundleDir = runDir + "/bundle"
	hideDir   = runDir + "/hide"
	upperDir  = "/u"
	layersDir = "/l" // short, as it is repeated in the overlayfs options

	crunPath    = "/bin/crun"
	crunRoot    = "/run/crun"
	crunLog     = runDir + "/crun.log"
	pidFile     = runDir + "/pid"
	containerID = "container"
	cgroupPath  = "/container"
)

// rootfsDir is where the root filesystem of the container is. Tests change it.
var rootfsDir = runDir + "/rootfs"

func main() {
	if os.Getpid() != 1 {
		fmt.Fprintln(os.Stderr, "krun-init must run as the init of a microVM")
		os.Exit(1)
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "krun-init:", err)
	}
	powerOff()
}

func powerOff() {
	unix.Sync()
	_ = unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF)
	select {}
}

func run() error {
	if err := setupSystem(); err != nil {
		return err
	}
	control, err := dial(krun.StreamControl)
	if err != nil {
		return err
	}
	ctr := &container{
		procs:   newProcesses(),
		console: &console{},
		windows: map[string]*window{
			krun.StreamStdout: newWindow(krun.OutputWindow),
			krun.StreamStderr: newWindow(krun.OutputWindow),
		},
	}
	host := newHost(control, ctr.console, ctr.windows)

	if err := ctr.start(); err != nil {
		// The host shows this to the user.
		host.send(krun.Event{Event: krun.EventFailed, Error: err.Error()})
		host.waitPowerOff()
		return err
	}
	host.send(krun.Event{Event: krun.EventStarted})
	go host.serve(ctr)

	event := ctr.wait()
	if err := ctr.unmount(); err != nil {
		fmt.Fprintln(os.Stderr, "krun-init:", err)
	}
	host.send(event)
	host.waitPowerOff()
	return nil
}

func mount(source, target, fstype string, flags uintptr, data string) error {
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	if err := unix.Mount(source, target, fstype, flags, data); err != nil {
		return fmt.Errorf("mounting %s (%s) on %s: %w", source, fstype, target, err)
	}
	return nil
}

// setupSystem sets up the guest itself.
func setupSystem() error {
	// A container cannot pivot_root away from the initramfs, which is the
	// root of the mount tree. A bind mount of it can be replaced.
	if err := mount("/", "/newroot", "", unix.MS_BIND, ""); err != nil {
		return err
	}
	if err := os.Chdir("/newroot"); err != nil {
		return err
	}
	if err := unix.Mount(".", "/", "", unix.MS_MOVE, ""); err != nil {
		return fmt.Errorf("moving the root mount: %w", err)
	}
	if err := unix.Chroot("."); err != nil {
		return err
	}
	if err := os.Chdir("/"); err != nil {
		return err
	}

	const safe = unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC
	for _, m := range []struct {
		source, target, fstype string
		flags                  uintptr
		data                   string
	}{
		{"proc", "/proc", "proc", safe, ""},
		{"sysfs", "/sys", "sysfs", safe, ""},
		{"devtmpfs", "/dev", "devtmpfs", unix.MS_NOSUID, ""},
		{"cgroup2", "/sys/fs/cgroup", "cgroup2", safe, ""},
		{"tmpfs", "/run", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=0755"},
		{"tmpfs", "/tmp", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=1777"},
		{krun.ShareTag, shareDir, "virtiofs", safe | unix.MS_RDONLY, ""},
	} {
		if err := mount(m.source, m.target, m.fstype, m.flags, m.data); err != nil {
			return err
		}
	}
	if err := loopbackUp(); err != nil {
		return fmt.Errorf("bringing up the loopback interface: %w", err)
	}
	return nil
}

func loopbackUp() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}

// dial opens a stream to the host.
func dial(stream string) (*os.File, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.Connect(fd, &unix.SockaddrVM{CID: krun.HostCID, Port: krun.Port}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("connecting to the host: %w", err)
	}
	f := os.NewFile(uintptr(fd), stream)
	if _, err := io.WriteString(f, stream+"\n"); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func readJSON(name string, v any) error {
	b, err := os.ReadFile(filepath.Join(shareDir, name))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("parsing %s: %w", name, err)
	}
	return nil
}

// disks maps the IDs of the virtio-blk devices to their device nodes.
func disks() (map[string]string, error) {
	dirs, err := filepath.Glob("/sys/block/vd*")
	if err != nil {
		return nil, err
	}
	res := map[string]string{}
	for _, dir := range dirs {
		b, err := os.ReadFile(filepath.Join(dir, "serial"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		res[strings.TrimRight(string(b), "\x00\n ")] = filepath.Join("/dev", filepath.Base(dir))
	}
	return res, nil
}

// mountRootfs stacks the disks of the container at rootfsDir.
func mountRootfs(cfg *krun.GuestConfig) error {
	devices, err := disks()
	if err != nil {
		return err
	}
	device := func(id string) (string, error) {
		dev, ok := devices[id]
		if !ok {
			return "", fmt.Errorf("no disk %q", id)
		}
		return dev, nil
	}

	var lower []string // the bottom one first
	for i, id := range cfg.Layers {
		dev, err := device(id)
		if err != nil {
			return err
		}
		dir := fmt.Sprintf("%s/%d", layersDir, i)
		if err := mount(dev, dir, "ext4", unix.MS_RDONLY, ""); err != nil {
			return err
		}
		lower = append(lower, dir)
	}

	// Every layer has a /lost+found, which is not in the image. Hide it with
	// a whiteout, in a layer of its own to keep it out of the writable one.
	if err := os.MkdirAll(hideDir, 0o755); err != nil {
		return err
	}
	if err := unix.Mknod(filepath.Join(hideDir, "lost+found"), unix.S_IFCHR, 0); err != nil {
		return fmt.Errorf("hiding lost+found: %w", err)
	}
	lower = append(lower, hideDir)
	slices.Reverse(lower)

	dev, err := device(cfg.Upper)
	if err != nil {
		return err
	}
	if err := mount(dev, upperDir, "ext4", 0, "discard"); err != nil {
		return err
	}
	upper, work := filepath.Join(upperDir, "upper"), filepath.Join(upperDir, "work")
	for _, dir := range []string{upper, work} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return mount("overlay", rootfsDir, "overlay", 0,
		// index=off: with an index, the upper directory would only go with the
		// very same lower ones, and hideDir is new on each boot.
		fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s,index=off", strings.Join(lower, ":"), upper, work))
}

// copyTree copies a file or directory of the share to the guest, so that the
// container can write to it.
func copyTree(src, dst string) error {
	st, err := os.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case st.IsDir():
		if err := os.MkdirAll(dst, 0o700); err != nil {
			return err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
				return err
			}
		}
	case st.Mode().IsRegular():
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		b, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		if err := os.WriteFile(dst, b, 0o600); err != nil {
			return err
		}
	case st.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dst)
	default:
		return fmt.Errorf("%s: not a file or directory", src)
	}
	return os.Chmod(dst, st.Mode().Perm())
}

func exitCode(status syscall.WaitStatus) int {
	if status.Signaled() {
		return 128 + int(status.Signal())
	}
	return status.ExitStatus()
}
