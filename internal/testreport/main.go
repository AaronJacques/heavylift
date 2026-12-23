// Command testreport reads what go test -json writes, from one run or more,
// prints what go test prints without it, and then how many tests were
// skipped and why: a test that never runs on this computer isn't a test that
// passed. It judges nothing: script/check takes go test's own exit code.
package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
)

func main() {
	if err := report(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "testreport:", err)
		os.Exit(1)
	}
}

// event is one of test2json's (go doc test2json).
type event struct{ Action, Package, Test, Output string }

type test struct{ pkg, name string }

func report(in io.Reader, out io.Writer) error {
	said := map[test]string{} // by tests that haven't ended
	skipped := map[string]int{}
	lines := bufio.NewReader(in)
	for {
		line, err := lines.ReadString('\n')
		var e event
		if json.Unmarshal([]byte(line), &e) != nil || e.Action == "" {
			fmt.Fprint(out, line) // go's own words
		} else {
			t := test{e.Package, e.Test}
			switch {
			case e.Action == "build-output" || e.Action == "output" && e.Test == "" && e.Output != "PASS\n":
				fmt.Fprint(out, e.Output)
			case e.Action == "output" && e.Test != "" && !strings.HasPrefix(e.Output, "=== "):
				said[t] += e.Output
			case e.Action == "fail" && e.Test == "":
				// What a panic or the time limit cut short never ends.
				for _, cut := range slices.SortedFunc(maps.Keys(said), func(a, b test) int { return cmp.Compare(a.name, b.name) }) {
					if cut.pkg == e.Package {
						fmt.Fprint(out, said[cut])
						delete(said, cut)
					}
				}
			case e.Action == "fail":
				fmt.Fprint(out, said[t])
				delete(said, t)
			case e.Action == "skip" && e.Test != "":
				skipped[reason(said[t])]++
				delete(said, t)
			case e.Action == "pass":
				delete(said, t)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	return summary(out, skipped)
}

// logged is a line a test logged, with where.
var logged = regexp.MustCompile(`^\s*[^\s:]+\.go:\d+: `)

// reason is why a test was skipped: the last it logged.
func reason(said string) string {
	why := ""
	for l := range strings.Lines(said) {
		if at := logged.FindString(l); at != "" {
			why = strings.TrimSpace(l[len(at):])
		} else if why != "" && !strings.HasPrefix(strings.TrimSpace(l), "--- SKIP") {
			why += " " + strings.TrimSpace(l)
		}
	}
	return cmp.Or(why, "no reason given")
}

func summary(out io.Writer, skipped map[string]int) error {
	all := 0
	for _, n := range skipped {
		all += n
	}
	if all == 0 {
		_, err := fmt.Fprintln(out, "no test was skipped")
		return err
	}
	fmt.Fprintf(out, "%d skipped here, so nothing checked what they test:\n", all)
	for _, why := range slices.SortedFunc(maps.Keys(skipped), func(a, b string) int {
		return cmp.Or(cmp.Compare(skipped[b], skipped[a]), cmp.Compare(a, b))
	}) {
		if _, err := fmt.Fprintf(out, "%5d  %s\n", skipped[why], why); err != nil {
			return err
		}
	}
	return nil
}
