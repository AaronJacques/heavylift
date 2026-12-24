package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"takt.now/takt/internal/config"
	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

func runData(stateDir string, args []string) {
	sub := ""
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "push":
		runDataPush(stateDir, args)
	case "status":
		runDataStatus(stateDir, args)
	default:
		fatal(usageErr("data", "say push or status"))
	}
}

type dataPushOptions struct {
	verify  *bool
	machine *string
}

func defineDataPushFlags(fs *flag.FlagSet) *dataPushOptions {
	return &dataPushOptions{
		verify:  fs.Bool("verify", false, "Read every file, here and on the machine, and send again what is damaged"),
		machine: fs.String("machine", "", "Send them to this machine, not the one a job would go to now"),
	}
}

// runDataPush sends data folders without a job.
func runDataPush(stateDir string, args []string) {
	fs := newFlags("data push")
	o := defineDataPushFlags(fs)
	parseFlags("data push", fs, args)
	if fs.NArg() > 1 {
		fatal(usageErr("data push", "name one job of takt.yml, or none for all"))
	}
	cwd, err := os.Getwd()
	if err != nil {
		fatal(err)
	}
	cfg, _, err := config.FindAndLoad(cwd)
	if err != nil {
		fatal(err)
	}
	jobs, err := dataJobs(cfg, cwd, fs.Arg(0))
	if err != nil {
		fatal(err)
	}
	client := coord.NewClient(stateDir)
	opts := dataOptions()
	opts.Alone, opts.Verify = true, *o.verify
	for _, j := range jobs {
		j.PinMachine = *o.machine
		if len(jobs) > 1 {
			fmt.Fprintf(os.Stderr, "takt: the data folders of the job %s\n", j.NamedJob)
		}
		if err := untilCtrlC(func(ctx context.Context) error {
			return client.PushData(coord.WithDataOptions(ctx, opts), &j)
		}, "No job was submitted."); err != nil {
			fatal(err)
		}
	}
}

// dataJobs are the jobs whose data folders to send: the one called name, or
// all of cfg, those that send the same to the same place once.
func dataJobs(cfg *config.Config, cwd, name string) ([]model.Job, error) {
	names := cfg.JobNames()
	if name != "" {
		if _, ok := cfg.Job(name); !ok {
			known := "it has no jobs"
			if len(names) > 0 {
				known = "it has " + strings.Join(names, ", ")
			}
			return nil, notFoundError{msg: fmt.Sprintf("%s is not a job in this project's takt.yml (%s)", name, known)}
		}
		if len(cfg.DataFor(name)) == 0 {
			return nil, fmt.Errorf("takt.yml gives the job %s no data folder: name one with data", name)
		}
		names = []string{name}
	}
	var jobs []model.Job
	seen := map[string]bool{}
	add := func(j model.Job) {
		j.Needs.Features, _ = model.CanonicalFeatures(j.Needs.Features)
		key := fmt.Sprint(cfg.DataFor(j.NamedJob), j.Needs.Features, j.Needs.GPUMemMB, j.Isolation)
		if !seen[key] {
			seen[key] = true
			jobs = append(jobs, j)
		}
	}
	for _, name := range names {
		if len(cfg.DataFor(name)) == 0 {
			continue
		}
		named, _ := cfg.Job(name)
		j := model.Job{WorkDir: cwd, Project: coord.ProjectOf(cwd), RequestedBy: requester()}
		named.Apply(&j)
		add(j)
	}
	if len(names) == 0 && len(cfg.DataFor("")) > 0 {
		// Only commands use them: where a plain one would go.
		add(model.Job{Command: "true", WorkDir: cwd, Project: coord.ProjectOf(cwd), RequestedBy: requester()})
	}
	if len(jobs) == 0 {
		return nil, errors.New("this project's takt.yml declares no data folder: name one with data")
	}
	return jobs, nil
}

// machineData is what a machine has, as takt data status --json prints it.
type machineData struct {
	Machine string              `json:"machine"`
	Online  bool                `json:"online"`
	Data    []model.DataHolding `json:"data"`
}

func runDataStatus(stateDir string, args []string) {
	fs := newFlags("data status")
	asJSON := defineJSONFlag(fs)
	parseFlags("data status", fs, args)
	noArgs("data status", fs.Args())
	machines, err := coord.NewClient(stateDir).Machines(context.Background())
	if err != nil {
		fatal(err)
	}
	if *asJSON {
		all := []machineData{}
		for _, m := range machines {
			all = append(all, machineData{m.Name, m.Online, append([]model.DataHolding{}, m.Data...)})
		}
		printJSON(all)
		return
	}
	writeDataStatus(os.Stdout, machines, time.Now())
}

func writeDataStatus(w io.Writer, machines []model.Machine, now time.Time) {
	none := true
	for _, m := range machines {
		if len(m.Data) == 0 {
			continue
		}
		none = false
		state := ""
		if !m.Online {
			state = " (away; as last seen)"
		}
		fmt.Fprintf(w, "%s%s\n", displayMachineName(m), state)
		data := slices.Clone(m.Data)
		slices.SortStableFunc(data, func(a, b model.DataHolding) int {
			return cmp.Or(cmp.Compare(a.Label, b.Label), cmp.Compare(a.Side, b.Side), b.LastUsed.Compare(a.LastUsed))
		})
		t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, d := range data {
			var says []string
			if m.OS == "windows" {
				says = append(says, map[string]string{model.DataInVM: "for container jobs", model.DataOnHost: "for jobs on Windows itself"}[d.Side])
			}
			if d.Seeded {
				says = append(says, "takes no room beside the folder itself")
			}
			fmt.Fprintf(t, "  %s\t%s\t%d files\t%s\tused %s\t%s\n", cmp.Or(d.Label, "a data folder"), d.ID[:min(12, len(d.ID))], d.Files, model.DataSize(d.Bytes), sinceWords(d.LastUsed, now), strings.Join(says, ", "))
		}
		_ = t.Flush()
	}
	if none {
		fmt.Fprintln(w, "No machine has a data folder. takt run sends those takt.yml declares, and so does takt data push.")
	}
}

// sinceWords is how long at is ago, for people.
func sinceWords(at, now time.Time) string {
	switch d := now.Sub(at); {
	case at.IsZero():
		return "at an unknown time"
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours())/24)
	}
}
