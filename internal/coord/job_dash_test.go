package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// dashCall sends a request to the dashboard, as its own page on this machine
// does unless change says otherwise.
func dashCall(c *Coordinator, method, path, body string, change func(*http.Request)) (int, map[string]any) {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr, r.Host = "127.0.0.1:5000", "127.0.0.1:7742"
	r.Header.Set("X-Takt", "1")
	if change != nil {
		change(r)
	}
	w := httptest.NewRecorder()
	c.WebHandler().ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// dashQueue is a coordinator with jobA, jobB and jobC queued, jobA with a log.
func dashQueue(t *testing.T) *Coordinator {
	t.Helper()
	dir := t.TempDir()
	c, err := New(Config{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	log := filepath.Join(dir, "a.log")
	if err := os.WriteFile(log, []byte("one\n<img src=x onerror=\"document.title='run'\">\nstep 2 of 9"), 0o600); err != nil {
		t.Fatal(err)
	}
	queueUp(t, c, model.Job{ID: jobA, Kind: "app: a", LogPath: log}, model.Job{ID: jobB, Kind: "app: b"}, model.Job{ID: jobC, Kind: "app: c"})
	return c
}

// A job's log can hold anything a command printed, and its buttons change the
// fleet: another machine, another site and a request without the dashboard's
// header get neither.
func TestOnlyThisMachinesDashboardManagesJobs(t *testing.T) {
	c := dashQueue(t)
	for _, call := range []struct{ method, path, body string }{
		{"GET", "/api/jobs/" + jobA + "/log", ""},
		{"GET", "/api/jobs/" + jobA + "/log?offset=0", ""},
		{"POST", "/api/jobs/" + jobB + "/move", `{"direction":"up","past":"` + jobA + `"}`},
		{"POST", "/api/jobs/" + jobA + "/cancel", `{}`},
		{"POST", "/api/sleep", `{"machine":"win-pc","requeue":true}`},
		{"POST", "/api/fallback", `{"machine":"win-pc","on":true}`},
	} {
		for what, change := range map[string]func(*http.Request){
			"without X-Takt":        func(r *http.Request) { r.Header.Del("X-Takt") },
			"from another site":     func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
			"under another name":    func(r *http.Request) { r.Host = "evil.example:7742" },
			"from another machine":  func(r *http.Request) { r.RemoteAddr = "192.0.2.20:5000" },
			"with an empty address": func(r *http.Request) { r.RemoteAddr = "" },
		} {
			if code, out := dashCall(c, call.method, call.path, call.body, change); code != http.StatusForbidden || out["text"] != nil {
				t.Errorf("%s %s %s: %d %v, want 403", call.method, call.path, what, code, out)
			}
		}
	}
	if got := shownQueue(t, c); !reflect.DeepEqual(got, []string{jobA, jobB, jobC}) {
		t.Errorf("the queue is %v after refused requests", got)
	}
}

func TestTheDashboardsJobButtons(t *testing.T) {
	c := dashQueue(t)
	log := "/api/jobs/" + jobA + "/log"
	code, out := dashCall(c, "GET", log, "", nil)
	if text, _ := out["text"].(string); code != 200 || !strings.HasPrefix(text, "one\n<img src=x") || out["open"] != "step 2 of 9" {
		t.Errorf("the log: %d %v", code, out)
	}
	if code, out := dashCall(c, "GET", log+"?offset=4", "", nil); code != 200 || out["offset"] != 4.0 || strings.HasPrefix(out["text"].(string), "one") {
		t.Errorf("the log from 4: %d %v", code, out)
	}
	move := func(id, way, past string) (int, any) {
		code, out := dashCall(c, "POST", "/api/jobs/"+id+"/move", `{"direction":"`+way+`","past":"`+past+`"}`, nil)
		return code, out["error"]
	}
	if code, why := move(jobC, "up", jobB); code != 200 {
		t.Errorf("moving c up past b: %d %v", code, why)
	}
	if got := shownQueue(t, c); !reflect.DeepEqual(got, []string{jobA, jobC, jobB}) {
		t.Errorf("the queue is %v, want c before b", got)
	}
	// The page showed an older queue: nothing moves, and it hears why.
	if code, why := move(jobA, "down", jobB); code != http.StatusConflict || !strings.Contains(why.(string), "the queue changed") {
		t.Errorf("moving past a job that isn't next: %d %v", code, why)
	}
	if code, out := dashCall(c, "POST", "/api/jobs/"+jobB+"/cancel", `{}`, nil); code != 200 {
		t.Errorf("cancelling b: %d %v", code, out)
	}
	if j, _, _ := c.store.GetJob(jobB); j.State != model.StateCancelled {
		t.Errorf("b is %s, want cancelled", j.State)
	}
	for _, bad := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", log + "?offset=-1", "", 400},
		{"GET", log + "?offset=x", "", 400},
		{"GET", "/api/jobs/" + jobE + "/log", "", 404},
		{"POST", "/api/jobs/" + jobE + "/cancel", `{}`, 404},
		{"POST", "/api/jobs/" + jobE + "/move", `{"direction":"up","past":"` + jobA + `"}`, 404},
		{"POST", "/api/jobs/" + jobA + "/move", `{"direction":"up"}`, 400},
		{"POST", "/api/jobs/" + jobA + "/move", `{"direction":"first","past":"` + jobC + `"}`, 400},
	} {
		if code, out := dashCall(c, bad.method, bad.path, bad.body, nil); code != bad.want || out["error"] == nil {
			t.Errorf("%s %s %s: %d %v, want %d and why", bad.method, bad.path, bad.body, code, out, bad.want)
		}
	}
}

func TestTheDashboardPutsABusyMachineToSleep(t *testing.T) {
	p := newSleepyPC(t, nil)
	if code, out := dashCall(p.c, "POST", "/api/sleep", `{"machine":"win-pc"}`, nil); code != http.StatusConflict || out["error"] == nil {
		t.Errorf("without requeue: %d %v, want a refusal", code, out)
	}
	code, out := dashCall(p.c, "POST", "/api/sleep", `{"machine":"win-pc","requeue":true}`, nil)
	if code != 200 || out["asleep"] != true || out["requeued"] != 1.0 || out["jobs_off"] != true {
		t.Errorf("with requeue: %d %v", code, out)
	}
}

// The page can name the --here jobs that ended only when the coordinator
// answers with them, whichever button stopped them.
func TestTheDashboardIsToldWhichHereJobsEnded(t *testing.T) {
	for path, body := range map[string]string{"/api/sleep": `{"machine":"win-pc","requeue":true}`, "/api/pause": `{"machine":"win-pc"}`} {
		t.Run(path, func(t *testing.T) {
			p := newSleepyPC(t, nil)
			here, err := p.c.Submit(hereDeploy())
			if err != nil {
				t.Fatal(err)
			}
			startedTimes(t, p.f, 2)
			jobIn(t, p.c, here.ID, model.StateRunning, 20*time.Second)
			code, out := dashCall(p.c, "POST", path, body, nil)
			if code != 200 || out["requeued"] != 1.0 || fmt.Sprint(out["ended"]) != "["+here.ID+"]" {
				t.Errorf("%d %v, want the --here job %s ended and the other one requeued", code, out, here.ID)
			}
		})
	}
}

func TestTheDashboardSaysWhyASleepFailed(t *testing.T) {
	p := newSleepyPC(t, errors.New("access denied"))
	code, out := dashCall(p.c, "POST", "/api/sleep", `{"machine":"win-pc","requeue":true}`, nil)
	if why, _ := out["error"].(string); code != http.StatusConflict || !strings.Contains(why, "access denied") || !strings.Contains(why, "Run jobs here off") {
		t.Errorf("%d %v", code, out)
	}
}

func TestTheDashboardSetsAFallbackMachine(t *testing.T) {
	c := dashQueue(t)
	for _, m := range []model.Machine{{Name: "laptop", OS: "darwin"}, {Name: "rented", OS: "linux", CommandPower: true}} {
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
	}
	for _, on := range []bool{true, false} {
		body := fmt.Sprintf(`{"machine":"laptop","on":%v}`, on)
		if code, out := dashCall(c, "POST", "/api/fallback", body, nil); code != 200 || out["fallback"] != on {
			t.Errorf("%s: %d %v", body, code, out)
		}
		if m, _, _ := c.store.GetMachine("laptop"); m.Fallback != on {
			t.Errorf("fallback is %v, want %v", m.Fallback, on)
		}
	}
	if code, _ := dashCall(c, "POST", "/api/fallback", `{"machine":"laptop"}`, nil); code != http.StatusBadRequest {
		t.Errorf("neither on nor off: %d", code)
	}
}

// TestDashboardManagesJobs clicks a job's and a machine's buttons in headless
// Chromium: the log is read only once asked for, and shown as text with the
// line the job is in the middle of; a move goes past the job shown next to
// it; cancelling and a sleep under jobs ask first, in the coordinator's
// words; and what takes long, fails or stays held says so on the page.
func TestDashboardManagesJobs(t *testing.T) {
	chromeBin := chromium(t)
	c := dashQueue(t)
	_ = c.store.UpsertMachine(model.Machine{Name: "coordinator", Coordinator: true, OS: "linux", Online: true, Cores: 8, MemTotalMB: 16384, MemAvailMB: 12000})
	mux := http.NewServeMux()
	mux.HandleFunc("/jobs-check", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0"><iframe id="f" src="/?nosse=1" style="width:1000px;height:1400px;border:0"></iframe><script>
const done = (res) => { const el = document.createElement('pre'); el.id = 'jobs-result'; el.textContent = JSON.stringify(res); document.body.appendChild(el); };
document.getElementById('f').addEventListener('load', () => setTimeout(() => run().catch(e => done({ error: String(e && e.stack || e) })), 450));
const sleep = (ms) => new Promise(r => setTimeout(r, ms));
async function run() {
  const [A, B, C] = ['` + jobA + `', '` + jobB + `', '` + jobC + `'];
  const fw = document.getElementById('f').contentWindow, fd = fw.document, realFetch = fw.fetch.bind(fw);
  // The virtual clock runs ahead of the frames, which a question waits for.
  fw.requestAnimationFrame = (f) => fw.setTimeout(f, 16);
  const calls = [];
  let answer = null; // for a call the coordinator isn't asked
  fw.fetch = (url, opts) => {
    if (url !== '/api/status') calls.push(url + (opts && opts.body ? ' ' + opts.body : ''));
    return answer && opts && opts.body ? answer : realFetch(url, opts);
  };
  const reply = (status, body) => sleep(300).then(() => new Response(JSON.stringify(body), { status }));
  const row = (id) => fd.querySelector('#q-list [data-job-id="' + id + '"]');
  const btn = (id, act) => row(id).querySelector('[data-job-act="' + act + '"]');
  const answerBtn = (at, yes) => at.querySelector('[data-answer="' + yes + '"]');
  const res = {};
  row(A).click();
  res.edges = ['up', 'down'].map(w => !!btn(A, w));
  res.unread = calls.length === 0;
  btn(A, 'log').click();
  await sleep(300);
  const log = () => row(A).querySelector('.jlog-text');
  res.log = log() && log().textContent;
  res.logTags = log() && log().querySelectorAll('img').length;
  res.logCalls = calls.splice(0);
  fw.render(JSON.parse(JSON.stringify(await (await realFetch('/api/status')).json())));
  res.logStays = !!log();
  btn(A, 'down').click();
  await sleep(300);
  res.moved = calls.splice(0).filter(c => c.includes('/move'));
  res.order = [...fd.querySelectorAll('#q-list [data-job-id]')].map(e => e.dataset.jobId);
  row(C).click();
  btn(C, 'cancel').click();
  res.cancelAsks = row(C).querySelector('.note-say').textContent;
  answerBtn(row(C), 'no').click();
  await sleep(50);
  res.kept = !row(C).querySelector('.note-say') && !calls.some(c => c.includes('/cancel'));
  btn(C, 'cancel').click();
  await sleep(600); // no question takes a yes before it could be read
  answerBtn(row(C), 'yes').click();
  await sleep(300);
  res.cancelled = !row(C);

  // win-pc, busy, with laptop standing in.
  const st = await (await realFetch('/api/status')).json();
  const pc = { name: 'win-pc', os: 'windows', online: true, state: 'ready', cores: 16, mem_total_mb: 32768, mem_avail_mb: 20000, power: { wakeable: true, can_suspend: true, mac: 'x' }, stand_ins: ['laptop'] };
  const job = (id, more) => Object.assign({ id, kind: 'app: ' + id, machine: 'win-pc', state: 'running', priority: 1, needs: { cores: 1, mem_mb: 512 } }, more);
  const show = (pcMore, running, more) => { const s = Object.assign({}, st, { machines: st.machines.concat(Object.assign({}, pc, pcMore)), running, queued: [] }, more); fw.fetch = ((f) => (url, opts) => url === '/api/status' ? Promise.resolve(new Response(JSON.stringify(s))) : f(url, opts))(fw.fetch); fw.render(s); };
  const lane = () => fd.querySelector('.lane[data-machine="win-pc"]');
  const note = () => { const n = lane().querySelector('.note-slot .note-say'); return n ? n.textContent : ''; };
  const press = (what) => lane().querySelector('[data-' + what + '="win-pc"]').click();
  show({}, [job('r1'), job('r2'), job('r3', { attached_to: 'r1' })]);
  press('menu');
  press('sleep');
  res.sleepAsks = note();
  await sleep(600);
  answer = reply(409, { error: "win-pc didn't end r1 within 30 seconds. win-pc stays awake, with Run jobs here off" });
  calls.length = 0;
  answerBtn(lane(), 'yes').click();
  await sleep(100);
  res.sleeping = note().replace(/[0-9]+s$/, 'Ns');
  press('menu'); // the answer, a click beside the menu, closed it
  res.sleepingOff = lane().querySelector('[data-sleep]').disabled;
  await sleep(500);
  res.sleepFailed = note();
  res.sleepCall = calls.splice(0);
  answer = reply(200, { machine: 'win-pc', paused_since: new Date().toISOString(), requeued: 1, held: ['r2'] });
  press('pause');
  await sleep(600);
  res.held = note();
  show({ paused_since: new Date().toISOString(), online: false, state: 'jobs off' }, [job('r2')], { link_problem: 'address in use', web_problem: 'port taken' });
  res.offWords = lane().querySelector('.menu-slot .mm-why').textContent.replace(/since [0-9]+:[0-9]+/, 'since T');
  res.problems = [...fd.querySelectorAll('#problems div')].map(d => d.textContent);
  show({}, [job('r4', { place_note: 'on the fallback machine laptop: win-pc is offline since 14:02' })], { recent: [job('d1', { state: 'done', artifacts_missing: 'the link broke' })] });
  const fields = (id) => Object.fromEntries([...fd.querySelectorAll('[data-job-id="' + id + '"] dt')].map(d => [d.textContent, d.nextElementSibling.textContent]));
  res.placed = fields('r4').Placed;
  res.artifacts = fields('d1').Artifacts;
  const warn = fd.querySelector('#log-list [data-job-id="d1"] .log-warn');
  res.artifactsRow = warn.offsetWidth > 100 && warn.textContent; // seen, too, on a row nobody opened
  answer = reply(200, { machine: 'win-pc', fallback: true });
  calls.length = 0;
  show({ docker: { gpu_caps: ['cuda'] } }, []);
  if (!lane().querySelector('.m-menu')) press('menu');
  press('fallback');
  await sleep(500);
  res.fallback = [calls.find(c => c.includes('/api/fallback')), lane().querySelector('[data-fallback]').getAttribute('aria-pressed')];
  lane().querySelector('[data-stats]').click();
  res.role = lane().querySelector('.fleet-figures').textContent;
  show({ command_power: true }, []);
  res.overflow = !lane().querySelector('[data-fallback]');
  done(res);
}
</script></body></html>`))
	})
	mux.Handle("/", c.WebHandler())
	ts := httptest.NewServer(mux)
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, chromeBin, "--headless=new", "--disable-gpu", "--window-size=1100,1500",
		"--virtual-time-budget=9000", "--dump-dom", ts.URL+"/jobs-check").Output()
	if err != nil {
		t.Fatalf("chromium: %v", err)
	}
	_, rest, ok := strings.Cut(string(out), `<pre id="jobs-result">`)
	if !ok {
		t.Fatal("no result")
	}
	rest, _, _ = strings.Cut(rest, `</pre>`)
	var got map[string]any
	if err := json.Unmarshal([]byte(strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&").Replace(rest)), &got); err != nil {
		t.Fatalf("%v in %q", err, rest)
	}
	for key, want := range map[string]any{
		"error":  nil,
		"edges":  []any{false, true},
		"unread": true,
		"log":    "one\n<img src=x onerror=\"document.title='run'\">\nstep 2 of 9", "logTags": 0.0,
		"logCalls":     []any{"/api/jobs/" + jobA + "/log", "/api/jobs/" + jobA + "/log?offset=47"},
		"logStays":     true,
		"moved":        []any{"/api/jobs/" + jobA + `/move {"direction":"down","past":"` + jobB + `"}`},
		"order":        []any{jobB, jobA, jobC},
		"cancelAsks":   "Cancel app: c? It leaves the queue.",
		"kept":         true,
		"cancelled":    true,
		"sleepAsks":    "Put win-pc to sleep? 2 running jobs go back to the queue and start over. Run jobs here stays off until you turn it on. " + model.StandInWords([]string{"laptop"}),
		"sleeping":     "Putting win-pc to sleep… Ns",
		"sleepingOff":  true,
		"sleepFailed":  "win-pc didn't end r1 within 30 seconds. win-pc stays awake, with Run jobs here off",
		"sleepCall":    []any{`/api/sleep {"machine":"win-pc","requeue":true}`},
		"held":         "1 job went back to the queue. Takt can't reach win-pc, and 1 job may still run there, so Takt doesn't start it twice. Cancel it to give it up: r2",
		"offWords":     "Off since T: Takt starts nothing here, but can't reach it, and 1 job may still run there",
		"placed":       "on the fallback machine laptop: win-pc is offline since 14:02",
		"artifacts":    "didn't come back: the link broke",
		"fallback":     []any{`/api/fallback {"machine":"win-pc","on":true}`, "true"},
		"role":         "Fallback worker · containers: cuda",
		"overflow":     true,
		"artifactsRow": "its artifacts didn't come back",
	} {
		if !reflect.DeepEqual(got[key], want) {
			t.Errorf("%s: %v\nwant %v", key, got[key], want)
		}
	}
	var problems []any
	for _, p := range (model.StatusSummary{LinkProblem: "address in use", WebProblem: "port taken"}).Problems() {
		problems = append(problems, p)
	}
	if len(problems) != 2 || !reflect.DeepEqual(got["problems"], problems) {
		t.Errorf("problems: %v, want those of takt status %v", got["problems"], problems)
	}
}
