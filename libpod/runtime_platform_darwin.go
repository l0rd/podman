//go:build !remote

package libpod

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"go.podman.io/common/pkg/config"
	"go.podman.io/image/v5/types"
	"go.podman.io/storage"
	"go.podman.io/storage/pkg/fileutils"
	"golang.org/x/sys/unix"
)

// sockCloexec is zero: darwin sockets cannot be created close-on-exec, so
// the few sockets that need it set FD_CLOEXEC after creation.
const sockCloexec = 0

// runtimeNeedsUserns is always false on darwin. Podman runs as the macOS
// user and never needs a user namespace on the host: containers run as root
// of their own guest kernel.
func runtimeNeedsUserns() (bool, error) {
	return false, nil
}

// krunmonRuntimeName is the OCI runtime of the darwin engine: krunmon runs
// each container in its own libkrun microVM and replaces conmon.
const krunmonRuntimeName = "krunmon"

// initOCIRuntimes sets up the darwin OCI runtime. Without krunmon, image
// commands work, while creating or starting containers fails with
// ErrRuntimeUnavailable.
func (r *Runtime) initOCIRuntimes() error {
	krunmon, err := newKrunmonOCIRuntime(r.config)
	if err == nil {
		r.ociRuntimes = map[string]OCIRuntime{krunmonRuntimeName: krunmon}
		r.defaultOCIRuntime = krunmon
		return nil
	}
	logrus.Debugf("Containers are not available: %v", err)

	// Built directly rather than with getMissingRuntime, which logs an
	// error meant for containers whose runtime has disappeared.
	rt := &MissingRuntime{
		name:       krunmonRuntimeName,
		exitsDir:   filepath.Join(r.config.Engine.TmpDir, "exits"),
		persistDir: filepath.Join(r.config.Engine.TmpDir, "persist"),
	}
	r.ociRuntimes = map[string]OCIRuntime{krunmonRuntimeName: rt}
	r.defaultOCIRuntime = rt
	return nil
}

// readUptime returns how long the host has been running, from the boot time
// the kernel reports.
func readUptime() (time.Duration, error) {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return 0, fmt.Errorf("reading kern.boottime: %w", err)
	}
	return time.Since(time.Unix(tv.Unix())), nil
}

// setPlatformImageContext makes images default to linux: containers run in a
// Linux microVM, so pulls must not pick the host OS (darwin) from manifest
// lists. An explicit --os or --platform still wins.
func setPlatformImageContext(sys *types.SystemContext) {
	if sys.OSChoice == "" {
		sys.OSChoice = "linux"
	}
}

// defaultGraphDriver stores image layers as ext4 disk images, which are
// attached to the microVM of each container.
const defaultGraphDriver = "ext4img"

// upperTemplateOption is the graph driver option for the empty ext4 file
// system that the writable disk of a container is cloned from.
const upperTemplateOption = defaultGraphDriver + ".upper_template"

// Files that krunmon needs, in the krun directory next to it.
const (
	kernelFile        = "kernel"
	initramfsFile     = "initramfs.cpio.gz"
	upperTemplateFile = "upper-template.ext4"
)

// krunDataFile returns the path of a file that comes with krunmon.
func krunDataFile(cfg *config.Config, name string) (string, error) {
	krunmon, err := cfg.FindHelperBinary(krunmonRuntimeName, false)
	if err != nil {
		return "", err
	}
	// Package managers may link the binary to where the files are.
	if krunmon, err = filepath.EvalSymlinks(krunmon); err != nil {
		return "", err
	}
	file := filepath.Join(filepath.Dir(krunmon), "krun", name)
	if err := fileutils.Exists(file); err != nil {
		return "", err
	}
	return file, nil
}

// setPlatformStorageDefaults selects the graph driver if nothing else does.
// It is named explicitly, rather than left to c/storage, because a store may
// also hold a vfs driver: c/storage never picks an existing one by itself, and
// refuses to choose between several.
func setPlatformStorageDefaults(opts *storage.StoreOptions, cfg *config.Config) {
	if opts.GraphDriverName == "" {
		opts.GraphDriverName = defaultGraphDriver
	}
	if opts.GraphDriverName != defaultGraphDriver {
		return
	}
	for _, option := range opts.GraphDriverOptions {
		if strings.HasPrefix(option, upperTemplateOption+"=") {
			return
		}
	}
	// Image commands work without the template.
	template, err := krunDataFile(cfg, upperTemplateFile)
	if err != nil {
		logrus.Debugf("Writable layers are not available: %v", err)
		return
	}
	opts.GraphDriverOptions = append(slices.Clone(opts.GraphDriverOptions), upperTemplateOption+"="+template)
}
