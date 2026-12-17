package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGPUAccessPolicy(t *testing.T) {
	reg := defaultRegistry()
	space := t.TempDir()
	child := filepath.Join(space, "child")
	if got := resolveSpacePolicy(reg, nil, space); got.GPUAccess {
		t.Fatal("GPU access must be off by default")
	}
	reg.Defaults.GPUAccess = true
	if got := resolveSpacePolicy(reg, nil, space); !got.GPUAccess {
		t.Fatal("global GPU access not inherited")
	}
	sp := defaultSpacePolicy("test")
	sp.GPUAccess = boolPtr(false)
	reg.Spaces[space] = sp
	if got := resolveSpacePolicy(reg, nil, child); got.GPUAccess || got.InheritedFrom != space {
		t.Fatalf("explicit denial must override the default and be inherited, got access=%v from=%q", got.GPUAccess, got.InheritedFrom)
	}
	reg.Defaults.GPUAccess = false
	sp.GPUAccess = boolPtr(true)
	reg.Spaces[space] = sp
	if got := resolveSpacePolicy(reg, nil, child); !got.GPUAccess || got.InheritedFrom != space {
		t.Fatalf("explicit opt-in must be inherited, got access=%v from=%q", got.GPUAccess, got.InheritedFrom)
	}
}

func TestDRMSysfsArgs(t *testing.T) {
	sys := t.TempDir()
	device := filepath.Join(sys, "devices", "pci0000:00", "0000:00:02.0")
	node := filepath.Join(device, "drm", "renderD128")
	classPath := filepath.Join(sys, "class", "drm", "renderD128")
	charPath := filepath.Join(sys, "dev", "char", "226:128")
	for _, path := range []string{node, filepath.Dir(classPath), filepath.Dir(charPath)} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(node, "dev"), []byte("226:128\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		classPath:                     node,
		charPath:                      node,
		filepath.Join(node, "device"): device,
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	bound := map[string]bool{}
	links := []string{"--symlink", node, classPath, "--symlink", node, charPath}
	want := append([]string{"--ro-bind-try", device, device}, links...)
	if got := gpuDRMSysfsArgs(sys, "renderD128", bound); !slices.Equal(got, want) {
		t.Fatalf("GPU device metadata: got %q, want %q", got, want)
	}
	if got := gpuDRMSysfsArgs(sys, "renderD128", bound); !slices.Equal(got, links) {
		t.Fatalf("unexpected duplicate metadata bind: %q", got)
	}
	if err := os.Symlink("/", filepath.Join(sys, "class", "drm", "renderD129")); err != nil {
		t.Fatal(err)
	}
	if got := gpuDRMSysfsArgs(sys, "renderD129", bound); len(got) > 0 {
		t.Fatalf("metadata outside sysfs devices must not be bound: %q", got)
	}
}

func TestGPUDeviceSelection(t *testing.T) {
	for _, name := range []string{"renderD128", "nvidia0", "nvidiactl", "nvidia-uvm", "kfd"} {
		if !numberedGPUNode(name, "renderD") && !nvidiaOrComputeNode(name) {
			t.Errorf("GPU node not recognized: %s", name)
		}
	}
	for _, name := range []string{"card0", "nvidia", "nvidia-other", "renderD", "renderD128.tmp", "input", "mem"} {
		if numberedGPUNode(name, "renderD") || nvidiaOrComputeNode(name) {
			t.Errorf("unexpected GPU node: %s", name)
		}
	}
	dev := t.TempDir()
	if err := os.Symlink("/dev/null", filepath.Join(dev, "nvidia0")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dev, "kfd"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := gpuDeviceArgs(dev, t.TempDir()); len(got) != 0 {
		t.Fatalf("non-device files or symlinks must not be passed through: %q", got)
	}
}

func TestGPUDeviceArgsNVIDIAInitstate(t *testing.T) {
	dev := t.TempDir()
	sys := t.TempDir()
	for _, name := range []string{"nvidia-uvm", "nvidia0"} {
		if err := os.WriteFile(filepath.Join(dev, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var want []string
	for _, name := range []string{"nvidia", "nvidia_uvm"} {
		path := filepath.Join(sys, "module", name, "initstate")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("live\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		want = append(want, "--ro-bind-try", path, path)
	}
	want = append([]string{
		"--dev-bind-try", filepath.Join(dev, "nvidia-uvm"), filepath.Join(dev, "nvidia-uvm"),
		"--dev-bind-try", filepath.Join(dev, "nvidia0"), filepath.Join(dev, "nvidia0"),
	}, want...)
	got := gpuDeviceArgsWithDeviceCheck(dev, sys, func(string) bool { return true })
	if !slices.Equal(got, want) {
		t.Fatalf("GPU args: got %q, want %q", got, want)
	}

	// Missing optional state files are skipped, and symlinked files are rejected.
	if err := os.Remove(filepath.Join(sys, "module", "nvidia_uvm", "initstate")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sys, "module", "nvidia_uvm", "target"), []byte("live\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(sys, "module", "nvidia_uvm", "initstate")); err != nil {
		t.Fatal(err)
	}
	if got := gpuDeviceArgsWithDeviceCheck(dev, sys, func(string) bool { return true }); !slices.Equal(got, want[:9]) {
		t.Fatalf("missing or symlinked initstate should be skipped: got %q, want %q", got, want[:9])
	}
}

func TestGPUDeviceArgsDoesNotMountNVIDIAInitstateWithoutNVIDIA(t *testing.T) {
	dev := t.TempDir()
	sys := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dev, "dri"), 0o755); err != nil {
		t.Fatal(err)
	}
	// An ordinary file named like a NVIDIA node must not enable the mounts.
	if err := os.WriteFile(filepath.Join(dev, "nvidia0"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"nvidia", "nvidia_uvm"} {
		path := filepath.Join(sys, "module", name, "initstate")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("live\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := gpuDeviceArgsWithDeviceCheck(dev, sys, func(string) bool { return false }); len(got) != 0 {
		t.Fatalf("NVIDIA initstate mounts must require a real NVIDIA device, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(dev, "dri", "renderD128"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got := gpuDeviceArgsWithDeviceCheck(dev, sys, func(path string) bool {
		return filepath.Base(path) == "renderD128"
	})
	if slices.Contains(got, "--ro-bind-try") || slices.Contains(got, filepath.Join(sys, "module", "nvidia", "initstate")) {
		t.Fatalf("AMD render node must not enable NVIDIA initstate mounts: %q", got)
	}
}

func TestBuildBwrapArgsGPUOffOmitsGPUMounts(t *testing.T) {
	home := t.TempDir()
	args := buildBwrapArgs(home, Paths{}, WorkspaceResolution{Cwd: home, SpaceKey: home},
		NetModeOffline, &SandboxLayout{GPUAccess: false}, nil, nil, nil, []string{"/bin/true"})
	joined := strings.Join(args, " ")
	for _, gpuArg := range []string{"--dev-bind-try /dev/dri", "--dev-bind-try /dev/nvidia", "/etc/vulkan", "/etc/glvnd", "/etc/OpenCL/vendors", "/sys/module/nvidia"} {
		if strings.Contains(joined, gpuArg) {
			t.Fatalf("GPU-off sandbox contains %q: %v", gpuArg, args)
		}
	}
}
