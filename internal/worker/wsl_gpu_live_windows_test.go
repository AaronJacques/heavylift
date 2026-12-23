package worker

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"
)

// TestWSLGPULive checks for real, in the distro of the account that runs
// it, that a container computes with CUDA, as the worker does. It runs
// only when asked (TAKT_WSL_GPU_LIVE=1), and starts nothing: the distro
// must run already, with this build's takt in it (run a container job on
// this machine first). It downloads NVIDIA's check image, about 90 MB,
// when the distro doesn't have it.
func TestWSLGPULive(t *testing.T) {
	if os.Getenv("TAKT_WSL_GPU_LIVE") == "" {
		t.Skip("set TAKT_WSL_GPU_LIVE=1 to check this machine's GPU in WSL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	if !wslDockerAnswers(ctx) {
		t.Fatalf("Docker doesn't answer in this account's WSL distro %s: run a container job here first", LinuxVMName)
	}
	cards := nvidiaCards(probeHostGPUs())
	if len(cards) == 0 {
		t.Fatal("nvidia-smi lists no card on Windows")
	}
	t.Logf("driver %s, WSL %s, card %s with %d of %d MB in use", cards[0].DriverVersion, readWSLHost().Version, cards[0].Model, cards[0].MemUsedMB, cards[0].MemMB)
	res := checkWSLGPU(ctx)
	t.Logf("%+v", res)
	if !slices.Equal(res.Caps, []string{"cuda"}) || res.Error != "" || res.Card == "" {
		t.Errorf("a container didn't compute with CUDA: %+v", res)
	}
}
