//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"

	spec "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/podman/v6/pkg/krun"
)

func setupRootfs(t *testing.T) {
	t.Helper()
	old := rootfsDir
	rootfsDir = t.TempDir()
	t.Cleanup(func() { rootfsDir = old })
	for name, data := range map[string]string{
		"etc/passwd": "root:x:0:0:root:/root:/bin/sh\nweb:x:33:100:web:/srv:/bin/sh\n",
		"etc/group":  "root:x:0:\nusers:x:100:\nextra:x:200:web\n",
	} {
		path := filepath.Join(rootfsDir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	}
}

func testSpec() *spec.Spec {
	return &spec.Spec{Process: &spec.Process{Cwd: "/"}, Root: &spec.Root{}, Linux: &spec.Linux{}}
}

func TestResolveUser(t *testing.T) {
	setupRootfs(t)
	for _, tc := range []struct {
		user     string
		groups   []string
		uid, gid uint32
		gids     []uint32
		home     string
	}{
		{"", nil, 0, 0, nil, "/root"},
		{"web", nil, 33, 100, []uint32{100, 200}, "/srv"},
		{"web:users", []string{"extra"}, 33, 100, []uint32{100, 200}, "/srv"},
		{"web:0", nil, 33, 0, []uint32{0}, "/srv"},
		{"1234", []string{"77"}, 1234, 0, []uint32{0, 77}, "/"},
	} {
		s := testSpec()
		require.NoError(t, resolveUserErr(s, &krun.GuestConfig{User: tc.user, Groups: tc.groups}), tc.user)
		assert.Equal(t, tc.uid, s.Process.User.UID, tc.user)
		assert.Equal(t, tc.gid, s.Process.User.GID, tc.user)
		assert.Equal(t, tc.gids, s.Process.User.AdditionalGids, tc.user)
		assert.Equal(t, []string{"HOME=" + tc.home}, s.Process.Env, tc.user)
	}
	for _, name := range []string{"nobody", "web:nogroup"} {
		require.Error(t, resolveUserErr(testSpec(), &krun.GuestConfig{User: name}), name)
	}

	s := testSpec()
	s.Process.Env = []string{"HOME=/set"}
	require.NoError(t, resolveUserErr(s, &krun.GuestConfig{}))
	assert.Equal(t, []string{"HOME=/set"}, s.Process.Env)
}

func TestPasswdEntry(t *testing.T) {
	setupRootfs(t)
	passwd := filepath.Join(rootfsDir, "etc/passwd")
	before, err := os.ReadFile(passwd)
	require.NoError(t, err)
	for _, name := range []string{"", "web", "33"} {
		require.NoError(t, resolveUserErr(testSpec(), &krun.GuestConfig{User: name, Passwd: true}))
	}
	s := testSpec()
	s.Root.Readonly = true
	require.NoError(t, resolveUserErr(s, &krun.GuestConfig{User: "1234", Passwd: true}))
	after, err := os.ReadFile(passwd)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))

	for range 2 { // only added once
		require.NoError(t, resolveUserErr(testSpec(), &krun.GuestConfig{User: "1234:5", Passwd: true}))
	}
	after, err = os.ReadFile(passwd)
	require.NoError(t, err)
	assert.Equal(t, string(before)+"1234:*:1234:5:container user:/:/bin/sh\n", string(after))
}

func TestPasswdOutsideRootfs(t *testing.T) {
	setupRootfs(t)
	outside := filepath.Join(t.TempDir(), "passwd")
	require.NoError(t, os.WriteFile(outside, nil, 0o644))
	passwd := filepath.Join(rootfsDir, "etc/passwd")
	require.NoError(t, os.Remove(passwd))
	require.NoError(t, os.Symlink(outside, passwd))
	_ = resolveUserErr(testSpec(), &krun.GuestConfig{User: "1234", Passwd: true})
	b, err := os.ReadFile(outside)
	require.NoError(t, err)
	assert.Empty(t, b, "links in the image do not lead out of it")
}

func TestWorkDir(t *testing.T) {
	setupRootfs(t)
	s := testSpec()
	s.Process.Cwd = "/new/dir"
	require.ErrorContains(t, resolveUserErr(s, &krun.GuestConfig{}), "does not exist")
	if os.Geteuid() == 0 {
		require.NoError(t, resolveUserErr(s, &krun.GuestConfig{CreateWorkDir: true}))
		assert.DirExists(t, filepath.Join(rootfsDir, "new/dir"))
	}
	s.Process.Cwd = "/etc/passwd"
	require.ErrorContains(t, resolveUserErr(s, &krun.GuestConfig{}), "not a directory")
	s.Process.Cwd = "/vol/sub"
	s.Mounts = []spec.Mount{{Destination: "/vol"}}
	require.NoError(t, resolveUserErr(s, &krun.GuestConfig{}))
}

func TestAdaptSpecMounts(t *testing.T) {
	setupRootfs(t)
	s := testSpec()
	s.Linux.Namespaces = []spec.LinuxNamespace{{Type: spec.PIDNamespace}, {Type: spec.NetworkNamespace}}
	s.Mounts = []spec.Mount{{Type: "bind", Source: "/Users/me", Destination: "/me"}}
	require.ErrorContains(t, adaptSpec(s, &krun.GuestConfig{}), "not shared")

	s.Mounts = []spec.Mount{{Type: "proc", Source: "proc", Destination: "/proc"}}
	require.NoError(t, adaptSpec(s, &krun.GuestConfig{}))
	assert.Equal(t, []spec.LinuxNamespace{{Type: spec.PIDNamespace}}, s.Linux.Namespaces)
	assert.Equal(t, rootfsDir, s.Root.Path)
}

func resolveUserErr(config *spec.Spec, cfg *krun.GuestConfig) error {
	_, err := resolveUser(config, cfg)
	return err
}
