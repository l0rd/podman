//go:build !remote && (linux || freebsd)

package libpod

import (
	runcuser "github.com/moby/sys/user"
	"go.podman.io/podman/v6/pkg/lookup"
)

// rootfsOnHost is whether the root filesystem of a container can be mounted
// on the host, and so be read and changed before the container starts.
const rootfsOnHost = true

// liveNetworkChanges is whether running containers can join and leave
// networks.
const liveNetworkChanges = true

// defaultRootUID and defaultRootGID return the host IDs of root in a container
// without ID mappings.
func defaultRootUID() int { return 0 }
func defaultRootGID() int { return 0 }

// needRootfsOnHost returns an error if rootfsOnHost is false.
func needRootfsOnHost(_ string) error { return nil }

// mountContainerImage mounts the storage of the container.
func (c *Container) mountContainerImage() (string, error) {
	return c.runtime.storageService.MountContainerImage(c.ID())
}

// lookupExecUser looks up the user the container runs as.
func (c *Container) lookupExecUser(overrides *lookup.Overrides) (*runcuser.ExecUser, error) {
	return lookup.GetUserGroupInfo(c.state.Mountpoint, c.config.User, overrides)
}

// lookupContainerGroups looks up the additional groups of the container.
func (c *Container) lookupContainerGroups(overrides *lookup.Overrides) ([]uint32, error) {
	return lookup.GetContainerGroups(c.config.Groups, c.state.Mountpoint, overrides)
}
