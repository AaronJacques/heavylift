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
