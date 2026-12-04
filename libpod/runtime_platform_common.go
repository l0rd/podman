//go:build !remote && (linux || freebsd)

package libpod

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"go.podman.io/buildah/pkg/util"
	"go.podman.io/common/pkg/config"
	"go.podman.io/image/v5/types"
	"go.podman.io/podman/v6/libpod/define"
	"go.podman.io/storage"
	"go.podman.io/storage/pkg/unshare"
	"golang.org/x/sys/unix"
)

// sockCloexec is or-ed into socket types to create close-on-exec sockets.
const sockCloexec = unix.SOCK_CLOEXEC

// runtimeNeedsUserns reports whether the runtime must run in a user
// namespace to manage containers, which is the case for rootless users
// without CAP_SYS_ADMIN.
func runtimeNeedsUserns() (bool, error) {
	if os.Geteuid() != 0 {
		return true, nil
	}
	hasCapSysAdmin, err := unshare.HasCapSysAdmin()
	if err != nil {
		return false, err
	}
	return !hasCapSysAdmin, nil
}

// initOCIRuntimes finds conmon and sets up the configured OCI runtimes and
// the default one.
func (r *Runtime) initOCIRuntimes() error {
	// Find a working conmon binary
	cPath, err := r.config.FindConmon()
	if err != nil {
		return err
	}
	r.conmonPath = cPath

	// Get us at least one working OCI runtime.
	r.ociRuntimes = make(map[string]OCIRuntime)

	// Initialize remaining OCI runtimes
	var defaultOCIRuntimeErr error
	for name, paths := range r.config.Engine.OCIRuntimes {
		ociRuntime, err := newConmonOCIRuntime(name, paths, r.conmonPath, r.runtimeFlags, r.config)
		if err != nil {
			// Don't fatally error.
			// This will allow us to ship configs including optional
			// runtimes that might not be installed (crun, kata).
			// Only an infof so default configs don't spec errors.
			logrus.Debugf("Configured OCI runtime %s initialization failed: %v", name, err)
			if name == r.config.Engine.OCIRuntime {
				defaultOCIRuntimeErr = err
			}
			continue
		}

		r.ociRuntimes[name] = ociRuntime
	}

	// Do we have a default OCI runtime?
	if r.config.Engine.OCIRuntime != "" {
		// If the string starts with / it's a path to a runtime
		// executable.
		if strings.HasPrefix(r.config.Engine.OCIRuntime, "/") {
			ociRuntime, err := newConmonOCIRuntime(r.config.Engine.OCIRuntime, []string{r.config.Engine.OCIRuntime}, r.conmonPath, r.runtimeFlags, r.config)
			if err != nil {
				return err
			}

			r.ociRuntimes[r.config.Engine.OCIRuntime] = ociRuntime
			r.defaultOCIRuntime = ociRuntime
		} else {
			ociRuntime, ok := r.ociRuntimes[r.config.Engine.OCIRuntime]
			if !ok {
				if defaultOCIRuntimeErr != nil {
					return fmt.Errorf("default OCI runtime %q failed to initialize: %w", r.config.Engine.OCIRuntime, defaultOCIRuntimeErr)
				}
				return fmt.Errorf("default OCI runtime %q not found: %w", r.config.Engine.OCIRuntime, define.ErrInvalidArg)
			}
			r.defaultOCIRuntime = ociRuntime
		}
	}
	logrus.Debugf("Using OCI runtime %q", r.defaultOCIRuntime.Path())

	// Do we have at least one valid OCI runtime?
	if len(r.ociRuntimes) == 0 {
		return fmt.Errorf("no OCI runtime has been configured: %w", define.ErrInvalidArg)
	}

	// Do we have a default runtime?
	if r.defaultOCIRuntime == nil {
		return fmt.Errorf("no default OCI runtime was configured: %w", define.ErrInvalidArg)
	}

	return nil
}

// readUptime returns how long the host has been running.
func readUptime() (time.Duration, error) {
	return util.ReadUptime()
}

// setPlatformImageContext adjusts the image system context to the platform.
// Containers share the host's OS, so nothing changes.
func setPlatformImageContext(_ *types.SystemContext) {}

// setPlatformStorageDefaults adjusts the storage options that neither the
// configuration nor the database sets. c/storage has the right defaults.
func setPlatformStorageDefaults(_ *storage.StoreOptions, _ *config.Config) {}
