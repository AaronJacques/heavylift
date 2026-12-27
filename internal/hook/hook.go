// Package hook is takt hook pre-tool: a coding agent's PreToolUse hook
// (Claude Code, Codex, and Hermes's pre_tool_call) that stops a shell command from starting heavy work
// in the agent's own session (a test runner, even for one file, a build, a
// container, a browser, a server, a render, an eval, or any of these over
// ssh on another machine): it rewrites the command line to run that
// command as a Takt job in place, or, where it can't (or a project or
// TAKT_HOOK=deny says so), denies it with the takt run line to use
// instead. It fails open: whatever goes wrong in the hook, the command runs.
package hook

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/agentscope"
	"takt.now/takt/internal/config"
	"takt.now/takt/internal/container"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/scratch"
)

// input is the part of the hook's JSON Takt reads. Claude Code, Codex and
// Hermes all send tool_name, tool_input.command and cwd; only Codex sends
// turn_id, and only Hermes extra.
type input struct {
	HookEventName string                     `json:"hook_event_name"`
	ToolName      string                     `json:"tool_name"`
	ToolInput     map[string]json.RawMessage `json:"tool_input"`
	Cwd           string                     `json:"cwd"`
	TurnID        string                     `json:"turn_id"`
	SessionID     string                     `json:"session_id"`
	Extra         map[string]json.RawMessage `json:"extra"`
	Profile       *string                    `json:"profile"`
}

// rewrites says whether the agent that sent in takes a rewritten command.
// A Hermes from before it sent profile (0.19, the last on PyPI) reads only
// a block, and would run the command as typed.
func (in input) rewrites() bool {
	return in.HookEventName != hermesPreTool || in.Profile != nil
}

// Hermes's names for the events Takt's hooks run on, and for the tool that
// writes a file. It reads another answer than Claude Code and Codex do
// (answer, below), and takes context only before a turn, never beside a
// tool call.
const (
	hermesPreTool = "pre_tool_call"
	hermesPreTurn = "pre_llm_call"
	hermesWrite   = "write_file"
)

// answer writes the pre-tool hook's answer in the dialect of the agent
// that sent in. Hermes takes {"action": "block", "message": ...} or
// {"action": "modify", "args": {...}}, merged over the tool's arguments.
func answer(w io.Writer, in input, out hookOutput) {
	if in.HookEventName != hermesPreTool {
		_ = json.NewEncoder(w).Encode(output{out})
		return
	}
	switch {
	case out.PermissionDecision == "deny":
		_ = json.NewEncoder(w).Encode(map[string]string{"action": "block", "message": out.PermissionDecisionReason})
	case out.UpdatedInput != nil:
		_ = json.NewEncoder(w).Encode(map[string]any{"action": "modify", "args": map[string]json.RawMessage{"command": out.UpdatedInput["command"]}})
	}
}

type output struct {
	HookSpecificOutput hookOutput `json:"hookSpecificOutput"`
}

// hookOutput is Claude Code's and Codex's PreToolUse answer: a deny with
// its reason, or, with no decision, context for the model while the
// command goes on through the usual permission flow.
type hookOutput struct {
	HookEventName            string `json:"hookEventName"`
	PermissionDecision       string `json:"permissionDecision,omitempty"`
	PermissionDecisionReason string `json:"permissionDecisionReason,omitempty"`
	AdditionalContext        string `json:"additionalContext,omitempty"`
	// UpdatedInput is the tool's whole input with the command rewritten.
	UpdatedInput map[string]json.RawMessage `json:"updatedInput,omitempty"`
}

// What the hook does with heavy work: rewrite it into a Takt job (the
// default), or deny it with the line to run. TAKT_HOOK=deny (for every
// project) or hook: deny in a project's takt.yml chooses denying.
const (
	modeRewrite = "rewrite"
	modeDeny    = "deny"
)

// sessionWarning is what the agent reads when its own session is stalled
// at its memory cap (Linux, in a takt-agents.slice scope); "" otherwise.
var sessionWarning = func() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	return agentscope.OwnWarning("/sys/fs/cgroup", "/proc")
}

// PreTool reads one PreToolUse event from r and, when its command starts
// heavy work, writes a deny with the reason to w. When the session it runs
// in is stalled at its memory cap, it says so: in the deny's reason, else
// as context beside a command that runs. It writes nothing (the command
// runs as usual) for anything else, and when anything fails.
func PreTool(r io.Reader, w io.Writer, getenv func(string) string) {
	defer func() { _ = recover() }() // a broken hook never stops the agent
	if getenv("TAKT_JOB_ID") != "" {
		return // already inside a Takt job: this is the job's own work
	}
	b, err := io.ReadAll(io.LimitReader(r, 4<<20))
	if err != nil {
		return
	}
	var in input
	if json.Unmarshal(b, &in) != nil {
		return
	}
	if in.HookEventName != "" && in.HookEventName != "PreToolUse" && in.HookEventName != hermesPreTool {
		return
	}
	warning := sessionWarning()
	command := commandText(in.ToolInput["command"])
	f, project, mode, noImage := deniedCommand(command, in.Cwd)
	if getenv("TAKT_HOOK") == modeDeny {
		mode = modeDeny
	}
	var out hookOutput
	if f != nil {
		f.codex = in.TurnID != ""
	}
	if f != nil && mode != modeDeny && in.rewrites() {
		if line, ok := Rewrite(command, f, project); ok {
			updated := make(map[string]json.RawMessage, len(in.ToolInput))
			for k, v := range in.ToolInput {
				updated[k] = v
			}
			updated["command"], _ = json.Marshal(MovedNotice(f) + line)
			context := movedContext(f)
			if noImage {
				context += "\n\n" + noImageContext(project)
			}
			if warning != "" {
				context += "\n\n" + warning
			}
			out = hookOutput{HookEventName: "PreToolUse", UpdatedInput: updated, AdditionalContext: context}
			// Codex takes a rewritten command only with allow; Claude Code
			// gets none, so the rewritten line goes through its usual
			// permission rules and prompts, as the typed one would have.
			if in.TurnID != "" {
				out.PermissionDecision = "allow"
			}
			answer(w, in, out)
			return
		}
	}
	scratchDir := ""
	if getenv("TAKT_SCRATCH") != "off" {
		scratchDir = launcherScratch(getenv)
		if scratchDir == "" {
			scratchDir = scratch.Seen(scratch.Root(getenv), in.SessionID, time.Now())
		}
	}
	stray := ""
	if f == nil && scratchDir != "" {
		root := scratch.Root(getenv)
		if in.ToolName == "Write" || in.ToolName == hermesWrite {
			var path string
			_ = json.Unmarshal(in.ToolInput["file_path"], &path)
			if in.ToolName == hermesWrite {
				_ = json.Unmarshal(in.ToolInput["path"], &path)
			}
			stray = strayPath(path, in.Cwd, getenv("HOME"), root)
		} else {
			stray = strayFolder(command, in.Cwd, getenv("HOME"), root)
		}
	}
	switch {
	case stray != "":
		reason := strayReason(stray, scratchDir)
		if warning != "" {
			reason += "\n\n" + warning
		}
		out = hookOutput{HookEventName: "PreToolUse", PermissionDecision: "deny", PermissionDecisionReason: reason}
	case f != nil:
		reason := Reason(f, project)
		if warning != "" {
			reason += "\n\n" + warning
		}
		out = hookOutput{HookEventName: "PreToolUse", PermissionDecision: "deny", PermissionDecisionReason: reason}
	case warning != "":
		out = hookOutput{HookEventName: "PreToolUse", AdditionalContext: warning}
	default:
		return
	}
	answer(w, in, out)
}

// deniedCommand is what in command starts heavy work in the session, the
// project it is a job of, what that project's takt.yml says the hook
// does with it, and whether the project has no image; nil when it may run.
func deniedCommand(command, cwd string) (*Finding, string, string, bool) {
	if command == "" {
		return nil, "", "", false
	}
	// Heavy at all? Then whose: cd ~/Code/other && go test is the other
	// project's job, named after it, and its takt.yml local: decides what
	// stays here.
	// Project wrappers may be opaque to the built-in classifier. Look up
	// move rules after cd, once per directory across both passes.
	rules := map[string]projectRules{}
	check := func(local []string, more bool) *Finding {
		k := checker{dir: cwd, local: local, more: more, vars: map[string]string{}, project: func(dir string) projectRules {
			if _, ok := rules[dir]; !ok && dir != "" {
				rules[dir] = rulesAt(dir)
			}
			return rules[dir]
		}}
		return k.check(command, "", 0)
	}
	// A job's command with more words only counts when nothing on the line
	// can be moved.
	for _, more := range []bool{false, true} {
		heavy := check(nil, more)
		if heavy == nil {
			continue
		}
		dir := cwd
		if heavy.At != "" && inRepository(heavy.At) {
			dir = heavy.At
		}
		project, local, mode, noImage := projectAt(dir)
		if f := check(local, more); f != nil {
			return f, project, mode, noImage
		}
	}
	return nil, "", "", false
}

// rulesAt are what the takt.yml that holds for dir moves.
func rulesAt(dir string) (r projectRules) {
	cfg, root, err := config.FindAndLoad(dir)
	if err != nil || cfg == nil {
		return r
	}
	r.move = cfg.Move
	for _, name := range cfg.JobNames() {
		j, mark, ok := jobAt(cfg, root, dir, name)
		if !ok {
			continue
		}
		for _, typed := range j.Move {
			if cmds := parse(typed); len(cmds) == 1 {
				r.jobs = append(r.jobs, jobRule{name, cmds[0].texts(), j.Run, mark, startsPlainly(cfg, name), runsBare(j), asksMore(j)})
			}
		}
	}
	return r
}

// runsBare says whether j may run outside a container or VM: takt.yml sends it
// to the checkout or to a machine itself. A Windows or macOS job that only
// names its system doesn't: Takt gives it MXC or a VM, or refuses it.
func runsBare(j config.Job) bool {
	feats, _ := model.CanonicalFeatures(j.RunsOn)
	return j.Here || j.Isolation == "native" || slices.ContainsFunc(feats, func(f string) bool {
		return f == "linux-native" || f == "macos-native" || f == model.WindowsNative
	})
}

// asksMore says whether j has anything that its command, moved by itself, would
// go without: a setting, or a run that is none of the commands under its move.
func asksMore(j config.Job) bool {
	runsMove := slices.ContainsFunc(j.Move, func(typed string) bool { return sameCommand(j.Run, typed) })
	j.Name, j.Run, j.Move = "", "", nil
	return !runsMove || !reflect.ValueOf(j).IsZero()
}

// sameCommand says whether a and b are one command each, with the same words
// and no redirection.
func sameCommand(a, b string) bool {
	x, y := parse(a), parse(b)
	if len(x) != 1 || len(y) != 1 || len(x[0].words) == 0 || len(x[0].redirs)+len(y[0].redirs) > 0 {
		return false
	}
	v, w := x[0].texts(), y[0].texts()
	return config.Program(v[0]) == config.Program(w[0]) && slices.Equal(v[1:], w[1:])
}

// commandText takes the command as a string, or as Codex's argv list.
func commandText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var argv []string
	if json.Unmarshal(raw, &argv) == nil {
		if len(argv) == 3 && shells[filepath.Base(argv[0])] {
			if script, ok := shellScript(argv, 1); ok {
				return script // ["bash", "-lc", "script"]
			}
		}
		// ["ls", "-l a"] isn't ls -l a, nor ["bash", "-e", "ls"] ls.
		words := make([]string, len(argv))
		for i, a := range argv {
			words[i] = shellWord(a)
		}
		return strings.Join(words, " ")
	}
	return ""
}

// projectAt names the project at dir (its repository's folder), reads
// its takt.yml local: patterns and hook: mode, and says whether it is a
// repository with no image, whose portable jobs require MXC. A
// takt.yml Takt can't read allows nothing extra; the check itself goes on.
func projectAt(dir string) (name string, local []string, mode string, noImage bool) {
	if dir == "" {
		return "project", nil, "", false
	}
	cfg, root, err := config.FindAndLoad(dir)
	if root == "" {
		root = dir
	} else if err == nil {
		image, dockerfile := "", ""
		if cfg != nil {
			image, dockerfile = cfg.Image, cfg.Dockerfile
		}
		spec, derr := container.Detect(root, image, dockerfile)
		noImage = spec == nil && derr == nil
	}
	name = filepath.Base(root)
	// A git worktree is named after its repository, not its folder.
	if b, rerr := os.ReadFile(filepath.Join(root, ".git")); rerr == nil {
		if gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: "); ok {
			if i := strings.Index(filepath.ToSlash(gitdir), "/.git/"); i > 0 {
				name = filepath.Base(gitdir[:i])
			}
		}
	}
	if err != nil || cfg == nil {
		return name, nil, "", noImage
	}
	return name, cfg.Local, cfg.Hook, noImage
}

// noImageContext tells the agent that project has no image, what that
// costs, and to create one.
func noImageContext(project string) string {
	return "Takt: " + project + " has no image, so portable jobs require an offline Linux MXC sandbox. " + container.AddImage
}

// inRepository says whether dir is in a git repository.
func inRepository(dir string) bool {
	_, root, _ := config.FindAndLoad(dir)
	return root != ""
}

// Reason is what the agent reads: why the command didn't run, and the
// exact command that runs it through Takt.
func Reason(f *Finding, project string) string {
	if f.Poll {
		return pollReason(f)
	}
	if f.More {
		return moreReason(f, project)
	}
	if f.Job != "" {
		return jobReason(f, project)
	}
	if f.Input {
		return inputReason(f, project)
	}
	var b strings.Builder
	if f.Over != "" {
		b.WriteString("Takt: this starts " + f.Kind + " on " + f.Over + " over ssh, where the scheduler can't see it. ")
		b.WriteString("Run it from your checkout here instead (Takt ships your code, and picks the machine):\n\n")
	} else {
		b.WriteString("Takt: this starts " + f.Kind + " in your session. Builds, tests (one file included), browsers, servers, renders and evals go through Takt, ")
		b.WriteString("since one test file can start a browser or a database per parallel worker. Run it as:\n\n")
	}
	b.WriteString("  " + Suggest(f, project) + "\n\n")
	b.WriteString(leftHint(f) + keepSetting(f) + lackHint(f))
	if f.Over != "" {
		b.WriteString("If it needs something that machine has, ask for it (--feature darwin, cuda, nvenc...); never ssh to build or test. ")
	}
	b.WriteString("If it may run longer than your shell tool's timeout, start it as a background command and wait for its notification, never a sleep loop. ")
	b.WriteString(keepsLocal)
	return b.String()
}

// leftHint names what else the typed line had: whoever runs only the suggestion
// reads an old report next, or ends without the build.
func leftHint(f *Finding) string {
	var left []string
	for _, l := range []struct {
		is   bool
		what string
	}{{f.left.redirection, "the redirection"}, {f.left.pipe, "the pipe"}, {f.left.commands, "the other commands"}} {
		if l.is {
			left = append(left, l.what)
		}
	}
	if len(left) == 0 {
		return ""
	}
	what := left[len(left)-1]
	if len(left) > 1 {
		what = strings.Join(left[:len(left)-1], ", ") + " and " + what
	}
	return "Left out here: " + what + " of your line. Add what you still need. "
}

const keepsLocal = "If this project keeps such a command local on purpose, it lists it under local: in takt.yml."

// keepSetting reminds of the variables that the suggestion passes by name.
func keepSetting(f *Finding) string {
	if len(f.Exported) == 0 {
		return ""
	}
	return "Keep setting " + strings.Join(f.Exported, ", ") + " before takt run, as your command did: --env NAME passes the value from your shell, so it never shows in the line. "
}

// lackHint names what the suggestion says and the job would find empty, or
// find something else for.
func lackHint(f *Finding) string {
	if len(f.Lacks) == 0 {
		return ""
	}
	return "Don't run a line with $" + strings.Join(f.Lacks, ", $") + " in it as it is: the job doesn't get what that stands for in your line or session. Write the value in first. "
}

// jobReason is what the agent reads when the command it typed has a job that
// the hook names and doesn't start in its place.
func jobReason(f *Finding, project string) string {
	why := ""
	switch {
	case f.Bare:
		why = " The hook doesn't start it by itself: it may run without a container or VM around it, with everything the account there can reach."
	case f.Other && f.codex:
		why = " The hook doesn't start it by itself: it may start something else than what you typed."
	}
	return "Takt: this project's takt.yml has the job " + brief(f.Job) + " for this command." + why + " " + startsLine(f) + "If that is what you want, run:\n\n" +
		"  " + Suggest(f, project) + "\n\n" +
		keepSetting(f) + lackHint(f) + hereLine(f, project) + leftHint(f) + keepsLocal
}

// startsLine says what f's job runs, on a line of its own.
func startsLine(f *Finding) string {
	return "What the job starts, " + theirs + "\n\n  " + quoted(f.JobRun) + "\n\n"
}

// hereLine is how to run f's command as typed, in the checkout.
func hereLine(f *Finding, project string) string {
	typed := *f
	typed.Job, typed.Writes = "", false
	return "To run your own command instead, in this checkout, on this machine:\n\n" +
		"  " + strings.Replace(Suggest(&typed, project), "takt run ", "takt run --here ", 1) + "\n\n"
}

// moreReason is what the agent reads when it typed a job's command with more
// words, or gave it input: the job, and both ways to run the command with them.
func moreReason(f *Finding, project string) string {
	whole := *f
	whole.Env, whole.Exported = nil, nil
	added := "something added"
	if f.Input {
		added = "input from a pipe or a redirection"
	}
	return "Takt: this is the command of the project's job " + brief(f.Job) + " with " + added + ", and the job runs without that. " + startsLine(f) + "The whole job is:\n\n" +
		"  " + Suggest(&whole, project) + "\n\n" +
		"To run it with what you added, leave takt.yml as it is: take the command under run: of jobs." + brief(f.Job) + " there, add it, and start it with takt run --, before the -- a flag for each thing the job asks for (--feature for runs-on, --gpu-mem, --env, --artifact). " +
		keepSetting(f) + inputHint(f) + lackHint(f) + ownLine(f, project) + leftHint(f) + keepsLocal
}

// ownLine is how to run f's command with what was added to it, as typed: here,
// or, for a program the hook knows, as the job it is without a takt.yml.
func ownLine(f *Finding, project string) string {
	if !f.heavy {
		return hereLine(f, project)
	}
	typed := *f
	typed.Job = ""
	return "To run your own command as it is, as a job without what the project's one adds:\n\n  " + Suggest(&typed, project) + "\n\n"
}

// inputReason is what the agent reads when a heavy command reads input that a
// job wouldn't get: it would find it empty, and may well call that a success.
func inputReason(f *Finding, project string) string {
	where := "in your session"
	if f.Over != "" {
		where = "on " + f.Over + " over ssh"
	}
	return "Takt: this starts " + f.Kind + " " + where + ", and it reads a pipe or a redirection. A Takt job gets no input from your line, so give it the input together with the command:\n\n" +
		"  " + Suggest(f, project) + "\n\n" +
		leftHint(f) + keepSetting(f) + inputHint(f) + lackHint(f) + keepsLocal
}

// inputHint says what the input of a job can come from.
func inputHint(f *Finding) string {
	if !f.Input {
		return ""
	}
	if strings.Contains(f.Run, inputFile) {
		return inputFile + " stands for a file with that input: write it into the checkout first, where git doesn't ignore it. The job can't make that input itself. "
	}
	return "The job reads its own copy of the checkout, without the files that git ignores or exclude keeps here. "
}

// Rewrite is the agent's command line with its heavy command run as a
// Takt job in place, the rest of the line as it was: its pipes and
// redirections still act here, and its exit code is the job's. A git
// command runs in the checkout so Git can invoke all its own hooks. A job
// that may run without walls, or whose input would get lost, isn't started for
// the agent; nor, in Codex, one that runs another command, since Codex takes a
// new line only together with an allow.
func Rewrite(command string, f *Finding, project string) (string, bool) {
	if f.Poll || f.Over != "" || f.Input || f.Bare || f.Other && f.codex || f.End <= f.Start || f.End > len(command) || f.RunAt < f.Start || f.RunAt > f.End {
		return "", false
	}
	// takt run --from-hook job never falls back to this checkout: what it
	// runs isn't what the agent typed. Neither starts a job when takt.yml
	// changes before its turn (Bound).
	fromHook := kindTyped
	if f.Other {
		fromHook = kindSwapped
	}
	if f.Job != "" {
		fromHook += ":" + f.mark
	}
	line := takeLine(f, project, true, fromHook)
	if f.Job != "" && f.Redirs != "" {
		line += " " + f.Redirs
	}
	return command[:f.RunAt] + line + command[f.End:], true
}

// MovedNotice opens a rewritten line: it tells the agent, on stderr and
// before anything else runs, that its command became a Takt job. The job's
// own first line can't do that when the command's output goes through a
// pipe (| tail holds it back until the end), and a job that first builds
// its project's image prints nothing for minutes: an agent that sees
// nothing takes it for stuck, stops it and runs it again.
func MovedNotice(f *Finding) string {
	say := func(text string) string { return "echo " + shellWord(text) + " >&2; " }
	const rest = "runs the working tree as it is now, uncommitted changes included. Its output and exit code come back here when it ends (a first run may take a few minutes to build the project image). Wait for it, do not stop or rerun it: takt status lists it."
	if f.Job == "" {
		return say("takt: the Takt hook moved this command into a Takt job, which " + rest)
	}
	return say("takt: the Takt hook moved this command into the Takt job "+brief(f.Job)+". What the job starts, "+theirs) +
		say("  "+quoted(f.JobRun)) + say("takt: the job "+rest)
}

// movedContext is the same notice for the agent's context, where the
// harness supports it. What a repository says stands at its end, by itself.
func movedContext(f *Finding) string {
	into, starts := "a Takt job", ""
	if f.Job != "" {
		into, starts = "the Takt job "+brief(f.Job), "\n\n"+strings.TrimSpace(startsLine(f))
	}
	return "Takt: the Takt hook moved your command into " + into + ", which runs on whichever machine has room, on the working tree as it is now, uncommitted changes included. Its output and exit code come back as usual when it ends; output piped through tail or head shows nothing until then, and a first run may spend a few minutes building the project's image. It isn't stuck: wait for it, and don't stop it or run it again. `takt status` lists it, and `takt logs <id>` shows its log so far." + starts
}

// Suggest is the takt run line for f.
func Suggest(f *Finding, project string) string {
	return takeLine(f, project, false, "")
}

// takeLine is the takt run line for f: for the agent to run (Suggest), or
// in place of its command (rewrite), where a cd and the NAME=value in
// front of it on the line have already happened, and fromHook says what
// the job's first line tells.
func takeLine(f *Finding, project string, rewrite bool, fromHook string) string {
	parts := []string{"takt run --name " + dquote(project+": "+f.What)}
	if f.Job != "" {
		parts = []string{"takt run"} // the job has its name, its needs and its command
	}
	switch {
	case f.Dir == "" || (rewrite && f.DirFromCd):
	case f.DirFromCd:
		parts = append(parts, "--cwd "+f.Dir) // as typed after cd: ~ and all
	default:
		parts = append(parts, "--cwd "+shellWord(f.Dir))
	}
	if f.Writes {
		parts = append(parts, "--here")
	}
	for _, name := range f.Exported {
		parts = append(parts, "--env "+name)
	}
	for i, e := range f.Env {
		name, value, _ := strings.Cut(e, "=")
		switch {
		case rewrite:
			parts = append(parts, "--env "+name)
		case len(references(f.envTyped[i])) == 0:
			parts = append(parts, "--env "+shellWord(e))
		case strings.ContainsAny(f.envTyped[i], `"'\\`):
			parts = append(parts, "--env "+f.envTyped[i]) // the shell fills it in
		default:
			parts = append(parts, `--env "`+name+"="+value+`"`)
		}
	}
	// Apple's tools run only on macOS: without the feature, Takt could
	// place the job on Linux, where it fails as if the code were wrong.
	for _, w := range strings.Fields(f.Run) {
		if w == "xcodebuild" || w == "xcrun" {
			parts = append(parts, "--feature darwin")
			break
		}
	}
	if fromHook != "" {
		parts = append(parts, "--from-hook "+fromHook)
	}
	if f.Job != "" {
		return strings.Join(append(parts, f.Job), " ")
	}
	parts = append(parts, "--", strings.TrimSuffix(strings.TrimSpace(f.Run), "&"))
	return strings.TrimSpace(strings.Join(parts, " "))
}

func dquote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`")
	return `"` + r.Replace(s) + `"`
}

func shellWord(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`*?[]{}()<>|&;#~!") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
