package worker

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"takt.now/takt/internal/dataset"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
)

// The data folders of jobs on this machine: the coordinator's calls that
// bring them, what the probe tells of them, and what the disk policy may
// remove. internal/dataset keeps them.

func dataStore(root string) *dataset.Store { return dataset.Open(filepath.Join(root, "data")) }

// dataDisk is the free and total room where data folders go; tests replace it.
var dataDisk = func() (free, size uint64, ok bool) {
	_ = os.MkdirAll(cacheRoot(), 0o755)
	free, size, _, ok = statDisk(cacheRoot())
	return free, size, ok
}

// dataLabel checks the arguments the data calls share: the side of the
// machine, then at most more others, the first of them the folder's path,
// which names it for people.
func dataLabel(args []string, more int) (label string, err error) {
	if len(args) == 0 || len(args) > 1+more || args[0] != model.DataOnHost && args[0] != model.DataInVM {
		return "", errArgs
	}
	if len(args) > 1 {
		if label = args[1]; label != "" && !dataset.ValidPath(label) {
			return "", errArgs
		}
	}
	return label, nil
}

// inVM says whether a data call is for the VM's side of this machine
// (vmdata.go).
func inVM(args []string) bool { return len(args) > 0 && args[0] == model.DataInVM }

// DataLook, in place of the bytes data-missing is to have room for besides,
// asks for no room at all: whoever waits for another transfer only looks how
// far that got, and names but a part of its folder, so nothing may go for it.
const DataLook = "look"

// dataMissing writes a line for each file of the manifest in that isn't
// here: its hash, and how much of it came already. It refuses a data folder
// the disk has no room for before any of it is sent; the third argument is
// how much the job needs on top, for a copy of its own, or DataLook. room is
// what may be written at most beside what it frees, whatever this disk says.
// freed is how much that was.
func dataMissing(args []string, room uint64, in io.Reader, out io.Writer) (freed uint64, err error) {
	label, err := dataLabel(args, 2)
	if err != nil {
		return 0, err
	}
	var extra uint64
	look := len(args) == 3 && args[2] == DataLook
	if len(args) == 3 && !look {
		if extra, err = strconv.ParseUint(args[2], 10, 63); err != nil {
			return 0, errArgs
		}
	}
	m, err := dataset.ParseManifest(in)
	if err != nil {
		return 0, err
	}
	store := dataStore(cacheRoot())
	want, err := store.Lacks(m)
	if err != nil {
		return 0, err
	}
	need := extra
	for _, w := range want {
		need += uint64(w.Size - w.Have)
	}
	if !look {
		if freed, err = makeDataRoom(store, m, label, need, room, time.Now()); err != nil {
			return freed, err
		}
	}
	// Only now is something about to come. A transfer that was refused, or
	// has nothing to send, must not keep the leftovers.
	if len(want) > 0 {
		if want, err = store.Missing(m); err != nil {
			return freed, err
		}
	}
	return freed, writeWanted(out, want)
}

func writeWanted(out io.Writer, want []dataset.Wanted) error {
	b := bufio.NewWriter(out)
	for _, w := range want {
		fmt.Fprintf(b, "%s %d\n", w.SHA256, w.Have)
	}
	return b.Flush()
}

// makeDataRoom makes sure need more bytes fit on the disk, and into room and
// what it frees. When they don't, what old transfers left goes, then data
// sets nobody uses, oldest first, if that is enough; files of m stay.
func makeDataRoom(store *dataset.Store, m dataset.Manifest, label string, need, room uint64, now time.Time) (freed uint64, err error) {
	free, size, ok := dataDisk()
	reserve := size / 100 * minFreePercent
	// short is how much has to go once after bytes went.
	short := func(after uint64) (n uint64) {
		if ok && free+after < need+reserve {
			n = need + reserve - free - after
		}
		if need > room && need-room > freed+after {
			n = max(n, need-room-freed-after)
		}
		return n
	}
	if need == 0 || short(0) == 0 {
		return 0, nil
	}
	keep := map[string]bool{}
	for _, f := range m.Files {
		keep[f.SHA256] = true
	}
	idle, _ := idleData(store, now, keep)
	old, recent, _, _ := dataLeftovers(store, now, keep)
	left := append(old, recent...)
	var could uint64
	for _, s := range idle {
		could += s.frees
	}
	for _, l := range left {
		could += uint64(l.Bytes)
	}
	if short(could) == 0 {
		var failed error
		enough := func(gone int64, err error) bool {
			if err != nil && !errors.Is(err, dataset.ErrInUse) {
				failed = err // the next one may be enough
			}
			freed += uint64(gone)
			before := free
			if f, _, ok := dataDisk(); ok {
				free = f
			}
			// A disk may take a moment to count what was removed.
			free = max(free, before+uint64(gone))
			return short(0) == 0
		}
		if len(left) > 0 && enough(store.RemoveLeftovers(left, now.Add(-dataRecentlyUsed), keep)) {
			return freed, nil
		}
		for _, s := range slices.Backward(idle) {
			if s.Seeded {
				continue
			}
			if enough(store.Remove(s.ID, now.Add(-dataRecentlyUsed), keep)) {
				return freed, nil
			}
		}
		if failed != nil {
			return freed, fmt.Errorf("couldn't make room for more: %w", failed)
		}
	}
	if need > room && need-room > freed {
		return freed, fmt.Errorf("%s needs %s more, and %s has room for %s: Takt leaves %d%% of its disk free", cmp.Or(label, "the data folder"), fmtBytes(need), tidyMachineName(), fmtBytes(room+freed), minFreePercent)
	}
	return freed, fmt.Errorf("%s has %s free; %s needs %s more and Takt leaves %d%% free", tidyMachineName(), fmtBytes(free), cmp.Or(label, "the data folder"), fmtBytes(need), minFreePercent)
}

// dataPuts are the packs being read: a disk that hangs stops reading them,
// and more of them than this would stop all else on the link.
var dataPuts = make(chan bool, link.MaxStalled)

// dataPut stores the files of the pack in. With as many as it reads at once
// on their way, it turns the pack away unread.
func dataPut(args []string, in io.Reader) (dataset.PutResult, error) {
	if _, err := dataLabel(args, 0); err != nil {
		return dataset.PutResult{}, err
	}
	leave, err := enterDataPut(false)
	if leave == nil {
		return dataset.PutResult{Full: err == nil}, err
	}
	defer leave()
	return dataStore(cacheRoot()).Put(in)
}

// enterDataPut takes a place for a pack. leave is nil without one, or
// without room on the disk, which err then says. reuses: the pack goes where
// the disk has it already.
func enterDataPut(reuses bool) (leave func(), err error) {
	select {
	case dataPuts <- true:
	default:
		return nil, nil
	}
	// Others fill the disk too since dataMissing looked.
	if free, size, ok := dataDisk(); ok && !reuses && free < size/100*minFreePercent+uint64(dataset.MaxPackBytes) {
		<-dataPuts
		return nil, fmt.Errorf("%s has only %s free and Takt leaves %d%% free: no room for more of the data folder", tidyMachineName(), fmtBytes(free), minFreePercent)
	}
	return func() { <-dataPuts }, nil
}

// SeededData gives this machine's own worker data folders that are on this
// machine, for the person who submits: as clones, which take no room.
type SeededData struct {
	store   *dataset.Store
	arrived time.Time
}

// SeedData looks where the worker keeps data folders. The caller then asks
// the worker to commit a set it lacks: IsTheWorkers says whether it looked
// in the same place.
func SeedData() *SeededData {
	_ = os.MkdirAll(filepath.Join(cacheRoot(), "data"), 0o755)
	s := dataStore(cacheRoot())
	return &SeededData{store: s, arrived: s.LastArrival()}
}

// IsTheWorkers: the worker noted what it was asked in this store. One of a
// system install, or with another cache folder, has a store of its own.
func (s *SeededData) IsTheWorkers() bool { return s.store.LastArrival().After(s.arrived) }

// Take takes in m, read from the folder from. It leaves the disk's free
// space as it is, but for a little that the names of the files take.
func (s *SeededData) Take(ctx context.Context, m dataset.Manifest, label string, from *dataset.Contents) error {
	const perFile = 4 << 10
	if free, size, ok := dataDisk(); ok && free < size/100*minFreePercent+uint64(len(m.Files))*perFile {
		return fmt.Errorf("it has only %s free, and Takt leaves %d%% free", fmtBytes(free), minFreePercent)
	}
	return s.store.Seed(ctx, m, label, from)
}

// DataCommitted answers data-commit: the set the machine has now, or how
// many of its files are missing, which the output lists as data-missing does.
type DataCommitted struct {
	Holding *model.DataHolding `json:"holding,omitempty"`
	Missing int                `json:"missing,omitempty"`
}

func dataCommit(args []string, in io.Reader, out io.Writer) (DataCommitted, error) {
	label, err := dataLabel(args, 1)
	if err != nil {
		return DataCommitted{}, err
	}
	m, err := dataset.ParseManifest(in)
	if err != nil {
		return DataCommitted{}, err
	}
	want, err := dataStore(cacheRoot()).Commit(m, label)
	if err != nil {
		return DataCommitted{}, err
	}
	if len(want) > 0 {
		return DataCommitted{Missing: len(want)}, writeWanted(out, want)
	}
	id := m.ID()
	for _, h := range dataHoldings() {
		if h.ID == id {
			return DataCommitted{Holding: &h}, nil
		}
	}
	return DataCommitted{}, errors.New("the data folder was removed as it was entered")
}

func dataVerify(ctx context.Context, args []string, in io.Reader) (dataset.VerifyResult, error) {
	if _, err := dataLabel(args, 0); err != nil {
		return dataset.VerifyResult{}, err
	}
	m, err := dataset.ParseManifest(in)
	if err != nil {
		return dataset.VerifyResult{}, err
	}
	return dataStore(cacheRoot()).Verify(ctx, m)
}

// DataHoldings are the data sets this machine has whole, on either side, for
// the probe.
func DataHoldings() []model.DataHolding { return append(dataHoldings(), vmHoldings()...) }

func dataHoldings() []model.DataHolding {
	var out []model.DataHolding
	for _, s := range dataStore(cacheRoot()).Sets() {
		if s.Files == 0 {
			continue // damaged
		}
		out = append(out, model.DataHolding{ID: s.ID, Side: model.DataOnHost, Label: s.Label, Files: s.Files, Bytes: s.Bytes, Seeded: s.Seeded, LastUsed: s.LastUsed})
	}
	return out
}

// pinData keeps the data sets waiting and running jobs need, each named as
// <side>/<id>, whatever the disk policy says. nil comes from a coordinator
// that names none because it is older: what was said before stands.
func pinData(owner string, data []string) {
	if data == nil {
		return
	}
	on := func(side string) (ids []string) {
		for _, d := range data {
			if id, ok := strings.CutPrefix(d, side+"/"); ok && dataset.ValidID(id) {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		return slices.Compact(ids)
	}
	root := cacheRoot()
	var err error
	if _, none := os.Stat(filepath.Join(root, "data")); none == nil {
		err = dataStore(root).SetPins(owner, on(model.DataOnHost))
	}
	if vmDataRun != nil {
		err = errors.Join(err, pinVMData(owner, on(model.DataInVM)))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "takt: could not note which data folders jobs need: %v\n", err)
	}
}

// --- The disk policy ----------------------------------------------------------

// dataBudget is how much the data sets nobody uses may take together on a
// disk of size bytes (0 when unknown).
func dataBudget(size uint64) uint64 {
	if part := size / 100 * dataBudgetPercent; size > 0 && part < dataBudgetMax {
		return part
	}
	return dataBudgetMax
}

// idleSet is a data set no job uses or waits for.
type idleSet struct {
	dataset.Set
	frees uint64 // the files no set used later names, nor one that is kept; 0 when seeded
}

// idleData lists the sets that may go, the last used first, and the bytes
// of the files the others name. Files in keep count for neither, nor do
// seeded sets, whose files the person's own folder holds. None may go
// when it can't be told which of them jobs wait for.
func idleData(store *dataset.Store, now time.Time, keep map[string]bool) (idle []idleSet, kept uint64) {
	pinned, unsure := store.Pins()
	counted := map[string]bool{}
	for sha := range keep {
		counted[sha] = true
	}
	count := func(s dataset.Set) (n uint64) {
		for sha, size := range store.Uses(s.ID) {
			if !counted[sha] {
				counted[sha] = true
				n += uint64(size)
			}
		}
		if s.Seeded {
			return 0
		}
		return n
	}
	for _, s := range store.Sets() {
		if unsure != nil || pinned[s.ID] || now.Sub(s.LastUsed) < dataRecentlyUsed || store.Busy(s.ID) {
			kept += count(s)
		} else {
			idle = append(idle, idleSet{Set: s})
		}
	}
	slices.SortStableFunc(idle, func(a, b idleSet) int { return b.LastUsed.Compare(a.LastUsed) })
	for i := range idle {
		idle[i].frees = count(idle[i].Set)
	}
	return idle, kept
}

// dataItems: the data sets of jobs, and what transfers that never ended left.
// A set goes dataMaxAge after its last use (a seeded one dataSeededMaxAge), the oldest once those nobody
// uses are over their budget (dataBudget), and under pressure in their turn.
// Never one a job uses, one a waiting job needs, or one used or sent within
// dataRecentlyUsed.
func (e *tidyEnv) dataItems(context.Context) []tidyItem {
	store := dataStore(e.root)
	var out []tidyItem
	var total uint64
	budget := dataBudget(diskSize(e.cacheDisk))
	idle, _ := idleData(store, e.now, nil)
	for _, s := range idle {
		total += s.frees
		expired := e.now.Sub(s.LastUsed) > dataMaxAge || total > budget
		if s.Seeded {
			expired = e.now.Sub(s.LastUsed) > dataSeededMaxAge
		}
		what := "data folder " + s.ID[:12]
		if s.Label != "" {
			what = "data folder " + s.Label + " (" + s.ID[:12] + ")"
		}
		out = append(out, tidyItem{what: what, kind: tidyData, disk: e.cacheDisk, used: s.LastUsed, bytes: s.frees,
			expired: expired,
			remove: func(context.Context) error {
				pinned, err := store.Pins()
				if err != nil {
					return err
				}
				if pinned[s.ID] {
					return errInUse // a job came to need it since the pass began
				}
				_, err = store.Remove(s.ID, e.now.Add(-dataRecentlyUsed), nil)
				if errors.Is(err, dataset.ErrInUse) {
					return errInUse
				}
				return err
			}})
	}

	old, recent, _, err := dataLeftovers(store, e.now, nil)
	if err != nil { // the log says so
		out = append(out, tidyItem{what: "files of data folders no job needs", kind: tidyData, disk: e.cacheDisk, expired: true,
			remove: func(context.Context) error { return err }})
	}
	leftovers := func(what string, left []dataset.Leftover, expired bool) {
		if len(left) == 0 {
			return
		}
		it := tidyItem{what: what, kind: tidyData, disk: e.cacheDisk, expired: expired,
			remove: func(context.Context) error {
				_, err := store.RemoveLeftovers(left, e.now.Add(-dataRecentlyUsed), nil)
				if errors.Is(err, dataset.ErrInUse) {
					return errInUse
				}
				return err
			}}
		for _, l := range left {
			it.bytes += uint64(l.Bytes)
			it.used = latest(it.used, l.Changed)
		}
		out = append(out, it)
	}
	leftovers("what old transfers of data folders left", old, true)
	leftovers("what unfinished transfers of data folders sent", recent, false)
	return out
}

// dataLeftovers sorts what no data set needs, but for files in keep, by its
// age: past its rule, recent, and what stays whatever the disk has. All stays while a
// transfer goes on, and dataRecentlyUsed after: the next pack or the end of
// the transfer counts on what came before, which may be days old.
func dataLeftovers(store *dataset.Store, now time.Time, keep map[string]bool) (old, recent, kept []dataset.Leftover, err error) {
	left, err := store.Leftovers(keep)
	if now.Sub(store.LastArrival()) <= dataRecentlyUsed {
		return nil, nil, left, err
	}
	for _, l := range left {
		age, limit := now.Sub(l.Changed), dataOrphanMaxAge
		if l.Part {
			limit = dataPartMaxAge
		}
		switch {
		case age > limit:
			old = append(old, l)
		case age > dataRecentlyUsed:
			recent = append(recent, l)
		default:
			kept = append(kept, l)
		}
	}
	return old, recent, kept, err
}

// dataStorage is what data folders take: what the policy could remove, and
// the rest.
func (e *tidyEnv) dataStorage(ctx context.Context) (reclaimable, protected uint64) {
	for _, it := range e.dataItems(ctx) {
		reclaimable += it.bytes
	}
	store := dataStore(e.root)
	_, protected = idleData(store, e.now, nil)
	_, _, kept, _ := dataLeftovers(store, e.now, nil)
	for _, l := range kept {
		protected += uint64(l.Bytes)
	}
	return reclaimable, protected
}
