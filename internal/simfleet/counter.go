package simfleet

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// countScript is a job that says in a file what it does: "start", a "beat"
// every fifth of a second, and "end". One start and one end mean the job ran
// exactly once, and no new beat after a cancel means it really stopped.
//
//	sh count.sh <file> <beats> [<exit code>]
const countScript = `#!/bin/sh
say() { echo "$1 ${TAKT_JOB_ID:-none} $$ $(date +%s)" >>"$file"; }
file=$1 beats=$2 i=0
say start
while [ "$i" -lt "$beats" ]; do
  i=$((i + 1))
  say beat
  echo "beat $i"
  sleep 0.2
done
say end
exit "${3:-0}"
`

// Counter is what a counting job did, over all its runs.
type Counter struct {
	Starts, Ends, Beats int
	Jobs                []string // the id of each start's job
	PIDs                []int    // each start's process
	LastBeat            time.Time
}

// readCounter reads the file a counting job writes; none yet is all zero.
func readCounter(path string) (Counter, error) {
	var c Counter
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	for l := range strings.Lines(string(data)) {
		f := strings.Fields(l)
		if len(f) != 4 || !strings.HasSuffix(l, "\n") {
			continue // cut short by a power cut, or still being written
		}
		switch f[0] {
		case "start":
			pid, _ := strconv.Atoi(f[2])
			c.Starts++
			c.Jobs, c.PIDs = append(c.Jobs, f[1]), append(c.PIDs, pid)
		case "beat":
			sec, _ := strconv.ParseInt(f[3], 10, 64)
			c.Beats++
			c.LastBeat = time.Unix(sec, 0)
		case "end":
			c.Ends++
		}
	}
	return c, nil
}
