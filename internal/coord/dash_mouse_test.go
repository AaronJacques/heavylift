package coord

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// realPage is the dashboard in headless Chromium under real mouse and key
// events. A script's click() begins on no button and has no second click, so
// it can't show what a person's does.
type realPage struct {
	t       *testing.T
	session string
	send    func(method string, params any, session string) (json.RawMessage, error)
}

// realBrowser starts Chromium with its DevTools protocol on a pipe: a JSON
// message, then a zero byte. It returns what opens a page of url.
func realBrowser(t *testing.T) func(t *testing.T, url string, width int) *realPage {
	t.Helper()
	bin := chromium(t)
	theirIn, in, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	out, theirOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "--headless=new", "--disable-gpu", "--no-first-run", "--user-data-dir="+t.TempDir(), "--remote-debugging-pipe", "about:blank")
	cmd.ExtraFiles = []*os.File{theirIn, theirOut}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = theirIn.Close()
	_ = theirOut.Close()
	type answer struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	var mu sync.Mutex
	last, waiting := 0, map[int]chan answer{}
	go func() {
		r := bufio.NewReader(out)
		for {
			raw, err := r.ReadBytes(0)
			if err != nil {
				return
			}
			var a answer
			if json.Unmarshal(raw[:len(raw)-1], &a) != nil {
				continue
			}
			mu.Lock()
			ch := waiting[a.ID]
			delete(waiting, a.ID)
			mu.Unlock()
			if ch != nil {
				ch <- a
			}
		}
	}()
	send := func(method string, params any, session string) (json.RawMessage, error) {
		ch := make(chan answer, 1)
		mu.Lock()
		last++
		waiting[last] = ch
		msg := map[string]any{"id": last, "method": method, "params": params}
		if session != "" {
			msg["sessionId"] = session
		}
		raw, _ := json.Marshal(msg)
		_, err := in.Write(append(raw, 0))
		mu.Unlock()
		if err != nil {
			return nil, err
		}
		select {
		case a := <-ch:
			if a.Error != nil {
				return nil, fmt.Errorf("%s: %s", method, a.Error.Message)
			}
			return a.Result, nil
		case <-time.After(20 * time.Second):
			return nil, fmt.Errorf("%s: no answer", method)
		}
	}
	t.Cleanup(func() {
		// Asked to close, it ends its other processes first. Those of a killed
		// one still wrote to its folder while the test removed that.
		go func() { _, _ = send("Browser.close", map[string]any{}, "") }()
		ended := make(chan struct{})
		go func() { _ = cmd.Wait(); close(ended) }()
		select {
		case <-ended:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-ended
		}
		_ = in.Close()
		_ = out.Close()
	})
	return func(t *testing.T, url string, width int) *realPage {
		t.Helper()
		p := &realPage{t: t, send: send}
		var target struct {
			TargetID  string `json:"targetId"`
			SessionID string `json:"sessionId"`
		}
		// In a window of its own: Chromium answers each mouse move in a tab
		// behind another only after 5 seconds.
		_ = json.Unmarshal(p.call("Target.createTarget", map[string]any{"url": "about:blank", "newWindow": true}), &target)
		id := target.TargetID
		_ = json.Unmarshal(p.call("Target.attachToTarget", map[string]any{"targetId": id, "flatten": true}), &target)
		p.session = target.SessionID
		p.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 1600, "deviceScaleFactor": 1, "mobile": false})
		p.call("Page.navigate", map[string]any{"url": url})
		p.until(`document.readyState === 'complete' && !!lastStatus`)
		return p
	}
}

func (p *realPage) call(method string, params any) json.RawMessage {
	p.t.Helper()
	out, err := p.send(method, params, p.session)
	if err != nil {
		p.t.Fatal(err)
	}
	return out
}

// js is what expr is in the page.
func (p *realPage) js(expr string) any {
	p.t.Helper()
	var out struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	_ = json.Unmarshal(p.call("Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true}), &out)
	if out.ExceptionDetails != nil {
		p.t.Fatalf("%s: %s", expr, out.ExceptionDetails.Exception.Description)
	}
	return out.Result.Value
}

func (p *realPage) until(expr string) {
	p.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if p.js(`(() => { try { return !!(`+expr+`) } catch (e) { return false } })()`) == true {
			return
		}
	}
	p.t.Fatalf("never happened: %s", expr)
}

type point struct{ X, Y float64 }

// at is the middle of the shown element that sel names.
func (p *realPage) at(sel string) point {
	p.t.Helper()
	find := fmt.Sprintf(`[...document.querySelectorAll(%q)].find(e => e.getClientRects().length)`, sel)
	p.until(find)
	at := p.js(`(() => { const el = ` + find + `; el.scrollIntoView({ block: 'nearest' }); const r = el.getBoundingClientRect(); return [r.x + r.width / 2, r.y + r.height / 2]; })()`).([]any)
	return point{at[0].(float64), at[1].(float64)}
}

func (p *realPage) mouse(kind string, at point, count int) {
	p.t.Helper()
	params := map[string]any{"type": kind, "x": at.X, "y": at.Y, "button": "left", "clickCount": count}
	if kind == "mouseMoved" {
		delete(params, "button")
	}
	p.call("Input.dispatchMouseEvent", params)
}

// press is one click there, the second of a double click when count is 2.
func (p *realPage) press(at point, count int) {
	p.t.Helper()
	p.mouse("mouseMoved", at, 0)
	p.mouse("mousePressed", at, count)
	time.Sleep(20 * time.Millisecond)
	p.mouse("mouseReleased", at, count)
}

func (p *realPage) click(sel string) { p.t.Helper(); p.press(p.at(sel), 1) }

func (p *realPage) key(name string, code int) {
	p.t.Helper()
	down := map[string]any{"type": "keyDown", "key": name, "code": name, "windowsVirtualKeyCode": code}
	if name == "Enter" {
		down["text"] = "\r"
	}
	p.call("Input.dispatchKeyEvent", down)
	p.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": name, "code": name, "windowsVirtualKeyCode": code})
}

// busyPC shows win-pc with two jobs, one of them with another attached, next
// to the coordinator, and keeps what the page asks for in calls instead of
// asking the coordinator. show(change) draws a later status.
const busyPC = `(() => {
  const job = (id, more) => Object.assign({ id, kind: 'app: ' + id, machine: 'win-pc', state: 'running', priority: 1, needs: { cores: 1, mem_mb: 512 }, started_at: new Date().toISOString() }, more);
  const st = Object.assign({}, lastStatus, { queued: [], recent: [], running: [job('r1'), job('r2'), job('r3', { attached_to: 'r1' })] });
  st.machines = lastStatus.machines.filter(m => m.name !== 'win-pc').concat({ name: 'win-pc', os: 'windows', online: true, state: 'ready', cores: 16, mem_total_mb: 32768, mem_avail_mb: 20000, power: { wakeable: true, can_suspend: true, mac: 'x' } });
  window.calls = [];
  window.answers = {};
  const real = window.fetch.bind(window);
  window.fetch = (url, opts) => {
    if (url === '/api/status') return Promise.resolve(new Response(JSON.stringify(window.shown)));
    calls.push(url + (opts && opts.body ? ' ' + opts.body : ''));
    const say = Object.entries(answers).find(([path]) => url.includes(path));
    return Promise.resolve(new Response(JSON.stringify(say ? (typeof say[1] === 'function' ? say[1](url) : say[1]) : {})));
  };
  window.pc = () => shown.machines.find(m => m.name === 'win-pc');
  window.show = (change) => { window.shown = JSON.parse(JSON.stringify(window.shown || st)); if (change) change(shown); render(shown); };
  window.asked = (what) => calls.filter(c => c.includes(what)).length;
  // sleeps is /api/sleep as the coordinator answers it: from then on its status says win-pc is asleep.
  window.sleeps = (more) => () => { Object.assign(pc(), { state: 'asleep', asleep_since: new Date().toISOString() }); return Object.assign({ machine: 'win-pc', asleep: true, asleep_since: pc().asleep_since }, more); };
  show();
})()`

func busyDashboard(t *testing.T) string {
	t.Helper()
	c := dashQueue(t)
	if err := c.store.UpsertMachine(model.Machine{Name: "coordinator", Coordinator: true, OS: "linux", Online: true, Cores: 8, MemTotalMB: 16384, MemAvailMB: 12000}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(c.WebHandler())
	t.Cleanup(ts.Close)
	return ts.URL + "/?nosse=1"
}

// A question takes a yes only once it could be read: never from the double
// click that opened it, wherever its button lands, and still from the keyboard.
func TestADoubleClickNeverAnswersTheDashboard(t *testing.T) {
	open, url := realBrowser(t), busyDashboard(t)
	for _, width := range []int{280, 354, 420, 640, 800} {
		for _, q := range []struct {
			what, call string
			steps      []string
		}{
			{"sleep", "/api/sleep", []string{`[data-menu="win-pc"]`, `[data-sleep="win-pc"]`}},
			{"cancel", "/cancel", []string{`[data-job-id="r1"] .jrow-name`, `[data-job-act="cancel"][data-job="r1"]`}},
		} {
			t.Run(fmt.Sprintf("%s at %d", q.what, width), func(t *testing.T) {
				t.Parallel()
				p := open(t, url, width)
				p.js(busyPC)
				p.click(q.steps[0])
				at := p.at(q.steps[1])
				asked := func(want float64, why string) {
					t.Helper()
					time.Sleep(60 * time.Millisecond)
					if got := p.js(`asked('` + q.call + `')`); got != want {
						t.Fatalf("%s: asked %v times, want %v", why, got, want)
					}
				}
				p.press(at, 1)
				time.Sleep(60 * time.Millisecond)
				p.press(at, 2)
				asked(0, "the second click of the double click that opened it")
				yes := p.at(`[data-answer="yes"]`)
				p.press(yes, 1)
				asked(0, "a click before anyone could read it")
				time.Sleep(600 * time.Millisecond)
				yes = p.at(`[data-answer="yes"]`)
				p.press(yes, 2)
				asked(0, "the second click of a slow double click")
				if width != 354 {
					p.press(yes, 1)
				} else {
					p.js(`document.querySelector('[data-answer="yes"]').focus()`)
					p.js(`show(st => { pc().cpu_use_pct = 77; st.running[0].started_at = new Date(Date.now() - 90000).toISOString(); })`)
					p.key("Enter", 13)
				}
				asked(1, "one click, or Enter")
			})
		}
	}
}

// The half second counts from the first frame that shows the question, so not
// while the page stalls or is hidden, or while selected text holds the redraw
// back. Drawing it again adds nothing to it.
func TestADashboardQuestionWaitsUntilItIsSeen(t *testing.T) {
	open, url := realBrowser(t), busyDashboard(t)
	for name, c := range map[string]struct {
		before, after string
		held          bool // the question isn't drawn until after
	}{
		"the page stalls":                 {before: `(() => { const real = ask; ask = (...args) => { real(...args); for (const end = performance.now() + 800; performance.now() < end;); }; })()`},
		"asked while hidden":              {before: `hide()`, after: `back()`},
		"hidden right after it was drawn": {after: `(hide(), new Promise(r => setTimeout(r, 900)).then(back))`},
		"held back by selected text":      {before: `getSelection().selectAllChildren(document.querySelector('[data-job-id="r1"] .jrow-name'))`, after: `(getSelection().removeAllRanges(), show())`, held: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := open(t, url, 900)
			p.js(busyPC)
			// A hidden page as Chromium has it: no frame is drawn.
			p.js(`(() => {
			  const frame = window.requestAnimationFrame, held = [];
			  const turn = (away) => { Object.defineProperty(document, 'hidden', { configurable: true, value: away }); document.dispatchEvent(new Event('visibilitychange')); };
			  window.hide = () => { window.requestAnimationFrame = f => held.push(f); turn(true); };
			  window.back = () => { window.requestAnimationFrame = frame; turn(false); held.splice(0).forEach(f => frame(f)); window.opened = performance.now(); };
			  let open = false;
			  window.opened = window.clicked = 0;
			  new MutationObserver(() => { const was = open; open = !!document.querySelector('[data-answer="yes"]'); if (open && !was) opened = performance.now(); }).observe(document.body, { childList: true, subtree: true });
			  addEventListener('click', () => { clicked = performance.now(); }, true);
			})()`)
			p.click(`[data-job-id="r1"] .jrow-name`)
			cancel := `[data-job-act="cancel"][data-job="r1"]`
			p.click(cancel)
			yes := p.at(`[data-answer="yes"]`)
			p.click(`[data-answer="no"]`)
			p.at(cancel)
			if c.before != "" {
				p.js(c.before)
			}
			p.click(cancel)
			if !c.held {
				p.at(`[data-answer="yes"]`)
			}
			if c.after != "" {
				if c.before != "" {
					time.Sleep(900 * time.Millisecond)
				}
				if c.held && p.js(`asking.size === 1 && !document.querySelector('[data-answer="yes"]')`) != true {
					t.Fatal("the selected text didn't hold the question back")
				}
				p.js(c.after)
			}
			p.press(yes, 1)
			if ms, _ := p.js(`clicked - opened`).(float64); ms < 0 || ms >= 500 {
				t.Fatalf("the click came %.0f ms after the question, too late to show that it waits", ms)
			}
			time.Sleep(60 * time.Millisecond)
			if got := p.js(`asked('/cancel')`); got != 0.0 {
				t.Fatal("answered as soon as it appeared")
			}
			for i := range 8 {
				p.js(fmt.Sprintf(`show(st => { st.running[0].started_at = new Date(Date.now() - %d).toISOString(); })`, 90000*(i+1)))
				time.Sleep(100 * time.Millisecond)
			}
			p.press(p.at(`[data-answer="yes"]`), 1)
			time.Sleep(60 * time.Millisecond)
			if got := p.js(`asked('/cancel')`); got != 1.0 {
				t.Errorf("one click after that asked %v times", got)
			}
		})
	}
}

// Someone who clicks the answer too early and goes on clicking gets through.
// Someone who goes on clicking where they opened the question doesn't.
func TestClickingOnAnswersTheDashboard(t *testing.T) {
	open, url := realBrowser(t), busyDashboard(t)
	for name, c := range map[string]struct {
		first int           // the click count of the first click on the answer
		every time.Duration // between the clicks
		want  float64
	}{
		"on the answer":           {1, 250 * time.Millisecond, 1},
		"on the answer, slowly":   {1, 400 * time.Millisecond, 1},
		"from opening it, onward": {2, 250 * time.Millisecond, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := open(t, url, 900)
			p.js(busyPC)
			p.click(`[data-job-id="r2"] .jrow-name`)
			p.click(`[data-job-act="cancel"][data-job="r2"]`)
			time.Sleep(100 * time.Millisecond)
			at := p.at(`[data-answer="yes"]`)
			for n := range 6 {
				p.press(at, c.first+n)
				if p.js(`!!document.querySelector('[data-answer="yes"]')`) != true {
					break
				}
				time.Sleep(c.every)
			}
			if got := p.js(`asked('/cancel')`); got != c.want {
				t.Errorf("asked %v times, want %v", got, c.want)
			}
		})
	}
}

// What a click does shows at once, not with the next live update, and an
// update never takes the button from under it.
func TestTheDashboardAnswersAClickAtOnce(t *testing.T) {
	open, url := realBrowser(t), busyDashboard(t)
	p := open(t, url, 900)
	p.js(busyPC)
	p.js(`answers['/log'] = { offset: 0, next: 4, size: 4, state: 'done', text: 'one\n' }`)
	p.click(`[data-job-id="r1"] .jrow-name`)
	at := p.at(`[data-job-act="log"][data-job="r1"]`)
	p.js(`(() => { const draw = render; window.draws = 0; render = (st) => { draws++; draw(st); }; window.at0 = 0;
	  addEventListener('click', () => { window.at0 = performance.now(); }, true);
	  new MutationObserver(() => { if (at0 && !window.shownAt && document.querySelector('.jlog')) window.shownAt = performance.now(); }).observe(document.body, { childList: true, subtree: true }); })()`)
	p.mouse("mouseMoved", at, 0)
	p.mouse("mousePressed", at, 1)
	p.js(`(window.held = document.querySelector('[data-job-act="log"][data-job="r1"]'), show(st => { st.running[0].started_at = new Date(Date.now() - 90000).toISOString(); }))`)
	if p.js(`held.isConnected`) != true {
		t.Error("an update replaced the pressed button")
	}
	// On a busy page the next press begins before the release was handled.
	p.js(`['pointerup', 'pointerdown'].forEach(k => held.dispatchEvent(new PointerEvent(k, { bubbles: true })))`)
	time.Sleep(50 * time.Millisecond)
	p.js(`show(st => { st.running[0].started_at = new Date(Date.now() - 180000).toISOString(); })`)
	if p.js(`held.isConnected`) != true {
		t.Error("the release before took the next press's button")
	}
	p.mouse("mouseReleased", at, 1)
	time.Sleep(200 * time.Millisecond)
	if ms, _ := p.js(`window.shownAt ? shownAt - at0 : -1`).(float64); ms < 0 || ms > 150 {
		t.Errorf("the log showed %.0f ms after the click", ms)
	}
	if got := p.js(`document.querySelector('[data-job-act="log"][data-job="r1"]').getAttribute('aria-pressed')`); got != "true" {
		t.Errorf("the Log button is pressed: %v", got)
	}
}

// A press holds updates back only while it can still become a click, and never
// for good: the page may not hear how it ended.
func TestAPressNeverStopsTheDashboard(t *testing.T) {
	open, url := realBrowser(t), busyDashboard(t)
	for name, c := range map[string]struct {
		button string
		modify int // 2 is Ctrl
		end    string
		after  time.Duration
	}{
		"the right button":      {button: "right"},
		"the middle button":     {button: "middle"},
		"Ctrl, a Mac's menu":    {button: "left", modify: 2},
		"a menu opened":         {button: "left", end: `held.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true }))`},
		"another window's turn": {button: "left", end: `window.dispatchEvent(new FocusEvent('blur'))`},
		"no word of its end":    {button: "left", after: 9 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := open(t, url, 900)
			p.js(busyPC)
			p.click(`[data-job-id="r1"] .jrow-name`)
			at := p.at(`[data-job-act="log"][data-job="r1"]`)
			p.mouse("mouseMoved", at, 0)
			p.js(`(window.held = document.querySelector('[data-job-act="log"][data-job="r1"]'), document.querySelector('[data-job-act="cancel"][data-job="r1"]').focus())`)
			p.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": at.X, "y": at.Y, "button": c.button, "modifiers": c.modify, "clickCount": 1})
			update := `show(st => { st.running[0].started_at = new Date(Date.now() - 90000).toISOString(); })`
			if c.end != "" || c.after != 0 {
				p.js(update)
				time.Sleep(c.after)
				if p.js(`held.isConnected`) != true {
					t.Fatal("an update replaced the pressed button")
				}
				if c.end != "" {
					p.js(c.end)
				}
			} else {
				p.js(update)
			}
			// No other update comes: it draws the last one by itself.
			p.until(`!held.isConnected`)
			p.js(`(window.held = document.querySelector('[data-job-act="log"][data-job="r1"]'), show(st => { st.running[0].started_at = new Date(Date.now() - 180000).toISOString(); }))`)
			if p.js(`held.isConnected`) != false {
				t.Error("the update after that wasn't drawn")
			}
		})
	}
}

// The space bar clicks once it is let go, on the button it was pressed on.
func TestAnUpdateNeverTakesTheSpaceBarsButton(t *testing.T) {
	open, url := realBrowser(t), busyDashboard(t)
	p := open(t, url, 900)
	p.js(busyPC)
	p.js(`answers['/log'] = { offset: 0, next: 4, size: 4, state: 'done', text: 'one\n' }`)
	p.click(`[data-job-id="r1"] .jrow-name`)
	p.js(`(window.held = document.querySelector('[data-job-act="log"][data-job="r1"]'), held.focus())`)
	space := map[string]any{"type": "keyDown", "key": " ", "code": "Space", "text": " ", "windowsVirtualKeyCode": 32}
	p.call("Input.dispatchKeyEvent", space)
	space["autoRepeat"] = true
	p.call("Input.dispatchKeyEvent", space)
	p.js(`show(st => { st.running[0].started_at = new Date(Date.now() - 90000).toISOString(); })`)
	if p.js(`held.isConnected`) != true {
		t.Error("an update replaced the pressed button")
	}
	p.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": " ", "code": "Space", "windowsVirtualKeyCode": 32})
	p.until(`!held.isConnected && document.querySelector('[data-job-act="log"][data-job="r1"]').getAttribute('aria-pressed') === 'true'`)
}

// Who uses the keyboard keeps their place when an update redraws the rows.
func TestTheDashboardKeepsTheKeyboardsPlace(t *testing.T) {
	open, url := realBrowser(t), busyDashboard(t)
	p := open(t, url, 900)
	p.js(busyPC)
	p.js(`answers['/log'] = { offset: 0, next: 4, size: 4, state: 'done', text: 'one\n' }`)
	p.click(`[data-job-id="r1"] .jrow-name`)
	for i, sel := range []string{`[data-job-act="cancel"][data-job="r1"]`, `.jlog-text`} {
		if i == 1 {
			p.click(`[data-job-act="log"][data-job="r1"]`)
			p.until(`!!document.querySelector('.jlog-text').textContent`)
		}
		p.js(`(window.row = document.querySelector('[data-job-id="r1"]'), document.querySelector('` + sel + `').focus())`)
		p.js(fmt.Sprintf(`show(st => { st.running[1].kind = 'app: renamed %d'; })`, i))
		if got := p.js(`row.isConnected + ' ' + document.activeElement.matches('` + sel + `')`); got != "false true" {
			t.Errorf("%s: the old row is there and the focus stayed: %v", sel, got)
		}
	}
}

// "win-pc is asleep" ends with the sleep it is about, whether or not a status
// ever showed win-pc offline, or awake.
func TestTheDashboardForgetsASleepThatIsOver(t *testing.T) {
	open, url := realBrowser(t), busyDashboard(t)
	for name, c := range map[string]struct{ during, after string }{
		"its link dropped":           {`pc().online = false`, `pc().online = true; pc().state = 'jobs off'; delete pc().asleep_since`},
		"its link stayed up":         {``, `pc().state = 'jobs off'; pc().asleep_since = '0001-01-01T00:00:00Z'`},
		"it runs jobs again":         {``, `pc().state = 'ready'; delete pc().asleep_since; delete pc().paused_since`},
		"it went offline meanwhile":  {`pc().online = false`, `pc().state = 'offline'; delete pc().asleep_since`},
		"it sleeps again, unwatched": {`pc().online = false`, `pc().asleep_since = new Date(Date.now() + 3600000).toISOString()`},
		"it left the fleet":          {``, `st.machines = st.machines.filter(m => m.name !== 'win-pc')`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := open(t, url, 900)
			p.js(busyPC)
			p.js(`answers['/api/sleep'] = sleeps({ requeued: 2, jobs_off: true })`)
			p.click(`[data-menu="win-pc"]`)
			p.click(`[data-sleep="win-pc"]`)
			time.Sleep(600 * time.Millisecond)
			p.click(`[data-answer="yes"]`)
			note := `(said.get('m:win-pc') || { text: '' }).text`
			p.until(`document.querySelector('.lane[data-machine="win-pc"] .note-slot').innerText.includes('win-pc is asleep. 2 jobs went back to the queue. Run jobs here is off.')`)
			time.Sleep(100 * time.Millisecond)
			p.js(`show(st => { st.running = []; pc().paused_since = new Date().toISOString(); })`)
			p.js(`show(st => { ` + c.during + ` })`)
			if got, _ := p.js(note).(string); !strings.Contains(got, "is asleep") {
				t.Errorf("asleep, it says %q", got)
			}
			p.js(`show(st => { ` + c.after + ` })`)
			if got := p.js(note); got != "" {
				t.Errorf("once that is over, it says %q", got)
			}
		})
	}
}

// A status from before the sleep can arrive after the answer to it.
func TestAStatusFromBeforeASleepDoesNotEndIt(t *testing.T) {
	open, url := realBrowser(t), busyDashboard(t)
	p := open(t, url, 900)
	p.js(busyPC)
	p.js(`(() => {
	  const ask = window.fetch;
	  window.fetch = (path, opts) => path === '/api/status' ? new Promise(done => { window.answer = () => done(ask(path)); }) : ask(path, opts);
	  window.before = JSON.parse(JSON.stringify(shown));
	  answers['/api/sleep'] = sleeps({ requeued: 2, jobs_off: true });
	  document.querySelector('[data-menu="win-pc"]').click();
	  document.querySelector('[data-sleep="win-pc"]').click();
	})()`)
	time.Sleep(600 * time.Millisecond)
	p.click(`[data-answer="yes"]`)
	p.until(`said.has('m:win-pc') && !!window.answer`)
	p.js(`render(before)`)
	if p.js(`said.has('m:win-pc')`) != true {
		t.Error("a status from before the sleep ended it")
	}
	p.js(`(answer(), new Promise(r => setTimeout(r, 100)))`)
	p.js(`render(before)`)
	if p.js(`said.has('m:win-pc')`) != false {
		t.Error("it says asleep still, awake again")
	}
}

// With the coordinator itself behind the page: what a sleep did names the
// --here job it ended. win-pc then goes on answering, so the coordinator takes
// the sleep back, and with it goes what the page said, though win-pc was
// online all along.
func TestTheDashboardFollowsASleepOnTheCoordinator(t *testing.T) {
	setFor(t, &NotAsleepAfter, 4*time.Second)
	pc := newSleepyPC(t, nil)
	here, err := pc.c.Submit(hereDeploy())
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, pc.f, 2)
	jobIn(t, pc.c, here.ID, model.StateRunning, 20*time.Second)
	ts := httptest.NewServer(pc.c.WebHandler())
	t.Cleanup(ts.Close)
	p := realBrowser(t)(t, ts.URL, 900)
	p.js(`(() => { const draw = render; window.offline = 0; render = (st) => { if (!st.machines.find(m => m.name === 'win-pc').online) offline++; draw(st); }; })()`)
	p.click(`[data-menu="win-pc"]`)
	p.click(`[data-sleep="win-pc"]`)
	time.Sleep(600 * time.Millisecond)
	p.click(`[data-answer="yes"]`)
	note := `document.querySelector('.lane[data-machine="win-pc"] .note-slot').innerText`
	p.until(note + `.includes("win-pc is asleep. 1 job went back to the queue. ` + EndedWords([]string{here.ID}) + `. Run jobs here is off.")`)
	waitFor(t, "the coordinator to take the sleep back", 20*time.Second, func() bool { return !pc.machine().Asleep() })
	p.until(note + `.trim() === ""`)
	if n := p.js(`offline`); n != 0.0 {
		t.Errorf("win-pc was offline in %v statuses: this shows nothing", n)
	}
}

// A --here job would run a second time from the queue, so it ends: the
// question says so before, and the answer names it.
func TestTheDashboardNamesTheHereJobsThatEnd(t *testing.T) {
	open, url := realBrowser(t), busyDashboard(t)
	p := open(t, url, 900)
	p.js(busyPC)
	p.js(`show(st => { st.running[1].here = true; })`)
	note := `document.querySelector('.lane[data-machine="win-pc"] .note-slot').innerText`
	p.js(`answers['/api/sleep'] = sleeps({ requeued: 1, ended: ['r2'], jobs_off: true })`)
	p.click(`[data-menu="win-pc"]`)
	if got, _ := p.js(`document.querySelector('.lane[data-machine="win-pc"] .menu-slot').innerText`).(string); !strings.Contains(got, "to run elsewhere. --here jobs end") {
		t.Errorf("the menu says %q", got)
	}
	p.click(`[data-sleep="win-pc"]`)
	if got, _ := p.js(note).(string); !strings.Contains(got, "1 running job goes back to the queue and starts over. 1 --here job ends and doesn't run again by itself. Run jobs here stays off") {
		t.Errorf("before it sleeps it says %q", got)
	}
	time.Sleep(600 * time.Millisecond)
	p.click(`[data-answer="yes"]`)
	p.until(note + `.includes("win-pc is asleep. 1 job went back to the queue. ` + EndedWords([]string{"r2"}) + `. Run jobs here is off.")`)
	p.js(`answers['/api/pause'] = { machine: 'win-pc', paused_since: new Date().toISOString(), requeued: 0, ended: ['r1', 'r2'] }`)
	p.js(`document.querySelector('.lane[data-machine="win-pc"] .m-menu') || document.querySelector('[data-menu="win-pc"]').click()`)
	p.click(`[data-pause="win-pc"]`)
	p.until(note + `.trim().startsWith("` + EndedWords([]string{"r1", "r2"}) + `.")`)
	if got := p.js(`stopsSay([{ here: true }, { here: true }])`); got != "2 --here jobs end and don't run again by themselves." {
		t.Error(got)
	}
}

func TestTheDashboardsLogAndRows(t *testing.T) {
	open, url := realBrowser(t), busyDashboard(t)
	p := open(t, url, 900)
	p.js(busyPC)
	// Jobs that share the run are named before it is cancelled.
	for id, want := range map[string]string{
		"r1": "Cancel app: r1? It runs on win-pc and stops now. 1 other job shares its run and starts over: r3.",
		"r2": "Cancel app: r2? It runs on win-pc and stops now.",
		"r3": "Cancel app: r3? It shares the run of job r1, which goes on.",
	} {
		if got := p.js(`cancelQuestion(shown.running.find(j => j.id === '` + id + `'))`); got != want {
			t.Errorf("%s: %v", id, got)
		}
	}
	p.js(`show(st => { st.queued = [{ id: 'q1', kind: 'app: q1', state: 'queued', priority: 1, needs: {} }, ...['q2', 'q3'].map(id => ({ id, kind: 'app: q1', state: 'queued', priority: 1, needs: {}, attached_to: 'q1' }))]; st.recent = [st.queued[0], Object.assign({}, st.queued[0], { id: 'f1', state: 'failed', exit_code: 3 })]; })`)
	if got := p.js(`cancelQuestion(shown.queued[0])`); got != "Cancel app: q1? It leaves the queue. 2 other jobs share its place and stay: q2, q3." {
		t.Error(got)
	}
	// A job that waits has no exit code yet.
	p.js(`(logFilterState = 'all', show())`)
	row := func(id string) string {
		s, _ := p.js(`document.querySelector('#log-list [data-job-id="` + id + `"]').textContent`).(string)
		return s
	}
	if strings.Contains(row("q1"), "exit") || !strings.Contains(row("f1"), "exit 3") {
		t.Errorf("%q, %q", row("q1"), row("f1"))
	}
	// A log far behind is read from its end, with a pause between reads, and
	// not while lines of it are marked.
	p.js(`(() => {
	  const born = Date.now(), line = 'x'.repeat(127) + '\n';
	  answers['/log'] = (url) => {
	    const size = Math.floor((Date.now() - born + 1000) * 900 / 128) * 128, at = url.includes('offset') ? Number(url.split('=')[1]) : Math.max(0, size - 65536);
	    const text = line.repeat(Math.min(65536, size - at) / 128);
	    return { offset: at, next: at + text.length, size, state: 'running', text };
	  };
	})()`)
	p.click(`[data-job-id="r2"] .jrow-name`)
	p.click(`[data-job-act="log"][data-job="r2"]`)
	time.Sleep(4500 * time.Millisecond)
	if n, _ := p.js(`asked('/log')`).(float64); n < 3 || n > 7 {
		t.Errorf("%v reads in 4.5 seconds: %v", n, p.js(`calls`))
	}
	p.js(`(getSelection().setBaseAndExtent(logView.text.firstChild, 0, logView.text.firstChild, 20), window.before = asked('/log'))`)
	time.Sleep(2600 * time.Millisecond)
	if got := p.js(`[String(getSelection()).length, asked('/log') - before]`); fmt.Sprint(got) != "[20 0]" {
		t.Errorf("marked and read: %v", got)
	}
}

// What a log is behind by, up to what is shown of it, comes in parts of
// 64 KB, with a pause between the reads.
func TestTheDashboardPausesBetweenTheReadsOfALog(t *testing.T) {
	open, url := realBrowser(t), busyDashboard(t)
	p := open(t, url, 900)
	p.js(busyPC)
	p.js(`(() => {
	  const line = 'x'.repeat(127) + '\n';
	  let size = 128;
	  window.reads = [];
	  answers['/log'] = (url) => {
	    const at = url.includes('offset') ? Number(url.split('=')[1]) : 0, all = size, text = line.repeat(Math.min(65536, all - at) / 128);
	    reads.push([at, performance.now()]);
	    size = 128 * 1601; // 200 KB come at once after the first read
	    return { offset: at, next: at + text.length, size: all, state: 'running', text };
	  };
	})()`)
	p.click(`[data-job-id="r2"] .jrow-name`)
	p.click(`[data-job-act="log"][data-job="r2"]`)
	p.until(`reads.length > 4`)
	if got := p.js(`reads.slice(0, 5).map(r => r[0]).join(' ')`); got != "0 128 65664 131200 196736" {
		t.Errorf("read from %v", got)
	}
	if got, _ := p.js(`Math.min(...[2, 3, 4].map(i => reads[i][1] - reads[i - 1][1]))`).(float64); got < 240 {
		t.Errorf("only %.0f ms between two reads", got)
	}
}
