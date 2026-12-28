package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// A Mac and a Windows machine run Linux container jobs in one Linux VM of
// Takt's own that starts when a job needs it and stops after LinuxVMIdle
// without one: a Tart VM on a Mac (linuxvm.go), a WSL 2 distro on Windows
// (linuxvm_windows.go). Inside it the same takt build, for Linux, runs the
// job in the project's container (`takt worker vm-container`), with its
// memory cap and CPU weight, and streams its output back.
//
// On Windows the distro is Takt's own, LinuxVMName, imported per user from
// a small Alpine root filesystem (no administrator, no Store app), with
// Docker Engine added in it. It never touches the person's own distros or
// their .wslconfig: the VM's size is what WSL gives every distro, which
// .wslconfig sets, and Takt offers jobs that. A Windows job's checkout is
// made in the distro's own disk from the mirror the coordinator shipped to
// Windows (seen at /mnt/c/...), since builds on Windows' files through WSL
// are many times slower; the files a job declares as artifacts are copied
// back to the Windows checkout folder, where the coordinator collects them.

// LinuxVMName names the Linux VM: the Tart VM on a Mac, the WSL distro on
// Windows.
const LinuxVMName = "takt-linux"

// LinuxVMIdle is how long the Linux VM keeps running without a job.
var LinuxVMIdle = 15 * time.Minute

func linuxVMStateDir() string { return filepath.Join(paths.CacheDir(), "linux-vm") }

// lastActiveFile is there from the Linux VM's first use until Takt stopped it,
// LinuxVMIdle after the last one, and says when that was.
func lastActiveFile() string { return filepath.Join(linuxVMStateDir(), "last-active") }

// wslVMUp says whether the Linux VM of a machine with OS goos is a WSL distro
// that Takt has started and not stopped yet (stopIdleLinuxVM). While WSL
// doesn't answer Takt can't stop it: soon after LinuxVMIdle it counts as up no
// more, so nobody waits for its memory. A job in it counts by itself.
func wslVMUp(goos string) bool {
	if goos != "windows" {
		return false
	}
	info, err := os.Stat(lastActiveFile())
	return err == nil && time.Since(info.ModTime()) < LinuxVMIdle+5*time.Minute
}

func touchLinuxVMActive() {
	p := lastActiveFile()
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(time.Now().Format(time.RFC3339)), 0o644)
}

// errWSLCall says that wsl.exe failed itself, before or while it reached the
// distro: that is no answer to what it was asked.
var errWSLCall = errors.New("WSL doesn't answer")

// wslOutOfTime is the exit code of a wsl.exe that had to be ended.
const wslOutOfTime = -2

// wslCallFailed says whether wsl.exe's exit code is its own failure. What it
// runs in Linux ends with 0 to 255; wsl.exe itself with -1, which Windows
// hands on as 4294967295.
func wslCallFailed(code int) bool { return uint32(code) == 0xffffffff }

// wslCallError is errWSLCall, with what wsl.exe said, when code is its own
// failure. It writes that on stdout.
func wslCallError(out string, code int) error {
	if !wslCallFailed(code) {
		return nil
	}
	if said := lastLines(out, 2); said != "" {
		return fmt.Errorf("%w: %s", errWSLCall, said)
	}
	return errWSLCall
}

// wslPauses are the waits before wslAgain's further tries.
var wslPauses = []time.Duration{time.Second, 3 * time.Second}

// wslAgain makes a call through wsl.exe again when wsl.exe itself failed:
// such a failure is often over a second later. Only for a call that may run
// twice, as the first may have reached the distro all the same: never for
// the one that hands over a job.
func wslAgain(ctx context.Context, call func() error) error {
	for _, pause := range wslPauses {
		err := call()
		if !errors.Is(err, errWSLCall) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
	return call()
}

// wslListed reads whether `wsl --list --quiet`, which printed out and ended
// with code, lists Takt's distro. A list that failed is no "no".
func wslListed(out string, code int) (bool, error) {
	low := strings.ToLower(out)
	switch {
	case slices.Contains(parseWSLList(out), LinuxVMName):
		return true, nil
	case code == 0, strings.Contains(low, "no installed distributions"), strings.Contains(low, "no running distributions"):
		return false, nil
	case strings.TrimSpace(out) == "":
		return false, errWSLCall
	}
	return false, fmt.Errorf("%w: %s", errWSLCall, lastLines(out, 2))
}

// wslNotHandedOver is the result of a job that err kept from being handed to
// the distro. When WSL itself failed, the job can run once it answers again.
func wslNotHandedOver(err error) ExecResult {
	return ExecResult{ExitCode: 1, InfraError: "Linux VM (WSL 2): " + err.Error(), NoRun: errors.Is(err, errWSLCall)}
}

// wslNoResult is what a job's call that ended with err printed instead of a
// result: wsl.exe says on stdout why it failed, the takt in the distro on
// stderr.
func wslNoResult(err error, stdout, stderr []byte) string {
	msg := "no result from the Linux VM"
	if err != nil {
		msg = err.Error()
	}
	for _, said := range [][]byte{stderr, stdout} {
		if s := lastLines(decodeWSLOutput(said), 3); s != "" {
			msg += ": " + s
		}
	}
	return "Linux VM (WSL 2): " + msg
}

// vmJobRequest is what the host hands the takt inside its Linux VM.
type vmJobRequest struct {
	Request    ExecRequest `json:"request"`
	RepoRoot   string      `json:"repo_root,omitempty"` // the checkout, shared into the VM (a Mac)
	ObjectsDir string      `json:"objects_dir,omitempty"`
	// WithObjects are the objects of the --with repositories' mirrors (a Mac).
	WithObjects []string `json:"with_objects,omitempty"`
	// DataTrees are the job's data folders in the shared cache (a Mac).
	DataTrees []dataTree `json:"data_trees,omitempty"`
	// Mirror is the host's mirror of the job's repository as the VM sees it:
	// the VM checks the job out on its own disk from it (Windows).
	Mirror string `json:"mirror,omitempty"`
	// ArtifactsTo is the host's checkout folder as the VM sees it: the files
	// the job declares as artifacts are copied there after it runs.
	ArtifactsTo string `json:"artifacts_to,omitempty"`
	// WSL says the VM is a Windows machine's WSL 2 distro: a job that asks
	// for a GPU gets it the way WSL shows it (wslgpu.go).
	WSL bool `json:"wsl,omitempty"`
}

// wslJobRequest is what the takt in a Windows machine's distro gets to run
// container job req: the mirror to check it out from, where WSL sees it.
func wslJobRequest(req ExecRequest) (vmJobRequest, error) {
	mirror := req.RemoteGitURL
	if mirror == "" {
		mirror = filepath.Join(paths.CacheDir(), "mirrors", req.RepoID+".git")
	}
	seen, ok := wslPath(mirror)
	if !ok {
		return vmJobRequest{}, fmt.Errorf("WSL can't see %s (Takt's cache must be on a local drive; TAKT_CACHE_DIR moves it)", mirror)
	}
	req.SealedSecrets = "" // already opened into req.Env; it travels on stdin only
	// The distro has no link config of its own: it reaches the registry with
	// this machine's, which travels on stdin only like the secrets.
	req.Registry = registryFor(req)
	return vmJobRequest{WSL: true, Request: req, Mirror: seen}, nil
}

// wslJobResult reads the result the takt in the distro answered; ok is
// false when it answered none. A job that found the GPU gone takes the
// machine's offer back.
func wslJobResult(raw []byte, now time.Time) (res ExecResult, ok bool) {
	if json.Unmarshal(raw, &res) != nil {
		return ExecResult{}, false
	}
	noteLostWSLGPU(res.InfraError, now)
	return res, true
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.buf) }

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// jobWorkDir is the folder a job runs in within its checkout root: sub when
// it names one inside it, else the root.
func jobWorkDir(root, sub string) string {
	if sub == "" {
		return root
	}
	if s := filepath.Clean(sub); !filepath.IsAbs(s) && s != ".." && !strings.HasPrefix(s, ".."+string(filepath.Separator)) {
		return filepath.Join(root, s)
	}
	return root
}

// copyArtifacts copies the regular files under src that patterns match to
// the same relative paths under dst, and says how many it copied.
func copyArtifacts(src, dst string, patterns []string) (int, error) {
	n := 0
	for _, p := range patterns {
		matches, _ := filepath.Glob(filepath.Join(src, p))
		for _, m := range matches {
			st, err := os.Stat(m)
			if err != nil || !st.Mode().IsRegular() {
				continue
			}
			rel, err := filepath.Rel(src, m)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			data, err := os.ReadFile(m)
			if err != nil {
				return n, err
			}
			to := filepath.Join(dst, rel)
			if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
				return n, err
			}
			if err := os.WriteFile(to, data, 0o644); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

// WSL's root filesystem for Takt's distro: Alpine's minimal one, about
// 4 MB, checked against its published SHA-256. Docker Engine, Git and curl
// are added in it the first time it starts.
const wslAlpineBranch = "v3.24"

var wslRootfs = map[string]struct{ URL, SHA256 string }{
	"amd64": {"https://dl-cdn.alpinelinux.org/alpine/v3.24/releases/x86_64/alpine-minirootfs-3.24.4-x86_64.tar.gz", "cdaa38cb8de3537967ee5b6c9b6cd00cc962da2b018e6eea48696bb274923012"},
	"arm64": {"https://dl-cdn.alpinelinux.org/alpine/v3.24/releases/aarch64/alpine-minirootfs-3.24.4-aarch64.tar.gz", "4b14c18f7e90a063b61462ea1462a5732c154bf6adad594974fe6487cd98a8de"},
}

// The commands that fix what a Windows machine lacks for WSL 2. Installing
// WSL turns the Virtual Machine Platform on too; both need an
// administrator once and a restart.
const (
	wslInstallFix = "wsl --install --no-distribution (in PowerShell or cmd as administrator, once; it also turns the Virtual Machine Platform on), then restart Windows"
	wslVMPFix     = "wsl --install --no-distribution (as administrator; it turns the Virtual Machine Platform on), then restart Windows"
	wslUpdateFix  = "wsl --update (in PowerShell as administrator, once)"
	// wslRestartFix is all there is to do while Windows waits for the
	// restart that finishes what setup turned on.
	wslRestartFix = "restart Windows"
	// wslNoAnswerFix is for a WSL that Takt has had no answer from yet.
	wslNoAnswerFix = "restart Windows if WSL still doesn't answer in a few minutes"
	// wslWaitsForRestart is what WSL lacks then.
	wslWaitsForRestart = "WSL waits for the restart Windows needs to finish setting it up"
)

// wslMissingNote is a Windows machine's note while WSL isn't installed and
// its Linux VM is off: Linux jobs go elsewhere, and the command installs it,
// or, while Windows waits for a restart, that restart.
func wslMissingNote(h wslHost) model.ReadyItem {
	it := model.ReadyItem{
		What:   "WSL",
		Detail: "WSL isn't installed: Linux jobs won't run here",
		Fix:    "wsl --install --no-distribution (in PowerShell as administrator), then restart Windows",
		Info:   true,
	}
	switch {
	case h.RestartPending:
		it.Detail, it.Fix = wslWaitsForRestart+": Linux jobs won't run here until then", wslRestartFix
	case h.NeedsUpdate:
		it.Detail, it.Fix = "WSL needs an update before it runs: Linux jobs won't run here", wslUpdateFix
	}
	return it
}

// wslHost is what a Windows machine has of what WSL 2 needs, as a normal
// user can tell: WSL itself, the Virtual Machine Platform feature, a
// running hypervisor, and virtualization on in the firmware.
type wslHost struct {
	Exe       bool   // wsl.exe is part of this Windows
	Installed bool   // WSL answers `wsl --status` (not the stub that offers to install it)
	Version   string // `wsl --version`'s WSL version; "" for the inbox WSL
	// WSL2Problem is what `wsl --status` says keeps WSL 2 from running
	// (WSL words it in English only; elsewhere VMP says the same).
	WSL2Problem string
	// VMP is the Virtual Machine Platform feature's InstallState from CIM:
	// 1 on, 2 off, 0 unknown.
	VMP int
	// Hypervisor says a hypervisor runs; FirmwareVirt that the firmware has
	// virtualization on, which Windows reports only while none runs. Known
	// says CIM could tell.
	Hypervisor, FirmwareVirt, Known bool
	Distro                          bool // Takt's distro is imported
	// NeedsUpdate: WSL's Windows features are on, but WSL itself must be
	// updated before it runs ("must be updated to the latest version").
	NeedsUpdate bool
	// RestartPending: Windows waits for a restart to finish what was
	// turned on (WindowsRestartPending), WSL's features among it.
	RestartPending bool
	// NoAnswer is what WSL's own failure said instead of answering `wsl
	// --status`: whether it is Installed isn't known then.
	NoAnswer string
}

// readStatus reads what `wsl --status` printed and its exit code.
func (h *wslHost) readStatus(out string, code int) {
	h.Installed = code == 0 && !wslNotInstalled(out)
	h.NeedsUpdate = !h.Installed && wslNeedsUpdate(out)
	h.WSL2Problem = parseWSLStatus(out)
	h.NoAnswer = ""
	if (code == wslOutOfTime || wslCallFailed(code)) && !wslNotInstalled(out) && !h.NeedsUpdate && h.WSL2Problem == "" {
		h.NoAnswer = errWSLCall.Error()
		if said := oneLine(lastLines(out, 2)); said != "" {
			h.NoAnswer += ": " + said
		}
	}
}

// err is nil when h has everything for Takt's WSL 2 distro. It is errWSLCall
// when nothing is known to be missing, but WSL didn't answer.
func (h wslHost) err() error {
	switch missing, fix := h.problem(); missing {
	case "":
		return nil
	case h.NoAnswer:
		return fmt.Errorf("%w%s", errWSLCall, strings.TrimPrefix(h.NoAnswer, errWSLCall.Error()))
	default:
		return fmt.Errorf("%s; do this once on this machine: %s", missing, fix)
	}
}

// wslCacheTTL is how long a reading of WSL is reused, as for the Hypervisor
// Platform: what it finds changes only when someone installs something. One
// that WSL didn't answer is taken again after wslNoAnswerTTL.
const (
	wslCacheTTL    = 5 * time.Minute
	wslNoAnswerTTL = 30 * time.Second
)

// wslReading is the last reading of WSL, kept in the worker's memory.
type wslReading struct {
	host wslHost
	next time.Time // when it is due again
}

// take keeps h, read at now. While WSL doesn't answer, what it said last holds.
func (r *wslReading) take(h wslHost, now time.Time) wslHost {
	r.next = now.Add(wslCacheTTL)
	missing, _ := h.problem()
	silent := h.NoAnswer != "" && missing == h.NoAnswer
	if silent {
		r.next = now.Add(wslNoAnswerTTL)
	}
	if !silent || !r.host.Installed {
		r.host = h
	}
	return r.host
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// problem says what h lacks for Takt's WSL 2 distro and what fixes it, in
// the order to do it; both are "" when it has everything.
func (h wslHost) problem() (missing, fix string) {
	var miss, fixes []string
	add := func(m, f string) {
		miss = append(miss, m)
		fixes = append(fixes, f)
	}
	if !h.Exe {
		return "this Windows has no WSL (it needs Windows 10 version 2004 or later, or Windows 11)", "update Windows"
	}
	firmwareOff := h.Known && !h.Hypervisor && !h.FirmwareVirt
	if firmwareOff {
		add("virtualization is off in the firmware", firmwareFix)
	}
	if h.RestartPending && !firmwareOff && (!h.Installed && h.NoAnswer == "" || h.VMP == 2 || h.WSL2Problem != "" || (h.VMP == 1 && h.Known && !h.Hypervisor)) {
		// Whatever else it lacks may come with the restart: the install
		// command now would only ask for the same restart.
		return wslWaitsForRestart, wslRestartFix
	}
	switch {
	case !h.Installed && h.NeedsUpdate:
		add("WSL needs an update before it runs", wslUpdateFix)
	case !h.Installed && h.NoAnswer == "":
		add("WSL isn't installed", wslInstallFix)
	case h.VMP == 2:
		add("the Virtual Machine Platform feature is off, so WSL can't run WSL 2", wslVMPFix)
	case h.WSL2Problem != "" && !firmwareOff:
		add("WSL can't run WSL 2 ("+h.WSL2Problem+")", wslVMPFix)
	case h.VMP == 1 && h.Known && !h.Hypervisor && !firmwareOff:
		add("the Virtual Machine Platform is on but its hypervisor isn't running", whpxRestartFix)
	case h.NoAnswer != "" && !firmwareOff:
		add(h.NoAnswer, wslNoAnswerFix)
	}
	return strings.Join(miss, "; "), strings.Join(fixes, ", then ")
}

// decodeWSLOutput reads what wsl.exe printed: UTF-8 with WSL_UTF8=1 on a
// recent WSL, but UTF-16 from the inbox one and the stub that offers to
// install WSL, whatever the environment says.
func decodeWSLOutput(b []byte) string {
	utf16le := false
	if len(b) >= 2 && b[0] == 0xff && b[1] == 0xfe {
		b, utf16le = b[2:], true
	} else if len(b) >= 4 {
		zeros := 0
		for i := 1; i < len(b); i += 2 {
			if b[i] == 0 {
				zeros++
			}
		}
		utf16le = zeros*4 >= len(b) // most odd bytes are zero: ASCII as UTF-16LE
	}
	s := string(b)
	if utf16le {
		u := make([]uint16, 0, len(b)/2)
		for i := 0; i+1 < len(b); i += 2 {
			u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
		}
		s = string(utf16.Decode(u))
	}
	s = strings.ReplaceAll(s, "\x00", "")
	return strings.ReplaceAll(s, "\r", "")
}

// dottedVersion is a version as WSL prints them: 2.3.26.0.
var dottedVersion = regexp.MustCompile(`\d+(\.\d+){2,}`)

// parseWSLVersion reads `wsl --version`: the WSL version, or "". WSL says it
// in Windows' language ("WSL version: 2.3.26.0", "WSL-Version: 2.3.26.0"),
// always first, before the kernel's and WSLg's.
func parseWSLVersion(out string) string {
	return dottedVersion.FindString(out)
}

// parseWSLStatus reads `wsl --status` for what keeps WSL 2 from running:
// the line that says WSL 2 isn't supported, or "".
func parseWSLStatus(out string) string {
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		low := strings.ToLower(l)
		if strings.Contains(low, "wsl2 is not supported") || strings.Contains(low, "wsl 2 is not supported") ||
			strings.Contains(low, "virtual machine platform") || strings.Contains(low, "enable virtualization") {
			return strings.TrimRight(l, ".")
		}
	}
	return ""
}

// wslNeedsUpdate says whether wsl.exe's output is WSL's ask to be updated
// before it runs, as the inbox wsl.exe says once WSL's Windows features are
// on but WSL itself isn't installed (in English; elsewhere doctor says it
// isn't installed).
func wslNeedsUpdate(out string) bool {
	low := strings.ToLower(out)
	return strings.Contains(low, "must be updated") || strings.Contains(low, "wsl.exe --update")
}

// wslNotInstalled says whether wsl.exe's output is the stub's offer to
// install WSL (in English; elsewhere its exit code says so).
func wslNotInstalled(out string) bool {
	return strings.Contains(strings.ToLower(out), "subsystem for linux is not installed")
}

// parseWSLList reads `wsl --list --quiet`: one distro name a line. Lines
// with spaces are WSL's messages ("has no installed distributions"), never
// names.
func parseWSLList(out string) []string {
	var names []string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.ContainsAny(l, " \t") {
			continue
		}
		names = append(names, l)
	}
	return names
}

// parseWSLVirt reads the line PowerShell prints from CIM:
// HypervisorPresent|VirtualizationFirmwareEnabled|the Virtual Machine
// Platform's InstallState (empty when CIM didn't list it).
func parseWSLVirt(out string) (hypervisor, firmware bool, vmp int, ok bool) {
	for _, l := range strings.Split(out, "\n") {
		parts := strings.Split(strings.TrimSpace(l), "|")
		if len(parts) != 3 {
			continue
		}
		h, errH := strconv.ParseBool(strings.TrimSpace(parts[0]))
		f, errF := strconv.ParseBool(strings.TrimSpace(parts[1]))
		if errH != nil || errF != nil {
			continue
		}
		v, _ := strconv.Atoi(strings.TrimSpace(parts[2]))
		if v != 1 && v != 2 {
			v = 0
		}
		return h, f, v, true
	}
	return false, false, 0, false
}

// wslVirtCommand is the PowerShell that prints what parseWSLVirt reads.
// None of it needs an administrator.
const wslVirtCommand = `$c = Get-CimInstance Win32_ComputerSystem; $p = Get-CimInstance Win32_Processor | Select-Object -First 1; ` +
	`$f = Get-CimInstance Win32_OptionalFeature -Filter "Name='VirtualMachinePlatform'" -ErrorAction SilentlyContinue; ` +
	`"$($c.HypervisorPresent)|$($p.VirtualizationFirmwareEnabled)|$($f.InstallState)"`

// wslSize is the WSL 2 VM's size, which every distro shares: memory and
// processors from .wslconfig's [wsl2] section, else WSL's defaults (half
// the memory, every logical processor). note says where it came from, for
// the job log.
func wslSize(wslconfig string, totalMB, cpus int) (memMB, cores int, note string) {
	memMB, cores = totalMB/2, cpus
	from := []string{}
	section := ""
	for _, l := range strings.Split(wslconfig, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, ";") {
			continue
		}
		if strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]") {
			section = strings.ToLower(strings.TrimSpace(l[1 : len(l)-1]))
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok || section != "wsl2" {
			continue
		}
		v = strings.Trim(strings.TrimSpace(strings.SplitN(v, "#", 2)[0]), `"`)
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "memory":
			if mb, ok := parseWSLMemory(v); ok && mb > 0 {
				memMB = mb
				from = append(from, "memory")
			}
		case "processors":
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cores = n
				from = append(from, "processors")
			}
		}
	}
	if totalMB > 0 && memMB > totalMB {
		memMB = totalMB
	}
	if cpus > 0 && cores > cpus {
		cores = cpus
	}
	switch len(from) {
	case 0:
		note = "WSL's defaults: half the memory, every processor"
	case 2:
		note = "memory and processors from .wslconfig"
	default:
		note = from[0] + " from .wslconfig, the rest WSL's default"
	}
	return memMB, cores, note
}

// wslStartLine is what a job's log says as the Linux VM starts: its size, and
// the file that sets it. That one is in the profile of the account Takt runs
// as, which on a whole-machine install isn't the person's.
func wslStartLine(memMB, cores int, note, wslconfig string) string {
	return fmt.Sprintf("takt: starting the Linux VM (WSL 2 distro %s; WSL gives it %d cores and %s, %s; %s sets them)",
		LinuxVMName, cores, formatMemCap(memMB), note, wslconfig)
}

// parseWSLMemory reads a .wslconfig size ("8GB", "4096MB", "16g") in MB.
func parseWSLMemory(v string) (int, bool) {
	v = strings.ToUpper(strings.ReplaceAll(v, " ", ""))
	num := strings.TrimRight(v, "KMGTB")
	unit := strings.TrimSuffix(v[len(num):], "B")
	f, err := strconv.ParseFloat(num, 64)
	if err != nil || f <= 0 {
		return 0, false
	}
	switch unit {
	case "":
		return int(f / (1 << 20)), true // bytes
	case "K":
		return int(f / 1024), true
	case "M":
		return int(f), true
	case "G":
		return int(f * 1024), true
	case "T":
		return int(f * 1024 * 1024), true
	}
	return 0, false
}

// wslDocker is the Docker engine a Windows machine offers through its WSL
// distro: the WSL 2 VM's size.
func wslDocker(arch string, memMB, cores int) *model.DockerEngine {
	return &model.DockerEngine{Platform: "linux/" + arch, CPUs: cores, MemMB: memMB, Compose: true}
}

// wslPath is where a Windows path is inside the distro: C:\Users\x is
// /mnt/c/Users/x. ok is false for a path WSL doesn't mount (a share).
func wslPath(win string) (string, bool) {
	if len(win) < 2 || win[1] != ':' {
		return "", false
	}
	d := win[0] | 0x20
	if d < 'a' || d > 'z' {
		return "", false
	}
	rest := strings.ReplaceAll(win[2:], `\`, "/")
	rest = strings.TrimRight(rest, "/")
	if rest != "" && !strings.HasPrefix(rest, "/") {
		rest = "/" + rest
	}
	return "/mnt/" + string(d) + rest, true
}

// wslExecArgs is wsl.exe's command line running argv in Takt's distro as
// user, without a shell and from /, never the Windows folder the worker
// started in.
func wslExecArgs(user string, argv ...string) []string {
	return append([]string{"--distribution", LinuxVMName, "--user", user, "--cd", "/", "--exec"}, argv...)
}

// wslDataArgs is wsl.exe's command line for a call about the distro's data
// folders (vmdata.go).
func wslDataArgs(args ...string) []string {
	return wslExecArgs(wslUser, append([]string{"/usr/local/bin/takt", "worker", "data"}, args...)...)
}

// wslImportArgs imports Takt's distro from a root filesystem into dir, as
// WSL 2 whatever WSL's default version is.
func wslImportArgs(dir, rootfs string) []string {
	return []string{"--import", LinuxVMName, dir, rootfs, "--version", "2"}
}

// wslTerminateArgs stops Takt's distro, and only it.
func wslTerminateArgs() []string { return []string{"--terminate", LinuxVMName} }

// The distro's own files: how its Docker daemon starts, and the user jobs
// run as (uid 1000, so the checkout and caches are the job's).
const (
	wslDockerd = "/usr/local/lib/takt/dockerd"
	wslUser    = "takt"
)

// wslProvisionScript is the idempotent setup run as root in Takt's distro
// each time a job starts it: WSL's settings for the distro (no Windows
// programs or PATH inside, mounts at /mnt), Docker Engine, Git and curl,
// the user jobs run as, the script that runs Docker's daemon, and the
// coordinator's address when its name only resolves on Windows.
func wslProvisionScript(hostsLine string) string {
	var b strings.Builder
	b.WriteString(`set -e
cat > /etc/wsl.conf <<'EOF'
[automount]
root = /mnt/
[interop]
enabled = false
appendWindowsPath = false
[user]
default = ` + wslUser + `
EOF
if ! command -v dockerd >/dev/null || ! command -v git >/dev/null || ! command -v curl >/dev/null || ! docker compose version >/dev/null 2>&1; then
  printf '%s\n' https://dl-cdn.alpinelinux.org/alpine/` + wslAlpineBranch + `/main https://dl-cdn.alpinelinux.org/alpine/` + wslAlpineBranch + `/community > /etc/apk/repositories
  apk add --no-cache -q docker docker-cli-compose docker-cli-buildx git git-lfs curl ca-certificates iptables ip6tables
fi
id ` + wslUser + ` >/dev/null 2>&1 || adduser -D -u 1000 -s /bin/sh ` + wslUser + `
addgroup ` + wslUser + ` docker >/dev/null 2>&1 || true
git config --system --replace-all safe.directory '*'
mkdir -p /usr/local/lib/takt
cat > ` + wslDockerd + ` <<'EOF'
#!/bin/sh
# Docker's daemon for Takt's jobs, in the foreground: the wsl.exe that runs
# it keeps the distro up until Takt stops it (wsl --terminate).
mountpoint -q /sys/fs/cgroup || mount -t cgroup2 cgroup2 /sys/fs/cgroup
exec dockerd --group docker >>/var/log/dockerd.log 2>&1
EOF
chmod 755 ` + wslDockerd + `
`)
	if hostsLine != "" {
		fmt.Fprintf(&b, "sed -i '/# takt$/d' /etc/hosts && echo %s >> /etc/hosts\n", shellQuote(hostsLine))
	}
	return b.String()
}

// wslTaktInstallScript installs this takt build for Linux in the distro
// from src, the build the Windows worker staged in its cache (stageVMBuild)
// as the distro sees it (/mnt/c/...): the live build, or a canary's staged
// one beside it, never over it. Nothing in it reaches the network.
func wslTaktInstallScript(src, version string, canary bool) string {
	bin, versionFile := "/usr/local/bin/takt", "/usr/local/lib/takt.version"
	if canary {
		bin, versionFile = "/usr/local/bin/takt-canary", "/usr/local/lib/takt-canary.version"
	}
	q := shellQuote
	return fmt.Sprintf("set -e\n[ \"$(cat %[1]s 2>/dev/null)\" = %[2]s ] && exit 0\ninstall -m 755 %[3]s %[4]s.new\nmv -f %[4]s.new %[4]s\necho %[2]s > %[1]s\n",
		versionFile, q(version), q(src), bin)
}
