package main

import (
	"os"
	"path/filepath"
	"strings"
)

func decimalDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func numberedGPUNode(name, prefix string) bool {
	tail, ok := strings.CutPrefix(name, prefix)
	return ok && decimalDigits(tail)
}

func nvidiaOrComputeNode(name string) bool {
	switch name {
	case "nvidiactl", "nvidia-modeset", "nvidia-uvm", "nvidia-uvm-tools", "kfd":
		return true
	}
	return numberedGPUNode(name, "nvidia")
}

func isCharDevice(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func isChildPath(parent, path string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// gpuDRMSysfsArgs recreates the two sysfs aliases used by libdrm/Mesa to
// identify a render node. Mount the backing device's metadata, not all of sysfs.
func gpuDRMSysfsArgs(sysRoot, renderName string, bound map[string]bool) []string {
	classPath := filepath.Join(sysRoot, "class", "drm", renderName)
	node, err := filepath.EvalSymlinks(classPath)
	if err != nil || !isChildPath(filepath.Join(sysRoot, "devices"), node) {
		return nil
	}
	device, err := filepath.EvalSymlinks(filepath.Join(classPath, "device"))
	if err != nil || !isChildPath(filepath.Join(sysRoot, "devices"), device) || !isChildPath(device, node) {
		device = node
	}
	var args []string
	if !bound[device] {
		args = append(args, "--ro-bind-try", device, device)
		bound[device] = true
	}
	args = append(args, "--symlink", node, classPath)
	if data, err := os.ReadFile(filepath.Join(node, "dev")); err == nil {
		id := strings.TrimSpace(string(data))
		major, minor, ok := strings.Cut(id, ":")
		if ok && decimalDigits(major) && decimalDigits(minor) {
			alias := filepath.Join(sysRoot, "dev", "char", id)
			if target, err := filepath.EvalSymlinks(alias); err == nil && target == node {
				args = append(args, "--symlink", node, alias)
			}
		}
	}
	return args
}

// bwrap's ordinary --bind is nodev. Pass through only specific GPU character
// devices. The process still needs the host's device permissions.
func gpuDeviceArgs(devRoot, sysRoot string) []string {
	return gpuDeviceArgsWithDeviceCheck(devRoot, sysRoot, isCharDevice)
}

func gpuDeviceArgsWithDeviceCheck(devRoot, sysRoot string, isDevice func(string) bool) []string {
	var args []string
	hasNVIDIA := false
	bound := make(map[string]bool)
	if names, err := os.ReadDir(filepath.Join(devRoot, "dri")); err == nil {
		for _, entry := range names {
			name := entry.Name()
			path := filepath.Join(devRoot, "dri", name)
			if numberedGPUNode(name, "renderD") && isDevice(path) {
				args = append(args, "--dev-bind-try", path, path)
				args = append(args, gpuDRMSysfsArgs(sysRoot, name, bound)...)
			}
		}
	}
	if names, err := os.ReadDir(devRoot); err == nil {
		for _, entry := range names {
			name := entry.Name()
			path := filepath.Join(devRoot, name)
			if nvidiaOrComputeNode(name) && isDevice(path) {
				args = append(args, "--dev-bind-try", path, path)
				if strings.HasPrefix(name, "nvidia") {
					hasNVIDIA = true
				}
			}
		}
	}
	if hasNVIDIA {
		// Both module states are needed for NVIDIA's Vulkan, NVML, and CUDA initialization.
		for _, name := range []string{"nvidia", "nvidia_uvm"} {
			path := filepath.Join(sysRoot, "module", name, "initstate")
			if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
				args = append(args, "--ro-bind-try", path, path)
			}
		}
	}
	return args
}
