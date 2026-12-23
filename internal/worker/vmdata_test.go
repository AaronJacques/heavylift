package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/dataset"
)

// fakeDistro stands in for Takt's WSL distro: the takt in it runs in this
// process, with a cache of its own. It returns that and the calls so far.
func fakeDistro(t *testing.T) (root string, calls func() []string, running *bool) {
	t.Helper()
	root = t.TempDir()
	var said []string
	up := true
	old := vmDataRun
	vmDataRun = func(ctx context.Context, start bool, args []string, in io.Reader, out io.Writer) error {
		if !up && !start {
			return errVMNotRunning
		}
		up = true
		line := wslDataArgs(args...)
		said = append(said, strings.Join(line, " "))
		windows := os.Getenv("TAKT_CACHE_DIR")
		t.Setenv("TAKT_CACHE_DIR", root)
		defer t.Setenv("TAKT_CACHE_DIR", windows)
		if runDataCLI(ctx, args, in, out) != 0 {
			return errors.New("exit status 1")
		}
		return nil
	}
	handedPins.ids, handedPins.at = nil, time.Time{}
	t.Cleanup(func() { vmDataRun = old })
	return root, func() []string { return said }, &up
}

// What the coordinator sends for a Windows machine's container jobs ends in
// the distro, and the machine says which side has it.
func TestDataForTheDistroGoesThere(t *testing.T) {
	windows, _ := dataWorker(t, 50*gb, 100*gb)
	distro, _, running := fakeDistro(t)
	m := dataSet(t, map[string]string{"a.jpg": "one", "b/c.jpg": "two"})
	manifest := func() io.Reader { return bytes.NewReader(m.Encode()) }

	_, out, err := call[any](t, manifest(), "data-missing", "vm", "data/my images")
	if err != nil || strings.Count(out, " 0\n") != 2 || strings.Contains(out, "{") {
		t.Fatalf("missing %q: %v", out, err)
	}
	if put, _, err := call[dataset.PutResult](t, dataPack(t, "one"), "data-put", "vm"); err != nil || put.Files != 1 {
		t.Fatalf("put %+v: %v", put, err)
	}
	if done, out, err := call[DataCommitted](t, manifest(), "data-commit", "vm", "data/my images"); err != nil || done.Holding != nil || done.Missing != 1 || strings.Count(out, "\n") != 1 {
		t.Fatalf("commit with a gap: %+v %q %v", done, out, err)
	}
	if _, _, err := call[dataset.PutResult](t, dataPack(t, "two"), "data-put", "vm"); err != nil {
		t.Fatal(err)
	}
	done, _, err := call[DataCommitted](t, manifest(), "data-commit", "vm", "data/my images")
	if err != nil || done.Holding == nil || done.Holding.Side != "vm" || done.Holding.Label != "data/my images" {
		t.Fatalf("commit: %+v %v", done.Holding, err)
	}
	if heldData(windows)[m.ID()] || !heldData(distro)[m.ID()] {
		t.Error("it is on the wrong side")
	}
	// The probe tells of it while the distro is stopped too.
	*running = false
	if got := Probe("win-pc", false).Data; len(got) != 1 || got[0].ID != m.ID() || got[0].Side != "vm" {
		t.Errorf("the probe tells of %+v", got)
	}
	if found, _, err := call[dataset.VerifyResult](t, manifest(), "data-verify", "vm"); err != nil || found.Files != 2 {
		t.Errorf("verify %+v: %v", found, err)
	}

	// The takt there answers with its own words, and wsl.exe with others.
	if _, _, err := call[any](t, strings.NewReader("no pack"), "data-put", "vm"); err == nil || strings.Contains(err.Error(), "WSL") || strings.Contains(err.Error(), "{") {
		t.Errorf("a broken pack: %v", err)
	}
	vmDataRun = func(_ context.Context, _ bool, _ []string, _ io.Reader, out io.Writer) error {
		fmt.Fprintln(out, "There is no distribution with the supplied name.")
		return errors.New("exit status 1")
	}
	if _, _, err := call[any](t, dataPack(t, "one"), "data-put", "vm"); err == nil || !strings.Contains(err.Error(), "There is no distribution") {
		t.Errorf("wsl.exe failed: %v", err)
	}
	vmDataRun = nil
	if _, _, err := call[any](t, dataPack(t, "one"), "data-put", "vm"); !errors.Is(err, errNoVMData) {
		t.Errorf("a machine without a distro: %v", err)
	}
	// A distro made anew has nothing.
	forgetVMSets()
	if got := Probe("win-pc", false).Data; len(got) != 0 {
		t.Errorf("after the distro was made anew: %+v", got)
	}
}

// The distro's disk is a file on Windows' disk, which must not fill up.
func TestDataForTheDistroHeedsWindowsDisk(t *testing.T) {
	_, disk := dataWorker(t, 5*gb+1, 100*gb)
	fakeDistro(t)
	m := dataSet(t, map[string]string{"a.jpg": "one"})
	if _, _, err := call[any](t, bytes.NewReader(m.Encode()), "data-missing", "vm", "data"); err == nil || !strings.Contains(err.Error(), "has room for 0.0 GB") {
		t.Errorf("no room on Windows: %v", err)
	}
	if _, _, err := call[any](t, dataPack(t, "one"), "data-put", "vm"); err == nil || !strings.Contains(err.Error(), "no room") {
		t.Errorf("a pack without room on Windows: %v", err)
	}
	disk.free = 50 * gb
	if _, out, err := call[any](t, bytes.NewReader(m.Encode()), "data-missing", "vm"); err != nil || out == "" {
		t.Errorf("with room: %q %v", out, err)
	}
}

// A call that answers without reading all that is sent to it is over then,
// however slowly the rest comes.
func TestAnswerDoesntWaitForTheRestOfAPack(t *testing.T) {
	var out bytes.Buffer
	cmd := exec.Command("git", "hash-object", "--stdin")
	cmd.Stdout = &out
	if err := runFed(cmd, strings.NewReader("hello\n")); err != nil || strings.TrimSpace(out.String()) != "ce013625030ba8dba906f756967f9e9ca394464a" {
		t.Errorf("it read %q: %v", out.String(), err)
	}
	quiet, end := io.Pipe()
	defer end.Close()
	done := make(chan error, 1)
	go func() { done <- runFed(exec.Command("git", "version"), quiet) }()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Error("it still waits for a submitter that went quiet")
	}
}

// Every call to the distro names Takt's own, its user and its takt, and goes
// without a shell. What jobs need is there before anything may be removed.
func TestWSLDataRelayArguments(t *testing.T) {
	windows, _ := dataWorker(t, 50*gb, 100*gb)
	distro, calls, running := fakeDistro(t)
	const wsl = "--distribution takt-linux --user takt --cd / --exec /usr/local/bin/takt worker data "
	if got := strings.Join(wslDataArgs("put"), " "); got != wsl+"put" {
		t.Errorf("wsl.exe %s", got)
	}
	for _, folder := range []string{"", "data/images", `my "pictures" $HOME %PATH%`, "bilder/ä"} {
		arg := folderArg(folder)
		back, err := argFolder(arg)
		if err != nil || back != folder || strings.Trim(arg, "x0123456789abcdef") != "" {
			t.Errorf("%q goes as %q and comes as %q: %v", folder, arg, back, err)
		}
	}

	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	pinData("one", nil) // a coordinator from before
	pinData("one", []string{"host/" + a})
	if len(calls()) != 0 || heldPins(t, windows)[a] {
		t.Errorf("without data here: %v", calls())
	}
	pinData("one", []string{"vm/" + a, "host/" + b, "vm/../x"})
	pinData("two", []string{"vm/" + b})
	if len(calls()) != 0 {
		t.Errorf("a sweep started the distro: %v", calls())
	}
	*running = false
	handOverPins(context.Background(), false)
	if len(calls()) != 0 {
		t.Errorf("a pass over the disk started the distro: %v", calls())
	}
	m := dataSet(t, map[string]string{"a.jpg": "one"})
	if _, _, err := call[any](t, bytes.NewReader(m.Encode()), "data-missing", "vm", "data", "7"); err != nil {
		t.Fatal(err)
	}
	want := []string{wsl + "pins", wsl + "missing x64617461 7 " + fmt.Sprint(uint64(45*gb))}
	if got := calls(); !slices.Equal(got, want) {
		t.Errorf("wsl.exe ran\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := heldPins(t, distro); len(got) != 2 || !got[a] || !got[b] {
		t.Errorf("the distro keeps %v", got)
	}
	// Told once, until they change: also when none is needed any more.
	handOverPins(context.Background(), false)
	if len(calls()) != 2 {
		t.Errorf("told again: %v", calls())
	}
	pinData("one", []string{})
	pinData("two", []string{})
	handOverPins(context.Background(), false)
	if got := heldPins(t, distro); len(got) != 0 {
		t.Errorf("the distro still keeps %v", got)
	}
}

func heldPins(t *testing.T, root string) map[string]bool {
	t.Helper()
	pinned, err := dataStore(root).Pins()
	if err != nil {
		t.Fatal(err)
	}
	return pinned
}
