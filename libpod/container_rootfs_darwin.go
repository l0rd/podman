//go:build !remote

package libpod

import (
	"fmt"
	"os"
	"path/filepath"

	runcuser "github.com/moby/sys/user"
	"go.podman.io/podman/v6/libpod/define"
	"go.podman.io/podman/v6/pkg/lookup"
)

// rootfsOnHost is false: the root filesystem of a container is a stack of
// ext4 images, which only the guest kernel can mount. The guest init does what
// libpod does on the host elsewhere, such as resolving the container's user.
const rootfsOnHost = false

// liveNetworkChanges is false: the network devices of a microVM are fixed when
// it boots.
const liveNetworkChanges = false

// defaultRootUID and defaultRootGID return the host IDs of root in a container
// without ID mappings. Files for the container are owned by the macOS user,
// and the guest sees them as owned by root.
func defaultRootUID() int { return os.Getuid() }
func defaultRootGID() int { return os.Getgid() }

// needRootfsOnHost returns an error for what needs the root filesystem of a
// container on the host.
func needRootfsOnHost(what string) error {
	return fmt.Errorf("%s on darwin: %w", what, define.ErrNotImplemented)
}

// mountContainerImage returns an empty directory, which stands for the root
// filesystem where libpod needs a path on the host.
func (c *Container) mountContainerImage() (string, error) {
	dir := filepath.Join(c.state.RunDir, "rootfs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// lookupExecUser returns root as a placeholder: the guest resolves the user.
func (c *Container) lookupExecUser(_ *lookup.Overrides) (*runcuser.ExecUser, error) {
	return &runcuser.ExecUser{}, nil
}

// lookupContainerGroups returns nothing: the guest resolves the groups.
func (c *Container) lookupContainerGroups(_ *lookup.Overrides) ([]uint32, error) {
	return nil, nil
}
