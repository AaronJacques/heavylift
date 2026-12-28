package simfleet

import (
	"slices"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/power"
)

// Machine is a simulated machine: what its worker reports, and what it is
// told or lacks.
type Machine struct {
	Name string `json:"name"`
	// Probe is what the worker answers when the coordinator asks how the
	// machine is. Its Version is this build's when empty.
	Probe model.Machine `json:"probe"`
	// LinuxVM turns the machine's Linux VM on once it joined, as takt
	// machine set does: without it a PC or a Mac takes no container jobs.
	LinuxVM bool `json:"linux_vm,omitempty"`
	// IgnoresWake is a machine that sleeps through wake packets.
	IgnoresWake bool `json:"ignores_wake,omitempty"`
	// AnswersAfter is how long its worker takes to say how the machine is.
	AnswersAfter time.Duration `json:"answers_after,omitempty"`
	// Lacks are the coordinator's calls its worker is too old to know.
	Lacks []string `json:"lacks,omitempty"`
}

// WinPC is a Windows PC with an NVIDIA card and Docker in its Linux VM,
// whose containers have proven to compute with CUDA (worker/wslgpu.go). It
// sleeps and wakes by Wake-on-LAN. The figures follow what a Windows worker
// reports (worker/os_windows.go, worker/gpu.go); no real PC was read.
func WinPC() Machine {
	return Machine{Name: "win-pc", LinuxVM: true, Probe: model.Machine{
		Hostname: "win-pc", OS: "windows", Arch: "amd64", Cores: 16, CPUUsePct: 3,
		MemTotalMB: 32 << 10, MemAvailMB: 26 << 10,
		FreeDiskGB: 600, WorkDisk: disk(600, 1000),
		Features: []string{"windows", "amd64", "git", "linux-vm", "linux", "docker", "cuda", "nvenc", "vulkan", "opengl", model.DataFeature},
		Docker:   &model.DockerEngine{Platform: "linux/amd64", CPUs: 16, MemMB: 24 << 10, GPU: true, GPUCaps: []string{"cuda"}, Compose: true},
		GPUs: []model.GPU{{Vendor: "nvidia", Model: "NVIDIA GeForce RTX 2080 Ti", Driver: "nvidia", MemMB: 11264, MemUsedMB: 600,
			UtilPct: 2, UtilKnown: true, TempC: 41, PowerW: 20, FanPct: 30, Caps: []string{"cuda", "nvenc", "vulkan", "opengl"}}},
		GPUMemMeasured: true,
		// Nothing of Takt's on the card: MemUsedMB is the desktop's, and stays so.
		GPUQuiet:          true,
		NativeMemMeasured: true,
		VMDisks:           []model.VMDisk{{Name: "Linux VM", FreeBytes: 200 << 30, SizeBytes: 250 << 30}},
		Storage:           &model.WorkerStorage{FreeBytes: 600 << 30, ReclaimableBytes: 20 << 30, ProtectedBytes: 5 << 30},
		Power:             &power.Info{Wakeable: true, CanSuspend: true, Iface: "Ethernet", MAC: "02:00:00:00:00:01", Broadcast: "127.0.0.1"},
		WindowsVMHost:     &model.HostCheck{Missing: "simulated: no Windows VMs"},
		LinuxVMHost:       &model.HostCheck{},
	}}
}

// Laptop is a Mac laptop that runs trusted macOS jobs and no containers.
func Laptop() Machine {
	return Machine{Name: "laptop", Probe: model.Machine{
		Hostname: "laptop", OS: "darwin", Arch: "arm64", Cores: 10, CPUUsePct: 8, Laptop: true,
		MemTotalMB: 24 << 10, MemAvailMB: 14 << 10,
		FreeDiskGB: 120, WorkDisk: disk(120, 460),
		Features: []string{"darwin", "arm64", "macos-native-supported", "macos-native", "macos", "metal", model.DataFeature},
		GPUs:     []model.GPU{{Vendor: "apple", Model: "Apple M4 GPU", Shared: true, Caps: []string{"metal"}}},
		Power:    &power.Info{Reason: "simulated: on Wi-Fi", Unfixable: power.NoBuiltInEthernet},
	}}
}

// ContainerLaptop is Laptop with its Linux VM on, so that it can stand in for
// the PC with container jobs (Fleet.standIn).
func ContainerLaptop() Machine {
	l := Laptop()
	l.LinuxVM = true
	l.Probe.Features = append(l.Probe.Features, "linux-vm", "linux", "docker")
	l.Probe.Docker = &model.DockerEngine{Platform: "linux/arm64", CPUs: 8, MemMB: 18 << 10, Compose: true}
	return l
}

func disk(freeGB, sizeGB uint64) *model.VMDisk {
	return &model.VMDisk{Name: "disk", FreeBytes: freeGB << 30, SizeBytes: sizeGB << 30}
}

// now is the machine as its worker reports it at this moment.
func (m Machine) now() model.Machine {
	p := m.Probe
	p.Name, p.Online, p.LastProbeAt = m.Name, true, time.Now()
	if p.Version == "" {
		p.Version = model.BuildVersion
	}
	total := p.FreeDiskGB
	if p.WorkDisk != nil {
		d := *p.WorkDisk
		d.At, p.WorkDisk, total = p.LastProbeAt, &d, int(d.SizeBytes>>30)
	}
	p.VMDisks = slices.Clone(p.VMDisks)
	for i := range p.VMDisks {
		p.VMDisks[i].At = p.LastProbeAt
	}
	if p.Storage != nil {
		s := *p.Storage
		s.At, p.Storage = p.LastProbeAt, &s
	}
	if p.Telemetry == nil {
		p.Load1 = p.CPUUsePct / 100 * float64(p.Cores)
		p.Telemetry = &model.MachineTelemetry{
			CPUUserPct: p.CPUUsePct, Load1: p.Load1, Load5: p.Load1, Load15: p.Load1, UptimeSec: 3600,
			MemAppsMB: p.MemTotalMB - p.MemAvailMB, MemFreeMB: p.MemAvailMB, DiskTotalGB: total,
		}
	}
	return p
}
