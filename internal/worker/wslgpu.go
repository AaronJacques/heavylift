package worker

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/model"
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
	// WSLGPULost starts the InfraError of a job whose container couldn't
	// have the GPU it asked for: it goes back to the queue.
	WSLGPULost = "the Linux VM's GPU: "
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

// linuxVMGPURetry is how long after a check that failed the worker tries
// again by itself. Each one keeps the distro up for LinuxVMIdle after it,
// so it must be well over that for the distro to stop in between.
const linuxVMGPURetry = model.ContainerGPURetry

// linuxVMGPUSoon is how long after the first failure that may pass by itself
// it tries once more: right after a machine woke, WSL may have no network
// yet, and each hour's check would fail for that alone.
const linuxVMGPUSoon = 3 * time.Minute

// wslGPUCheckMinFreeMB is the free GPU memory a check waits for.
const wslGPUCheckMinFreeMB = 1024

// linuxVMGPU is what a Windows worker remembers of its last check whether
// containers reach the GPU, in linux-vm/gpu.json.
type linuxVMGPU struct {
	Caps    []string  `json:"caps,omitempty"`
	Card    string    `json:"card,omitempty"`
	Error   string    `json:"error,omitempty"` // why it failed, "" when it passed
	Fix     string    `json:"fix,omitempty"`
	Full    bool      `json:"full,omitempty"` // the card had no memory left for it
	Soon    bool      `json:"soon,omitempty"` // tried again after linuxVMGPUSoon, not linuxVMGPURetry
	At      time.Time `json:"at"`
	Key     string    `json:"key"`     // the NVIDIA driver and WSL it was checked with
	Version string    `json:"version"` // the worker's build: another tries a failure again at once
}

// wslKeyPart comes before WSL's version in linuxVMGPU.Key, "" while WSL
// didn't say it.
const wslKeyPart = ", WSL "

func linuxVMGPUPath() string { return filepath.Join(linuxVMStateDir(), "gpu.json") }

func loadLinuxVMGPU() linuxVMGPU {
	var st linuxVMGPU
	if raw, err := os.ReadFile(linuxVMGPUPath()); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	return st
}

// recordLinuxVMGPU remembers how a check with key went. Every second failure
// in a row waits the whole linuxVMGPURetry.
func recordLinuxVMGPU(c wslGPUCheck, key string, now time.Time) {
	saveLinuxVMGPU(linuxVMGPU{Caps: c.Caps, Card: c.Card, Error: strings.TrimSpace(c.Error), Fix: c.Fix, Full: c.Full,
		Soon: c.Error != "" && c.Fix == "" && !loadLinuxVMGPU().Soon,
		At:   now, Key: key, Version: model.BuildVersion})
}

func saveLinuxVMGPU(st linuxVMGPU) {
	raw, _ := json.Marshal(st)
	p := linuxVMGPUPath()
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	tmp := p + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) == nil {
		_ = os.Rename(tmp, p)
	}
}

// noteLostWSLGPU takes the machine's offer back when a job ended with
// infraError because its container couldn't have the GPU: the next check
// that passes makes it again. It runs after the whole linuxVMGPURetry, so
// that a GPU which only the check finds sends jobs round at most that often.
func noteLostWSLGPU(infraError string, now time.Time) {
	reason, lost := strings.CutPrefix(infraError, WSLGPULost)
	if !lost {
		return
	}
	why, fix := wslGPUWhy(reason)
	saveLinuxVMGPU(linuxVMGPU{Error: why, Fix: fix, At: now, Key: loadLinuxVMGPU().Key, Version: model.BuildVersion})
}

// linuxVMGPUPlan is what the last check means now.
type linuxVMGPUPlan struct {
	Caps  []string         // what containers may ask for
	Note  *model.ReadyItem // what readiness says, when they may ask for nothing
	Start bool             // the worker starts a check now
}

// planLinuxVMGPU says, from what the worker remembers (st), the driver and
// WSL it has now (key), whether a check runs now (running), whether
// someone asked the machine to check again (fresh) and whether its cards
// have no memory free for one (full), what containers may ask for, what
// its readiness says, and whether to check now. A pass holds until the
// driver or WSL changes: asking the driver inside WSL leaks a little of
// Windows' memory each time (microsoft/WSL#42371), so it isn't repeated.
func planLinuxVMGPU(st linuxVMGPU, key string, running, fresh, full bool, now time.Time) linuxVMGPUPlan {
	note := func(detail string) *model.ReadyItem {
		return &model.ReadyItem{What: model.ContainerGPUWhat, Detail: detail}
	}
	const with = " with NVIDIA's sample image that a container computes with CUDA"
	why := strings.ReplaceAll(st.Error, "\n", " / ")
	if running {
		if why != "" {
			return linuxVMGPUPlan{Note: note("checking again" + with + ", after: " + why)}
		}
		return linuxVMGPUPlan{Note: note("checking" + with + " (once, a few minutes)")}
	}
	if len(st.Caps) > 0 && st.Key == key {
		return linuxVMGPUPlan{Caps: st.Caps}
	}
	next := st.At.Add(linuxVMGPURetry)
	if st.Soon {
		next = st.At.Add(linuxVMGPUSoon)
	}
	start := (st.Error == "" && !st.Full) || fresh || !now.Before(next) || st.Key != key || st.Version != model.BuildVersion
	if start && full {
		return linuxVMGPUPlan{Note: note("waits for 1 GB of free GPU memory to check that a container computes with CUDA")}
	}
	again := "Takt checks again in " + untilWords(next.Sub(now)) + ", or when takt doctor runs"
	if start {
		again = "Takt checks again now"
	}
	switch {
	case st.Soon && !start: // no answer yet: the machine stays awake for a job that waits
		return linuxVMGPUPlan{Note: note("checking again in " + untilWords(next.Sub(now)) + with + ", after: " + why)}
	case st.Error != "":
		n := note(model.ContainerGPUFailed + why + "; " + again)
		if n.Fix = st.Fix; n.Fix == "" { // nothing someone must do first: it may pass by itself
			n.RetryInSec = 1
			if !start {
				n.RetryInSec = max(1, int(math.Ceil(next.Sub(now).Seconds())))
			}
		}
		return linuxVMGPUPlan{Note: n, Start: start}
	case st.Full && !start:
		return linuxVMGPUPlan{Note: note("waits for free GPU memory: the check found none; " + again)}
	}
	return linuxVMGPUPlan{Note: note("checking" + with + " (once, a few minutes)"), Start: true}
}

// nvidiaCards are the cards nvidia-smi answers for on Windows.
func nvidiaCards(gpus []hostGPU) []hostGPU {
	return slices.DeleteFunc(slices.Clone(gpus), func(g hostGPU) bool { return g.Vendor != "nvidia" || !g.SMI })
}

// wslGPUCardsFull says whether no NVIDIA card has the memory free that a
// check needs.
func wslGPUCardsFull(gpus []hostGPU) bool {
	return !slices.ContainsFunc(nvidiaCards(gpus), func(g hostGPU) bool {
		return g.MemMB <= 0 || g.MemMB-g.MemUsedMB >= wslGPUCheckMinFreeMB
	})
}

// offerContainerGPU puts on m, a Windows machine with these cards, what
// containers in its Linux VM have proven to use, or the note that says why
// nothing yet. start asks the caller to check now, with key. wsl reads
// WSL's version, which can take PowerShell half a minute: it is asked only
// with an NVIDIA card and the Linux VM ready, so never in a Windows job's
// own VM.
func offerContainerGPU(m *model.Machine, gpus []hostGPU, wsl func() string, running, fresh bool, now time.Time) (key string, start bool) {
	cards := nvidiaCards(gpus)
	if len(cards) == 0 || m.Docker == nil || !m.HasFeature("linux-vm") {
		return "", false
	}
	wslVersion := wsl()
	st := loadLinuxVMGPU()
	driver, checkedWSL, _ := strings.Cut(st.Key, wslKeyPart)
	if wslVersion == "" {
		// WSL didn't say, busy perhaps: that is no other WSL.
		wslVersion = checkedWSL
	}
	key = "driver " + cards[0].DriverVersion + wslKeyPart + wslVersion
	if checkedWSL == "" && st.Key != "" && st.Key != key && "driver "+cards[0].DriverVersion == driver && !running {
		// Nor is one that says its version for the first time.
		st.Key = key
		saveLinuxVMGPU(st)
	}
	p := planLinuxVMGPU(st, key, running, fresh, wslGPUCardsFull(gpus), now)
	if len(p.Caps) > 0 {
		d := *m.Docker // the static probe's, which other probes read
		d.GPUCaps = p.Caps
		m.Docker = &d
	}
	if p.Note != nil {
		m.Readiness = append(m.Readiness, *p.Note)
	}
	return key, p.Start
}
