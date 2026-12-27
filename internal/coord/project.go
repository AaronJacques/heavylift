package coord

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"takt.now/takt/internal/config"
	"takt.now/takt/internal/container"
	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/secrets"
)

// Ship checks the fleet before inspecting the project. A failed probe
// must not look like a fleet without an MXC worker or an image.
func (cl *Client) Ship(ctx context.Context, j *model.Job) error {
	machines, err := cl.Machines(ctx)
	if err != nil {
		return fmt.Errorf("cannot check coordinator capabilities: %w", err)
	}
	machines, localOnly, err := submissionMachines(machines, cl.worker, j)
	if err != nil {
		return err
	}
	if localOnly {
		note(ctx, "%s isn't trusted. Only this machine can run the job.", cl.worker)
	}
	sealed, err := ShipProject(ctx, cl, machines, j)
	if err == nil {
		j.SealedSecrets = sealed
	}
	return err
}

// PushData brings the data folders of j to the machine that would run it now,
// as Ship does, and nothing else of its project.
func (cl *Client) PushData(ctx context.Context, j *model.Job) error {
	machines, err := cl.Machines(ctx)
	if err != nil {
		return fmt.Errorf("cannot check coordinator capabilities: %w", err)
	}
	if machines, _, err = submissionMachines(machines, cl.worker, j); err != nil {
		return err
	}
	p, err := findProject(ctx, machines, j)
	if err != nil {
		return err
	}
	data, err := prepareData(ctx, cl, p, j)
	if data == nil || err != nil {
		return err
	}
	j.Container = p.spec
	return data.deliver(ctx, j)
}

// ShipProject ships a clean checkout for the selected OS or project image.
// Local execution requires an explicit request. A shipment failure must
// never change the selected environment.
// Secrets are sealed to each machine's key; sealed is nil when there are none.
// The snapshot goes to the coordinator through cl: a push on its own
// machine, a bundle over HTTPS from any other.
func ShipProject(ctx context.Context, cl *Client, machines []model.Machine, j *model.Job) (sealed map[string]string, err error) {
	if j.WorkDir == "" {
		return nil, fmt.Errorf("shipping a job requires a working directory")
	}
	ctx = ForJob(ctx, j) // its snapshots show in the queue as this job, uploading
	p, err := findProject(ctx, machines, j)
	if err != nil {
		return nil, err
	}
	repoRoot, cfg, spec, windows := p.repoRoot, p.cfg, p.spec, p.windows
	// Before the snapshot: one of a project whose data folder git doesn't
	// ignore would take in all of it.
	data, err := prepareData(ctx, cl, p, j)
	if err != nil {
		return nil, err
	}
	ships, err := takeSnapshots(repoRoot, cfg, j, false)
	if err != nil {
		return nil, err
	}
	own := ships.list[0]
	if err := ships.hasImage(spec); err != nil {
		return nil, err
	}
	for _, line := range ships.notes() {
		if data == nil || !slices.Contains(data.warned, strings.TrimPrefix(line, "warning: ")) {
			note(ctx, "%s", line)
		}
	}
	if own.alone && !own.filtered {
		note(ctx, "%s is a shallow clone, so the job gets its working tree without the git history (git fetch --unshallow there ships the history too)", filepath.Base(repoRoot))
	}
	for _, s := range ships.list {
		if err := cl.PushSnapshot(ctx, s.root, s.repoID, s.ref, s.sha); err != nil {
			return nil, fmt.Errorf("ship %s: %w", s.what, err)
		}
	}
	j.Excluded, j.ExcludeUnused, j.ExcludeBack = len(ships.kept), len(ships.unused()), config.FirstOf(ships.back, 20)
	j.RepoID, j.SnapshotRef, j.GitCommit = own.repoID, own.ref, own.sha
	// The default branch goes along, so checkouts have origin/main for tools
	// that compare against it (undercover, changed-files lint).
	// A shallow clone's default branch has no history to ship either, and
	// under exclude no history goes at all.
	if own.base != "" {
		if err := cl.PushSnapshot(ctx, repoRoot, own.repoID, own.ref+"-base", own.base); err == nil {
			j.BaseRef, j.BaseBranch = own.ref+"-base", own.baseBranch
		}
	}
	if rel, relErr := filepath.Rel(repoRoot, j.WorkDir); relErr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		j.WorkSubdir = rel
	}

	if spec != nil {
		if cfg != nil && len(cfg.BuildSecrets) > 0 {
			declared := cfg.SecretsFor(j.NamedJob)
			spec.BuildSecrets = map[string]string{}
			for _, name := range cfg.BuildSecrets {
				if _, ok := declared[name]; !ok {
					return nil, fmt.Errorf("build_secrets: %s is not declared in secrets", name)
				}
				spec.BuildSecrets[name] = name
			}
		}
		spec.Project = gitship.ProjectKey(repoRoot)
		container.MeasureSidecars(repoRoot, spec)
		for _, s := range ships.list {
			if s.filtered && s.inside {
				spec.Excludes += s.repoID[len(s.repoID)-8:] // its list's hash (Excludes.StoreID)
			}
		}
		var missing []string
		for _, p := range container.HashInputs(repoRoot, spec) {
			if ships.keptBack(p) {
				missing = append(missing, p)
				note(ctx, "the image needs %s, which exclude keeps on this machine: its build fails unless the Dockerfile makes one", p)
			}
		}
		spec.ImageHash = container.ImageHash(repoRoot, spec, missing...)
		j.Container = spec
	}
	// [prepare] runs before the job, in its container or on macOS. It is
	// a POSIX shell command, which a Windows VM's cmd.exe wouldn't run.
	if cfg != nil && j.PrepareCmd == "" && !windows {
		j.PrepareCmd = cfg.Prepare.Command
	}
	// takt.yml's windows: is what the project's Windows jobs need: they run
	// in a VM from the project's own image, which has it.
	if cfg != nil && windows && cfg.Windows.Declared() {
		j.WindowsSetup = cfg.Windows.Setup
		j.WindowsEnv = nil
		for k, v := range cfg.Windows.Env {
			j.WindowsEnv = append(j.WindowsEnv, k+"="+v)
		}
		sort.Strings(j.WindowsEnv)
	}
	if data != nil {
		if err := data.deliver(ctx, j); err != nil {
			return nil, err
		}
	}
	return sealSecrets(ctx, cfg, repoRoot, machines, j), nil
}

type projectCheck struct{}

// WithProjectCheck has a ship under ctx ask check about the project's takt.yml
// (nil for none, with the folder it is in) before it goes by it, and end with
// check's error.
func WithProjectCheck(ctx context.Context, check func(cfg *config.Config, root string) error) context.Context {
	return context.WithValue(ctx, projectCheck{}, check)
}

// project is where a job comes from, and the container it runs in.
type project struct {
	repoRoot, cfgRoot string // cfgRoot is takt.yml's folder
	cfg               *config.Config
	spec              *model.Container
	windows           bool // the job asked for Windows
}

// findProject finds the project of j and what it runs in, and settles what j
// needs for that.
func findProject(ctx context.Context, machines []model.Machine, j *model.Job) (*project, error) {
	if err := j.ResolveExecution(); err != nil {
		return nil, err
	}
	windows := j.Needs.Windows()
	repoRoot, rerr := gitship.RepoRoot(j.WorkDir)
	cfg, cfgRoot, cfgErr := config.FindAndLoad(j.WorkDir)
	if cfgErr != nil {
		// Ignoring an invalid Windows setup can turn a VM job into a native job.
		return nil, cfgErr
	}
	if check, ok := ctx.Value(projectCheck{}).(func(*config.Config, string) error); ok {
		if err := check(cfg, cfgRoot); err != nil {
			return nil, err
		}
	}
	if cfg != nil {
		if windows && cfg.Windows.Declared() && j.Needs.Sandbox() {
			return nil, fmt.Errorf("takt.yml windows setup requires a Windows VM. Use isolated execution or explicitly request native execution to skip setup")
		}
		for _, w := range cfg.Warnings {
			note(ctx, "%s", w)
		}
	}
	if (rerr != nil || repoRoot == "") && cfgRoot != "" {
		repoRoot = cfgRoot
	}
	if repoRoot == "" {
		if notAProject(j.WorkDir) {
			return nil, fmt.Errorf("run Takt inside a Git project. Use --here only for an intentional local command")
		}
		if missing, install := gitship.GitMissing(); missing {
			return nil, fmt.Errorf("this job needs a Git snapshot and git isn't installed on this machine: %s", install)
		}
		return nil, fmt.Errorf("%s is not in a git repository. Run inside a project or use git init there. Local commands require --here", j.WorkDir)
	}
	if err := resolvePlatform(j, machines, cfg != nil && cfg.Windows.Declared()); err != nil {
		return nil, err
	}

	var spec *model.Container
	if !j.Needs.Mac() && !windows && !j.Needs.LinuxHost() {
		image, dockerfile := "", ""
		if cfg != nil {
			image, dockerfile = cfg.Image, cfg.Dockerfile
		}
		var err error
		if spec, err = container.Detect(repoRoot, image, dockerfile); err != nil {
			return nil, err
		}
		if container.IsMachineDefault(spec) {
			note(ctx, "%s has no image, so this job runs in the machine default devcontainer %s, not an offline MXC sandbox. %s", filepath.Base(repoRoot), spec.Source, container.AddImage)
		}
		if spec == nil {
			if j.Isolation == "isolated" {
				return nil, fmt.Errorf("isolated job needs a project image. %s", container.AddImage)
			}
			j.Isolation = "sandbox"
			if err := j.ResolveExecution(); err != nil {
				return nil, err
			}
			note(ctx, "%s has no image, so this job requires an offline Linux MXC sandbox. %s", filepath.Base(repoRoot), container.AddImage)
			if !slices.ContainsFunc(machines, func(m model.Machine) bool { return m.HasFeature("linux-sandbox") && m.HasFeature("mxc") }) {
				return nil, fmt.Errorf("no Linux MXC sandbox advertised. Check the coordinator and takt capabilities, or add a project image")
			}
		}
	}

	if cfg != nil && len(cfg.Exclude) > 0 && !sameDir(cfgRoot, repoRoot) {
		return nil, fmt.Errorf("%s: exclude belongs in the takt.yml at the repository's top, %s, where it holds for every folder", filepath.Join(cfgRoot, "takt.yml"), repoRoot)
	}
	if spec != nil {
		askForGPU(spec, j) // it decides which machine gets the job's data
	}
	return &project{repoRoot: repoRoot, cfgRoot: cfgRoot, cfg: cfg, spec: spec, windows: windows}, nil
}

// askForGPU settles whether a container job uses a GPU.
func askForGPU(spec *model.Container, j *model.Job) {
	// spec.GPU means Docker's NVIDIA runtime (--gpus all): cuda and
	// nvenc, or a bare --gpu-mem that names no capability. The other
	// capabilities get their devices on the worker. A devcontainer's
	// hostRequirements.gpu means cuda, so the job asks for it.
	asksGPU := false
	for _, f := range j.Needs.Features {
		asksGPU = asksGPU || model.IsGPUCapability(model.GPUCapability(f))
	}
	if hasAny(j.Needs.Features, "gpu", "cuda", "nvenc") || (j.Needs.GPUMemMB > 0 && !asksGPU) {
		spec.GPU = true
	}
	if spec.GPU && !hasAny(j.Needs.Features, "gpu", "cuda", "nvenc") {
		j.Needs.Features = append(j.Needs.Features, "cuda")
	}
}

// shipment is a snapshot that was taken and not sent yet.
type shipment struct {
	root, repoID, ref, sha string
	what                   string // for messages
	inside                 bool   // it is in the job's own checkout: the checkout itself, or a submodule
	filtered               bool   // exclude applies to it: no history, and a store of its own
	alone                  bool   // it has no history: filtered, or from a shallow clone
	base, baseBranch       string // the default branch as the lists were held against it, "" for none
}

// shipments are a job's snapshots, its own repository's first.
type shipments struct {
	list  []shipment
	kept  []string           // the files exclude keeps here: from the top of the job's own checkout, or absolute for a repository beside it
	back  []string           // the files that go, though a list elsewhere keeps them: takt.yml takes them back
	let   []string           // the files that go, though their own list names them, each with the entry that lets it go
	rules []gitship.Excludes // of each repository
	lists config.Lists
}

// take snapshots the repository at root, to be sent as ref, without the
// files exclude names. place is where it is in the job's own checkout: "."
// for that itself, "" for a repository beside it.
func (s *shipments) take(root, ref, what, place string) (shipment, error) {
	ex, snap, err := s.lists.Take(root)
	if err != nil {
		return shipment{}, err
	}
	s.rules = append(s.rules, ex)
	named := func(files []string) (out []string) {
		for _, f := range files {
			if place == "" {
				f = filepath.Join(root, filepath.FromSlash(f))
			} else {
				f = path.Join(place, f)
			}
			out = append(out, f)
		}
		return out
	}
	s.kept, s.back = append(s.kept, named(snap.Left)...), append(s.back, named(snap.Back)...)
	for _, l := range snap.Let {
		s.let = append(s.let, fmt.Sprintf("%s (%q)", named([]string{l.Path})[0], l.Entry))
	}
	sh := shipment{root: root, repoID: ex.StoreID(gitship.RepoID(root)), ref: ref, sha: snap.SHA, what: what, inside: place != "", filtered: len(ex) > 0, alone: snap.Alone, base: snap.Base, baseBranch: snap.BaseBranch}
	s.list = append(s.list, sh)
	return sh, nil
}

// keptBack says whether exclude kept the file at p, from the top of the
// job's own checkout, on this machine; in any case, as exclude reads it.
func (s *shipments) keptBack(p string) bool {
	return p != "" && slices.ContainsFunc(s.kept, func(f string) bool { return strings.EqualFold(f, path.Clean(filepath.ToSlash(p))) })
}

// hasImage refuses an exclude that keeps what the job's image comes from.
func (s *shipments) hasImage(spec *model.Container) error {
	if spec == nil {
		return nil
	}
	for _, p := range append([]string{spec.Source, spec.Dockerfile}, spec.Compose...) {
		if s.keptBack(p) {
			return fmt.Errorf("the job's image comes from %s, which exclude in takt.yml keeps on this machine", p)
		}
	}
	return nil
}

// Preview is what a job would do about exclude.
type Preview struct {
	Applies bool     // a list is involved
	Kept    []string // the files that stay here
	Back    []string // those that go, though a list elsewhere keeps them
	Let     []string // those that go, though their own list names them, each with the entry that lets it go
	Unused  []string // the patterns that match no file
	Unread  []string // the lists elsewhere that can't be read, a sentence each
}

// PreviewExclude is what a job from repoRoot would do about takt.yml's
// exclude, its submodules' and its with: repositories' included, with
// nothing sent, or the error that stops it: a private key in a new file does
// so in a project without a list too, so it takes the snapshots of any. None
// of them stays in a repository. CheckDataFolders comes first.
func PreviewExclude(repoRoot string, cfg *config.Config, spec *model.Container) (Preview, error) {
	ships, err := takeSnapshots(repoRoot, cfg, &model.Job{WorkDir: repoRoot}, true)
	if err == nil {
		err = ships.hasImage(spec)
	}
	if err != nil {
		return Preview{}, err
	}
	return Preview{Applies: ships.filtered(), Kept: ships.kept, Back: ships.back, Let: ships.let, Unused: ships.unused(), Unread: ships.lists.Warnings}, nil
}

// filtered says whether exclude applies to any of them.
func (s *shipments) filtered() bool {
	return slices.ContainsFunc(s.list, func(sh shipment) bool { return sh.filtered })
}

// unused are the exclude patterns that match no file.
func (s *shipments) unused() []string {
	var out []string
	for _, ex := range s.rules {
		for _, p := range ex.Unused(s.lists.Used) {
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// notes are what the submitter should know of exclude before anything is sent.
func (s *shipments) notes() []string {
	var out []string
	for _, w := range s.lists.Warnings {
		out = append(out, "warning: "+w)
	}
	for _, p := range s.unused() {
		out = append(out, "warning: "+UnusedExclude(p))
	}
	if len(s.back) > 0 {
		out = append(out, "warning: "+config.TakenBack(config.FirstOf(s.back, 20)))
	}
	if len(s.let) > 0 {
		out = append(out, config.LetGo(config.FirstOf(s.let, 20)))
	}
	switch {
	case s.list[0].filtered:
		out = append(out, FilesStay(len(s.kept))+" on this machine (exclude in takt.yml), and so does the git history: no origin/main, git log or git describe in the job")
	case s.filtered():
		out = append(out, FilesStay(len(s.kept))+" on this machine (exclude in takt.yml)")
	}
	return out
}

// UnusedExclude is what the submitter reads of a pattern that matches nothing.
func UnusedExclude(pattern string) string {
	return "exclude " + pattern + " matches no file, so nothing is left out for it: check its spelling"
}

// FilesStay says how many files exclude keeps here.
func FilesStay(n int) string {
	if n == 1 {
		return "1 file stays"
	}
	return fmt.Sprintf("%d files stay", n)
}

// excludeLines are what j's log says of takt.yml's exclude, whoever
// submitted it and wherever their stderr went: how much stayed behind, but
// no names, what goes though a list elsewhere keeps it, and the
// coordinator's older copies, from before the list.
func excludeLines(stateDir string, j model.Job) []string {
	var out []string
	if j.Excluded > 0 || gitship.Filtered(j.RepoID) {
		line := fmt.Sprintf("%d files stayed on the submitting machine (exclude in takt.yml)", j.Excluded)
		if j.Excluded == 1 {
			line = "1 file stayed on the submitting machine (exclude in takt.yml)"
		}
		if gitship.Filtered(j.RepoID) {
			line += ", and so did the git history"
		}
		out = append(out, line)
	}
	if j.ExcludeUnused > 0 {
		out = append(out, fmt.Sprintf("warning: %d of the exclude patterns in takt.yml match no file, so nothing was left out for them: takt doctor in the project names them", j.ExcludeUnused))
	}
	if len(j.ExcludeBack) > 0 {
		out = append(out, "warning: "+config.TakenBack(j.ExcludeBack))
	}
	seen := map[string]bool{}
	for _, r := range append([]model.WithRepo{{RepoID: j.RepoID}}, j.With...) {
		for _, store := range gitship.OtherStores(filepath.Join(stateDir, "repos"), r.RepoID) {
			if !seen[store] {
				seen[store] = true
				out = append(out, gitship.OldCopyLine("the coordinator", store))
			}
		}
	}
	return out
}

func sameDir(a, b string) bool {
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// takeSnapshots snapshots everything j ships and sends none of it: when
// one of them fails, nothing has left this machine. It records the
// repositories beside and inside the job's own on j. With preview nobody can
// send them.
func takeSnapshots(repoRoot string, cfg *config.Config, j *model.Job, preview bool) (*shipments, error) {
	s := &shipments{lists: config.Lists{Preview: preview}}
	own, err := s.take(repoRoot, fmt.Sprintf("refs/takt/snap-%d", time.Now().UnixNano()), "git snapshot", ".")
	if err != nil {
		return nil, fmt.Errorf("snapshot %s: %w", filepath.Base(repoRoot), err)
	}
	var withDirs []string
	if cfg != nil {
		withDirs = cfg.With
	}
	if err := s.takeWith(repoRoot, own.ref, append(slices.Clone(withDirs), j.WithDirs...), j); err != nil {
		return nil, err
	}
	if err := s.takeSubmodules(repoRoot, own.ref, j); err != nil {
		return nil, err
	}
	return s, s.lists.Check()
}

// takeWith snapshots each repository in dirs (takt.yml's with: and takt
// run --with; relative ones are from j.WorkDir) exactly as the job's own,
// uncommitted and untracked files included, for its repository's mirror,
// under a ref of its own next to snapRef. It records them on j, with where
// each sits under the job's root (gitship.Layout): there the worker checks
// each one out.
func (s *shipments) takeWith(repoRoot, snapRef string, dirs []string, j *model.Job) error {
	if len(dirs) == 0 {
		return nil
	}
	var roots []string
	seen := map[string]bool{}
	for _, d := range dirs {
		if !filepath.IsAbs(d) {
			d = filepath.Join(j.WorkDir, d)
		}
		d = filepath.Clean(d)
		if st, err := os.Stat(d); err != nil || !st.IsDir() {
			return fmt.Errorf("--with %s: no such folder", d)
		}
		root, err := gitship.RepoRoot(d)
		if err != nil || root == "" {
			if missing, install := gitship.GitMissing(); missing {
				return fmt.Errorf("--with %s: git isn't installed on this machine, and Takt ships a repository's snapshot: %s, then git init there", d, install)
			}
			return fmt.Errorf("--with %s is not in a git repository; Takt ships a repository's snapshot, so run git init there", d)
		}
		if root = filepath.Clean(root); !seen[root] {
			seen[root] = true
			roots = append(roots, root)
		}
	}
	repoPath, places, err := gitship.Layout(repoRoot, roots)
	if err != nil {
		return err
	}
	j.WithDirs, j.With = roots, nil
	for i, root := range roots {
		// Each gets a ref of its own: another worktree of the job's own
		// repository (or of another --with) shares its RepoID, so its
		// mirror, and under one ref the last snapshot pushed would be
		// every checkout's.
		sh, err := s.take(root, fmt.Sprintf("%s-with-%d", snapRef, i+1), "--with "+root, "")
		if err != nil {
			return fmt.Errorf("snapshot --with %s: %w", root, err)
		}
		j.With = append(j.With, model.WithRepo{Dir: root, Path: places[i], RepoID: sh.repoID, SnapshotRef: sh.ref, Commit: sh.sha})
	}
	j.RepoPath = repoPath
	return nil
}

// ProjectOf is the project a job from dir names (gitship.ProjectName),
// and "" for a folder in no project: a home folder or one above it,
// outside git. The installer's first job, from the home folder, showed
// the person's name as its project.
func ProjectOf(dir string) string {
	if dir == "" {
		return ""
	}
	if notAProject(dir) {
		if root, err := gitship.RepoRoot(dir); err != nil || root == "" {
			return ""
		}
	}
	return gitship.ProjectName(dir)
}

// notAProject says whether dir is a folder no project lives in: the home
// folder, one above it, or the file system's root.
func notAProject(dir string) bool {
	dir = filepath.Clean(dir)
	if dir == filepath.Dir(dir) { // the root (or a Windows drive's)
		return true
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	home = filepath.Clean(home)
	return dir == home || strings.HasPrefix(home, dir+string(filepath.Separator))
}

// takeSubmodules snapshots each submodule checked out in repoRoot as it is
// there, like a --with repository, and records it on j at its place inside
// the job's own checkout: the snapshot of the checkout holds only the commit
// each one points to, not its files.
func (s *shipments) takeSubmodules(repoRoot, snapRef string, j *model.Job) error {
	paths, err := gitship.Submodules(repoRoot)
	if err != nil {
		return err
	}
	for i, p := range paths {
		dir := filepath.Join(repoRoot, filepath.FromSlash(p))
		sh, err := s.take(dir, fmt.Sprintf("%s-sub-%d", snapRef, i+1), "submodule "+p, p)
		if err != nil {
			return fmt.Errorf("snapshot submodule %s: %w", p, err)
		}
		j.With = append(j.With, model.WithRepo{
			Dir: dir, Path: path.Join(j.RepoPath, p), RepoID: sh.repoID, SnapshotRef: sh.ref, Commit: sh.sha, Submodule: true,
		})
	}
	return nil
}

// sealSecrets resolves the secrets the project's config gives j (its own
// and, for a takt.yml job, the job's) and seals them to each machine's key,
// naming them on j; nil when there are none.
func sealSecrets(ctx context.Context, cfg *config.Config, repoRoot string, machines []model.Machine, j *model.Job) map[string]string {
	if cfg == nil {
		return nil
	}
	plain, serr := config.ResolveSecrets(repoRoot, cfg.SecretsFor(j.NamedJob))
	if serr != nil {
		note(ctx, "warning: the job runs without its secrets: %v", serr)
		return nil
	}
	if len(plain) == 0 {
		return nil
	}
	names := make([]string, 0, len(plain))
	for k := range plain {
		names = append(names, k)
	}
	sort.Strings(names)
	j.SecretNames = names
	sealed := map[string]string{}
	for _, m := range machines {
		if m.PubKey != "" {
			if ct, err := secrets.Seal(m.PubKey, plain); err == nil && ct != "" {
				sealed[m.Name] = ct
			}
		}
	}
	return sealed
}

func hasAny(list []string, want ...string) bool {
	for _, have := range list {
		for _, w := range want {
			if have == w {
				return true
			}
		}
	}
	return false
}
