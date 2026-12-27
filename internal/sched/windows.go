package sched

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/selfupdate"
)

// WindowsVMsOff is why a Windows job waits when no machine has Windows VMs on.
const WindowsVMsOff = "needs windows: no machine has Windows VMs on (turn them on in a machine's ⋯ menu on the dashboard, or with takt machine set <machine> --windows on)"

// ImageFailed starts what a host says while its Windows image failed and
// waits for its next try: "failed: <why>; next try in 9 min".
const ImageFailed = "failed: "

// WindowsImageWhy says why m, with Windows VMs on, doesn't run Windows VMs
// yet, from what its worker says about its image: "the Windows image isn't
// ready on laptop: the test VM didn't answer over SSH; next try in 9 min",
// "downloading the Windows image: 3.1 of 9.3 GB". It is "" when its worker
// says nothing.
func WindowsImageWhy(m model.Machine) string {
	if !m.WindowsVMsOn() {
		return ""
	}
	for _, r := range m.Readiness {
		switch {
		case r.What == "Windows VMs":
			return "needs setup for Windows VMs: " + r.Detail
		case r.What != "Windows image":
		case strings.HasPrefix(r.Detail, ImageFailed):
			return "the Windows image isn't ready on " + m.Name + ": " + strings.TrimPrefix(r.Detail, ImageFailed)
		default:
			return r.Detail
		}
	}
	return ""
}

// WaitingForImage starts what a host that can't build the Windows image
// (a Windows host) says while there is none to pull and nobody builds it.
const WaitingForImage = "waiting for the Windows image: "

// WindowsVMsOnlyNote says why a Windows machine doesn't take a job whose
// project declares what its Windows jobs need.
const WindowsVMsOnlyNote = "this project's Windows jobs run in VMs from its own Windows image (takt.yml windows), or ask --feature windows-native"

// windowsPlacementRefusal is why m can't take Windows job j, or "": a job
// whose project declares windows.setup or windows.env runs only in a VM
// from that project's image, reproducibly, never on whatever a Windows
// machine happens to have installed (a Windows machine with Windows VMs
// runs it in one); a job that asks for windows-native runs only on a
// Windows machine. Other Windows jobs go to either.
func windowsPlacementRefusal(m model.Machine, j model.Job) string {
	if !j.WindowsJob() {
		return ""
	}
	native := j.Needs.NativeWindows()
	switch {
	case native && !NativeWindows(m):
		return "runs Windows jobs in VMs; this job asks for windows-native (a Windows machine)"
	case !native && j.WindowsDeclared() && NativeWindows(m) && !m.HasFeature("windows-vm") && WindowsImageWhy(m) != "":
		return WindowsImageWhy(m) // Windows VMs on, its image not ready yet
	case !native && j.WindowsDeclared() && NativeWindows(m) && !m.HasFeature("windows-vm"):
		return "its own Windows, not a fresh VM for this project's setup (Windows VMs are off); " + WindowsVMsOnlyNote
	case !native && j.WindowsDeclared() && m.HasFeature("windows-vm") && !m.HasFeature(model.WindowsSetupFeature):
		return "its worker is older than the coordinator and can't build this project's Windows image; it takes the job once it updates"
	}
	return ""
}

// wantsWindowsVM says whether Windows job j runs in a VM even on a
// Windows machine: its project declares what its Windows jobs need, or it
// asks for windows-vm.
func wantsWindowsVM(j model.Job) bool {
	return j.Needs.RequiresWindowsVM(j.WindowsDeclared())
}

// WindowsVMWait is WindowsWait for a job whose project declares nothing
// about Windows.
func WindowsVMWait(machines []model.Machine, features []string) (string, bool) {
	return WindowsWait(machines, model.Job{}, features)
}

// WindowsWait words why Windows job j waits when nothing could run it yet:
// what each KVM host is doing about Windows VMs ("needs windows: workstation
// is building its Windows image (34%)"), from the notes its worker reports,
// or that no Windows machine joined for a windows-native job. ok is false
// when the job doesn't ask for Windows, or a machine that may run it is
// there, so the reason lies elsewhere.
//
// Windows VMs are a setting of each machine, off unless someone turns them
// on, so a job that needs one when no machine has them on says how.
func WindowsWait(machines []model.Machine, j model.Job, features []string) (string, bool) {
	n := model.Needs{Features: features}
	if !n.Windows() {
		return "", false
	}
	if n.NativeWindows() {
		for _, m := range machines {
			if NativeWindows(m) {
				return "", false
			}
		}
		return "needs windows-native: no Windows machine joined the fleet (takt join-command --windows prints how)", true
	}
	vmOnly := n.RequiresWindowsVM(j.WindowsDeclared())
	for _, m := range machines {
		if m.HasFeature("windows-vm") || (!vmOnly && NativeWindows(m)) {
			return "", false // the usual reasons say why it waits for them
		}
	}
	if !slices.ContainsFunc(machines, model.Machine.WindowsVMsOn) {
		why := WindowsVMsOff
		if blocked := windowsVMBlockers(machines); blocked != "" {
			asked := "windows"
			if slices.Contains(features, "windows-vm") {
				asked = "windows-vm"
			}
			why = "needs " + asked + ": " + blocked
		}
		var natives []string
		for _, m := range machines {
			if NativeWindows(m) {
				natives = append(natives, m.Name)
			}
		}
		switch {
		case !vmOnly || len(natives) == 0:
		case j.WindowsDeclared():
			why += "; " + WindowsVMsOnlyNote
		default:
			// It asked for a VM: a Windows machine runs it itself when it
			// asks for windows instead.
			why += "; or ask --feature windows to run it on " + strings.Join(natives, " or ") + " itself"
		}
		return why, true
	}
	var building, other []string
	for _, m := range machines {
		if !m.Online || m.EphemeralJob != "" || !m.WindowsVMsOn() {
			continue
		}
		for _, r := range m.Readiness {
			switch {
			case r.What == "Windows VMs":
				other = append(other, m.Name+" needs setup for Windows VMs (see the note on "+m.Name+")")
			case r.What == "Windows image" && strings.HasPrefix(r.Detail, ImageFailed):
				other = append(other, WindowsImageWhy(m))
			case r.What == "Windows image" && strings.HasPrefix(r.Detail, WaitingForImage):
				other = append(other, m.Name+" is "+r.Detail) // a host that can't build it, with nothing to pull
			case r.What != "Windows image", strings.HasPrefix(r.Detail, "waiting for "):
				// Not about the image, or a host waiting on another's build.
			case strings.Contains(r.Detail, "build failed"):
				other = append(other, m.Name+"'s Windows image build failed (see the note on "+m.Name+")")
			case strings.HasPrefix(r.Detail, "needs "):
				other = append(other, m.Name+" needs more free disk for its Windows image (see the note on "+m.Name+")")
			case r.Percent > 0:
				building = append(building, m.Name+" is building its Windows image ("+strconv.Itoa(r.Percent)+"%)")
			default:
				detail, _, _ := strings.Cut(r.Detail, ";")
				building = append(building, m.Name+" is building its Windows image ("+detail+")")
			}
		}
	}
	if all := append(building, other...); len(all) > 0 {
		return "needs windows: " + strings.Join(all, " · "), true
	}
	return "needs windows: no machine runs Windows VMs (an x86_64 machine does once it has what its note says: libvirt on Linux with KVM, QEMU and the Hypervisor Platform on Windows)", true
}

// windowsVMBlockers names the machines that could run Windows VMs once
// someone does something on them first, and what ("takt-win can't run
// Windows VMs yet: QEMU for Windows isn't installed (install QEMU ...,
// then takt machine set takt-win --windows on)"), as takt capabilities
// says. It is "" while a machine needs only the setting turned on, which
// WindowsVMsOff says how to do.
func windowsVMBlockers(machines []model.Machine) string {
	var out []string
	for _, m := range machines {
		if m.EphemeralJob != "" {
			continue
		}
		why := m.WindowsVMsWhyNot()
		if why == "" {
			return ""
		}
		fix := m.CapabilityFix("windows_vms")
		if fix == "" {
			continue // nothing anyone can do (no KVM, say)
		}
		out = append(out, m.Name+" can't run Windows VMs yet: "+why+" ("+fix+", then takt machine set "+m.Name+" --windows on)")
	}
	return strings.Join(out, " · ")
}

// NativeWindows says whether m is a Windows machine that joined the fleet
// itself (not a Windows job's own VM): it runs Windows jobs natively.
func NativeWindows(m model.Machine) bool {
	return m.OS == "windows" && m.EphemeralJob == ""
}

// InWindowsVM says whether j runs in a fresh Windows VM on m: a Windows
// job on a KVM host, or on a Windows machine with Windows VMs one whose
// project declares its Windows needs or that asks for windows-vm, rather
// than natively.
func InWindowsVM(m model.Machine, j model.Job) bool {
	if !j.WindowsJob() {
		return false
	}
	if !NativeWindows(m) {
		return true
	}
	return m.HasFeature("windows-vm") && wantsWindowsVM(j)
}

// DataSide is where on m job j finds its data folders: in Takt's WSL distro
// for a container on a Windows machine, else on the machine's own disk.
func DataSide(m model.Machine, j model.Job) string {
	if NativeWindows(m) && j.Container != nil {
		return model.DataInVM
	}
	return model.DataOnHost
}

// NoDataInWindowsVMs is why a job with data folders runs in no Windows VM.
const NoDataInWindowsVMs = "data folders don't reach Windows VMs yet"

// TooOldForData is what a machine does whose worker can't give jobs data
// folders.
const TooOldForData = "runs a Takt too old for data folders"

const lacksData = "doesn't have "

// NoDataFor says why m can't give j its data folders, or "".
func NoDataFor(m model.Machine, j model.Job) string {
	switch {
	case len(j.Data) == 0 || m.EphemeralJob != "":
		return ""
	case InWindowsVM(m, j):
		return NoDataInWindowsVMs
	case !m.HasFeature(model.DataFeature):
		return TooOldForData
	}
	var missing []string
	side := DataSide(m, j)
	for _, d := range j.Data {
		if !slices.ContainsFunc(m.Data, func(h model.DataHolding) bool { return h.ID == d.ID && h.Side == side }) {
			missing = append(missing, d.Path)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return lacksData + strings.Join(missing, ", ")
}

// IsNoData says whether a refusal's state is NoDataFor's.
func IsNoData(state string) bool {
	return state == TooOldForData || state == NoDataInWindowsVMs || strings.HasPrefix(state, lacksData)
}

const wslGivesContainers = "its Linux VM (WSL 2) gives containers "

// WSLNoGPUYet starts the refusal of a Windows machine that hasn't finished
// checking whether containers reach its GPU, or checks again by itself.
const WSLNoGPUYet = wslGivesContainers + "no GPU yet: "

// WSLGPURefusal is why container job j, sized n, can't use the GPU it asks
// for in Windows machine m's Linux VM (WSL 2), or the zero Refusal. m's own
// GPU features are Windows': a container gets only what one there has
// proven to use (DockerEngine.GPUCaps).
func WSLGPURefusal(m model.Machine, j model.Job, n model.Needs) Refusal {
	if !NativeWindows(m) || j.Container == nil || j.Here {
		return Refusal{}
	}
	var asked []string
	for _, f := range n.Features {
		if f = model.GPUCapability(f); model.IsGPUCapability(f) {
			asked = append(asked, f)
		}
	}
	if j.Container.GPU && !slices.Contains(asked, "cuda") && !slices.Contains(asked, "nvenc") {
		asked = append(asked, "cuda")
	}
	asked = slices.DeleteFunc(asked, m.Docker.HasGPUCap)
	if len(asked) == 0 {
		return Refusal{}
	}
	const vm = wslGivesContainers
	for _, c := range asked {
		if c != "cuda" {
			return Refusal{State: vm + "only cuda; its " + c + " serves Windows jobs (--feature windows)"}
		}
	}
	for _, r := range m.Readiness {
		if r.What != model.ContainerGPUWhat {
			continue
		}
		why, failed := strings.CutPrefix(r.Detail, model.ContainerGPUFailed)
		if failed && r.RetryInSec == 0 {
			return Refusal{State: vm + "no GPU: " + why}
		}
		return Refusal{State: WSLNoGPUYet + why, Busy: true}
	}
	const older = vm + "no GPU: its worker is older than the coordinator and can't check it"
	if why := cantUpdate(m); why != "" {
		return Refusal{State: older + ", nor update itself: " + why}
	}
	return Refusal{State: older + "; it takes the job once it updates"}
}

// cantUpdate is why m's worker doesn't move to this coordinator's build by
// itself, or "". What it said about another build is no answer for this one.
func cantUpdate(m model.Machine) string {
	for _, r := range m.Readiness {
		if r.What == model.UpdateNoteWhat+model.BuildVersion {
			return r.Detail
		}
	}
	if m.Version != "" && selfupdate.IsDevelopment(m.Version) {
		return "it is the development build " + m.Version
	}
	return ""
}

// OnceGPUChecked is m as it may be once its worker has said whether
// containers reach its GPU: for whether a machine is worth waking, or
// keeping awake, for a job. It is m itself unless that is still open: the
// check is due or running, or the worker is from before it and updates. A
// check that failed is an answer until its next try is due, if it has one:
// so a job that waits wakes a sleeping machine for each try, and not in
// between.
func OnceGPUChecked(m model.Machine, now time.Time) model.Machine {
	if !gpuUnproven(m) || gpuSaidNo(m, now) {
		return m
	}
	return withContainerCuda(m)
}

// gpuUnproven says whether m is a Windows machine with a card that no
// container in its Linux VM has proven to use.
func gpuUnproven(m model.Machine) bool {
	return NativeWindows(m) && m.Docker != nil && m.HasFeature("cuda") && !m.Docker.HasGPUCap("cuda")
}

// gpuSaidNo says whether m's worker has answered that containers don't
// reach its GPU, and has nothing to add now.
func gpuSaidNo(m model.Machine, now time.Time) bool {
	for _, r := range m.Readiness {
		if r.What == model.ContainerGPUWhat {
			return strings.HasPrefix(r.Detail, model.ContainerGPUFailed) &&
				(r.RetryInSec == 0 || now.Before(m.LastProbeAt.Add(time.Duration(r.RetryInSec)*time.Second)))
		}
	}
	return cantUpdate(m) != "" // from before the check, and staying so
}

// GPUSaidNo says whether container job j, sized n, waits for a GPU that m's
// worker has said containers there don't reach: until its next try is due,
// m needn't stay awake for the job.
func GPUSaidNo(m model.Machine, j model.Job, n model.Needs, now time.Time) bool {
	return gpuUnproven(m) && m.HasFeature("linux-vm") && gpuSaidNo(m, now) && WSLGPURefusal(m, j, n) != Refusal{}
}

func withContainerCuda(m model.Machine) model.Machine {
	d := *m.Docker
	d.GPUCaps = append(slices.Clone(d.GPUCaps), "cuda")
	m.Docker = &d
	return m
}

// AwayGPUWait names the Windows machine that container job j, sized n,
// waits for when every machine that could run it is away and what keeps it
// from that one is its containers' GPU, not proven yet or failed its
// check; and why: "asleep since 14:02, and its Linux VM (WSL 2) gives
// containers no GPU yet: ...". open says Takt wakes it for that by itself,
// now or once its next try is due. on is "" without such a machine.
func AwayGPUWait(machines []model.Machine, j model.Job, n model.Needs, now time.Time) (on, why string, open bool) {
	for _, m := range machines {
		if m.Online && !m.Asleep() || StoppedFor(m, j) || !FeaturesFit(m, j, n) {
			continue
		}
		if RunsKind(m, j, n) {
			return "", "", false // it waits for that one, whatever this one says
		}
		if !NativeWindows(m) || m.Docker == nil || !RunsKind(withContainerCuda(m), j, n) || on != "" && open {
			continue
		}
		refusal := WSLGPURefusal(m, j, n)
		worth := refusal.Busy || RunsKind(OnceGPUChecked(m, now), j, n)
		if on != "" && !worth {
			continue
		}
		away := OfflineState(m, now)
		switch {
		case m.Asleep() && m.NoWake != "":
			away = CantWakeState(m, now)
		case m.Asleep():
			away = "asleep since " + SinceClock(m.AsleepSince, now)
		case m.Off():
			away = OffState(m, now)
		}
		// Without when it checks again, or updates: not while it is away.
		state, _, _ := strings.Cut(refusal.State, "; ")
		on, why, open = m.Name, away+", and "+state, worth && CanWakeForWork(m)
	}
	return on, why, open
}

// windowsLinuxVMState is why Windows machine m, with no Linux VM running,
// waits to take a container job, with what to do: what it lacks for WSL 2
// and the command that fixes it (takt doctor's), that its Linux VM is off,
// or that it is getting ready.
func windowsLinuxVMState(m model.Machine) string {
	const base = "a Windows machine runs container jobs only in its Linux VM (WSL 2)"
	turnOn := "takt machine set " + m.Name + " --linux-vm on"
	if why := m.CapabilityWhyNot("linux_vm"); why != "" {
		s := base + ", which can't run yet: " + why
		if fix := m.CapabilityFix("linux_vm"); fix != "" {
			s += "; " + fix
			if !m.LinuxVMOn() {
				s += ", then " + turnOn
			}
		}
		return s
	}
	if !m.LinuxVMOn() {
		return base + ", which is off (" + turnOn + ")"
	}
	for _, r := range m.Readiness {
		switch {
		case r.What != "Linux VM" || !r.Blocking || r.Detail == "":
		case strings.HasPrefix(r.Detail, model.SetupFailed):
			return base + ", which " + r.Detail
		default:
			return base + ", which is getting ready (" + r.Detail + ")"
		}
	}
	return base + ", which is getting ready"
}

// nativeWindowsRefusal is why a Windows machine can't take j, or "". It
// runs Windows jobs (a job without --feature windows expects a Unix shell
// and tools), and container jobs in its Linux VM (WSL 2) when that is on,
// and receives either's code with Git for Windows.
func nativeWindowsRefusal(m model.Machine, j model.Job) string {
	if !NativeWindows(m) {
		return ""
	}
	if j.Container == nil && slices.Contains(j.Needs.Features, "linux") {
		return "a Windows machine; only container jobs run on Linux there, in its Linux VM"
	}
	if j.Here {
		return ""
	}
	if j.Container != nil {
		if !m.HasFeature("git") {
			return "needs Git for Windows to receive jobs' code (see the note on " + m.Name + ")"
		}
		return ""
	}
	if !j.WindowsJob() {
		return "a Windows machine; it runs Windows jobs (--feature windows), and container jobs once its Linux VM is on"
	}
	if !m.HasFeature("git") && !InWindowsVM(m, j) { // a VM's worker gets its checkout from the coordinator
		return "needs Git for Windows to check jobs out (see the note on " + m.Name + ")"
	}
	return ""
}
