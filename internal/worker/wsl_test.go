package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// utf16le is s as the WSL stub and the inbox wsl.exe print it.
func utf16le(s string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(s)) {
		b = append(b, byte(u), byte(u>>8))
	}
	return b
}

// What a fresh Windows 11 Pro without WSL printed for `wsl --status`, as
// seen in a Takt Windows VM: UTF-16 on stderr even with WSL_UTF8=1.
const wslStubOutput = "The Windows Subsystem for Linux is not installed. You can install by running 'wsl.exe --install'.\r\n\r\nFor more information please visit https://aka.ms/wslinstall\r\n"

func TestDecodeWSLOutputReadsUTF16AndUTF8(t *testing.T) {
	for name, raw := range map[string][]byte{
		"utf-16le":     utf16le(wslStubOutput),
		"utf-16le bom": append([]byte{0xff, 0xfe}, utf16le(wslStubOutput)...),
		"utf-8":        []byte(wslStubOutput),
	} {
		got := decodeWSLOutput(raw)
		if !strings.HasPrefix(got, "The Windows Subsystem for Linux is not installed.") || strings.ContainsAny(got, "\x00\r") {
			t.Errorf("%s: %q", name, got)
		}
		if !wslNotInstalled(got) {
			t.Errorf("%s: not read as WSL missing", name)
		}
	}
	if got := decodeWSLOutput([]byte("Ubuntü\n")); got != "Ubuntü\n" {
		t.Errorf("UTF-8 with non-ASCII: %q", got)
	}
}

func TestParseWhatWSLSays(t *testing.T) {
	version := "WSL version: 2.3.26.0\nKernel version: 5.15.167.4-1\nWSLg version: 1.0.65\nWindows version: 10.0.26100.2605\n"
	if v := parseWSLVersion(version); v != "2.3.26.0" {
		t.Errorf("version %q", v)
	}
	// WSL answers in Windows' language.
	for _, other := range []string{
		"WSL-Version: 2.3.26.0\nKernelversion: 5.15.167.4-1\nWSLg-Version: 1.0.65\nWindows-Version: 10.0.26100.2605\n",
		"Version WSL\u00a0: 2.3.26.0\nVersion du noyau\u00a0: 5.15.167.4-1\n",
		"WSL \u7248\u672c\uff1a 2.3.26.0\n\u5185\u6838\u7248\u672c\uff1a 5.15.167.4-1\n",
	} {
		if v := parseWSLVersion(other); v != "2.3.26.0" {
			t.Errorf("version %q in %q", v, other)
		}
	}
	if v := parseWSLVersion(wslStubOutput); v != "" {
		t.Errorf("the stub has no version: %q", v)
	}
	ok := "Default Distribution: Ubuntu\nDefault Version: 2\n"
	if p := parseWSLStatus(ok); p != "" {
		t.Errorf("a working WSL: %q", p)
	}
	bad := "Default Version: 2\n\nWSL2 is not supported with your current machine configuration.\nPlease enable the \"Virtual Machine Platform\" optional component and ensure virtualization is enabled in the BIOS.\n"
	if p := parseWSLStatus(bad); p != "WSL2 is not supported with your current machine configuration" {
		t.Errorf("WSL 2 unsupported: %q", p)
	}
	list := "Ubuntu\ntakt-linux\ndocker-desktop\n\n"
	if got := parseWSLList(list); !slices.Equal(got, []string{"Ubuntu", "takt-linux", "docker-desktop"}) {
		t.Errorf("list %q", got)
	}
	if got := parseWSLList("Windows Subsystem for Linux has no installed distributions.\nYou can resolve this by installing a distribution.\n"); len(got) != 0 {
		t.Errorf("WSL's message read as distros: %q", got)
	}
	for in, want := range map[string]struct {
		h, f bool
		vmp  int
		ok   bool
	}{
		"True|True|2\r\n":                 {true, true, 2, true}, // seen in a Takt Windows VM
		"False|True|1":                    {false, true, 1, true},
		"False|False|":                    {false, false, 0, true}, // CIM didn't list the feature
		"True|True|3":                     {true, true, 0, true},   // absent counts as unknown
		"Get-CimInstance : Access denied": {false, false, 0, false},
	} {
		h, f, vmp, ok := parseWSLVirt(in)
		if h != want.h || f != want.f || vmp != want.vmp || ok != want.ok {
			t.Errorf("%q: %v %v %d %v", in, h, f, vmp, ok)
		}
	}
}

// What a Windows machine lacks for WSL 2 and what fixes it, in the order
// to do it, each once and as an administrator where it must.
func TestWSLHostProblemAndFix(t *testing.T) {
	ready := wslHost{Exe: true, Installed: true, Version: "2.3.26.0", VMP: 1, Hypervisor: true, Known: true}
	for _, tc := range []struct {
		name         string
		h            wslHost
		missing, fix string
	}{
		{"ready", ready, "", ""},
		{"inbox WSL, CIM unknown", wslHost{Exe: true, Installed: true}, "", ""},
		{"no wsl.exe", wslHost{}, "this Windows has no WSL (it needs Windows 10 version 2004 or later, or Windows 11)", "update Windows"},
		{"not installed", wslHost{Exe: true, VMP: 2, Hypervisor: true, FirmwareVirt: true, Known: true}, "WSL isn't installed", wslInstallFix},
		{"not installed, firmware off", wslHost{Exe: true, VMP: 2, Known: true},
			"virtualization is off in the firmware; WSL isn't installed", firmwareFix + ", then " + wslInstallFix},
		{"VMP off", wslHost{Exe: true, Installed: true, VMP: 2, Known: true, FirmwareVirt: true},
			"the Virtual Machine Platform feature is off, so WSL can't run WSL 2", wslVMPFix},
		{"WSL 2 unsupported, CIM unknown", wslHost{Exe: true, Installed: true, WSL2Problem: "WSL2 is not supported with your current machine configuration"},
			"WSL can't run WSL 2 (WSL2 is not supported with your current machine configuration)", wslVMPFix},
		{"VMP on, no restart yet", wslHost{Exe: true, Installed: true, VMP: 1, Known: true, FirmwareVirt: true},
			"the Virtual Machine Platform is on but its hypervisor isn't running", whpxRestartFix},
		// Setup turned WSL's features on and asked for a restart: before
		// it, the restart is all there is to do.
		{"not installed, restart pending", wslHost{Exe: true, VMP: 2, Known: true, FirmwareVirt: true, RestartPending: true},
			wslWaitsForRestart, "restart Windows"},
		{"VMP on, restart pending", wslHost{Exe: true, Installed: true, VMP: 1, Known: true, FirmwareVirt: true, RestartPending: true},
			wslWaitsForRestart, "restart Windows"},
		{"ready, restart pending for something else", wslHost{Exe: true, Installed: true, VMP: 1, Hypervisor: true, Known: true, RestartPending: true}, "", ""},
		{"firmware off, restart pending", wslHost{Exe: true, VMP: 2, Known: true, RestartPending: true},
			"virtualization is off in the firmware; WSL isn't installed", firmwareFix + ", then " + wslInstallFix},
		// After the restart, the inbox wsl.exe asks to be updated.
		{"features on, WSL not updated in", wslHost{Exe: true, VMP: 1, Hypervisor: true, Known: true, NeedsUpdate: true},
			"WSL needs an update before it runs", wslUpdateFix},
	} {
		missing, fix := tc.h.problem()
		if missing != tc.missing || fix != tc.fix {
			t.Errorf("%s: %q / %q", tc.name, missing, fix)
		}
		if strings.Contains(missing+fix, "\u2014") {
			t.Errorf("%s: an em dash", tc.name)
		}
	}
	for _, f := range []string{wslInstallFix, wslVMPFix} {
		if !strings.Contains(f, "wsl --install --no-distribution") || !strings.Contains(f, "administrator") || !strings.Contains(f, "restart Windows") {
			t.Errorf("fix %q", f)
		}
	}
	if !strings.HasPrefix(wslUpdateFix, "wsl --update") || !strings.Contains(wslUpdateFix, "administrator") || strings.Contains(wslUpdateFix, "restart") {
		t.Errorf("update fix %q", wslUpdateFix)
	}
}

// The log named a .wslconfig in the person's user folder, while a service's
// worker reads the one of its own account.
func TestTheStartOfTheLinuxVMNamesItsConfigFile(t *testing.T) {
	const cfg = `C:\Windows\ServiceProfiles\Takt\.wslconfig`
	want := "takt: starting the Linux VM (WSL 2 distro " + LinuxVMName + "; WSL gives it 16 cores and 8G, WSL's defaults: half the memory, every processor; " + cfg + " sets them)"
	if got := wslStartLine(8192, 16, "WSL's defaults: half the memory, every processor", cfg); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestWSLSizeFollowsWSLConfig(t *testing.T) {
	for _, tc := range []struct {
		cfg        string
		mem, cores int
		note       string
	}{
		{"", 16384, 16, "WSL's defaults: half the memory, every processor"},
		{"[wsl2]\nmemory=8GB\nprocessors=4\n", 8192, 4, "memory and processors from .wslconfig"},
		{"[wsl2]\r\nmemory = 12gb # more for builds\r\n", 12288, 16, "memory from .wslconfig, the rest WSL's default"},
		{"[experimental]\nmemory=2GB\n[wsl2]\nprocessors=6\nswap=0\n", 16384, 6, "processors from .wslconfig, the rest WSL's default"},
		{"[wsl2]\nmemory=4096MB\n", 4096, 16, "memory from .wslconfig, the rest WSL's default"},
		{"[wsl2]\nmemory=64GB\nprocessors=64\n", 32768, 16, "memory and processors from .wslconfig"}, // never more than the machine
		{"[wsl2]\nmemory=lots\n", 16384, 16, "WSL's defaults: half the memory, every processor"},
	} {
		mem, cores, note := wslSize(tc.cfg, 32768, 16)
		if mem != tc.mem || cores != tc.cores || note != tc.note {
			t.Errorf("%q: %d MB, %d cores, %q", tc.cfg, mem, cores, note)
		}
	}
	d := wslDocker("amd64", 8192, 4)
	if d.Platform != "linux/amd64" || d.MemMB != 8192 || d.CPUs != 4 || !d.Compose {
		t.Errorf("%+v", d)
	}
}

func TestWSLPathAndCommands(t *testing.T) {
	for in, want := range map[string]string{
		`C:\Users\dev\AppData\Local\takt\cache\mirrors\abc.git`: "/mnt/c/Users/dev/AppData/Local/takt/cache/mirrors/abc.git",
		`d:\takt\`: "/mnt/d/takt",
		`E:`:       "/mnt/e",
	} {
		if got, ok := wslPath(in); !ok || got != want {
			t.Errorf("%s: %q %v", in, got, ok)
		}
	}
	for _, in := range []string{`\\server\share\takt`, `/home/x`, `1:\x`} {
		if got, ok := wslPath(in); ok {
			t.Errorf("%s mapped to %q", in, got)
		}
	}
	if got := strings.Join(wslExecArgs(wslUser, vmJobArgs("/usr/local/bin/takt", "j-r1")...), " "); got != "--distribution takt-linux --user takt --cd / --exec /usr/bin/env TAKT_RUN=j-r1 /usr/local/bin/takt worker vm-container" {
		t.Errorf("exec: %s", got)
	}
	if got := strings.Join(wslImportArgs(`C:\c\linux-vm\wsl`, `C:\c\linux-vm\rootfs.tar`), " "); got != `--import takt-linux C:\c\linux-vm\wsl C:\c\linux-vm\rootfs.tar --version 2` {
		t.Errorf("import: %s", got)
	}
	if got := strings.Join(wslTerminateArgs(), " "); got != "--terminate takt-linux" {
		t.Errorf("terminate: %s", got)
	}
	for arch, r := range wslRootfs {
		if !strings.HasPrefix(r.URL, "https://dl-cdn.alpinelinux.org/alpine/"+wslAlpineBranch+"/") || len(r.SHA256) != 64 {
			t.Errorf("%s rootfs %+v", arch, r)
		}
	}
}

func TestWSLScripts(t *testing.T) {
	s := wslProvisionScript("192.168.1.5 coord.local # takt")
	for _, want := range []string{
		"appendWindowsPath = false",
		"default = takt",
		"apk add --no-cache -q docker docker-cli-compose docker-cli-buildx git",
		"/alpine/" + wslAlpineBranch + "/community",
		"adduser -D -u 1000 -s /bin/sh takt",
		"addgroup takt docker",
		"safe.directory '*'",
		"exec dockerd --group docker",
		"sed -i '/# takt$/d' /etc/hosts && echo '192.168.1.5 coord.local # takt' >> /etc/hosts",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("provision lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(wslProvisionScript(""), "/etc/hosts") {
		t.Error("a hosts line with no address")
	}
	// The distro installs takt from the build Windows staged, through
	// /mnt/c: a Windows coordinator's 127.0.0.1:7743 is the distro itself
	// in WSL 2's NAT, and curl failed to connect there.
	live := wslTaktInstallScript("/mnt/c/ProgramData/takt/cache/linux-vm/takt-linux-amd64", "0.1.0+x", false)
	for _, want := range []string{
		"[ \"$(cat /usr/local/lib/takt.version 2>/dev/null)\" = '0.1.0+x' ] && exit 0",
		"install -m 755 '/mnt/c/ProgramData/takt/cache/linux-vm/takt-linux-amd64' /usr/local/bin/takt.new\n",
		"mv -f /usr/local/bin/takt.new /usr/local/bin/takt\n",
		"echo '0.1.0+x' > /usr/local/lib/takt.version\n",
	} {
		if !strings.Contains(live, want) {
			t.Errorf("install lacks %q:\n%s", want, live)
		}
	}
	for _, net := range []string{"curl", "wget", "http"} {
		if strings.Contains(live, net) {
			t.Errorf("install reaches the network (%s):\n%s", net, live)
		}
	}
	canary := wslTaktInstallScript("/mnt/c/x/takt-linux-arm64-canary", "0.2.0", true)
	if !strings.Contains(canary, "/usr/local/bin/takt-canary.new /usr/local/bin/takt-canary\n") || !strings.Contains(canary, "takt-canary.version") || strings.Contains(canary, "/usr/local/bin/takt\n") {
		t.Errorf("canary:\n%s", canary)
	}
}

func TestPackArtifactsAndJobWorkDir(t *testing.T) {
	src := t.TempDir()
	_ = os.MkdirAll(filepath.Join(src, "out", "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "out", "report.xml"), []byte("<ok/>"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "out", "sub", "x.log"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "README"), []byte("r"), 0o644)
	var out bytes.Buffer
	n, err := packArtifacts(t.Context(), src, []string{"out/*.xml", "out/sub/*", "missing/*", "../*"}, func(string) bool { return false }, &out)
	if err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	_, got := packed(t, &out)
	if got["out/report.xml"] != "<ok/>" {
		t.Errorf("report %q", got["out/report.xml"])
	}
	if _, ok := got["README"]; ok || len(got) != 2 {
		t.Errorf("packed what no pattern asked for: %q", got)
	}
	// It runs in the Linux VM; on Windows its paths are Windows' own.
	cases := map[string]string{"": "/r", "pkg/a": filepath.Join("/r", "pkg", "a"), "../x": "/r", "..": "/r"}
	if filepath.IsAbs("/etc") {
		cases["/etc"] = "/r"
	}
	for sub, want := range cases {
		if got := jobWorkDir("/r", sub); got != want {
			t.Errorf("%q: %q", sub, got)
		}
	}
}

// Stopping a job on Windows asks the distro about the attempts that were
// handed to it, each by its own name, and says what it can't confirm. The
// reaper asks for those whose runner on Windows is gone.
func TestStopAsksTheDistro(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	const job = "20991231-000000-0000c111"
	var asked []string
	answer, fail := `{"stopped":true}`, error(nil)
	old := vmRun
	vmRun = func(_ context.Context, argv ...string) ([]byte, error) {
		asked = append(asked, strings.Join(argv, " "))
		return []byte(answer), fail
	}
	t.Cleanup(func() { vmRun = old })
	mark := func(attempt int) string {
		dir := JobRuntimeDir(job, attempt)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		for name, text := range map[string]string{"req.json": "{}", vmMark: "/usr/local/bin/takt"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return filepath.Join(dir, vmMark)
	}
	first, second := mark(0), mark(1)
	if err := StopAttempt(job, 1); err != nil || strings.Join(asked, "; ") != "/usr/local/bin/takt worker vm-stop "+job+"-r1" {
		t.Errorf("asked %q: %v", asked, err)
	}
	if !fileExists(first) || fileExists(second) {
		t.Error("the marks don't say what the distro answered")
	}

	answer, fail = "", errors.New("exit status 1")
	if err := Stop(job); err == nil || err.Error() != "couldn't confirm that it ended in the Linux VM (exit status 1)" || !fileExists(first) {
		t.Errorf("without an answer: %v", err)
	}
	asked, fail = nil, errVMNotRunning
	if err := Stop(job); err != nil || !fileExists(first) {
		t.Errorf("a distro that is down: %v", err)
	}

	answer, fail, asked = `{"stopped":true}`, nil, nil
	if got := reapInVM(map[string]bool{job + "-r0": true}, 0, ""); len(got)+len(asked) != 0 {
		t.Errorf("reaped %v of a job to keep", got)
	}
	if got := reapInVM(nil, 0, "someone-else"); len(got) != 1 { // its req.json names no owner
		t.Errorf("reaped %v", got)
	}
	if fileExists(first) || len(asked) != 1 {
		t.Errorf("asked %q", asked)
	}
	raw := `{"owner":"theirs"}`
	third := mark(2)
	_ = os.WriteFile(filepath.Join(filepath.Dir(third), "req.json"), []byte(raw), 0o600)
	_ = os.RemoveAll(filepath.Dir(first))
	_ = os.RemoveAll(filepath.Dir(second))
	if got := reapInVM(nil, 0, "ours"); len(got) != 0 || !fileExists(third) {
		t.Errorf("reaped another coordinator's %v", got)
	}
}

// noWSLPauses has wslAgain try again at once.
func noWSLPauses(t *testing.T) {
	old := wslPauses
	wslPauses = []time.Duration{0, 0}
	t.Cleanup(func() { wslPauses = old })
}

// wsl.exe's own failure is no answer from the distro, and often over a moment
// later: it is asked again, up to three times. What a program in Linux says
// counts at once.
func TestOnlyWSLsOwnFailureIsAskedAgain(t *testing.T) {
	noWSLPauses(t)
	for _, tc := range []struct {
		codes []int
		calls int
		fails bool
	}{
		{[]int{0xffffffff, 0xffffffff, 0xffffffff, 0}, 3, true},
		{[]int{-1, 0}, 2, false}, // as a 32-bit reading, or a wsl.exe that didn't start
		{[]int{0xffffffff, 1, 0}, 2, false},
		{[]int{1, 0}, 1, false},
		{[]int{255, 0}, 1, false},
		{[]int{0}, 1, false},
	} {
		calls := 0
		err := wslAgain(context.Background(), func() error {
			calls++
			return wslCallError("Catastrophic failure\nError code: Wsl/Service/E_UNEXPECTED\n", tc.codes[calls-1])
		})
		if calls != tc.calls || errors.Is(err, errWSLCall) != tc.fails {
			t.Errorf("%v: %d calls, %v", tc.codes, calls, err)
		}
		if tc.fails && err != nil && !strings.Contains(err.Error(), "Wsl/Service/E_UNEXPECTED") {
			t.Errorf("%v keeps back what WSL said", err)
		}
	}
	wslPauses = []time.Duration{time.Hour, time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	if err := wslAgain(ctx, func() error { calls++; cancel(); return errWSLCall }); calls != 1 || !errors.Is(err, errWSLCall) {
		t.Errorf("a stopped job's call: %d calls, %v", calls, err)
	}
}

// A list that failed says neither that the distro is missing, which would
// have it made anew, nor that it is down, which would leave a job in it.
func TestAFailedWSLListIsNoAnswer(t *testing.T) {
	for _, tc := range []struct {
		out  string
		code int
		has  bool
		ok   bool
	}{
		{"Ubuntu\ntakt-linux\n", 0, true, true},
		{"Ubuntu\n", 0, false, true},
		{"", 0, false, true},
		{"", 0xffffffff, false, false},
		{"Catastrophic failure\nError code: Wsl/Service/E_UNEXPECTED\n", 0xffffffff, false, false},
		{"", -1, false, false},
		{"", -2, false, false}, // out of time
		// An older WSL ends with -1 when there is nothing to list.
		{"Windows Subsystem for Linux has no installed distributions.\n", 0xffffffff, false, true},
		{"There are no running distributions.\n", 0xffffffff, false, true},
	} {
		has, err := wslListed(tc.out, tc.code)
		if has != tc.has || (err == nil) != tc.ok || err != nil && !errors.Is(err, errWSLCall) {
			t.Errorf("%q, code %d: %v, %v", tc.out, tc.code, has, err)
		}
	}
}

// A `wsl --status` that failed doesn't say that WSL isn't installed. What it
// said last holds meanwhile, and it is asked again soon. A job that finds no
// answer at all never began, and isn't told to install WSL.
func TestAFailedWSLStatusIsNoAnswer(t *testing.T) {
	now := time.Now()
	base := wslHost{Exe: true, VMP: 1, Hypervisor: true, Known: true}
	read := func(out string, code int) wslHost {
		h := base
		h.readStatus(out, code)
		return h
	}
	const failure = "Catastrophic failure\nError code: Wsl/Service/E_UNEXPECTED\n"
	for _, tc := range []struct {
		out      string
		code     int
		noAnswer string
		missing  string
	}{
		{"Default Version: 2\n", 0, "", ""},
		{failure, 0xffffffff, "WSL doesn't answer: Catastrophic failure Error code: Wsl/Service/E_UNEXPECTED", ""},
		{"", -1, "WSL doesn't answer", ""},
		{"", wslOutOfTime, "WSL doesn't answer", ""},
		// Answers, whatever the code.
		{"The Windows Subsystem for Linux is not installed. You can install by running 'wsl.exe --install'.\n", 1, "", "WSL isn't installed"},
		{"The Windows Subsystem for Linux is not installed.\n", 0xffffffff, "", "WSL isn't installed"},
		{"WSL must be updated to the latest version. wsl.exe --update\n", 0xffffffff, "", "WSL needs an update before it runs"},
		{"", 1, "", "WSL isn't installed"},
	} {
		h := read(tc.out, tc.code)
		if want := tc.noAnswer + tc.missing; h.NoAnswer != tc.noAnswer {
			t.Errorf("%q, code %d: no answer %q, want %q", tc.out, tc.code, h.NoAnswer, tc.noAnswer)
		} else if missing, _ := h.problem(); missing != want {
			t.Errorf("%q, code %d: misses %q, want %q", tc.out, tc.code, missing, want)
		}
		if err := h.err(); err != nil && wslNotHandedOver(err).NoRun != (tc.noAnswer != "") || (err == nil) != (tc.noAnswer+tc.missing == "") {
			t.Errorf("%q, code %d: %v", tc.out, tc.code, err)
		}
	}

	good, silent := read("", 0), read(failure, 0xffffffff)
	var r wslReading
	if h := r.take(silent, now); h.NoAnswer == "" || r.next != now.Add(wslNoAnswerTTL) {
		t.Errorf("with nothing known yet: %+v, asked again at %s", h, r.next)
	}
	if h := r.take(good, now); h.err() != nil || r.next != now.Add(wslCacheTTL) {
		t.Errorf("answered: %+v", h)
	}
	if h := r.take(silent, now); h.err() != nil || r.next != now.Add(wslNoAnswerTTL) {
		t.Errorf("no answer after a good one: %+v, asked again at %s", h, r.next)
	}
	pending := silent
	if pending.RestartPending = true; r.take(pending, now).err() != nil {
		t.Error("a restart that Windows wants for something else counts as WSL's")
	}
	off := silent
	off.VMP = 2 // Windows itself says so
	if missing, _ := r.take(off, now).problem(); !strings.Contains(missing, "Virtual Machine Platform feature is off") || r.next != now.Add(wslCacheTTL) {
		t.Errorf("with the platform turned off it misses %q", missing)
	}
	if h := r.take(read("", 1), now); h.Installed || h.err() == nil {
		t.Errorf("uninstalled: %+v", h)
	}
}

// Only the first reading of WSL is waited for: a probe that is due for another
// one while WSL hangs has the last one at once, and one reading is on its way.
func TestAHangingWSLHoldsUpNoProbe(t *testing.T) {
	good := wslHost{Exe: true, Installed: true, VMP: 1, Hypervisor: true, Known: true}
	var r wslReading
	if h := r.get(false, func() wslHost { return good }); !h.Installed {
		t.Fatalf("the first reading: %+v", h)
	}
	due := func() {
		r.mu.Lock()
		r.next = time.Now().Add(-time.Second)
		r.mu.Unlock()
	}
	due()
	reads, hang := make(chan bool, 9), make(chan bool)
	defer close(hang)
	newer := good
	newer.Version = "2.7.8"
	slow := func() wslHost { reads <- true; <-hang; return newer }
	answered := make(chan wslHost, 3)
	go func() {
		for range 3 {
			answered <- r.get(false, slow)
		}
	}()
	for range 3 {
		select {
		case h := <-answered:
			if h != good {
				t.Errorf("meanwhile it says %+v", h)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("the probe waits for WSL")
		}
	}
	<-reads
	hang <- true
	for end := time.Now().Add(20 * time.Second); r.get(false, slow) != newer; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the new reading is never used")
		}
	}
	if len(reads) != 0 {
		t.Errorf("%d more readings at once", len(reads))
	}
	if h := r.get(true, func() wslHost { return good }); h != good {
		t.Errorf("asked afresh, it says %+v", h)
	}
}

// A job WSL's own failure kept out of the distro never began. One that a
// broken setup kept out is lost as before.
func TestAJobWSLKeptOutNeverBegan(t *testing.T) {
	res := wslNotHandedOver(fmt.Errorf("setting the distro up: %w", errWSLCall))
	if !res.NoRun || res.VMGone || res.InfraError != "Linux VM (WSL 2): setting the distro up: WSL doesn't answer" {
		t.Errorf("%+v", res)
	}
	if res := wslNotHandedOver(errors.New("setting the distro up: no space left")); res.NoRun || res.ExitCode != 1 {
		t.Errorf("%+v", res)
	}
}

// One WSL failure doesn't take a distro that works out of the offer. A first
// setup that failed so still says why.
func TestAWSLFailureKeepsAWorkingDistro(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	now := time.Now()
	recordLinuxVMSetup(errWSLCall, now)
	if st := loadLinuxVMSetup(); st.Error == "" {
		t.Error("a first setup that failed says nothing")
	}
	recordLinuxVMSetup(nil, now)
	recordLinuxVMSetup(fmt.Errorf("setting the distro up: %w", errWSLCall), now)
	if st := loadLinuxVMSetup(); !planLinuxVMSetup(st, false, false, now).Ready {
		t.Errorf("not offered any more: %+v", st)
	}
	recordLinuxVMSetup(errors.New("no space left"), now)
	if st := loadLinuxVMSetup(); planLinuxVMSetup(st, false, false, now).Ready {
		t.Error("a broken setup is offered")
	}
}

// wsl.exe says why it failed on stdout, where a result would be.
func TestAJobWithoutAResultSaysWhatWSLSaid(t *testing.T) {
	got := wslNoResult(errors.New("exit status 0xffffffff"), utf16le("Catastrophic failure\r\nError code: Wsl/Service/E_UNEXPECTED\r\n"), []byte("the job's last line\n"))
	if want := "Linux VM (WSL 2): exit status 0xffffffff: the job's last line: Catastrophic failure\nError code: Wsl/Service/E_UNEXPECTED"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got := wslNoResult(nil, nil, nil); got != "Linux VM (WSL 2): no result from the Linux VM" {
		t.Errorf("%q", got)
	}
}

// A Windows machine says that its Linux VM is up from its first use until Takt
// stopped it. A Mac's holds its memory in a VM of another kind.
func TestTheProbeSaysWhetherWSLIsUp(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	if wslVMUp("windows") {
		t.Error("up before its first use")
	}
	touchLinuxVMActive()
	if !wslVMUp("windows") || wslVMUp("darwin") {
		t.Errorf("after a use: Windows %v, Mac %v", wslVMUp("windows"), wslVMUp("darwin"))
	}
	// A WSL that doesn't answer is never stopped, and its last use is kept.
	for ago, want := range map[time.Duration]bool{LinuxVMIdle: true, LinuxVMIdle + 10*time.Minute: false} {
		at := time.Now().Add(-ago)
		if err := os.Chtimes(lastActiveFile(), at, at); err != nil {
			t.Fatal(err)
		}
		if got := wslVMUp("windows"); got != want {
			t.Errorf("%s after its last use: up %v", ago, got)
		}
	}
}
