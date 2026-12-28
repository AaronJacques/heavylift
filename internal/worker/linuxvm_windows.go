//go:build windows

package worker

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows/registry"

	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// A Windows machine runs Linux container jobs in Takt's own WSL 2 distro
// (wsl.go says how). This is the Windows side: what WSL the machine has,
// the distro's import and start, each job's hand-over, and its stop when
// idle. Nothing here needs an administrator; what does (installing WSL,
// the Virtual Machine Platform) is the fix the machine's Linux VM setting
// shows until someone runs it once.

// linuxVMsCapable says whether this machine could run the Linux VM: any
// Windows machine but a Windows job's own VM.
func linuxVMsCapable() bool { return os.Getenv(ephemeralEnv) == "" }

func wslExe() string {
	win := os.Getenv("SystemRoot")
	if win == "" {
		win = `C:\Windows`
	}
	return filepath.Join(win, "System32", "wsl.exe")
}

// wslCmd is wsl.exe with args, with no console window, printing UTF-8
// where it can.
func wslCmd(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, wslExe(), args...)
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	hideConsole(cmd)
	return cmd
}

// wslRun runs wsl.exe with args for at most timeout and returns what it
// printed, decoded, and its exit code (wslExitCode). It tries again when
// wsl.exe itself failed.
func wslRun(ctx context.Context, timeout time.Duration, args ...string) (out string, code int) {
	_ = wslAgain(ctx, func() error {
		out, code = wslRunOnce(ctx, timeout, args...)
		return wslCallError(out, code)
	})
	return out, code
}

// wslRunOnce is wslRun for what must not run twice.
func wslRunOnce(ctx context.Context, timeout time.Duration, args ...string) (string, int) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := wslCmd(ctx, args...).CombinedOutput()
	return decodeWSLOutput(out), wslExitCode(ctx, err)
}

// wslOutOfTime is the exit code of a wsl.exe that had to be ended.
const wslOutOfTime = -2

// wslExitCode is the exit code of a wsl.exe that ran under ctx and ended with
// err: -1 when it didn't run, as when it failed itself.
func wslExitCode(ctx context.Context, err error) int {
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case ctx.Err() != nil:
		return wslOutOfTime // Windows says 1, as a program in Linux may
	case errors.As(err, &exit):
		return exit.ExitCode()
	}
	return -1
}

// wslCacheTTL is how long a reading of WSL is reused, as for the Hypervisor
// Platform: what it finds changes only when someone installs something.
const wslCacheTTL = 5 * time.Minute

var (
	wslMu   sync.Mutex
	wslAt   time.Time
	wslLast wslHost
)

func detectWSLHost() wslHost { return detectWSLHostFresh(false) }

// detectWSLHostFresh reads what this machine has for WSL 2, at most every
// few minutes, kept in the worker's memory; fresh reads it again now.
func detectWSLHostFresh(fresh bool) wslHost {
	wslMu.Lock()
	defer wslMu.Unlock()
	if !fresh && !wslAt.IsZero() && time.Since(wslAt) < wslCacheTTL {
		return wslLast
	}
	wslLast, wslAt = readWSLHost(), time.Now()
	return wslLast
}

func readWSLHost() wslHost {
	var h wslHost
	h.Exe = fileExists(wslExe())
	if !h.Exe {
		return h
	}
	h.Hypervisor, h.FirmwareVirt, h.VMP, h.Known = wslVirt()
	h.RestartPending = WindowsRestartPending()
	if !wslServicePresent() {
		// Only the stub that offers to install WSL is here: asked
		// anything, it waits a minute for a key press. Never ask it.
		return h
	}
	ctx := context.Background()
	status, code := wslRun(ctx, 15*time.Second, "--status")
	h.Installed = code == 0 && !wslNotInstalled(status)
	h.NeedsUpdate = !h.Installed && wslNeedsUpdate(status)
	h.WSL2Problem = parseWSLStatus(status)
	if v, code := wslRunOnce(ctx, 15*time.Second, "--version"); code == 0 { // the inbox WSL doesn't know it
		h.Version = parseWSLVersion(v)
	}
	if h.Installed {
		h.Distro, _ = wslDistroExists(ctx)
	}
	return h
}

func wslVirt() (hypervisor, firmware bool, vmp int, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", wslVirtCommand)
	hideConsole(cmd)
	out, err := cmd.Output()
	if err != nil {
		return false, false, 0, false
	}
	return parseWSLVirt(string(out))
}

// wslServices are the services an installed WSL has: WSLService for WSL
// from the Store or `wsl --install` (Windows 11, recent Windows 10),
// LxssManager for the inbox WSL the optional feature turns on. A Windows
// with neither has only wsl.exe's stub.
var wslServices = []string{"WSLService", "LxssManager"}

// wslServicePresent says whether WSL is installed, from the registry
// and WSL's own folder: any user may read them, and it starts nothing.
func wslServicePresent() bool {
	if pf := os.Getenv("ProgramFiles"); pf != "" && fileExists(filepath.Join(pf, "WSL", "wsl.exe")) {
		return true
	}
	for _, s := range wslServices {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\`+s, registry.QUERY_VALUE)
		if err == nil {
			k.Close()
			return true
		}
	}
	return false
}

// wslDistroExists says whether Takt's distro is imported, wslDistroRunning
// whether it runs. An error is no answer: it may, or may not.
func wslDistroExists(ctx context.Context) (bool, error) {
	return wslListed(wslRun(ctx, 30*time.Second, "--list", "--quiet"))
}

func wslDistroRunning(ctx context.Context) (bool, error) {
	return wslListed(wslRun(ctx, 30*time.Second, "--list", "--running", "--quiet"))
}

// wslDistroUp is nil while Takt's distro runs, and errVMNotRunning when it
// doesn't.
func wslDistroUp(ctx context.Context) error {
	if !fileExists(wslExe()) {
		return errVMNotRunning
	}
	running, err := wslDistroRunning(ctx)
	if err == nil && !running {
		err = errVMNotRunning
	}
	return err
}

// probeLinuxVMHost is what the coordinator learns about running the Linux
// VM here: what is missing, and the fix, which the machine's Linux VM
// setting shows while it can't be turned on.
func probeLinuxVMHost(fresh bool) *model.HostCheck {
	if !linuxVMsCapable() {
		return nil
	}
	missing, fix := detectWSLHostFresh(fresh).problem()
	if missing == "" {
		startLinuxVMSetup(fresh)
	}
	return &model.HostCheck{Missing: missing, Fix: fix}
}

// linuxVMAvailable says whether this machine can run container jobs in its
// WSL distro now: WSL 2 works here, and its distro has been set up, the
// last time too (wslsetup.go).
func linuxVMAvailable() bool {
	if !linuxVMsCapable() {
		return false
	}
	if missing, _ := detectWSLHost().problem(); missing != "" {
		return false
	}
	return planLinuxVMSetup(loadLinuxVMSetup(), linuxVMSettingUp.Load(), false, time.Now()).Ready
}

// linuxVMSettingUp says a setup of the distro runs in the background.
var linuxVMSettingUp atomic.Bool

// startLinuxVMSetup sets the distro up in the background, with the Linux
// VM on and WSL 2 working, when it never has been, or its last setup failed
// and it is time to try again (fresh: someone asked the machine to check
// again).
func startLinuxVMSetup(fresh bool) {
	if !linuxVMOn() || !planLinuxVMSetup(loadLinuxVMSetup(), linuxVMSettingUp.Load(), fresh, time.Now()).Start {
		return
	}
	if !linuxVMSettingUp.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer linuxVMSettingUp.Store(false)
		// It counts as a job, so the idle check leaves the distro up meanwhile.
		jobs := filepath.Join(linuxVMStateDir(), "jobs")
		_ = os.MkdirAll(jobs, 0o755)
		mark := filepath.Join(jobs, "setup")
		_ = os.WriteFile(mark, []byte(strconv.Itoa(os.Getpid())), 0o644)
		defer func() {
			_ = os.Remove(mark)
			touchLinuxVMActive()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		fmt.Fprintf(os.Stderr, "takt worker: setting up the Linux VM (WSL 2 distro %s)\n", LinuxVMName)
		err := ensureWSLDistro(ctx, os.Stderr, false)
		if err != nil {
			fmt.Fprintf(os.Stderr, "takt worker: the Linux VM couldn't set itself up: %v\n", err)
		}
		recordLinuxVMSetup(err, time.Now())
		expireStaticProbe()
	}()
}

// linuxVMGPUChecking says a check of the containers' GPU runs in the
// background.
var linuxVMGPUChecking atomic.Bool

// probeContainerGPU offers this machine's NVIDIA card to containers once
// one in the distro computed with it, and checks that when it is due
// (wslgpu.go).
func probeContainerGPU(m *model.Machine, gpus []hostGPU, fresh bool) {
	key, start := offerContainerGPU(m, gpus, func() string { return detectWSLHost().Version }, linuxVMGPUChecking.Load(), fresh, time.Now())
	if !start || !linuxVMGPUChecking.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer linuxVMGPUChecking.Store(false)
		// It counts as a job, so the idle check leaves the distro up meanwhile.
		jobs := filepath.Join(linuxVMStateDir(), "jobs")
		_ = os.MkdirAll(jobs, 0o755)
		mark := filepath.Join(jobs, "gpu-check")
		_ = os.WriteFile(mark, []byte(strconv.Itoa(os.Getpid())), 0o644)
		defer func() {
			_ = os.Remove(mark)
			touchLinuxVMActive()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		fmt.Fprintf(os.Stderr, "takt worker: checking that a container in the Linux VM computes with CUDA (%s)\n", key)
		if err := ensureWSLDistro(ctx, os.Stderr, false); err != nil {
			// The Linux VM's own trouble, not the GPU's: its setup says so
			// and tries again, and this check stays due.
			fmt.Fprintf(os.Stderr, "takt worker: the Linux VM couldn't set itself up: %v\n", err)
			recordLinuxVMSetup(err, time.Now())
			expireStaticProbe()
			return
		}
		res := checkWSLGPU(ctx)
		if res.Error != "" {
			fmt.Fprintf(os.Stderr, "takt worker: containers can't use the GPU: %s\n", res.Error)
		}
		recordLinuxVMGPU(res, key, time.Now())
	}()
}

// checkWSLGPU has the takt in the distro, which runs, check its
// containers' GPU as the user jobs run as.
func checkWSLGPU(ctx context.Context) wslGPUCheck {
	cmd := wslCmd(ctx, wslExecArgs(wslUser, "/usr/local/bin/takt", "worker", "vm-gpu")...)
	stderr := &tailBuffer{max: 4096}
	cmd.Stderr = stderr
	raw, err := cmd.Output()
	var res wslGPUCheck
	if json.Unmarshal(raw, &res) == nil && (len(res.Caps) > 0 || res.Error != "" || res.Full) {
		return res
	}
	msg := "no result from the Linux VM"
	if err != nil {
		msg = err.Error()
	}
	return wslGPUCheck{Error: strings.TrimSpace("the check didn't run: " + msg + " " + lastLines(decodeWSLOutput([]byte(stderr.String())), 3))}
}

// wslConfigPath is the .wslconfig that WSL reads for the account this worker
// runs as, a service's on a whole-machine install.
func wslConfigPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".wslconfig")
}

// linuxVMSize is the WSL 2 VM's size here, and where it came from.
func linuxVMSize() (memMB, cores int, note string) {
	total, _, _ := probeMemory()
	cfg, _ := os.ReadFile(wslConfigPath())
	return wslSize(string(cfg), total, runtime.NumCPU())
}

// linuxVMDocker is the Docker engine this machine offers through its
// distro: what WSL gives its VM.
func linuxVMDocker() *model.DockerEngine {
	mem, cores, _ := linuxVMSize()
	return wslDocker(runtime.GOARCH, mem, cores)
}

// linuxVMReadiness is what the Linux VM still needs here, when it is on.
// With it off (a Windows machine's default), a machine without WSL says
// so, as a note: nothing waits, but the Linux VM can't be turned on.
func linuxVMReadiness() []model.ReadyItem {
	if !linuxVMsCapable() {
		return nil
	}
	if !linuxVMOn() {
		if h := detectWSLHost(); h.Exe && !h.Installed {
			return []model.ReadyItem{wslMissingNote(h)}
		}
		return nil
	}
	missing, fix := detectWSLHost().problem()
	if missing != "" {
		return []model.ReadyItem{{What: "Linux VM", Detail: missing + "; container jobs run in WSL 2 here", Fix: fix}}
	}
	if p := planLinuxVMSetup(loadLinuxVMSetup(), linuxVMSettingUp.Load(), false, time.Now()); p.Note != nil {
		return []model.ReadyItem{*p.Note}
	}
	return nil
}

// runContainerInWSL runs a container job in the distro, starting it (and
// making it, the first time) when it isn't running.
func runContainerInWSL(ctx context.Context, req ExecRequest, out io.Writer) ExecResult {
	if !linuxVMOn() {
		return ExecResult{ExitCode: 1, InfraError: "the Linux VM for containers is off on this machine"}
	}
	jobs := filepath.Join(linuxVMStateDir(), "jobs")
	_ = os.MkdirAll(jobs, 0o755)
	mark := filepath.Join(jobs, sanitizeUnit(req.JobID))
	// The marker names this process: a job stopped from outside never
	// removes it, and the idle check drops it once the process is gone.
	_ = os.WriteFile(mark, []byte(strconv.Itoa(os.Getpid())), 0o644)
	defer func() {
		_ = os.Remove(mark)
		touchLinuxVMActive()
	}()
	touchLinuxVMActive()
	if err := ensureWSLDistro(ctx, out, req.CanaryVersion != ""); err != nil {
		if ctx.Err() != nil {
			return ExecResult{ExitCode: 124, InfraError: "timeout"}
		}
		if req.CanaryVersion == "" {
			// The machine offers no container jobs until a setup works
			// again, and its readiness says why (wslsetup.go).
			recordLinuxVMSetup(err, time.Now())
			expireStaticProbe()
		}
		return wslNotHandedOver(err)
	}
	if req.CanaryVersion == "" {
		if st := loadLinuxVMSetup(); !st.Done || st.Error != "" {
			recordLinuxVMSetup(nil, time.Now())
			expireStaticProbe()
		}
	}
	// WSL's clock stops while Windows sleeps: never start a job behind. On
	// a system install the distro is the service account's, and so is this
	// worker's wsl.exe, which reaches it as root the same way.
	noteHostSkew(req.SentAt, time.Now(), out)
	// All of it again when WSL fails: the time a single call sets or reads
	// would be off by the wait.
	if err := wslAgain(ctx, func() error { return syncGuestClock(ctx, wslRoot, time.Now, out) }); err != nil {
		if ctx.Err() != nil {
			return ExecResult{ExitCode: 124, InfraError: "timeout"}
		}
		return wslNotHandedOver(err)
	}
	if winBuildRunning(windowsImageDir()) {
		// Seen: a build unpacking small packages for 2 minutes while the
		// machine pulled its 25 GB Windows image onto the same disk.
		fmt.Fprintln(out, "takt: this machine is getting its Windows image meanwhile (tens of GB on the same disk), so the Linux VM's disk is slower until that is done")
	}
	vr, err := wslJobRequest(req)
	if err != nil {
		return ExecResult{ExitCode: 1, InfraError: "Linux VM (WSL 2): " + err.Error()}
	}
	if len(req.Artifacts) > 0 {
		// Where the coordinator collects artifacts from, as on any worker.
		dir := filepath.Join(paths.CacheDir(), "worktrees", req.RepoID, req.JobID)
		_ = os.RemoveAll(dir)
		if os.MkdirAll(dir, 0o755) == nil {
			vr.ArtifactsTo, _ = wslPath(dir)
		}
	}
	bin := "/usr/local/bin/takt"
	if req.CanaryVersion != "" {
		bin += "-canary" // never replaces the distro's live takt
	}
	return inVMWithData(ctx, func() ExecResult {
		return handToVM(req, bin, func() (ExecResult, bool) { return runWSLJob(ctx, bin, vr, out) })
	})
}

func init() {
	vmDataRun = wslData
	vmRun = wslTakt
}

// wslTakt is vmRun in the distro. A distro stopped as idle isn't asked for:
// a job touches last-active before it is handed over.
// It asks again when WSL itself fails: a stop, all it is for, may run twice.
func wslTakt(ctx context.Context, argv ...string) (answer []byte, err error) {
	if !fileExists(filepath.Join(linuxVMStateDir(), "last-active")) {
		return nil, errVMNotRunning
	}
	if err := wslDistroUp(ctx); err != nil {
		return nil, err
	}
	err = wslAgain(ctx, func() error {
		out, err := wslCmd(ctx, wslExecArgs(wslUser, argv...)...).Output()
		said := decodeWSLOutput(out)
		answer = []byte(said)
		if failed := wslCallError(said, wslExitCode(ctx, err)); failed != nil {
			return failed
		}
		return err
	})
	return answer, err
}

// wslDataReady is when the distro was last known to be set up for data: a
// folder comes in many packs, and looking each time takes seconds.
var wslDataReady struct {
	sync.Mutex
	at time.Time
}

// wslData is vmDataRun for Takt's distro. Like a job, a call keeps it up.
func wslData(ctx context.Context, start bool, args []string, in io.Reader, out io.Writer) error {
	if !linuxVMOn() {
		return errors.New("the Linux VM for containers is off on this machine")
	}
	defer wslInUse("data")()
	if start {
		if err := readyWSLForData(ctx); err != nil {
			return err
		}
	} else if err := wslDistroUp(ctx); err != nil {
		return err
	}
	cmd := wslCmd(ctx, wslDataArgs(args...)...)
	cmd.Stdout = out
	said := &tailBuffer{max: 4096}
	cmd.Stderr = said
	err := runFed(cmd, in)
	if err != nil {
		wslDataReady.Lock()
		wslDataReady.at = time.Time{}
		wslDataReady.Unlock()
		if s := strings.TrimSpace(lastLines(decodeWSLOutput(said.buf), 3)); s != "" {
			err = fmt.Errorf("%w: %s", err, s)
		}
	}
	return err
}

func readyWSLForData(ctx context.Context) error {
	wslDataReady.Lock()
	defer wslDataReady.Unlock()
	if time.Since(wslDataReady.at) < LinuxVMIdle/3 { // the distro stops only after LinuxVMIdle
		return nil
	}
	if err := ensureWSLDistro(ctx, os.Stderr, false); err != nil {
		return err
	}
	wslDataReady.at = time.Now()
	return nil
}

// wslUses tells the marks of one process's uses of the distro apart.
var wslUses atomic.Int64

// wslInUse keeps the idle check from stopping the distro until the use ends.
func wslInUse(what string) (end func()) {
	jobs := filepath.Join(linuxVMStateDir(), "jobs")
	_ = os.MkdirAll(jobs, 0o755)
	mark := filepath.Join(jobs, fmt.Sprintf("%s-%d-%d", what, os.Getpid(), wslUses.Add(1)))
	_ = os.WriteFile(mark, []byte(strconv.Itoa(os.Getpid())), 0o644)
	touchLinuxVMActive()
	return func() {
		_ = os.Remove(mark)
		touchLinuxVMActive()
	}
}

// runWSLJob hands vr to the takt at bin in the distro, which runs, and is
// that job's result. It says whether there was one.
func runWSLJob(ctx context.Context, bin string, vr vmJobRequest, out io.Writer) (ExecResult, bool) {
	payload, _ := json.Marshal(vr)
	cmd := wslCmd(ctx, wslExecArgs(wslUser, vmJobArgs(bin, AttemptKey(vr.Request.JobID, vr.Request.Attempt))...)...)
	cmd.Stdin = bytes.NewReader(payload)
	// The job's log comes back on stderr, its result alone on stdout.
	var result bytes.Buffer
	stderr := &tailBuffer{max: 4096}
	cmd.Stdout = &result
	cmd.Stderr = io.MultiWriter(out, stderr)
	err := cmd.Run()
	if res, ok := wslJobResult(result.Bytes(), time.Now()); ok {
		return res, true
	}
	if ctx.Err() != nil {
		return ExecResult{ExitCode: 124, InfraError: "timeout"}, false
	}
	return ExecResult{ExitCode: 1, InfraError: wslNoResult(err, result.Bytes(), stderr.buf)}, false
}

// ensureWSLDistro makes Takt's distro the first time, sets it up, starts
// Docker's daemon in it when it isn't running, and installs this takt
// build in it. It is quick when all is in place.
func ensureWSLDistro(ctx context.Context, out io.Writer, canary bool) error {
	dir := linuxVMStateDir()
	_ = os.MkdirAll(dir, 0o755)
	if unlock, err := filelock.Lock(filepath.Join(dir, "boot.lock")); err == nil {
		defer unlock()
	}
	if missing, fix := detectWSLHost().problem(); missing != "" {
		return fmt.Errorf("%s; do this once on this machine: %s", missing, fix)
	}
	exists, err := wslDistroExists(ctx)
	if err != nil {
		return err
	}
	if !exists {
		if err := importWSLDistro(ctx, out); err != nil {
			return err
		}
	}
	docker, err := wslDockerAnswers(ctx)
	if err != nil {
		return err
	}
	if !docker {
		mem, cores, note := linuxVMSize()
		fmt.Fprintln(out, wslStartLine(mem, cores, note, wslConfigPath()))
		if o, code := wslScript(ctx, "root", wslProvisionScript(coordinatorHostsLine(ctx))); code != 0 {
			return wslScriptError("setting the distro up", o, code)
		}
		keeper := exec.Command(wslExe(), wslExecArgs("root", "/bin/sh", wslDockerd)...)
		keeper.Env = append(os.Environ(), "WSL_UTF8=1")
		if err := startDetached(keeper); err != nil {
			return fmt.Errorf("starting Docker in the distro: %v", err)
		}
		deadline := time.Now().Add(2 * time.Minute)
		for {
			if docker, err = wslDockerAnswers(ctx); err != nil {
				return err
			}
			if docker {
				break
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if time.Now().After(deadline) {
				o, _ := wslScript(ctx, "root", "tail -n 5 /var/log/dockerd.log")
				return fmt.Errorf("Docker didn't start in the distro within 2 minutes: %s", lastLines(o, 3))
			}
			time.Sleep(2 * time.Second)
		}
	}
	// The distro gets takt from Windows, through /mnt/c, never from the
	// coordinator's address: inside WSL 2's NAT, 127.0.0.1 is the distro
	// itself, and Windows Firewall may keep it from Windows' other
	// addresses (vmbuild.go). That holds in WSL's mirrored mode too.
	get, err := linkGetter()
	if err != nil {
		return err
	}
	staged, err := stageVMBuild(ctx, get, dir, runtime.GOARCH, model.BuildVersion, canary)
	if err != nil {
		return err
	}
	src, ok := wslPath(staged)
	if !ok {
		return fmt.Errorf("WSL can't see %s (Takt's cache must be on a local drive; TAKT_CACHE_DIR moves it)", staged)
	}
	if o, code := wslScript(ctx, "root", wslTaktInstallScript(src, model.BuildVersion, canary)); code != 0 {
		return wslScriptError("installing takt "+model.BuildVersion+" in the distro", o, code)
	}
	return nil
}

// wslScriptError is a script's failure in the distro, or WSL's own.
func wslScriptError(doing, out string, code int) error {
	if err := wslCallError(out, code); err != nil {
		return fmt.Errorf("%s: %w", doing, err)
	}
	return fmt.Errorf("%s: %s", doing, lastLines(out, 3))
}

// wslScript runs a shell script in the distro as user, from stdin (a
// command line through wsl.exe would need Windows' quoting and the
// shell's), and returns what it printed and its exit code. It runs it again
// when wsl.exe itself failed, so a script must bear to run twice.
func wslScript(ctx context.Context, user, script string) (out string, code int) {
	_ = wslAgain(ctx, func() error {
		out, code = wslScriptOnce(ctx, user, script)
		return wslCallError(out, code)
	})
	return out, code
}

func wslScriptOnce(ctx context.Context, user, script string) (string, int) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute) // the first one installs Docker
	defer cancel()
	cmd := wslCmd(ctx, wslExecArgs(user, "/bin/sh", "-s")...)
	cmd.Stdin = strings.NewReader(script)
	o, err := cmd.CombinedOutput()
	said := decodeWSLOutput(o)
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		said += err.Error()
	}
	return said, wslExitCode(ctx, err)
}

// wslRoot runs a script as root in the distro, for the clock (guestRun).
func wslRoot(ctx context.Context, script string) (string, error) {
	o, code := wslScriptOnce(ctx, "root", script)
	if err := wslCallError(o, code); err != nil {
		return o, err
	}
	if code != 0 {
		return o, fmt.Errorf("exit %d: %s", code, strings.TrimSpace(lastLines(o, 2)))
	}
	return o, nil
}

// wslDockerAnswers says whether Docker runs in the distro. An error is no
// answer. wsl.exe gives up on the distro after 30 seconds and then says so
// itself: only a Docker that hangs takes longer.
func wslDockerAnswers(ctx context.Context) (bool, error) {
	if running, err := wslDistroRunning(ctx); err != nil || !running {
		return false, err
	}
	o, code := wslRun(ctx, 45*time.Second, wslExecArgs(wslUser, "docker", "info", "--format", "{{.ServerVersion}}")...)
	return code == 0, wslCallError(o, code)
}

// coordinatorHostsLine is the coordinator's address for the distro's
// /etc/hosts: its name may resolve only on Windows (a .local name).
func coordinatorHostsLine(ctx context.Context) string {
	cfg, err := loadLinkConfig()
	if err != nil {
		return ""
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || net.ParseIP(u.Hostname()) != nil {
		return ""
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", u.Hostname())
	if err != nil || len(ips) == 0 {
		return ""
	}
	return ips[0].String() + " " + u.Hostname() + " # takt"
}

// importWSLDistro downloads Alpine's root filesystem, checks it, and
// imports it as Takt's distro, in WSL 2, in Takt's cache folder.
func importWSLDistro(ctx context.Context, out io.Writer) error {
	spec, ok := wslRootfs[runtime.GOARCH]
	if !ok {
		return fmt.Errorf("no Linux root filesystem for %s", runtime.GOARCH)
	}
	dir := linuxVMStateDir()
	fmt.Fprintf(out, "takt: creating the Linux VM, WSL 2 distro %s, from %s (once)\n", LinuxVMName, spec.URL)
	tarPath := filepath.Join(dir, "rootfs.tar")
	defer os.Remove(tarPath)
	if err := downloadRootfs(ctx, spec.URL, spec.SHA256, tarPath); err != nil {
		return err
	}
	o, code := wslRunOnce(ctx, 10*time.Minute, wslImportArgs(filepath.Join(dir, "wsl"), tarPath)...)
	if code != 0 {
		return fmt.Errorf("wsl --import: %s", lastLines(o, 3))
	}
	forgetVMSets()
	return nil
}

// downloadRootfs fetches a .tar.gz, checks its SHA-256, and writes it
// unpacked to a .tar at dst.
func downloadRootfs(ctx context.Context, src, sum, dst string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("downloading the root filesystem: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading the root filesystem: %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return fmt.Errorf("downloading the root filesystem: %w", err)
	}
	if got := sha256.Sum256(raw); hex.EncodeToString(got[:]) != sum {
		return fmt.Errorf("the root filesystem from %s isn't the one Takt knows (SHA-256 %x)", src, got)
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, gz); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// stopIdleLinuxVM stops the distro once no job has used it for
// LinuxVMIdle: `wsl --terminate`, which touches no other distro.
func stopIdleLinuxVM() {
	dir := linuxVMStateDir()
	entries, _ := os.ReadDir(filepath.Join(dir, "jobs"))
	for _, e := range entries {
		path := filepath.Join(dir, "jobs", e.Name())
		raw, _ := os.ReadFile(path)
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && takt(pid) {
			return // a job is running in it
		}
		_ = os.Remove(path)
	}
	active := filepath.Join(dir, "last-active")
	info, err := os.Stat(active)
	if err != nil || time.Since(info.ModTime()) < LinuxVMIdle {
		return
	}
	// Idle: stop it if it runs, and forget the time, so this asks WSL once,
	// not each minute until the next job.
	ctx := context.Background()
	err = wslDistroUp(ctx)
	if err != nil && !errors.Is(err, errVMNotRunning) {
		return // no answer: it may run, and is asked again
	}
	defer os.Remove(active)
	if err != nil {
		return
	}
	vmSetsMayHaveGone(ctx) // nobody can ask it until it runs again, and a cancelled job never did
	fmt.Fprintf(os.Stderr, "takt worker: stopping the Linux VM (WSL distro %s) after %s without jobs\n", LinuxVMName, LinuxVMIdle)
	_, _ = wslRun(ctx, time.Minute, wslTerminateArgs()...)
}

// wslTidy has the takt in Takt's WSL distro tidy the distro's disk by the
// rules for a VM Takt owns, when the distro runs; it never starts it.
// Tests replace it.
var wslTidy = func(ctx context.Context) (string, error) {
	if err := wslDistroUp(ctx); err != nil {
		return "", err
	}
	// A pass counts as a job, so the idle check leaves the distro up meanwhile.
	jobs := filepath.Join(linuxVMStateDir(), "jobs")
	_ = os.MkdirAll(jobs, 0o755)
	mark := filepath.Join(jobs, "disk-tidy")
	_ = os.WriteFile(mark, []byte(strconv.Itoa(os.Getpid())), 0o644)
	defer func() {
		_ = os.Remove(mark)
		touchLinuxVMActive()
	}()
	var err error
	out := inVMWithData(ctx, func() (out []byte) {
		out, err = wslCmd(ctx, wslExecArgs(wslUser, "/usr/local/bin/takt", "worker", "tidy-disk", "--vm")...).Output()
		return out
	})
	return decodeWSLOutput(out), err
}

// readVMDiskNow reads the distro's Docker disk, when it runs.
func readVMDiskNow(ctx context.Context) (free, size uint64, err error) {
	if err := wslDistroUp(ctx); err != nil {
		return 0, 0, err
	}
	out, code := wslRun(ctx, time.Minute, wslExecArgs(wslUser, "/bin/sh", "-c", vmDFCommand)...)
	free, size, ok := parseDF(out)
	if code != 0 || !ok {
		return 0, 0, fmt.Errorf("df in the distro: %s", lastLines(out, 1))
	}
	return free, size, nil
}

// vmDiskGrowPlan says how to give the distro a bigger disk: WSL grows its
// virtual disk by itself up to its maximum, which --resize raises (WSL 2.5
// or later); a full Windows drive needs room on the drive instead.
func vmDiskGrowPlan(d model.VMDisk) vmGrowPlan {
	return vmGrowPlan{
		Fix: fmt.Sprintf("wsl --manage %s --resize %dGB", LinuxVMName, grownDiskGB(int((d.SizeBytes+(1<<30)-1)>>30))),
		Why: "; to give it more room",
	}
}

// loadVMDiskGrowing: Takt never stops the distro to grow its disk.
func loadVMDiskGrowing() (vmDiskGrowth, bool) { return vmDiskGrowth{}, false }

// grownDiskGB is the size a VM disk of cur GB grows to: half again, in
// steps of 10 GB.
func grownDiskGB(cur int) int {
	return (cur*3/2 + 9) / 10 * 10
}
