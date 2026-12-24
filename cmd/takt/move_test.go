package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/coord"
)

// answering runs a coordinator that answers as handler does, and returns its
// state directory.
func answering(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	stateDir := shortStateDir(t)
	sock := coord.SocketPath(stateDir)
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return stateDir
}

// takt move takes --past anywhere, sends it along, and passes a refusal on.
func TestMoveCommand(t *testing.T) {
	stateDir := answering(t, func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		switch {
		case r.URL.Path != "/jobs/b/move":
			http.Error(w, "404 page not found", 404)
		case in["past"] == "gone":
			http.Error(w, "the queue changed, look again: job gone isn't next to job b that way", 409)
		default:
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "b", "direction": in["direction"], "past": "a" + in["past"]})
		}
	})
	for _, tc := range []struct {
		args string
		code int
		want string
	}{
		{"b up", 0, "takt: b is now ahead of a in the queue\n"},
		{"b down --past 1", 0, "takt: b is now behind a1 in the queue\n"},
		{"--past 1 b up", 0, "takt: b is now ahead of a1 in the queue\n"},
		{"b --past=1 up", 0, "takt: b is now ahead of a1 in the queue\n"},
		{"b up --past gone", 1, "takt: the queue changed, look again"},
		{"old up", 1, "The coordinator and its workers update together"},
		{"b", exitUsage, "give the job's ID, then up or down"},
		{"b first", exitUsage, "give the job's ID, then up or down"},
		{"b up a", exitUsage, "give the job's ID, then up or down"},
		{"b up --before a", exitUsage, "there's no option --before"},
	} {
		out, errOut, code := runTakt(t, stateDir, append([]string{"move"}, strings.Fields(tc.args)...)...)
		if code != tc.code || !strings.Contains(out+errOut, tc.want) {
			t.Errorf("takt move %s: exit %d\n%s%s", tc.args, code, out, errOut)
		}
	}
}

// takt sleep --requeue and takt wake --no-wait ask the coordinator for just
// that, and say what became of the jobs. An older coordinator, which knows
// neither, answers as it always did.
func TestSleepAndWakeCommands(t *testing.T) {
	stateDir := answering(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch asked := r.URL.RequestURI() + " " + string(body); asked {
		case `/machines/win-pc/sleep {"requeue":true}`:
			_, _ = io.WriteString(w, `{"asleep":"win-pc","requeued":2,"jobs_off":true}`)
		case `/machines/gpu-pc/sleep {"requeue":true}`:
			_, _ = io.WriteString(w, `{"asleep":"gpu-pc","requeued":1,"jobs_off":true,"stand_ins":["laptop"]}`)
		case `/machines/gpu-pc/sleep `:
			_, _ = io.WriteString(w, `{"asleep":"gpu-pc","stand_ins":["laptop","mac"]}`)
		case `/machines/laptop/sleep {"requeue":true}`:
			_, _ = io.WriteString(w, `{"asleep":"laptop","requeued":1,"ended":["job-1","job-2"],"jobs_off":true}`)
		case `/machines/win-pc/sleep `, `/machines/old-pc/sleep {"requeue":true}`:
			_, _ = io.WriteString(w, `{"asleep":"win-pc"}`)
		case `/machines/win-pc/wake?wait=0 `:
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"waking":"win-pc"}`)
		case `/machines/win-pc/wake `, `/machines/old-pc/wake?wait=0 `:
			_, _ = io.WriteString(w, `{"awake":"win-pc","took_sec":9}`)
		default:
			http.Error(w, "unexpected: "+asked, 500)
		}
	})
	for _, tc := range []struct {
		args string
		code int
		want string
	}{
		{"sleep win-pc", 0, "takt: win-pc is going to sleep. takt wake win-pc brings it back.\n"},
		{"sleep win-pc --requeue", 0, "takt: win-pc is going to sleep. The 2 jobs it ran went back to the queue. Run jobs here is off there now. takt wake win-pc brings it back, and takt machine set win-pc --jobs on lets it run jobs again.\n"},
		{"sleep gpu-pc --requeue", 0, "takt: gpu-pc is going to sleep. The job it ran went back to the queue. Run jobs here is off there now. Takt doesn't wake it for jobs then, so it counts as away, and laptop, the fallback machine, may take its jobs that use no GPU. takt wake gpu-pc brings it back, and takt machine set gpu-pc --jobs on lets it run jobs again.\n"},
		{"sleep laptop --requeue", 0, "takt: laptop is going to sleep. The job it ran went back to the queue. 2 --here jobs were ended, and don't run again by themselves (job-1, job-2). Run jobs here is off there now. takt wake laptop brings it back, and takt machine set laptop --jobs on lets it run jobs again.\n"},
		{"sleep gpu-pc", 0, "takt: gpu-pc is going to sleep. Takt doesn't wake it for jobs then, so it counts as away, and laptop and mac, the fallback machines, may take its jobs that use no GPU. takt wake gpu-pc brings it back.\n"},
		{"sleep --requeue old-pc", 0, "takt: old-pc is going to sleep. takt wake old-pc brings it back.\n"},
		{"wake win-pc", 0, "takt: waking win-pc…\ntakt: win-pc is awake (9s)\n"},
		{"wake win-pc --no-wait", 0, "takt: waking win-pc; takt status shows when it is back\n"},
		{"wake --no-wait old-pc", 0, "takt: old-pc is awake\n"},
		{"sleep", exitUsage, "takt sleep: name the machine to put to sleep"},
		{"sleep win-pc --now", exitUsage, "there's no option --now"},
		{"wake win-pc laptop", exitUsage, "takt wake: name the machine to wake"},
	} {
		out, errOut, code := runTakt(t, stateDir, strings.Fields(tc.args)...)
		if code != tc.code || code == 0 && out != tc.want || !strings.Contains(out+errOut, tc.want) {
			t.Errorf("takt %s: exit %d\n%s%s", tc.args, code, out, errOut)
		}
	}
}
