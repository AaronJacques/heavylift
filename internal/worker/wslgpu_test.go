package worker

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeWSLGPU is a tree with the files WSL shows a distro for an NVIDIA
// card, but those left out.
func fakeWSLGPU(t *testing.T, without ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, f := range []string{wslGPUDevice, wslGPULib + "/libdxcore.so", wslGPULib + "/libcuda.so.1", wslGPULib + "/nvidia-smi", wslGPUDrivers + "/nv.inf/nvcubins.bin"} {
		if slices.ContainsFunc(without, func(w string) bool { return strings.HasPrefix(f, w) }) {
			continue
		}
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// A job in WSL gets the device and Windows' driver files, read-only, and
// nothing that needs the NVIDIA Container Toolkit or more rights.
func TestWSLGPURunArgs(t *testing.T) {
	const base = "--device /dev/dxg -v /usr/lib/wsl/lib:/usr/lib/wsl/lib:ro -v /usr/lib/wsl/drivers:/usr/lib/wsl/drivers:ro"
	if got := strings.Join(wslGPURun(fakeWSLGPU(t), "").Args, " "); got != base+" -v /usr/lib/wsl/lib/nvidia-smi:/usr/bin/nvidia-smi:ro" {
		t.Errorf("args %q", got)
	}
	// Docker makes a folder, as root, for a source that isn't there.
	if got := strings.Join(wslGPURun(fakeWSLGPU(t, wslGPULib+"/nvidia-smi"), "").Args, " "); got != base {
		t.Errorf("without nvidia-smi: %q", got)
	}
}

// WSL's folder comes first in the library path, so a driver an image
// brings doesn't win, and what the job or its image set stays.
func TestWSLGPUKeepsTheLibraryPath(t *testing.T) {
	root := fakeWSLGPU(t)
	for had, want := range map[string]string{
		"":                       "/usr/lib/wsl/lib",
		"/opt/conda/lib":         "/usr/lib/wsl/lib:/opt/conda/lib",
		"/usr/local/cuda/lib:/x": "/usr/lib/wsl/lib:/usr/local/cuda/lib:/x",
	} {
		if got := wslGPURun(root, had).Env["LD_LIBRARY_PATH"]; got != want {
			t.Errorf("%q: %q, want %q", had, got, want)
		}
	}
}

func TestWSLGPUMissingSaysWhat(t *testing.T) {
	for _, tc := range []struct{ without, want string }{
		{"", ""},
		{wslGPUDevice, "/dev/dxg is missing"},
		{wslGPULib + "/libcuda", "brings no CUDA for WSL (libcuda.so.1 is missing)"},
		{wslGPULib + "/libdxcore", "brings no CUDA for WSL (libdxcore.so is missing)"},
		{wslGPUDrivers, "brings no CUDA for WSL (/usr/lib/wsl/drivers is missing)"},
	} {
		var without []string
		if tc.without != "" {
			without = append(without, tc.without)
		}
		got := wslGPUMissing(fakeWSLGPU(t, without...))
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("without %q: %q, want %q", tc.without, got, tc.want)
		}
	}
}

// Each known way the check fails says what to do about it; anything else
// is passed on as the check said it.
func TestWSLGPUWhy(t *testing.T) {
	const driver = "update the NVIDIA driver on Windows"
	noCUDA := "the Windows NVIDIA driver brings no CUDA for WSL"
	for _, tc := range []struct{ out, why, fix string }{
		{wslGPUMissing(fakeWSLGPU(t, wslGPUDevice)), wslGPUMissing(fakeWSLGPU(t, wslGPUDevice)), ""},
		{wslGPUMissing(fakeWSLGPU(t, wslGPULib+"/libcuda")), noCUDA + " (libcuda.so.1 is missing)", driver},
		{"/cuda-samples/sample: error while loading shared libraries: libcuda.so.1: cannot open shared object file: No such file or directory", noCUDA + " (libcuda.so.1 didn't load)", driver},
		{"/cuda-samples/sample: error while loading shared libraries: libdxcore.so: cannot open shared object file", noCUDA + " (libdxcore.so didn't load)", driver},
		{"Failed to initialize NVML: GPU access blocked by the operating system\nFailed to properly shut down NVML: GPU access blocked by the operating system\n[Vector addition of 50000 elements]", "Windows blocks the GPU in WSL", "update Windows, WSL and the NVIDIA driver"},
		{"CUDA error: CUDA driver version is insufficient for CUDA runtime version", "the NVIDIA driver is too old for CUDA 12 (it needs 525 or newer)", driver},
		{wslGPUPullFailed + "dial tcp: lookup nvcr.io: no such host", wslGPUPullFailed + "dial tcp: lookup nvcr.io: no such host", ""},
		{"one\ntwo\nthree: \"odd\"\nfour\n", "two\nthree: \"odd\"\nfour", ""},
		{"", "", ""},
	} {
		if why, fix := wslGPUWhy(tc.out); why != tc.why || fix != tc.fix {
			t.Errorf("%q:\n got %q, %q\nwant %q, %q", tc.out, why, fix, tc.why, tc.fix)
		}
		if why, fix := wslGPUWhy(tc.why); why != tc.why || fix != tc.fix {
			t.Errorf("read again, %q became %q, %q", tc.why, why, fix)
		}
	}
	// A card in use is no failure: the check comes again later.
	for out, full := range map[string]bool{
		"Failed to allocate device vector A (error code out of memory)!": true,
		"CUDA_ERROR_OUT_OF_MEMORY":                                       true,
		"write /var/lib/docker: no space left on device":                 false,
	} {
		if wslGPUFull(out) != full {
			t.Errorf("%q: full %v", out, !full)
		}
	}
}
