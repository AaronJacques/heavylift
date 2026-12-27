package coord

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"takt.now/takt/internal/config"
	"takt.now/takt/internal/dataset"
	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// The submitter's side of data folders (data: in takt.yml). Before a job is
// submitted, the machine that is to run it gets what it lacks of them:
// everything is looked at and hashed here first, so a folder that may not
// travel stops the submit before anything left this machine. A job is only
// submitted once its data is whole at the other end.

// DataOptions are how a submitter wants its data folders sent.
type DataOptions struct {
	// Most is how many bytes may be missing at the other end, 0 for any
	// number: who waits for the answer may not wait for more.
	Most int64
	// HandBack is how long to wait for a machine that only a person can
	// bring back, 0 for as long as it takes.
	HandBack time.Duration
	// WakeCounts: the time a machine takes to wake counts for HandBack too.
	WakeCounts bool
	// Declared, if set, turns true once the job is known to have data folders.
	Declared *atomic.Bool
	// Alone: no job is submitted, only its data goes.
	Alone bool
	// Verify reads every file, here whatever the index says, and at the
	// other end. What is damaged there is sent again.
	Verify bool
	// Terminal: a person watches stderr, so progress stays on one line.
	Terminal bool
}

type dataOptionsKey struct{}

// WithDataOptions returns a context whose submits send data that way.
func WithDataOptions(ctx context.Context, o DataOptions) context.Context {
	return context.WithValue(ctx, dataOptionsKey{}, o)
}

// DataWaitError: no machine can take the job's data folders now, and only a
// person can change that, or one is still waking. Nothing was submitted.
type DataWaitError struct {
	Why    string
	waking string // the machine, "" for none
	alone  bool
}

func (e *DataWaitError) Error() string {
	nothing := "nothing was submitted"
	if e.alone {
		nothing = "nothing was sent"
	}
	if e.waking != "" {
		return nothing + ": " + e.waking + " is still waking up. Try again in a minute"
	}
	return nothing + ", and only a person can change why: " + e.Why
}

// Tests change these.
var (
	// sendStall is how long a pack may go without a byte leaving. It doesn't
	// count while the other end works on what it got.
	sendStall = time.Minute
	// After a failure a transfer is tried again, with pauses from
	// dataPauseMin to dataPauseMax between, until nothing worked for
	// dataGiveUp. A laptop's sleep doesn't count: the clock stands still.
	dataPauseMin, dataPauseMax = time.Second, 30 * time.Second
	dataGiveUp                 = 15 * time.Minute
	// dataElsewhereAfter is how long a machine may be away in the middle of
	// a transfer before another one gets the data: it may only restart.
	dataElsewhereAfter = 3 * time.Minute
	// dataAskEvery is how often a submit asks again where its data can go, or
	// how far another transfer got with a file it needs too.
	dataAskEvery = 2 * time.Second
	// How often progress is told, to a person watching and to a log.
	dataProgressLive, dataProgressLog = 2 * time.Second, 30 * time.Second
	// dataAsked runs between the answer of what is missing and its sending.
	dataAsked = func() {}
	// dataListed runs between the listing of a folder and its hashing.
	dataListed = func() {}
	seedData   = worker.SeedData
	// stayAwake keeps this machine from sleeping while it is idle.
	stayAwake = macStaysAwake
)

const (
	// dataLanes are the packs on their way at once.
	dataLanes = 2
	// dataReads is how often a folder whose files change is read.
	dataReads = 3
	// dataRefusals is how often in a row the other end may turn down what it
	// is sent, or give an answer nobody understands.
	dataRefusals = 5
	// dataWakesFor is how long waking a machine may take.
	dataWakesFor = 10 * time.Minute
	// dataSeedsFor is how long this machine may take for its own copy, and
	// dataSeedRate the bytes a second it reads at least of that.
	dataSeedsFor = 5 * time.Minute
	dataSeedRate = 50 << 20
)

// errElsewhere: another machine is to get the data now.
var errElsewhere = errors.New("the data goes to another machine")

// jobData are the data folders of a job about to be submitted.
type jobData struct {
	cl       *Client
	opts     DataOptions
	repoRoot string
	lists    config.Lists
	warned   []string // what of lists was said
	secrets  []config.SecretFile
	folders  []*dataFolder
	talk     dataTalk
	away     string // why it goes to a machine it doesn't go to first, as said
}

type dataFolder struct {
	path    string // from the repository's root, slash-separated
	root    string // the checkout it is read from
	list    *dataset.Listing
	read    dataset.Result
	reads   int  // how often it was
	unseen  bool // it changed, and its files' times don't tell (dataset.ChangedError)
	session DataSession
	at      DataTarget // where it goes, or went
	sent    map[DataTarget]*dataSent
	took    time.Duration
}

// dataSent is what of a folder went to one machine.
type dataSent struct {
	mu sync.Mutex
	// arrived are the bytes that came there from here, by their file's hash.
	arrived map[string]int64
	// unsure are pieces that left, and no answer said that they arrived.
	unsure []dataPiece
}

// sentTo is what of f went to at.
func (f *dataFolder) sentTo(at DataTarget) *dataSent {
	if f.sent[at] == nil {
		if f.sent == nil {
			f.sent = map[DataTarget]*dataSent{}
		}
		f.sent[at] = &dataSent{arrived: map[string]int64{}}
	}
	return f.sent[at]
}

func (s *dataSent) add(p dataPiece, n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.arrived[p.sha] = min(s.arrived[p.sha]+n, p.size) // a damaged file goes twice
}

func (s *dataSent) left(pieces []dataPiece) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unsure = append(s.unsure, pieces...)
}

// settle finds what of the unsure pieces arrived, now that the machine said
// what it still lacks.
func (s *dataSent) settle(lacks []dataset.Wanted) {
	s.mu.Lock()
	unsure := s.unsure
	s.unsure = nil
	s.mu.Unlock()
	if len(unsure) == 0 {
		return
	}
	have := map[string]int64{}
	for _, w := range lacks {
		have[w.SHA256] = w.Have
	}
	for _, p := range unsure {
		there, lacking := have[p.sha]
		if !lacking {
			there = p.size
		}
		if n := min(there-p.offset, p.length); n > 0 {
			s.add(p, n)
		}
	}
}

// set is f as a job names it.
func (f *dataFolder) set() model.DataSet {
	m, sent := f.read.Manifest, f.sentTo(f.at)
	set := model.DataSet{Path: f.path, ID: m.ID(), Files: len(m.Files), Bytes: m.Bytes(), Seconds: f.took.Seconds()}
	seen := map[string]bool{}
	for _, file := range m.Files {
		if file.Size == 0 || seen[file.SHA256] {
			set.Repeated++
			continue
		}
		seen[file.SHA256] = true
		if n := sent.arrived[file.SHA256]; n > 0 {
			set.SentFiles++
			set.SentBytes += n
		}
	}
	return set
}

// prepareData checks and hashes the data folders p gives j, and sends
// nothing: nil when there are none.
func prepareData(ctx context.Context, cl *Client, p *project, j *model.Job) (*jobData, error) {
	declared := p.cfg.DataFor(j.NamedJob)
	if len(declared) == 0 {
		return nil, nil
	}
	d := &jobData{cl: cl, repoRoot: p.repoRoot}
	d.opts, _ = ctx.Value(dataOptionsKey{}).(DataOptions)
	d.talk.live = d.opts.Terminal
	if d.opts.Declared != nil {
		d.opts.Declared.Store(true)
	}
	d.secrets = config.SecretFiles(p.repoRoot, p.cfg)
	in := placeIn(p.repoRoot, p.cfgRoot)
	for _, dir := range declared {
		dir = path.Join(in, dir)
		d.folders = append(d.folders, &dataFolder{path: dir, session: DataSession{Token: rand.Text(), Folder: dir}})
	}
	if err := d.check(ctx, j); err != nil {
		return nil, err
	}
	// Before gigabytes are read: whether the job can run at all, and a
	// machine that has to wake for it.
	probe := *j
	probe.Container = p.spec
	d.describe(&probe)
	plan, err := cl.PlanData(ctx, probe)
	if err != nil {
		return nil, plainRefusal(err)
	}
	if err := d.readFolders(ctx, d.folders); err != nil {
		return nil, err
	}
	return d, d.checkNames(plan)
}

// readFolders reads the folders which, and again any that changed meanwhile,
// until all of d's are as they were at one moment.
func (d *jobData) readFolders(ctx context.Context, which []*dataFolder) error {
	for len(which) > 0 {
		var again []*dataFolder
		for _, f := range which {
			if err := d.readFolder(ctx, f); err != nil && (!asChanged(err) || f.reads >= dataReads) {
				return err
			} else if err != nil {
				d.talk.say("%v changed while it was read, so its folder is read again", changedPath(err))
				again = append(again, f)
			}
		}
		if len(again) == 0 && len(d.folders) > 1 {
			for _, f := range d.folders {
				if err := f.list.Unchanged(f.read); err != nil && (!asChanged(err) || f.reads >= dataReads) {
					return err
				} else if err != nil {
					d.talk.say("%v changed while another data folder was read, so its folder is read again", changedPath(err))
					again = append(again, f)
				}
			}
		}
		which = again
	}
	return nil
}

// CheckDataFolders refuses what takt run would of the data folders of any job
// in cfg, the takt.yml at the top of repoRoot, before it looks into them. A
// snapshot beside a folder that git doesn't ignore would take in all of it.
func CheckDataFolders(ctx context.Context, repoRoot string, cfg *config.Config) error {
	var folders []string
	for _, job := range append([]string{""}, cfg.JobNames()...) {
		folders = append(folders, cfg.DataFor(job)...)
	}
	slices.Sort(folders)
	d := &jobData{repoRoot: repoRoot}
	for _, f := range slices.Compact(folders) {
		d.folders = append(d.folders, &dataFolder{path: f})
	}
	if len(d.folders) == 0 {
		return nil
	}
	return d.check(ctx, &model.Job{WorkDir: repoRoot})
}

// placeIn is where dir is in repoRoot, slash-separated. Either may name
// folders on the way there by a link.
func placeIn(repoRoot, dir string) string {
	place := ""
	for !sameDir(dir, repoRoot) && dir != filepath.Dir(dir) {
		place = path.Join(filepath.Base(dir), place)
		dir = filepath.Dir(dir)
	}
	return place
}

// inFolder says whether p is folder, or in it. Some machines take Data and
// data for one.
func inFolder(p, folder string) bool {
	p, folder = strings.ToLower(p), strings.ToLower(folder)
	return p == folder || strings.HasPrefix(p, folder+"/")
}

// check refuses what no look into the folders is needed for, and finds the
// checkout each is read from.
func (d *jobData) check(ctx context.Context, j *model.Job) error {
	subs, err := gitship.SubmodulePaths(d.repoRoot)
	if err != nil {
		return err
	}
	from := placeIn(d.repoRoot, j.WorkDir)
	for _, f := range d.folders {
		for _, sub := range subs {
			if inFolder(f.path, sub) || inFolder(sub, f.path) {
				return fmt.Errorf("data in takt.yml: %s and the submodule %s lie in one another: a data folder has to be this repository's own", f.path, sub)
			}
		}
		for _, pattern := range j.Artifacts {
			if inFolder(path.Join(from, filepath.ToSlash(pattern)), f.path) {
				return fmt.Errorf("artifacts %s is in the data folder %s, whose copy goes before artifacts are collected: have the job write it elsewhere", pattern, f.path)
			}
		}
		if f.root, err = dataCheckout(d.repoRoot, f.path); err != nil {
			return err
		}
		if f.root != d.repoRoot {
			note(ctx, "%s: using the main checkout's copy", f.path)
		}
	}
	return nil
}

// dataCheckout is the checkout to read a data folder from: the job's own, or
// for a linked worktree without it the main one, as git leaves what it
// ignores there.
func dataCheckout(repoRoot, folder string) (string, error) {
	here, err := gitship.FilesIn(repoRoot, folder)
	if err != nil {
		return "", err
	}
	if here.New != "" {
		return "", fmt.Errorf("%s has files git doesn't ignore (first: %s), so they would travel twice: add %s/ to .gitignore", folder, here.New, folder)
	}
	if here.Ignored {
		return repoRoot, nil
	}
	main := config.MainWorktreeRoot(repoRoot)
	if main == "" || sameDir(main, repoRoot) {
		return repoRoot, nil
	}
	there, err := gitship.FilesIn(main, folder)
	if err != nil {
		return "", err
	}
	if !there.Ignored {
		return repoRoot, nil
	}
	if here.Tracked || there.Tracked {
		return "", fmt.Errorf("%s has versioned files, and what git ignores in it is only in the main checkout, which may be on another branch: declare the ignored folder inside it, such as %s/raw", folder, folder)
	}
	return main, nil
}

// readFolder lists, checks and hashes a folder. Nothing takt.yml excludes
// passes, nor anything that looks like a key (dataset.Scan and Hash).
func (d *jobData) readFolder(ctx context.Context, f *dataFolder) (err error) {
	f.reads++
	if f.list, err = dataset.Scan(f.root, f.path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("data in takt.yml: %w", err)
		}
		return err
	}
	for _, line := range f.list.Notes {
		note(ctx, "%s", line)
	}
	paths := f.list.Paths()
	keeps, err := d.lists.Keeps(d.repoRoot, paths)
	if err != nil {
		return err
	}
	for _, w := range d.lists.Warnings {
		if !slices.Contains(d.warned, w) {
			d.warned = append(d.warned, w)
			note(ctx, "warning: %s", w)
		}
	}
	if kept := slices.DeleteFunc(paths, func(p string) bool { return !keeps[p] }); len(kept) > 0 {
		return fmt.Errorf("exclude keeps files of the data folder %s on this machine: %s (%d in all). Takt never sends these: move them out of the folder, or take them off the list", f.path, strings.Join(config.FirstOf(kept, 5), ", "), len(kept))
	}
	if err := d.checkSecretFiles(f); err != nil {
		return err
	}
	dataListed()

	total := f.list.Bytes()
	var done atomic.Int64
	stop := d.talk.tell(func() string {
		return fmt.Sprintf("%s: checking %s, %d%%", f.path, model.DataSize(total), percent(done.Load(), total))
	})
	f.read, err = f.list.Hash(ctx, dataset.Options{IndexDir: submitterDir("data-index"), ReadAll: d.opts.Verify || f.unseen,
		Progress: func(_ int, bytes int64) { done.Store(bytes) }})
	stop()
	if err != nil {
		return err
	}
	if err := d.checkContents(f); err != nil {
		return err
	}
	m := f.read.Manifest
	rest := ""
	if f.read.Hashed < len(m.Files) {
		rest = ", the rest unchanged since last time"
	}
	note(ctx, "%s: %d files (%s) checked, %d hashed%s", f.path, len(m.Files), model.DataSize(m.Bytes()), f.read.Hashed, rest)
	return nil
}

func percent(part, whole int64) int64 {
	if whole <= 0 {
		return 0
	}
	return min(99, part*100/whole)
}

// describe puts the folders on j, as far as they were read.
func (d *jobData) describe(j *model.Job) {
	j.DataDirs, j.Data = nil, nil
	for _, f := range d.folders {
		j.DataDirs = append(j.DataDirs, f.path)
		if f.list != nil {
			j.Data = append(j.Data, f.set())
		}
	}
}

// checkNames refuses files that can't exist where plan says the job runs.
func (d *jobData) checkNames(plan DataPlan) error {
	for _, f := range d.folders {
		if plan.WindowsNames {
			if err := f.read.Manifest.CheckWindowsNames(f.path); err != nil {
				return err
			}
		}
	}
	return nil
}

// deliver brings the folders to a machine that can run j and names them on
// it. What changes here meanwhile is read again, so j never gets half of
// one state and half of another.
func (d *jobData) deliver(ctx context.Context, j *model.Job) error {
	for {
		err := d.deliverOnce(ctx, j)
		if errors.Is(err, errElsewhere) {
			for _, f := range d.folders {
				f.session.Token = rand.Text() // the queue names the machine
			}
			continue
		}
		var changed *dataset.ChangedError
		if !errors.As(err, &changed) {
			return err
		}
		i := slices.IndexFunc(d.folders, func(f *dataFolder) bool { return strings.HasPrefix(changed.Path, f.path+"/") })
		if i < 0 || d.folders[i].reads >= dataReads {
			return err
		}
		f := d.folders[i]
		f.unseen = f.unseen || changed.Unseen
		d.talk.say("%s changed while it was sent, so its folder is read again", changed.Path)
		if err := d.readFolders(ctx, []*dataFolder{f}); err != nil {
			return err
		}
	}
}

func (d *jobData) deliverOnce(ctx context.Context, j *model.Job) error {
	d.describe(j)
	plan, err := d.place(ctx, *j)
	if err != nil {
		return err
	}
	if err := d.checkNames(plan); err != nil {
		return err
	}
	at, extra := DataTarget{plan.Machine, plan.Side}, int64(0)
	if plan.WindowsNames { // the job gets a copy of its own
		for _, f := range d.folders {
			extra += f.read.Manifest.Bytes()
		}
	}
	if plan.Away != "" && plan.Away != d.away {
		d.away = plan.Away
		note(ctx, "%s, so only %s can run this job", plan.Away, plan.Machine)
	}
	own := plan.Self != "" && at == DataTarget{plan.Self, model.DataOnHost}
	for _, f := range d.folders {
		f.at = at
	}
	for _, f := range d.folders {
		if !own || plan.Held {
			break
		}
		// Whatever keeps it from that, the folder is sent there like anywhere.
		if err := d.seed(ctx, at, f); err != nil && (ctx.Err() != nil || asChanged(err)) {
			return err
		}
	}
	if d.opts.Most > 0 && !plan.Held {
		if err := d.notTooMuch(ctx, at, extra, j); err != nil {
			return err
		}
	}
	for _, f := range d.folders {
		if err := d.send(ctx, at, f, extra, plan.Held, *j); err != nil {
			return err
		}
		if d.opts.Verify {
			if err := d.verify(ctx, at, f, extra, *j); err != nil {
				return err
			}
		}
	}
	if !own && plan.SelfSide == model.DataOnHost {
		if err := d.standIn(ctx, plan); err != nil {
			return err
		}
	}
	d.describe(j)
	return nil
}

// standIn has this machine's own worker ready to run the job too, should
// plan's machine go away. The job runs without that.
func (d *jobData) standIn(ctx context.Context, plan DataPlan) error {
	for _, f := range d.folders {
		var changed *dataset.ChangedError
		if err := d.seed(ctx, DataTarget{plan.Self, plan.SelfSide}, f); ctx.Err() != nil {
			return ctx.Err()
		} else if errors.As(err, &changed) && changed.Unseen {
			return err // then neither is what plan's machine has what is here
		} else if err != nil {
			note(ctx, "%s: %s can't stand in for %s with it: %s", f.path, plan.Self, plan.Machine, failureWords(err))
			return nil
		}
	}
	return nil
}

// seed gives the worker of this machine, at, a folder that is here already:
// without sending it, and without a second place on the disk.
func (d *jobData) seed(ctx context.Context, at DataTarget, f *dataFolder) error {
	ctx, cancel := context.WithTimeout(ctx, dataSeedsFor+time.Duration(f.read.Manifest.Bytes()/dataSeedRate)*time.Second)
	defer cancel()
	store := seedData()
	_, lacks, err := d.cl.DataCommit(ctx, at, f.read.Manifest, f.session)
	if err != nil || len(lacks) == 0 {
		return err
	}
	if !store.IsTheWorkers() {
		return errors.New("its worker keeps data folders where this account doesn't")
	}
	from, err := f.list.Open(f.read)
	if err != nil {
		return err
	}
	defer from.Close()
	if err := store.Take(ctx, f.read.Manifest, f.path, from); err != nil {
		return err
	}
	if _, lacks, err = d.cl.DataCommit(ctx, at, f.read.Manifest, f.session); err == nil && len(lacks) > 0 {
		err = fmt.Errorf("its worker lacks %d of the files", len(lacks))
	}
	return err
}

func asChanged(err error) bool { return changedPath(err) != "" }

// changedPath is the file that err says changed, "" when it says no such thing.
func changedPath(err error) string {
	var changed *dataset.ChangedError
	if errors.As(err, &changed) {
		return changed.Path
	}
	return ""
}

// place waits until there is a machine for the data of j.
func (d *jobData) place(ctx context.Context, j model.Job) (DataPlan, error) {
	t := d.newTrouble("the coordinator", nil)
	said := ""
	var waking, stuck time.Time
	for {
		plan, err := d.cl.PlanData(ctx, j)
		if err != nil {
			if err := t.over(ctx, err, false); err != nil {
				return plan, err
			}
			continue
		}
		t.ended()
		if plan.Machine != "" && (plan.Held || !plan.Waking) {
			return plan, nil
		}
		if plan.Wait != "" && plan.Wait != said {
			said = plan.Wait
			d.talk.say("%s waits: %s", dataNames(j), said)
		}
		now := time.Now()
		if !plan.Waking {
			waking = time.Time{}
		} else if waking.IsZero() {
			waking = now
		}
		if plan.Waking && now.Sub(waking) < dataWakesFor && !d.opts.WakeCounts {
			stuck = time.Time{}
		} else if stuck.IsZero() {
			stuck = now
		} else if d.opts.HandBack > 0 && now.Sub(stuck) >= d.opts.HandBack {
			wait := &DataWaitError{Why: said, alone: d.opts.Alone}
			if plan.Waking && now.Sub(waking) < dataWakesFor {
				wait.waking = plan.Machine
			}
			return plan, wait
		}
		if err := pause(ctx, dataAskEvery); err != nil {
			return plan, err
		}
	}
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// notTooMuch refuses to send more than the submitter waits for.
func (d *jobData) notTooMuch(ctx context.Context, at DataTarget, extra int64, j *model.Job) error {
	var names []string
	var bytes int64
	for _, f := range d.folders {
		want, err := d.cl.DataMissing(ctx, at, f.read.Manifest, f.session, extra)
		if err != nil {
			return plainRefusal(err)
		}
		for _, w := range want {
			bytes += w.Size - w.Have
		}
		if len(want) > 0 {
			names = append(names, f.path)
		}
	}
	if bytes <= d.opts.Most {
		return nil
	}
	cmd := "takt data push"
	if j.NamedJob != "" {
		cmd += " " + j.NamedJob
	}
	verb := "isn't"
	if len(names) > 1 {
		verb = "aren't"
	}
	return fmt.Errorf("%s of %s %s on %s yet: run %q in a shell, then submit again", model.DataSize(bytes), joinAnd(names), verb, at.Machine, cmd)
}

// send brings one folder to at, whole and checked, whatever happens to the
// connection on the way. held: the coordinator says it is there already.
func (d *jobData) send(ctx context.Context, at DataTarget, f *dataFolder, extra int64, held bool, j model.Job) error {
	m, start := f.read.Manifest, time.Now()
	if held {
		// Its use is noted there. A machine that is away does that when the
		// job comes, which wakes it.
		cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		_, lost, err := d.cl.DataCommit(cctx, at, m, f.session)
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || len(lost) == 0 {
			f.sentTo(at).settle(nil)
			d.report(ctx, at, f, time.Since(start))
			return nil
		}
	}
	// Agents start several jobs at once: one of them sends the folder, and
	// the others then find it there.
	unlock, err := d.lock(ctx, at, f)
	if err != nil {
		return err
	}
	defer unlock()

	t := d.newTrouble(at.Machine, &j)
	t.at = at
	way := &dataWay{jobData: d, at: at, f: f, sent: f.sentTo(at)}
	stop := func() {}
	defer func() { stop() }()
	var want []dataset.Wanted
	for ask, rounds := true, 0; ; {
		if ask {
			if want, err = d.cl.DataMissing(ctx, at, m, f.session, extra); err != nil {
				if err := t.over(ctx, err, false); err != nil {
					return err
				}
				continue
			}
			way.sent.settle(want)
			ask = false
		}
		if len(want) > 0 {
			way.lacks(want)
			if way.meter == nil {
				way.meter = &speed{}
				told, sleeps := d.talk.tell(way.progress), stayAwake()
				stop = sync.OnceFunc(func() { told(); sleeps() })
			}
			dataAsked()
			took, err := way.packs(ctx, want)
			if took > 0 {
				t.ended()
			}
			if err == nil && len(way.busy) > 0 {
				err = way.others(ctx, t)
				ask = true
			}
			if err != nil {
				if err := t.over(ctx, err, true); err != nil {
					return err
				}
				ask = true
			}
			if ask {
				continue
			}
		}
		_, still, err := d.cl.DataCommit(ctx, at, m, f.session)
		if err != nil {
			if err := t.over(ctx, err, false); err != nil {
				return err
			}
			ask = true
			continue
		}
		way.sent.settle(still)
		if len(still) == 0 {
			break
		}
		if rounds++; rounds > dataRefusals {
			return fmt.Errorf("%s still lacks %d files of %s after they were sent %d times", at.Machine, len(still), f.path, rounds)
		}
		want = still
	}
	stop() // before the line that stays
	d.report(ctx, at, f, time.Since(start))
	return nil
}

// verify has the machine read all it has of a folder, and sends it anew what
// is damaged.
func (d *jobData) verify(ctx context.Context, at DataTarget, f *dataFolder, extra int64, j model.Job) error {
	t := d.newTrouble(at.Machine, nil)
	woken := false
	for {
		stop := d.talk.tell(func() string { return fmt.Sprintf("%s: %s reads what it has", f.path, at.Machine) })
		found, err := d.cl.DataVerify(ctx, at, f.read.Manifest)
		stop()
		var away *RefusedError
		if errors.As(err, &away) && away.Status == http.StatusServiceUnavailable && !woken {
			woken = true
			if _, err := d.cl.Wake(ctx, at.Machine); err != nil && ctx.Err() == nil {
				return fmt.Errorf("%s is away, so nobody can read what it has of %s: %w", at.Machine, f.path, plainRefusal(err))
			}
			continue
		}
		if err != nil {
			if err := t.over(ctx, err, false); err != nil {
				return err
			}
			continue
		}
		note(ctx, "%s: %s read all %d files (%s), %d damaged", f.path, at.Machine, found.Files, model.DataSize(found.Bytes), found.Damaged)
		if found.Damaged > 0 {
			return d.send(ctx, at, f, extra, false, j)
		}
		return nil
	}
}

func (d *jobData) report(ctx context.Context, at DataTarget, f *dataFolder, took time.Duration) {
	f.took = took
	how := fmt.Sprintf("%.1fs", took.Seconds())
	if took >= 10*time.Second {
		how = took.Round(time.Second).String()
	}
	_, line, _ := strings.Cut(sentLine(f.set()), ": ")
	note(ctx, "%s: on %s: %s, %s", f.path, at.Machine, line, how)
}

// lock has one submit at a time from this machine send this set there.
func (d *jobData) lock(ctx context.Context, at DataTarget, f *dataFolder) (unlock func(), err error) {
	sum := sha256.Sum256([]byte(at.Machine + "/" + at.Side + "/" + f.read.Manifest.ID()))
	file := filepath.Join(submitterDir("data-locks"), hex.EncodeToString(sum[:16])+".lock")
	got := make(chan func(), 1)
	go func() {
		unlock, err := filelock.Lock(file)
		if err != nil {
			got <- func() {} // without it the folder may be sent twice, which does no harm
			return
		}
		got <- func() { filelock.Remove(file, unlock) }
	}()
	slow := time.After(time.Second)
	for {
		select {
		case unlock := <-got:
			return unlock, nil
		case <-slow:
			d.talk.say("%s: another takt run is sending it to %s; waiting for that", f.path, at.Machine)
		case <-ctx.Done():
			go func() { (<-got)() }()
			return nil, ctx.Err()
		}
	}
}

// --- Packs ----------------------------------------------------------------------

// dataWay is a folder on its way to a machine.
type dataWay struct {
	*jobData
	at     DataTarget
	f      *dataFolder
	meter  *speed
	total  atomic.Int64 // to send in all
	there  atomic.Int64 // of those, taken by the machine
	flying atomic.Int64 // and those that left in packs it hasn't taken yet
	sent   *dataSent

	mu   sync.Mutex
	busy map[string]bool // the files, by hash, that another transfer was bringing as a pack came
}

// lacks notes what the machine still lacks.
func (w *dataWay) lacks(want []dataset.Wanted) {
	left := bytesLeft(want)
	w.total.Store(max(w.total.Load(), left))
	w.there.Store(w.total.Load() - left)
}

func (w *dataWay) progress() string {
	done, total := w.there.Load()+w.flying.Load(), w.total.Load()
	line := fmt.Sprintf("%s: sending %s to %s, %d%%", w.f.path, model.DataSize(total), w.at.Machine, percent(done, total))
	rate := w.meter.rate(done, time.Now())
	if rate < 1 {
		return line
	}
	left := time.Duration(float64(max(total-done, 0)) / rate * float64(time.Second))
	about := "less than a minute"
	if left >= time.Hour {
		about = fmt.Sprintf("about %.1f h", left.Hours())
	} else if left >= time.Minute {
		about = fmt.Sprintf("about %d min", int(left.Round(time.Minute).Minutes()))
	}
	return line + fmt.Sprintf(", %s/s, %s left", model.DataSize(int64(rate)), about)
}

func bytesLeft(want []dataset.Wanted) (n int64) {
	for _, f := range want {
		n += f.Size - f.Have
	}
	return n
}

// others waits for the files that other transfers bring to the machine, for
// as long as any of them grows. Nothing is sent meanwhile, but for a byte now
// and then once they stand still: when the machine takes that, the other
// transfer is gone, and what is left is this one's to send.
func (w *dataWay) others(ctx context.Context, t *trouble) error {
	var files []dataset.File
	for _, file := range w.f.read.Manifest.Files {
		if w.busy[file.SHA256] {
			files = append(files, file)
		}
	}
	w.busy = nil
	m, err := dataset.NewManifest(files)
	if err != nil {
		return &hereError{err}
	}
	left, moved, tried, wait := int64(-1), time.Now(), time.Now(), dataPauseMin
	said := false
	for {
		want, err := w.cl.DataLook(ctx, w.at, m, w.f.session)
		if err != nil {
			return err
		}
		if len(want) == 0 {
			return nil
		}
		now := time.Now()
		if n := bytesLeft(want); left < 0 || n < left {
			if left >= 0 {
				t.ended()
			}
			left, moved, tried, wait = n, now, now, dataPauseMin
		}
		if now.Sub(moved) >= dataGiveUp {
			return &hereError{fmt.Errorf("another transfer holds files of %s on %s, and brought nothing of them for %s. What arrived stays there: run it again to go on", w.f.path, w.at.Machine, words(dataGiveUp))}
		}
		if now.Sub(tried) >= wait {
			tried, wait = now, min(2*wait, dataPauseMax)
			if free, err := w.free(ctx, want); free || err != nil {
				return err
			}
		}
		if !said {
			said = true
			w.talk.say("%s: another transfer is bringing %s of it to %s; waiting for that", w.f.path, model.DataSize(left), w.at.Machine)
		}
		if err := pause(ctx, dataAskEvery); err != nil {
			return err
		}
	}
}

// free says whether the machine takes a byte of one of want.
func (w *dataWay) free(ctx context.Context, want []dataset.Wanted) (bool, error) {
	from, err := w.f.list.Open(w.f.read)
	if err != nil {
		return false, &hereError{err}
	}
	defer from.Close()
	for _, f := range want {
		if n, err := w.put(ctx, from, []dataPiece{{f.SHA256, f.Size, f.Have, 1}}); n > 0 || err != nil {
			return true, err
		}
	}
	w.busy = nil
	return false, nil
}

// dataPiece is a part of a file, in a pack.
type dataPiece struct {
	sha                  string
	size, offset, length int64
}

// packQueue is what is still to be put into packs.
type packQueue struct {
	mu   sync.Mutex
	want []dataset.Wanted
}

// next is what goes into a lane's next pack. A file too big for one stays
// with its lane, *own: its pieces have to arrive in order.
func (q *packQueue) next(own **dataset.Wanted) (pieces []dataPiece) {
	q.mu.Lock()
	defer q.mu.Unlock()
	room := dataset.MaxPackBytes
	take := func(w *dataset.Wanted) {
		n := min(w.Size-w.Have, room)
		pieces = append(pieces, dataPiece{w.SHA256, w.Size, w.Have, n})
		w.Have += n
		room -= n
	}
	if *own != nil {
		if take(*own); (*own).Have == (*own).Size {
			*own = nil
		}
	}
	for room > 0 && len(pieces) < dataset.MaxPackFiles && len(q.want) > 0 {
		w := q.want[0]
		left := w.Size - w.Have
		if left > room && (left <= dataset.MaxPackBytes || *own != nil) {
			break // whole in the next pack
		}
		q.want = q.want[1:]
		if take(&w); w.Have < w.Size {
			*own = &w
		}
	}
	return pieces
}

// packs sends want, a few packs at once, and says how much the machine took.
// The first failure ends it, once the packs on their way are through.
func (w *dataWay) packs(ctx context.Context, want []dataset.Wanted) (took int64, err error) {
	from, err := w.f.list.Open(w.f.read)
	if err != nil {
		return 0, &hereError{err}
	}
	defer from.Close()
	w.busy = nil
	q := &packQueue{want: slices.Clone(want)}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range dataLanes {
		wg.Go(func() {
			var own *dataset.Wanted
			for {
				mu.Lock()
				failed := err != nil
				mu.Unlock()
				if failed {
					return
				}
				pieces := q.next(&own)
				if len(pieces) == 0 {
					return
				}
				n, putErr := w.put(ctx, from, pieces)
				w.mu.Lock()
				if own != nil && w.busy[own.SHA256] {
					own = nil // the rest of it too is another transfer's
				}
				w.mu.Unlock()
				mu.Lock()
				took += n
				// A changed file has to be read again, whatever else failed.
				var changed *dataset.ChangedError
				if err == nil || errors.As(putErr, &changed) {
					err = putErr
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return took, err
}

// put sends a pack until the machine has a place for it, and says how much
// it took of it. What another transfer is bringing it notes in w.busy.
func (w *dataWay) put(ctx context.Context, from *dataset.Contents, pieces []dataPiece) (int64, error) {
	for since := time.Now(); ; {
		got, err := w.putOnce(ctx, from, pieces)
		if err != nil {
			w.sent.left(pieces)
			return 0, w.whyOther(ctx, from, pieces, err)
		}
		if !got.Full {
			var bytes int64
			w.mu.Lock()
			for _, p := range pieces {
				if slices.Contains(got.Busy, p.sha) {
					if w.busy == nil {
						w.busy = map[string]bool{}
					}
					w.busy[p.sha] = true
					continue
				}
				w.sent.add(p, p.length)
				bytes += p.length
			}
			w.mu.Unlock()
			w.there.Add(bytes)
			return bytes, nil
		}
		if time.Since(since) > dataGiveUp {
			return 0, &hereError{fmt.Errorf("%s took nothing of %s for %s: it is busy with other transfers, or its disk hangs", w.at.Machine, w.f.path, words(dataGiveUp))}
		}
		if err := pause(ctx, dataPauseMin); err != nil {
			return 0, err
		}
	}
}

// whyOther looks into the files that the machine got whole with pieces, when it
// says that one isn't what was announced: a program that has it mapped into its
// memory may have changed it, which its times tell only later. If they are what
// they were, it broke on its way, and err stands.
func (w *dataWay) whyOther(ctx context.Context, from *dataset.Contents, pieces []dataPiece, err error) error {
	var refused *RefusedError
	if !errors.As(err, &refused) || !strings.Contains(refused.Msg, dataset.OtherContent) {
		return err
	}
	for _, p := range pieces {
		if p.offset+p.length < p.size {
			continue
		}
		if why := from.Check(ctx, p.sha); asChanged(why) || ctx.Err() != nil {
			return why
		}
	}
	return err
}

// hereError is a failure of this machine's, which no other try mends.
type hereError struct{ error }

func (e *hereError) Unwrap() error { return e.error }

var errPackOver = errors.New("the pack was answered")

func (w *dataWay) putOnce(ctx context.Context, from *dataset.Contents, pieces []dataPiece) (dataset.PutResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	written := make(chan error, 1)
	go func() {
		p := dataset.NewPackWriter(pw)
		var err error
		for _, f := range pieces {
			if err = from.Add(p, f.sha, f.offset, f.length); err != nil {
				break
			}
		}
		if err == nil {
			err = p.Close()
		}
		_ = pw.CloseWithError(err)
		written <- err
	}()
	body := &watchedBody{in: pr, flying: &w.flying, stalled: time.AfterFunc(sendStall, cancel)}
	session := w.f.session
	session.Total, session.Sent = w.total.Load(), w.there.Load()
	got, err := w.cl.DataPut(ctx, w.at, session, body)
	_ = pr.CloseWithError(errPackOver)
	unsent := <-written
	body.end()
	if unsent != nil && !errors.Is(unsent, errPackOver) && !errors.Is(unsent, io.ErrClosedPipe) {
		var changed *dataset.ChangedError
		if !errors.As(unsent, &changed) {
			unsent = &hereError{unsent}
		}
		return got, unsent
	}
	return got, err
}

// watchedBody counts what leaves, and ends a request that stops taking it.
type watchedBody struct {
	in      io.Reader
	flying  *atomic.Int64
	stalled *time.Timer

	mu    sync.Mutex
	n     int64
	ended bool
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.in.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ended {
		return n, err
	}
	b.n += int64(n)
	b.flying.Add(int64(n))
	if b.stalled.Stop(); err == nil { // at its end, the other side works on it
		b.stalled.Reset(sendStall)
	}
	return n, err
}

// Close is the transport's: it is through with the pack, sent or not.
func (b *watchedBody) Close() error {
	b.stalled.Stop()
	return nil
}

func (b *watchedBody) end() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ended = true
	b.stalled.Stop()
	b.flying.Add(-b.n)
}

// --- Failures -------------------------------------------------------------------

// trouble decides after a failure whether to try again, and waits before.
type trouble struct {
	d        *jobData
	who      string
	job      *model.Job // to ask where its data goes now, nil for no such question
	at       DataTarget
	since    time.Time // of the failures in a row
	pause    time.Duration
	refusals int
	said     bool
}

func (d *jobData) newTrouble(who string, j *model.Job) *trouble {
	return &trouble{d: d, who: who, job: j, pause: dataPauseMin}
}

// ended: something worked again.
func (t *trouble) ended() {
	if t.said {
		t.d.talk.say("%s: going on", t.who)
	}
	t.since, t.pause, t.refusals, t.said = time.Time{}, dataPauseMin, 0, false
}

// over returns nil when it is time to try again after err, or why there is
// no use. What the machine says of a pack may only be that a piece is
// missing, so then what it lacks is asked again.
func (t *trouble) over(ctx context.Context, err error, pack bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var refused *RefusedError
	var skew *SkewError
	var here *hereError
	var changed *dataset.ChangedError
	away := false
	switch {
	case errors.As(err, &skew), errors.As(err, &here), errors.As(err, &changed):
		return err
	case errors.As(err, &refused):
		switch refused.Status {
		case http.StatusServiceUnavailable:
			away = true
		case http.StatusRequestTimeout:
		default:
			if t.refusals++; !pack || t.refusals >= dataRefusals {
				return plainRefusal(err)
			}
		}
	case !Unreachable(err) && !connectionLost(err):
		if t.refusals++; t.refusals >= dataRefusals {
			return err
		}
	}
	now := time.Now()
	if t.since.IsZero() {
		t.since = now
	}
	why := failureWords(err)
	if now.Sub(t.since) >= dataGiveUp {
		// Not as an UnreachableError: the job mustn't run here for it.
		nothing := "nothing was submitted: "
		if t.d.opts.Alone {
			nothing = ""
		}
		return fmt.Errorf(nothing+"%s didn't answer for %s (%s). What arrived stays there: run it again to go on", t.who, words(dataGiveUp), why)
	}
	if t.pause > dataPauseMin && !t.said {
		t.said = true // not for a blip
		t.d.talk.say("the way to %s broke (%s); trying again for %s", t.who, why, words(dataGiveUp))
	}
	if away && t.job != nil {
		// Asking wakes it, if it sleeps.
		if plan, err := t.d.cl.PlanData(ctx, *t.job); err == nil && plan.Machine != "" && (plan.Machine != t.at.Machine || plan.Side != t.at.Side) && now.Sub(t.since) >= dataElsewhereAfter {
			return errElsewhere
		}
	}
	wait := t.pause
	t.pause = min(2*t.pause, dataPauseMax)
	return pause(ctx, wait)
}

// failureWords is a failure without the URLs in it.
func failureWords(err error) string {
	var refused *RefusedError
	if errors.As(err, &refused) {
		return refused.Msg
	}
	if Unreachable(err) {
		return UnreachablePlain(err)
	}
	return err.Error()
}

// plainRefusal is what the coordinator or a machine refused, in its words.
func plainRefusal(err error) error {
	var refused *RefusedError
	var skew *SkewError
	if errors.As(err, &refused) && !errors.As(err, &skew) {
		return errors.New(refused.Msg)
	}
	return err
}

func words(d time.Duration) string {
	if d >= time.Minute {
		return fmt.Sprintf("%d min", int(d.Minutes()))
	}
	return d.String()
}

// --- What the person sees ---------------------------------------------------------

// dataTalk is progress on stderr: on a terminal one line that changes, and a
// line now and then in a log. What stays there goes through say or note.
type dataTalk struct {
	live bool
	mu   sync.Mutex
	open bool // a line that changes is there
}

func (t *dataTalk) clearLocked() {
	if t.open {
		fmt.Fprint(os.Stderr, "\r\x1b[K")
		t.open = false
	}
}

func (t *dataTalk) say(format string, args ...any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.clearLocked()
	fmt.Fprintf(os.Stderr, "takt: "+format+"\n", args...)
}

// tell shows line now and then until stop is called, once or more.
func (t *dataTalk) tell(line func() string) (stop func()) {
	every := dataProgressLog
	if t.live {
		every = dataProgressLive
	}
	done, over := make(chan bool), make(chan bool)
	go func() {
		defer close(over)
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
			}
			t.mu.Lock()
			t.clearLocked()
			fmt.Fprint(os.Stderr, "takt: "+line())
			if t.open = t.live; !t.live {
				fmt.Fprintln(os.Stderr)
			}
			t.mu.Unlock()
		}
	}()
	return sync.OnceFunc(func() {
		close(done)
		<-over
		t.mu.Lock()
		t.clearLocked()
		t.mu.Unlock()
	})
}

// macStaysAwake holds off a Mac's idle sleep, not that of a closed lid.
func macStaysAwake() func() {
	if runtime.GOOS != "darwin" {
		return func() {}
	}
	c := exec.Command("caffeinate", "-i", "-w", strconv.Itoa(os.Getpid()))
	if c.Start() != nil {
		return func() {}
	}
	return func() {
		_ = c.Process.Kill()
		_ = c.Wait()
	}
}

// speed is how fast something goes lately.
type speed struct{ seen []speedAt }

type speedAt struct {
	at time.Time
	n  int64
}

// rate is the bytes a second of the last half minute, n being there now.
func (s *speed) rate(n int64, now time.Time) float64 {
	s.seen = append(s.seen, speedAt{now, n})
	for len(s.seen) > 2 && now.Sub(s.seen[1].at) > 30*time.Second {
		s.seen = s.seen[1:]
	}
	first := s.seen[0]
	if since := now.Sub(first.at).Seconds(); since > 0 && n > first.n {
		return float64(n-first.n) / since
	}
	return 0
}
