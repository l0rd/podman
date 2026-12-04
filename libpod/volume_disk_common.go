//go:build !remote && (linux || freebsd)

package libpod

// isGuestDisk returns whether the volume is a disk that only a guest mounts.
func (v *Volume) isGuestDisk() bool {
	return false
}

// createGuestDisk creates the disk of a volume that isGuestDisk.
func (v *Volume) createGuestDisk(_ string) error {
	return nil
}
