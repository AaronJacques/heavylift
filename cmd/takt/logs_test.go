package main

import "testing"

// takt logs takes its flags before or after the job id.
func TestParseLogsArgs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want logsArgs
	}{
		{[]string{"j1"}, logsArgs{id: "j1"}},
		{[]string{"j1", "-f"}, logsArgs{id: "j1", follow: true}},
		{[]string{"--follow", "j1"}, logsArgs{id: "j1", follow: true}},
		{[]string{"j1", "--until", "Listening on"}, logsArgs{id: "j1", until: "Listening on"}},
		{[]string{"--until=ready", "j1", "-f"}, logsArgs{id: "j1", until: "ready", follow: true}},
	} {
		got, err := parseLogsArgs(tc.args)
		if err != nil || got != tc.want {
			t.Errorf("%q: %+v %v", tc.args, got, err)
		}
	}
	for _, bad := range [][]string{nil, {"j1", "--until"}, {"j1", "--tail"}, {"j1", "j2"}} {
		if _, err := parseLogsArgs(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// One part of the log as JSON goes with no other way to read it.
func TestParseLogsPart(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		offset int64 // negative: none
	}{
		{[]string{"j1", "--json"}, -1},
		{[]string{"--json", "j1", "--offset", "0"}, 0},
		{[]string{"j1", "--offset=65536", "--json"}, 65536},
	} {
		got, err := parseLogsArgs(tc.args)
		if err != nil || got.id != "j1" || !got.part || (got.offset == nil) != (tc.offset < 0) || got.offset != nil && *got.offset != tc.offset {
			t.Errorf("%q: %+v %v", tc.args, got, err)
		}
	}
	for _, bad := range [][]string{{"j1", "--offset", "5"}, {"j1", "--json", "--offset"}, {"j1", "--json", "--offset", "-5"}, {"j1", "--json", "--offset=x"},
		{"j1", "--json", "-f"}, {"j1", "--json", "--until", "x"}, {"--json"}} {
		if _, err := parseLogsArgs(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}
