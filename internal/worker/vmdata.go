package worker

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/dataset"
	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/model"
)

// A Windows machine's container jobs run in Takt's WSL distro, so their data
// folders are on the distro's own disk (model.DataInVM): the takt there
// keeps them, and this one passes the coordinator's calls on to it as
// `takt worker data <call>`. What the call reads is on stdin. It answers on
// stdout: first what the call puts out, then a vmDataAnswer on a line.
//
// Windows keeps two things for the distro, as it doesn't run all the time:
// which data sets it has, for the probe, and which ones jobs need, for the
// next time it may remove some.

// errNoVMData is what a worker without such a distro says.
var errNoVMData = errors.New("this worker keeps no data folders in a VM")

// vmDataRun runs `takt worker data args...` in the distro. With start it
// starts the distro first when it has to; without, errVMNotRunning says it
// doesn't run. nil: this machine has no distro. Tests replace it.
var vmDataRun func(ctx context.Context, start bool, args []string, in io.Reader, out io.Writer) error

// vmDataAnswer is how a call ended.
type vmDataAnswer struct {
	Error  string          `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// vmDataReader takes what the takt in the distro prints apart: lists of files
// go on to out as they come, the answer stays, and so does the end of
// anything else, which only wsl.exe says.
type vmDataReader struct {
	out    io.Writer
	line   []byte
	answer []byte
	other  tailBuffer
}

var wantedLine = regexp.MustCompile(`^[0-9a-f]{64} [0-9]+\n$`)

func (r *vmDataReader) Write(p []byte) (int, error) {
	n := len(p)
	var list []byte
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n') + 1
		if i == 0 {
			r.line = append(r.line, p...)
			break
		}
		r.line, p = append(r.line, p[:i]...), p[i:]
		switch {
		case r.out != nil && wantedLine.Match(r.line):
			list = append(list, r.line...)
		case r.line[0] == '{':
			r.answer = slices.Clone(r.line)
		default:
			_, _ = r.other.Write(r.line)
		}
		r.line = r.line[:0]
	}
	if len(list) > 0 {
		if _, err := r.out.Write(list); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// folderArg is a data folder's path as an argument for wsl.exe, which has
// rules of its own for quotes, spaces and arguments that are empty.
func folderArg(folder string) string { return "x" + hex.EncodeToString([]byte(folder)) }

func argFolder(arg string) (string, error) {
	raw, ok := strings.CutPrefix(arg, "x")
	folder, err := hex.DecodeString(raw)
	if !ok || err != nil {
		return "", errArgs
	}
	return string(folder), nil
}

// vmData passes a call on to the takt in the distro.
func vmData(ctx context.Context, start bool, args []string, in io.Reader, out io.Writer, result any) error {
	if vmDataRun == nil {
		return errNoVMData
	}
	r := &vmDataReader{out: out, other: tailBuffer{max: 4096}}
	err := vmDataRun(ctx, start, args, in, r)
	var a vmDataAnswer
	if r.answer == nil || json.Unmarshal(r.answer, &a) != nil {
		if errors.Is(err, errVMNotRunning) || ctx.Err() != nil {
			return err
		}
		if err == nil {
			err = errors.New("no answer")
		}
		return fmt.Errorf("the Linux VM (WSL 2): %w: %s", err, strings.TrimSpace(lastLines(decodeWSLOutput(append(r.other.buf, r.line...)), 3)))
	}
	err = nil
	if result != nil && a.Result != nil {
		err = json.Unmarshal(a.Result, result)
	}
	if a.Error != "" {
		return errors.New(a.Error)
	}
	return err
}

// runFed runs cmd, with in as its stdin, until it ends: a call may answer
// without reading all of a pack, whose rest may be slow to come. (Given in
// as cmd.Stdin, Run would wait for it, whatever cmd.WaitDelay says.)
func runFed(cmd *exec.Cmd, in io.Reader) error {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_, _ = io.Copy(stdin, in)
		_ = stdin.Close()
	}()
	return cmd.Wait()
}

// runDataCLI is `takt worker data <call>` in the distro.
func runDataCLI(ctx context.Context, args []string, in io.Reader, out io.Writer) int {
	result, err := vmDataCall(ctx, args, in, out)
	var a vmDataAnswer
	if raw, bad := json.Marshal(result); bad == nil {
		a.Result = raw
	} else if err == nil {
		err = bad
	}
	if err != nil {
		a.Error = err.Error()
	}
	if json.NewEncoder(out).Encode(a) != nil || err != nil {
		return 1
	}
	return 0
}

func vmDataCall(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
	if len(args) == 0 {
		return nil, errArgs
	}
	here := append([]string{model.DataOnHost}, args[1:]...)
	if len(here) > 1 {
		var err error
		if here[1], err = argFolder(here[1]); err != nil {
			return nil, err
		}
	}
	switch args[0] {
	case "missing": // <folder> <extra-bytes> <bytes Windows has room for>
		if len(args) != 4 {
			return nil, errArgs
		}
		room, err := strconv.ParseUint(args[3], 10, 64)
		if err != nil {
			return nil, errArgs
		}
		return dataMissing(here[:3], room, in, out)
	case "put":
		return dataPut(here, in)
	case "commit": // <folder>
		return dataCommit(here, in, out)
	case "verify":
		return dataVerify(ctx, here, in)
	case "sets":
		return dataHoldings(), nil
	case "pins": // the sets jobs need, as JSON on stdin
		var ids []string
		if err := json.NewDecoder(in).Decode(&ids); err != nil {
			return nil, errArgs
		}
		return nil, dataStore(cacheRoot()).SetPins("host", ids)
	}
	return nil, errArgs
}

// --- The coordinator's calls ------------------------------------------------

func vmDataMissing(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	label, err := dataLabel(args, 2)
	if err != nil {
		return err
	}
	extra := "0"
	if len(args) == 3 {
		extra = args[2]
	}
	// The distro's disk is a file on Windows' own, which may be the fuller.
	// The file doesn't shrink: what was removed in it makes room there.
	room := uint64(math.MaxUint64)
	if free, size, ok := dataDisk(); ok {
		reserve := size / 100 * minFreePercent
		room = max(free, reserve) - reserve + vmSpare()
	}
	handOverPins(ctx, true)
	var freed uint64
	err = vmData(ctx, true, []string{"missing", folderArg(label), extra, strconv.FormatUint(room, 10)}, in, out, &freed)
	if freed > 0 {
		addVMSpare(int64(freed))
	}
	vmSetsMayHaveGone(ctx)
	return err
}

func vmDataPut(ctx context.Context, in io.Reader) (put dataset.PutResult, err error) {
	reuses := false
	if free, size, ok := dataDisk(); ok && free < size/100*minFreePercent+uint64(dataset.MaxPackBytes) {
		reuses = vmSpare() > 0
	}
	leave, err := enterDataPut(reuses)
	if leave == nil {
		return dataset.PutResult{Full: err == nil}, err
	}
	defer leave()
	err = vmData(ctx, true, []string{"put"}, in, nil, &put)
	if reuses {
		addVMSpare(-put.Bytes)
	}
	return put, err
}

// --- Room inside the distro's disk ------------------------------------------

// vmRoom is what data sets removed in the distro left free in the file that
// is its disk, less what came since, and when that last changed. Others may
// fill it too, so it counts for vmSpareFor.
type vmRoom struct {
	Bytes int64     `json:"bytes"`
	Free  uint64    `json:"free"` // on Windows' disk then, if less than Takt leaves
	At    time.Time `json:"at"`
}

const (
	vmSpareFor = 24 * time.Hour
	// vmGrowth is how much less Windows may have free by then: the file
	// grew after all, and the room in it isn't used.
	vmGrowth = 1 << 30
)

var vmRoomLock sync.Mutex

func vmRoomFile() string { return filepath.Join(linuxVMStateDir(), "data-room.json") }

func readVMRoom() (r vmRoom) {
	raw, err := os.ReadFile(vmRoomFile())
	if err != nil || json.Unmarshal(raw, &r) != nil || r.Bytes < 0 || time.Since(r.At) > vmSpareFor {
		return vmRoom{}
	}
	return r
}

// vmSpare is how much fits into the distro's disk without its file growing,
// as far as Takt knows.
func vmSpare() uint64 {
	vmRoomLock.Lock()
	defer vmRoomLock.Unlock()
	r := readVMRoom()
	if free, _, ok := dataDisk(); !ok || free+vmGrowth < r.Free {
		return 0
	}
	return uint64(r.Bytes)
}

func addVMSpare(n int64) {
	vmRoomLock.Lock()
	defer vmRoomLock.Unlock()
	r := readVMRoom()
	if r.Bytes == 0 && n < 0 {
		return
	}
	if n > 0 {
		free, size, _ := dataDisk()
		r.Free = min(free, size/100*minFreePercent) // above that it may grow
	}
	r.Bytes, r.At = max(r.Bytes+n, 0), time.Now()
	raw, _ := json.Marshal(r)
	_ = os.WriteFile(vmRoomFile(), raw, 0o644)
}

func vmDataCommit(ctx context.Context, args []string, in io.Reader, out io.Writer) (done DataCommitted, err error) {
	label, err := dataLabel(args, 1)
	if err != nil {
		return done, err
	}
	if err := vmData(ctx, true, []string{"commit", folderArg(label)}, in, out, &done); err != nil || done.Holding == nil {
		return done, err
	}
	done.Holding.Side = model.DataInVM
	if refreshVMSets(ctx) != nil {
		// It is there all the same.
		err = changeVMSets(func(sets []model.DataHolding) ([]model.DataHolding, error) {
			sets = slices.DeleteFunc(sets, func(h model.DataHolding) bool { return h.ID == done.Holding.ID })
			return append(sets, *done.Holding), nil
		})
	}
	return done, err
}

func vmDataVerify(ctx context.Context, in io.Reader) (found dataset.VerifyResult, err error) {
	err = vmData(ctx, true, []string{"verify"}, in, nil, &found)
	if err == nil {
		err = refreshVMSets(ctx) // damaged files are gone from it now
	}
	return found, err
}

// --- What the distro has ----------------------------------------------------

func vmSetsFile() string { return filepath.Join(linuxVMStateDir(), "data-sets.json") }

// vmHoldings are the data sets the distro had when it was last asked.
func vmHoldings() (sets []model.DataHolding) {
	raw, err := os.ReadFile(vmSetsFile())
	if err != nil || json.Unmarshal(raw, &sets) != nil {
		return nil
	}
	for i := range sets {
		sets[i].Side = model.DataInVM
	}
	return sets
}

// changeVMSets changes what is noted of the distro's sets, one change after
// the other: an older answer never replaces a newer one.
func changeVMSets(change func([]model.DataHolding) ([]model.DataHolding, error)) error {
	if err := os.MkdirAll(linuxVMStateDir(), 0o755); err != nil {
		return err
	}
	unlock, err := filelock.Lock(vmSetsFile() + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	sets, err := change(vmHoldings())
	if err != nil {
		return err
	}
	raw, err := json.Marshal(sets)
	if err != nil {
		return err
	}
	tmp := vmSetsFile() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, vmSetsFile())
}

// refreshVMSets asks the distro, while it runs, which sets it has.
func refreshVMSets(ctx context.Context) error {
	return changeVMSets(func([]model.DataHolding) (sets []model.DataHolding, err error) {
		return sets, vmData(ctx, false, []string{"sets"}, strings.NewReader(""), nil, &sets)
	})
}

// vmSetsMayHaveGone comes after anything that may have removed data sets in
// the distro to make room. A set that is gone and still listed keeps jobs
// waiting for it here, and wakes the machine for them.
func vmSetsMayHaveGone(ctx context.Context) {
	if len(vmHoldings()) == 0 {
		return
	}
	// Whoever asked may have left meanwhile.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := refreshVMSets(ctx); err != nil && !errors.Is(err, errVMNotRunning) {
		fmt.Fprintf(os.Stderr, "takt: could not ask the Linux VM which data folders it has: %v\n", err)
	}
}

// inVMWithData does what may tidy the distro's disk, a job or a pass over
// it: the distro hears first which sets jobs need, and says after what it
// has left.
func inVMWithData[T any](ctx context.Context, do func() T) T {
	handOverPins(ctx, false)
	defer vmSetsMayHaveGone(ctx)
	return do()
}

// forgetVMSets is for a distro made anew: it has none.
func forgetVMSets() {
	_ = os.Remove(vmRoomFile())
	_ = changeVMSets(func([]model.DataHolding) ([]model.DataHolding, error) { return nil, nil })
}

// --- What jobs need there ---------------------------------------------------

// vmPins keeps what the coordinators say jobs need in the distro. It holds
// nothing but that.
func vmPins() *dataset.Store { return dataset.Open(filepath.Join(linuxVMStateDir(), "data-pins")) }

func pinVMData(owner string, ids []string) error {
	store := filepath.Join(linuxVMStateDir(), "data-pins")
	if _, err := os.Stat(store); err != nil {
		if len(ids) == 0 {
			return nil
		}
		if err := os.MkdirAll(store, 0o755); err != nil {
			return err
		}
	}
	return vmPins().SetPins(owner, ids)
}

var handedPins struct {
	sync.Mutex
	ids []string
	at  time.Time
}

// handOverPins tells the distro which sets jobs need, before anything there
// may remove some: a transfer that needs room, a job, a pass over its disk.
func handOverPins(ctx context.Context, start bool) {
	if _, err := os.Stat(filepath.Join(linuxVMStateDir(), "data-pins")); err != nil || vmDataRun == nil {
		return // no job ever needed one
	}
	pinned, err := vmPins().Pins()
	if err == nil {
		ids := []string{}
		for id := range pinned {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		handedPins.Lock()
		defer handedPins.Unlock()
		if slices.Equal(handedPins.ids, ids) && time.Since(handedPins.at) < time.Hour {
			return
		}
		raw, _ := json.Marshal(ids)
		if err = vmData(ctx, start, []string{"pins"}, bytes.NewReader(raw), nil, nil); err == nil {
			handedPins.ids, handedPins.at = ids, time.Now()
		}
	}
	if err != nil && !errors.Is(err, errVMNotRunning) {
		fmt.Fprintf(os.Stderr, "takt: could not tell the Linux VM which data folders jobs need: %v\n", err)
	}
}
