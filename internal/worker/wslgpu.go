package worker

import "path/filepath"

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
			return "the Windows NVIDIA driver brings no CUDA for WSL (" + f.name + " is missing)"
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
