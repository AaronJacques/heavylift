package worker

import (
	"path/filepath"
	"strings"
)

// Containers in Takt's WSL 2 distro use the machine's NVIDIA card through
// what WSL itself shows every distro: the /dev/dxg device, and the
// libraries of Windows' own NVIDIA driver. Handing a container those is
// what Microsoft does for WSL's own containers and what the NVIDIA
// Container Toolkit does under WSL, which doesn't support the distro's
// Alpine. They bring CUDA; the video encoder, Vulkan and OpenGL stay with
// Windows jobs.

const (
	wslGPUDevice  = "/dev/dxg"
	wslGPULib     = "/usr/lib/wsl/lib"
	wslGPUDrivers = "/usr/lib/wsl/drivers"
	// wslGPULost starts the InfraError of a job whose container couldn't
	// have the GPU it asked for.
	wslGPULost = "the Linux VM's GPU: "
)

// What the check in the distro (vmGPUCheck) runs: NVIDIA's own CUDA test,
// which the GPU Operator's guide checks a cluster with, about 90 MB. It is
// named by digest, so it is this image or none; its tag is
// vectoradd-cuda12.5.0-ubuntu22.04.
const (
	wslGPUCheckImage  = "nvcr.io/nvidia/k8s/cuda-sample@sha256:7c7540bdf1f942d4fb6db97069fd6c289471b54ac29e3c7fcdf914cf77af7d41"
	wslGPUCheckPassed = "Test PASSED"
)

// Why the check fails, where Takt knows what to do about it.
const (
	wslNoCUDA        = "the Windows NVIDIA driver brings no CUDA for WSL"
	wslGPUBlocked    = "Windows blocks the GPU in WSL"
	wslGPUOldDriver  = "the NVIDIA driver is too old for CUDA 12 (it needs 525 or newer)"
	wslGPUPullFailed = "couldn't download NVIDIA's CUDA check image: "

	wslGPUDriverFix = "update the NVIDIA driver on Windows"
)

// wslGPUCheck is what `takt worker vm-gpu` answers from inside the distro.
type wslGPUCheck struct {
	Caps  []string `json:"caps,omitempty"` // what a container computed with: cuda, or nothing
	Card  string   `json:"card,omitempty"`
	Error string   `json:"error,omitempty"`
	Fix   string   `json:"fix,omitempty"`
	Full  bool     `json:"full,omitempty"` // the card had no memory left for the check, which says nothing about CUDA
}

// wslGPUWhy says why a check that printed output failed, and what fixes
// it. What Takt doesn't know is passed on as it is, its last three lines.
// A reason it gave reads the same when read again.
func wslGPUWhy(output string) (why, fix string) {
	low := strings.ToLower(output)
	switch {
	case strings.HasPrefix(output, wslGPUPullFailed):
	case strings.Contains(output, wslNoCUDA):
		return strings.TrimSpace(output), wslGPUDriverFix
	case strings.Contains(output, wslGPUBlocked), strings.Contains(low, "gpu access blocked by the operating system"):
		return wslGPUBlocked, "update Windows, WSL and the NVIDIA driver"
	case strings.Contains(output, wslGPUOldDriver), strings.Contains(low, "driver version is insufficient"):
		return wslGPUOldDriver, wslGPUDriverFix
	case strings.Contains(low, "error while loading shared libraries"):
		for _, lib := range []string{"libcuda.so.1", "libdxcore.so"} {
			if strings.Contains(output, lib) {
				return wslNoCUDA + " (" + lib + " didn't load)", wslGPUDriverFix
			}
		}
	}
	return lastLines(output, 3), ""
}

// wslGPUFull says whether a check that printed output failed only because
// the card's memory was in use.
func wslGPUFull(output string) bool {
	return strings.Contains(strings.ReplaceAll(strings.ToLower(output), "_", " "), "out of memory")
}

// wslGPURoot is where a container's GPU files are looked for: "" outside
// tests.
var wslGPURoot = ""

// wslGPUMissing says what a container would lack of the GPU, or "". root
// is "" outside tests.
func wslGPUMissing(root string) string {
	there := func(p string) bool { return fileExists(filepath.Join(root, filepath.FromSlash(p))) }
	if !there(wslGPUDevice) {
		return "WSL gave the Linux VM no GPU (" + wslGPUDevice + " is missing): gpuSupport may be off in the .wslconfig of the account Takt runs as, or Windows is too old"
	}
	for _, f := range []struct{ path, name string }{
		{wslGPULib + "/libcuda.so.1", "libcuda.so.1"},
		{wslGPULib + "/libdxcore.so", "libdxcore.so"},
		{wslGPUDrivers, wslGPUDrivers},
	} {
		if !there(f.path) {
			return wslNoCUDA + " (" + f.name + " is missing)"
		}
	}
	return ""
}

// wslGPURun are docker's options for a job that asked for cuda. libPath is
// the LD_LIBRARY_PATH the container would have had: WSL's folder goes
// before it, so a driver the image brings doesn't win. Its Env replaces
// what the job or its image set. root is "" outside tests.
func wslGPURun(root, libPath string) gpuRun {
	r := gpuRun{Args: []string{
		"--device", wslGPUDevice,
		"-v", wslGPULib + ":" + wslGPULib + ":ro",
		"-v", wslGPUDrivers + ":" + wslGPUDrivers + ":ro",
	}}
	// Docker would make a folder, as root, for a source that isn't there.
	if smi := wslGPULib + "/nvidia-smi"; fileExists(filepath.Join(root, filepath.FromSlash(smi))) {
		r.Args = append(r.Args, "-v", smi+":/usr/bin/nvidia-smi:ro")
	}
	lib := wslGPULib
	if libPath != "" {
		lib += ":" + libPath
	}
	r.Env = map[string]string{"LD_LIBRARY_PATH": lib}
	return r
}
