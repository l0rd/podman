//go:build !remote

package libpod

import (
	"fmt"
	"os"
	"path/filepath"

	"go.podman.io/podman/v6/libpod/define"
	"golang.org/x/sys/unix"
)

const (
	// volumeTypeDisk is the type of a local volume that is an ext4 disk,
	// attached to the VM of a container that uses it.
	volumeTypeDisk = "disk"
	// volumeDiskFile is the disk of such a volume, in its directory.
	volumeDiskFile = "volume.ext4"
)

func (v *Volume) isGuestDisk() bool {
	return v.config.Driver == define.VolumeDriverLocal && v.config.Options["type"] == volumeTypeDisk
}

// diskPath returns the path of the disk of a volume that isGuestDisk.
func (v *Volume) diskPath() string {
	return filepath.Join(filepath.Dir(v.config.MountPoint), volumeDiskFile)
}

// createGuestDisk clones the empty ext4 template that writable layers come
// from. The clone takes no space until it is written to.
func (v *Volume) createGuestDisk(dir string) error {
	if !v.isGuestDisk() {
		return nil
	}
	for key := range v.config.Options {
		switch key {
		case "type", "uid", "gid", "copy", "nocopy":
		default:
			return fmt.Errorf("volume option %s with type=disk: %w", key, define.ErrNotImplemented)
		}
	}
	template, err := krunDataFile(v.runtime.config, upperTemplateFile)
	if err != nil {
		return fmt.Errorf("creating the disk of volume %s: %w", v.Name(), err)
	}
	disk := filepath.Join(dir, volumeDiskFile)
	if err := unix.Clonefile(template, disk, unix.CLONE_NOFOLLOW); err != nil {
		return fmt.Errorf("creating the disk of volume %s: cloning %s: %w", v.Name(), template, err)
	}
	return os.Chmod(disk, 0o600)
}
