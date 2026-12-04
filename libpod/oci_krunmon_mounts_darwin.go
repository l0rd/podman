//go:build !remote

package libpod

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/sirupsen/logrus"
	"go.podman.io/podman/v6/pkg/krun"
)

// guestPlan is how the bind mounts and volumes of a container reach its
// guest.
type guestPlan struct {
	mounts  map[string]krun.Mount
	volumes []krun.Volume
	// shares are the virtio-fs shares besides krun.ShareTag.
	shares []krun.Share
	// disks are those of disk volumes.
	disks []krun.Disk
	// prepared are the named volumes that the guest prepares, to update
	// once it did.
	prepared []*Volume
	// guest is the configuration of the guest, without the network.
	guest krun.GuestConfig
}

// writeGuestDir prepares the directory with the files of libpod that the guest
// needs, and decides how the other bind mounts reach the guest.
func (r *KrunmonOCIRuntime) writeGuestDir(ctr *Container, dir string, layers []string) (*guestPlan, error) {
	s, err := r.readSpec(ctr)
	if err != nil {
		return nil, err
	}
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}

	plan := &guestPlan{mounts: map[string]krun.Mount{}}
	disks := map[string]string{} // mount point of a disk volume to its disk ID
	for _, nv := range ctr.config.NamedVolumes {
		vol, err := ctr.runtime.state.Volume(nv.Name)
		if err != nil {
			return nil, fmt.Errorf("retrieving volume %s: %w", nv.Name, err)
		}
		if err := plan.addVolume(vol, nv); err != nil {
			return nil, err
		}
		if vol.isGuestDisk() {
			if _, ok := disks[vol.config.MountPoint]; !ok {
				id := fmt.Sprintf("vol%d", len(plan.disks))
				disks[vol.config.MountPoint] = id
				plan.disks = append(plan.disks, krun.Disk{ID: id, Path: vol.diskPath(), Lock: true})
			}
		}
	}

	shares := map[string]int{} // host directory to index in plan.shares
	for _, m := range s.Mounts {
		if _, ok := plan.mounts[m.Source]; ok || !isBindMount(m) {
			continue
		}
		if r.ownedByLibpod(ctr, m.Source) {
			name := fmt.Sprintf("file%d", len(plan.mounts))
			if err := copyForGuest(m.Source, filepath.Join(dir, name)); err != nil {
				return nil, err
			}
			plan.mounts[m.Source] = krun.Mount{File: name}
			continue
		}
		if mount, ok := diskMount(disks, m.Source); ok {
			plan.mounts[m.Source] = mount
			continue
		}

		// Anything else is shared from the host.
		source, err := filepath.EvalSymlinks(m.Source)
		if err != nil {
			return nil, fmt.Errorf("mounting %s on %s: %v", m.Source, m.Destination, err) //nolint:errorlint // a missing source is not a missing command
		}
		st, err := os.Stat(source)
		if err != nil {
			return nil, err
		}
		share, rel := source, ""
		if !st.IsDir() {
			// virtio-fs shares directories: the guest only mounts the
			// file, but sees the others in its directory.
			share, rel = filepath.Dir(source), filepath.Base(source)
		}
		i, ok := shares[share]
		if !ok {
			i = len(plan.shares)
			shares[share] = i
			plan.shares = append(plan.shares, krun.Share{Tag: fmt.Sprintf("share%d", i), Path: share, ReadOnly: true})
		}
		if !slices.Contains(m.Options, "ro") {
			plan.shares[i].ReadOnly = false
		}
		plan.mounts[m.Source] = krun.Mount{Share: plan.shares[i].Tag, Path: rel}
	}

	if err := writeJSON(filepath.Join(dir, krun.SpecFile), s); err != nil {
		return nil, err
	}
	plan.guest = krun.GuestConfig{
		Layers:        layers,
		Upper:         "upper",
		User:          ctr.config.User,
		Groups:        ctr.config.Groups,
		Passwd:        ctr.config.Passwd == nil || *ctr.config.Passwd,
		CreateWorkDir: ctr.config.CreateWorkingDir,
		Mounts:        plan.mounts,
		Volumes:       plan.volumes,
		Stdin:         ctr.config.Stdin,
	}
	return plan, nil
}

// writeGuestConfig writes the configuration of the guest.
func (r *KrunmonOCIRuntime) writeGuestConfig(dir string, plan *guestPlan, interfaces []krun.Interface) error {
	cfg := plan.guest
	cfg.Interfaces = interfaces
	return writeJSON(filepath.Join(dir, krun.GuestConfigFile), cfg)
}

// diskMount returns how the guest finds a path in a disk volume.
func diskMount(disks map[string]string, source string) (krun.Mount, bool) {
	for mountPoint, id := range disks {
		if rel, err := filepath.Rel(mountPoint, source); err == nil && filepath.IsLocal(rel) {
			if rel == "." {
				rel = ""
			}
			return krun.Mount{Disk: id, Path: rel}, true
		}
	}
	return krun.Mount{}, false
}

// addVolume asks the guest to do the copy up and the chown that libpod does on
// the host elsewhere.
func (p *guestPlan) addVolume(vol *Volume, nv *ContainerNamedVolume) error {
	vol.lock.Lock()
	defer vol.lock.Unlock()
	if err := vol.update(); err != nil {
		return err
	}
	_, noCopy := vol.config.Options["nocopy"]
	v := krun.Volume{
		Destination: nv.Dest,
		CopyUp:      vol.state.NeedsCopyUp && !noCopy && !slices.Contains(nv.Options, "nocopy") && len(nv.SubPath) == 0,
		Chown:       vol.state.NeedsChown && !vol.UsesVolumeDriver(),
	}
	if v.CopyUp || v.Chown {
		p.volumes = append(p.volumes, v)
		p.prepared = append(p.prepared, vol)
	}
	return nil
}

// volumesPrepared records that the guest prepared the volumes.
func (p *guestPlan) volumesPrepared() {
	for _, vol := range p.prepared {
		if err := func() error {
			vol.lock.Lock()
			defer vol.lock.Unlock()
			if err := vol.update(); err != nil {
				return err
			}
			vol.state.NeedsCopyUp = false
			vol.state.NeedsChown = false
			return vol.save()
		}(); err != nil && !errors.Is(err, os.ErrNotExist) {
			logrus.Errorf("Saving the state of volume %s: %v", vol.Name(), err)
		}
	}
}
