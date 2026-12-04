//go:build !remote

package libpod

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	spec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVMSize(t *testing.T) {
	resources := func(quota int64, period uint64, limit int64) *spec.Spec {
		return &spec.Spec{Linux: &spec.Linux{Resources: &spec.LinuxResources{
			CPU:    &spec.LinuxCPU{Quota: &quota, Period: &period},
			Memory: &spec.LinuxMemory{Limit: &limit},
		}}}
	}
	for _, tc := range []struct {
		name   string
		spec   *spec.Spec
		cpus   uint
		memory uint64
	}{
		{"no limits", &spec.Spec{}, defaultVMCPUs, defaultVMMemoryMiB},
		{"unlimited", resources(-1, 100000, -1), defaultVMCPUs, defaultVMMemoryMiB},
		{"rounded up", resources(150000, 100000, 512*mib+1), 2, 513 + vmMemoryOverheadMiB},
		{"small", resources(1000, 100000, 6*mib), 1, minVMMemoryMiB},
	} {
		cpus, memory := vmSize(tc.spec)
		assert.Equal(t, tc.cpus, cpus, tc.name)
		assert.Equal(t, tc.memory, memory, tc.name)
	}
}

func TestPacketReader(t *testing.T) {
	stream := []byte{0, 0, 0, 3, 2, 'a', 'b', 0, 0, 0, 2, 3, 'c', 0, 0, 0, 9, 2}
	r := &packetReader{bufio.NewReader(bytes.NewReader(stream))}
	buf := make([]byte, 8)
	for _, want := range []string{"\x02ab", "\x03c"} {
		n, err := r.Read(buf)
		require.NoError(t, err)
		assert.Equal(t, want, string(buf[:n]))
	}
	_, err := r.Read(buf)
	require.ErrorContains(t, err, "too long")

	_, err = (&packetReader{bufio.NewReader(bytes.NewReader(nil))}).Read(buf)
	assert.ErrorIs(t, err, io.EOF)
}

func TestCopyForGuest(t *testing.T) {
	src, dst := filepath.Join(t.TempDir(), "src"), filepath.Join(t.TempDir(), "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "d"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "d", "f"), []byte("f"), 0o644))
	require.NoError(t, os.Symlink("/outside", filepath.Join(src, "link")))
	require.NoError(t, copyForGuest(src, dst))

	b, err := os.ReadFile(filepath.Join(dst, "d", "f"))
	require.NoError(t, err)
	assert.Equal(t, "f", string(b))
	st, err := os.Stat(filepath.Join(dst, "d", "f"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), st.Mode())
	link, err := os.Readlink(filepath.Join(dst, "link"))
	require.NoError(t, err)
	assert.Equal(t, "/outside", link, "links are copied, not followed")

	require.NoError(t, copyForGuest(filepath.Join(src, "d", "f"), filepath.Join(dst, "file")))
	assert.FileExists(t, filepath.Join(dst, "file"))
}

func TestOwnedByLibpod(t *testing.T) {
	ctr := &Container{config: &ContainerConfig{}, state: &ContainerState{RunDir: "/run/c"}}
	ctr.config.StaticDir = "/static/c"
	r := &KrunmonOCIRuntime{}
	for path, want := range map[string]bool{
		"/run/c/hosts":       true,
		"/static/c/a/b":      true,
		"/run/c2/hosts":      false,
		"/run/c/../other":    false,
		"/Users/me":          false,
		"relative":           false,
		"/static/c/../../me": false,
	} {
		assert.Equal(t, want, r.ownedByLibpod(ctr, path), path)
	}
}
