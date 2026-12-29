// The Orca panel itself (src/panel.ts) in headless Chromium, with real mouse
// and key events and a stand-in for Orca behind orca.plugin.request. Skipped
// without a chromium or google-chrome on the PATH. Run with:
//   node --test extensions/orca/panel.test.mjs
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { accessSync, constants } from "node:fs";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { createServer } from "node:http";
import { stripTypeScriptTypes } from "node:module";
import { tmpdir } from "node:os";
import { delimiter, extname, join, normalize } from "node:path";
import { after, before, describe, test } from "node:test";
import { fileURLToPath } from "node:url";
import { allowed } from "./src/logic.ts";

const onPath = name => (process.env.PATH || "").split(delimiter).map(dir => join(dir, name)).find(file => {
  try { accessSync(file, constants.X_OK); return true; } catch { return false; }
});
const chrome = ["chromium", "google-chrome", "chromium-browser"].map(onPath).find(Boolean);
const skip = chrome ? false : "headless chromium not installed";
const wait = ms => new Promise(resolve => setTimeout(resolve, ms));

const plugin = fileURLToPath(new URL(".", import.meta.url));
const types = { ".html": "text/html", ".css": "text/css", ".svg": "image/svg+xml", ".ts": "text/javascript" };
let server, browser, profile;
const takts = []; // what answers each open panel

// Chromium's DevTools protocol over a pipe: one JSON message, then a zero byte.
let send;
before(async () => {
  if (skip) return;
  server = createServer(async (req, res) => {
    if (req.url.startsWith("/takt?")) {
      let body = "";
      for await (const part of req) body += part;
      res.end(JSON.stringify(await takts[Number(req.url.slice(6))](JSON.parse(body))));
      return;
    }
    const file = join(plugin, normalize(new URL(req.url, "http://x").pathname));
    let text = await readFile(file, extname(file) === ".svg" ? null : "utf8").catch(() => null);
    if (text === null) { res.writeHead(404).end(); return; }
    if (file.endsWith(".ts")) text = stripTypeScriptTypes(text);
    if (file.endsWith(".html")) text = text.replace("<link", `<script>
      window.orca = { plugin: { request: (name, input) => fetch("/takt" + location.search, { method: "POST", body: JSON.stringify({ name, ...input }) }).then(r => r.json()) } };
      // When the last question came up, and the last click.
      let open = false, opened = 0, clicked = 0;
      new MutationObserver(() => { const was = open; open = !!document.querySelector(".confirm"); if (open && !was) opened = performance.now(); }).observe(document, { childList: true, subtree: true });
      addEventListener("click", () => { clicked = performance.now(); }, true);
    </script><link`);
    res.writeHead(200, { "Content-Type": types[extname(file)] || "application/octet-stream" }).end(text);
  });
  await new Promise(resolve => server.listen(0, "127.0.0.1", resolve));
  profile = await mkdtemp(join(tmpdir(), "takt-panel-test-"));
  browser = spawn(chrome, ["--headless=new", "--disable-gpu", "--no-first-run", "--user-data-dir=" + profile, "--remote-debugging-pipe", "about:blank"],
    { stdio: ["ignore", "ignore", "ignore", "pipe", "pipe"] });
  const [, , , into, from] = browser.stdio, waiting = new Map();
  let last = 0, rest = "";
  from.setEncoding("utf8").on("data", chunk => {
    const messages = (rest + chunk).split("\0");
    rest = messages.pop();
    for (const text of messages) {
      const message = JSON.parse(text), call = waiting.get(message.id);
      if (!call) continue;
      waiting.delete(message.id);
      if (message.error) call.reject(new Error(message.error.message));
      else call.resolve(message.result);
    }
  });
  send = (method, params = {}, sessionId) => new Promise((resolve, reject) => {
    waiting.set(++last, { resolve, reject });
    into.write(JSON.stringify({ id: last, method, params, sessionId }) + "\0");
  });
});
after(async () => {
  if (skip) return;
  const gone = new Promise(resolve => browser.once("exit", resolve));
  browser.kill();
  await gone;
  server.closeAllConnections();
  server.close();
  await rm(profile, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
});

const A = "20260101-000000-0000000a", B = "20260101-000000-0000000b", C = "20260101-000000-0000000c", D = "20260101-000000-0000000d";
const host = more => ({ os: "Windows", online: true, busy: 40, free: 20000, keep_cores: 2, keep_mem: 2048, sleep_after: 600, ...more });
function fleetOf(more = {}) {
  return {
    view: "fleet", admin: true, panel_actions: true, job_actions: true, rows: [
      { kind: "machine", title: "coordinator", badge: "ready", highlight: true, group: 0, cores: 8, total_mb: 16384, host: host({ os: "Linux", coordinator: true }) },
      { kind: "machine", title: "win-pc", badge: "ready", highlight: true, group: 0, cores: 16, total_mb: 32768,
        host: host({ requeue: true, sleep_ask: "1 running job goes back.", jobs_off_ask: "1 running job goes back." }) },
      { kind: "machine", title: "laptop", badge: "Asleep", group: 2, cores: 8, total_mb: 16384, host: host({ os: "macOS", online: false, can_wake: true }) },
      { kind: "job", id: A, title: "build", badge: "running", priority: "P1", machine: "win-pc", cpu: 2, memory: 1024, ask: "It runs on win-pc and stops now.", job: { cores: 2, memory: 1024 } },
      { kind: "queue", id: B, title: "lint", badge: "queued", priority: "P1", down: C, ask: "It leaves the queue.", job: { cores: 1, memory: 512 } },
      { kind: "queue", id: C, title: "docs", badge: "queued", priority: "P1", up: B, ask: "It leaves the queue.", job: { cores: 1, memory: 512 } },
    ],
    log: [
      { kind: "recent", id: D, title: "tests", badge: "done", priority: "P1", machine: "win-pc", at: 1e12, job: { cores: 1, memory: 512 } },
      { kind: "event", id: "7", title: "win-pc · image", detail: "The download failed", badge: "failed", retryable: true, machine: "win-pc", at: 1e12 },
    ], ...more,
  };
}
const accountsOf = () => ({
  view: "accounts", permissions: [{ id: "codex", name: "Codex", skip: false, supported: true }], rows: [
    { provider: "claude", account: "work", name: "work", title: "Claude Code", subtitle: "work", highlight: true, auto: false, impact: "New sessions use it." },
    { provider: "claude", account: "home", name: "home", title: "Claude Code", subtitle: "home", switch: true, impact: "New sessions use it." },
  ],
});

// A panel with its own fleet. answers has what takt prints by its first word,
// and ran is every command but the refreshes.
async function open(t, { width = 354, height = 1400, fleet = fleetOf(), accounts = accountsOf(), answers = {}, dark = false } = {}) {
  const calls = [];
  const panel = takts.push(async ({ name, args, argv }) => {
    if (name !== "takt") { calls.push({ args: [name, ...argv], at: Date.now() }); return { opened: true }; }
    assert.ok(allowed(args), "the worker refuses " + JSON.stringify(args));
    calls.push({ args, at: Date.now() });
    if (args[0] === "panel" && args[1] === "--json") return { code: 0, stdout: JSON.stringify(args[2] === "fleet" ? fleet : accounts), stderr: "" };
    const answer = answers[args[0]];
    return { code: 0, stdout: "", stderr: "", ...(typeof answer === "function" ? await answer(args) : answer) };
  }) - 1;
  // In a window of its own: Chrome hides a tab behind another, and a click
  // there comes only after 5 seconds.
  const { targetId } = await send("Target.createTarget", { url: "about:blank", newWindow: true });
  const { sessionId } = await send("Target.attachToTarget", { targetId, flatten: true });
  t.after(() => send("Target.closeTarget", { targetId }));
  const call = (method, params) => send(method, params, sessionId);
  await call("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: 1, mobile: false });
  await call("Page.navigate", { url: `http://127.0.0.1:${server.address().port}/src/panel.html?${panel}` });
  const js = async expression => {
    const { result, exceptionDetails } = await call("Runtime.evaluate", { expression, returnByValue: true, awaitPromise: true });
    if (exceptionDetails) throw new Error(exceptionDetails.exception?.description || exceptionDetails.text);
    return result.value;
  };
  const until = async (expression, what = expression) => {
    for (let tries = 0; tries < 100; tries++) {
      if (await js(expression).catch(() => false)) return;
      await wait(50);
    }
    assert.fail("never happened: " + what);
  };
  const sel = id => `document.querySelector('[data-id="${id}"]')`;
  const page = {
    js, until, call, calls, fleet, answers,
    ran: () => calls.map(c => c.args.join(" ")).filter(c => !c.startsWith("panel --json")),
    move: at => call("Input.dispatchMouseEvent", { ...at, type: "mouseMoved" }),
    // The middle of a control, by its data-id or a selector.
    at: async id => {
      const find = /^[.[]/.test(id) ? `document.querySelector(${JSON.stringify(id)})` : sel(id);
      await until(`!!${find}`, id);
      const at = await js(`(() => { const el = ${find}; el.scrollIntoView({ block: "nearest" }); const r = el.getBoundingClientRect(); return [r.x + r.width / 2, r.y + r.height / 2]; })()`);
      return { x: at[0], y: at[1] };
    },
    has: id => js(`!!${sel(id)}`),
    text: find => js(`document.querySelector(${JSON.stringify(find)})?.innerText ?? null`),
    // One press and release there. count is 2 for the second of a double click.
    press: async (at, count = 1, held = 20) => {
      const mouse = { ...at, button: "left", clickCount: count };
      await call("Input.dispatchMouseEvent", { ...at, type: "mouseMoved" });
      await call("Input.dispatchMouseEvent", { ...mouse, type: "mousePressed" });
      await wait(held);
      await call("Input.dispatchMouseEvent", { ...mouse, type: "mouseReleased" });
      await wait(30);
    },
    click: async id => page.press(await page.at(id)),
    // A click that came late shows nothing about the wait before it. What an
    // early one ran is known by the end of this.
    early: async what => {
      await wait(100);
      const ms = Math.round(await js("clicked - opened"));
      assert.ok(ms >= 0 && ms < 500, `${what}: the click came ${ms} ms after the question, too late to show that it waits`);
    },
    key: async (key, code) => {
      for (const type of ["keyDown", "keyUp"]) await call("Input.dispatchKeyEvent", { type, key, code: key, windowsVirtualKeyCode: code, ...(key === "Enter" && type === "keyDown" ? { text: "\r" } : {}) });
      await wait(30);
    },
  };
  await until("!!document.querySelector('.lane, .account')", "the panel shows its rows");
  if (dark) await js("document.documentElement.classList.add('dark')");
  return page;
}

// Every question the panel asks: what opens it, and the command its answer runs.
const fleetQuestions = [
  ["cancelling a job", [`job:${A}`, `cancel-${A}`], `cancel ${A}`],
  ["turning jobs off", ["settings-win-pc", "jobs"], "machine set win-pc --jobs off"],
  ["sleeping", ["settings-win-pc", "sleep"], "sleep win-pc --requeue"],
  ["the fallback switch", ["settings-win-pc", "fallback"], "machine set win-pc --fallback on"],
  ["a value's reset", ["settings-win-pc", "interactive-cores-reset"], "machine set win-pc --interactive-cores default"],
  ["moving a machine", ["settings-win-pc", "up"], "panel up win-pc"],
  ["waking", ["hover:stats-laptop", "wake-laptop"], "wake laptop --no-wait"],
  ["retrying an event", ["filter-Failed", "retry-7"], "panel retry 7"],
];
const accountQuestions = [
  ["switching accounts", ["switch-1"], "accounts use claude home"],
  ["automatic switching", ["auto-claude"], "accounts auto claude on"],
  ["skipping permissions", ["permissions", "skip-codex"], "accounts skip-permissions codex on"],
  ["cleaning up scratch", ["scratch"], "gc --json"],
];
const openTo = async (page, steps) => {
  for (const step of steps.slice(0, -1)) {
    if (step.startsWith("hover:")) await page.move(await page.at(step.slice(6))); // its buttons show then
    else if (step.startsWith("job:")) await openJob(page, step.slice(4));
    else await page.click(step);
  }
};
// A job's row has no id of its own while it is closed.
async function openJob(page, id) {
  const title = page.fleet.rows.concat(page.fleet.log).find(r => r.id === id).title;
  await page.until(`(() => { const row = [...document.querySelectorAll(".job .line")].find(l => l.firstChild.textContent === ${JSON.stringify(title)}); if (row) row.setAttribute("data-row", ${JSON.stringify(id)}); return !!row; })()`, "the row of " + title);
  await page.press(await page.at(`[data-row="${id}"]`));
  await page.until(`!!document.querySelector('[data-id="log-${id}"]')`, "the buttons of " + title);
}

// Each in a page of its own, so they run side by side.
describe("the Orca panel", { skip, concurrency: 4 }, () => {
  // What the log of a running job answers next.
  const part = (offset, text, more = {}) => ({ stdout: JSON.stringify({ offset, next: offset + text.length, size: offset + text.length, state: "running", text, open: "", ...more }) });

  test("a double click never answers the question it opened, at any width", async t => {
    // Two menus' switches at different heights: wherever the answer lands.
    for (const machine of ["coordinator", "win-pc"]) {
      await Promise.all([280, 354, 420, 640, 800].map(async width => {
        const page = await open(t, { width });
        await page.click("settings-" + machine);
        const at = await page.at("jobs");
        await page.press(at);
        await wait(60);
        await page.press(at, 2);
        await wait(100);
        assert.deepEqual(page.ran(), [], `${machine} at ${width}`);
        assert.ok(await page.has("confirm"), "the question stays");
      }));
    }
  });

  for (const [view, questions] of [["fleet", fleetQuestions], ["accounts", accountQuestions]]) {
    test(`every question in ${view} waits to be read, then takes one click`, async t => {
      await Promise.all(questions.map(async ([what, steps, command]) => {
        const page = await open(t, { answers: { gc: args => ({ stdout: JSON.stringify({ dry_run: args.includes("--dry-run"), folders: [{ removed: true }] }) }) } });
        if (view === "accounts") {
          await page.js(`[...document.querySelectorAll(".tab")][1].click()`);
          await page.until("!!document.querySelector('.account')");
        }
        await openTo(page, steps);
        assert.equal(await page.has("confirm"), false, what);
        page.calls.length = 0;
        await page.click(steps.at(-1));
        const confirm = await page.at("confirm");
        const answered = () => page.ran().filter(c => c === command).length;
        await page.press(confirm);
        await page.early(what);
        assert.equal(answered(), 0, what + ": answered before anyone could read it");
        await wait(700);
        await page.press(confirm, 2);
        assert.equal(answered(), 0, what + ": answered by the second click of a double click");
        assert.ok(await page.has("confirm"), what);
        await page.press(confirm);
        await wait(100);
        assert.equal(answered(), 1, what + ": " + page.ran().join(", "));
      }));
    });
  }

  test("a question waits from the first frame that shows it, and no longer for being drawn again", async t => {
    const page = await open(t), answered = () => page.ran().length;
    await openJob(page, A);
    await page.click(`cancel-${A}`);
    const confirm = await page.at("confirm");
    await page.click("cancel");
    // The page stalls right after the click that asks.
    await page.js(`document.querySelector('[data-id="cancel-${A}"]').addEventListener("click", () => { for (const end = performance.now() + 800; performance.now() < end;); })`);
    await page.click(`cancel-${A}`);
    await page.press(confirm);
    await page.early("after a stall");
    assert.equal(answered(), 0, "answered as soon as it appeared");
    for (let n = 0; n < 8; n++) {
      await page.js("document.documentElement.classList.toggle('dark')");
      await wait(100);
    }
    await page.press(confirm);
    await wait(100);
    assert.deepEqual(page.ran(), [`cancel ${A}`]);
  });

  test("a question on a hidden page waits until the page is back, then takes one click", async t => {
    await Promise.all([["asked while hidden", 0], ["hidden right after it was drawn", 100]].map(async ([what, seen]) => {
      const page = await open(t);
      await openJob(page, A);
      // A hidden page as Chromium has it: no frame is drawn.
      await page.js(`(() => {
        const frame = window.requestAnimationFrame, held = [];
        const turn = away => { Object.defineProperty(document, "hidden", { configurable: true, value: away }); document.dispatchEvent(new Event("visibilitychange")); };
        window.hide = () => { window.requestAnimationFrame = f => held.push(f); turn(true); };
        window.back = () => { window.requestAnimationFrame = frame; turn(false); held.splice(0).forEach(f => frame(f)); opened = performance.now(); };
      })()`);
      if (!seen) await page.js("hide()");
      await page.click(`cancel-${A}`);
      const confirm = await page.at("confirm");
      if (seen) await page.js("hide()");
      await wait(900);
      await page.js("back()");
      await page.press(confirm);
      await page.early(what);
      assert.deepEqual(page.ran(), [], what + ": answered as soon as the page was back");
      await wait(700);
      await page.press(confirm);
      await wait(100);
      assert.deepEqual(page.ran(), [`cancel ${A}`], what);
    }));
  });

  test("clicking on gets through on the answer, never from what opened it", async t => {
    await Promise.all([["on the answer", 1, 250, 1], ["on the answer, slowly", 1, 400, 1], ["from opening it, onward", 2, 250, 0]].map(async ([what, first, every, want]) => {
      const page = await open(t);
      await page.click("settings-win-pc");
      await page.click("sleep");
      const at = await page.at("confirm");
      for (let n = 0; n < 6 && await page.has("confirm"); n++) {
        await page.press(at, first + n);
        await wait(every);
      }
      assert.equal(page.ran().filter(c => c.startsWith("sleep")).length, want, what);
    }));
  });

  test("a question is answered from the keyboard", async t => {
    const page = await open(t);
    await page.click("settings-win-pc");
    const focus = () => page.js("document.activeElement.getAttribute('data-id')");
    const tabTo = async id => { for (let n = 0; n < 40 && await focus() !== id; n++) await page.key("Tab", 9); };
    await tabTo("jobs");
    await page.key("Enter", 13);
    await page.until(`!!document.querySelector('[data-id="confirm"]')`);
    await tabTo("confirm");
    assert.equal(await focus(), "confirm");
    await wait(700);
    assert.equal(await focus(), "confirm", "the focus stays while the answer gets ready");
    await page.key("Enter", 13);
    await wait(100);
    assert.deepEqual(page.ran(), ["machine set win-pc --jobs off"]);
  });

  test("cancelling asks in the coordinator's words, and Keep it keeps the job", async t => {
    const page = await open(t);
    await openJob(page, A);
    await page.click(`cancel-${A}`);
    assert.match(await page.text(".confirm"), /Cancel build\?[^]*It runs on win-pc and stops now\./);
    await page.click("cancel");
    assert.equal(await page.has("confirm"), false);
    assert.deepEqual(page.ran(), []);
  });

  test("the arrows move a job their own way, past the neighbour shown", async t => {
    const page = await open(t);
    await openJob(page, B);
    await page.click(`down-${B}`);
    await openJob(page, C);
    await page.click(`up-${C}`);
    await wait(100);
    assert.deepEqual(page.ran(), [`move ${B} down --past ${C}`, `move ${C} up --past ${B}`]);
  });

  test("a refresh never takes a pressed button, however busy the page is", async t => {
    const page = await open(t);
    await page.click("settings-win-pc");
    const at = await page.at("jobs"), mouse = { ...at, button: "left", clickCount: 1 };
    const held = () => page.js("held.isConnected");
    // The theme is drawn anew at once.
    const redraw = async () => { await page.js("document.documentElement.classList.toggle('dark')"); await wait(50); };
    await page.move(at);
    await wait(50);
    await page.js(`window.held = document.querySelector('[data-id="jobs"]')`);
    await page.call("Input.dispatchMouseEvent", { ...mouse, type: "mousePressed" });
    await redraw();
    assert.ok(await held(), "while it is pressed");
    // The next press begins before the release was handled.
    await page.js(`["pointerup", "pointerdown"].forEach(kind => held.dispatchEvent(new PointerEvent(kind, { bubbles: true })))`);
    await wait(50);
    await redraw();
    assert.ok(await held(), "the release before is not this press's");
    await page.call("Input.dispatchMouseEvent", { ...mouse, type: "mouseReleased" });
    await page.until(`!!document.querySelector('[data-id="confirm"]')`, "the question");
  });

  test("a press never stops the panel", async t => {
    const redraw = "document.documentElement.classList.toggle('dark')"; // the theme is drawn anew at once
    await Promise.all([
      ["the right button", { button: "right" }],
      ["the right button in a log", { button: "right" }, { log: true }],
      ["the middle button", { button: "middle" }],
      ["Ctrl, a Mac's menu", { button: "left", modifiers: 2 }],
      ["a menu opened", { button: "left" }, { end: "held.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true }))" }],
      ["another window's turn", { button: "left" }, { end: "window.dispatchEvent(new FocusEvent('blur'))" }],
      ["no word of its end", { button: "left" }, { after: 9000 }],
      ["no word of its end in a log", { button: "left" }, { log: true, after: 9000 }],
    ].map(async ([what, mouse, { log, end, after } = {}]) => {
      const page = await open(t, { answers: { logs: part(0, "one\ntwo\n", { state: "done" }) } });
      await openJob(page, A);
      if (log) {
        await page.click(`log-${A}`);
        await page.until("!!document.querySelector('.joblog')?.textContent");
      }
      const at = await page.at(log ? ".joblog" : `cancel-${A}`);
      await page.move(at);
      await page.js(`(window.held = document.querySelector('[data-id="cancel-${A}"]'), document.querySelector('[data-id="log-${A}"]').focus())`);
      await page.call("Input.dispatchMouseEvent", { ...at, ...mouse, clickCount: 1, type: "mousePressed" });
      await page.js(redraw);
      if (end || after) {
        await wait(after || 50);
        assert.ok(await page.js("held.isConnected"), what + ": while it is pressed");
        if (end) await page.js(end);
      }
      // No click and no other key: it goes on by itself.
      await page.until("!held.isConnected", what);
      await page.js(`window.held = document.querySelector('[data-id="cancel-${A}"]')`);
      await page.js(redraw);
      await page.until("!held.isConnected", what + ", the next one");
    }));
  });

  test("a refresh never takes the button the space bar is on", async t => {
    const page = await open(t);
    await page.click("settings-win-pc");
    await page.at("jobs");
    const space = { key: " ", code: "Space", windowsVirtualKeyCode: 32 };
    await page.js(`(window.held = document.querySelector('[data-id="jobs"]'), held.focus())`);
    for (const autoRepeat of [false, true]) await page.call("Input.dispatchKeyEvent", { ...space, type: "keyDown", text: " ", autoRepeat });
    await page.js("document.documentElement.classList.toggle('dark')");
    await wait(50);
    assert.ok(await page.js("held.isConnected"), "while it is pressed");
    await page.call("Input.dispatchKeyEvent", { ...space, type: "keyUp" });
    await page.until(`!!document.querySelector('[data-id="confirm"]')`, "the question");
  });

  test("a refusal is shown as one, and a success isn't", async t => {
    const page = await open(t, { answers: { move: { code: 1, stderr: "takt: the queue changed, look again\n" }, sleep: () => { page.fleet.rows[1].badge = "asleep"; return sleeping; } } });
    const sleeping = { stdout: "takt: win-pc is going to sleep. 1 --here job was ended, and doesn't run again by itself (20260101-000000-0000000e). Run jobs here is off there now. takt wake win-pc brings it back, and takt machine set win-pc --jobs on lets it run jobs again.\n" };
    await openJob(page, B);
    await page.click(`down-${B}`);
    await page.until(`document.querySelector('.job.open [role="status"].amber')?.innerText.includes("the queue changed, look again")`, "the refusal in amber");
    await page.click("settings-win-pc");
    await page.click("sleep");
    await wait(700);
    await page.click("confirm");
    await page.until(`document.querySelector('[data-id="lane-win-pc"] [role="status"].muted')?.innerText.includes("(20260101-000000-0000000e). Run jobs here is off there now.")`, "what sleep did, and the job it ended");
  });

  test("going to sleep is over with that sleep, whatever the panel saw of it", async t => {
    // What each read says of win-pc after the command, as in the Herdr panel's test.
    await Promise.all([
      ["its link stayed up", ["asleep", 1, true], ["jobs off", 0, true]],
      ["an older takt says since when only then", ["asleep", 0, true], ["Asleep", 1, false], ["ready", 0, true]],
      ["it woke before the first read", ["ready", 0, true]],
      ["it sleeps again, unwatched", ["Asleep", 1, false], ["Asleep", 2, false]],
      ["it left the fleet", ["Asleep", 1, false], null],
    ].map(async ([what, ...reads]) => {
      const page = await open(t, { answers: { sleep: () => { next(reads[0]); return { stdout: "takt: win-pc is going to sleep.\n" }; } } });
      const pc = page.fleet.rows[1];
      let count = 0;
      const next = read => {
        page.fleet.wait = `read ${++count}.`; // the panel shows it with the read
        if (!read) return page.fleet.rows.splice(1, 1);
        [pc.badge, pc.at, pc.host.online] = read;
      };
      await page.click("settings-win-pc");
      await page.click("sleep");
      await wait(700);
      await page.click("confirm");
      for (const [i, read] of reads.entries()) {
        if (i) next(read);
        await page.until(`document.body.innerText.includes("read ${i + 1}.")`);
        assert.equal(await page.js("document.body.innerText.includes('is going to sleep')"), i < reads.length - 1, `${what}, read ${i + 1}`);
      }
    }));
  });

  test("while one command runs, the others are grey and say what they wait for", async t => {
    let done;
    const page = await open(t, { answers: { sleep: () => new Promise(resolve => { done = resolve; }) } });
    const waits = "Waits for: Putting win-pc to sleep…";
    // Every button of the open menu, the jobs and the events that runs a command.
    const commands = () => page.js(`[...document.querySelectorAll('.menu .b, .job .b, .event .b, [data-id="wake-laptop"]')].filter(b => !b.dataset.id.startsWith("log-"))
      .map(b => [b.dataset.id, b.classList.contains("muted") && !b.classList.contains("green") && b.getAttribute("aria-disabled") === "true" && b.title === ${JSON.stringify(waits)}])`);
    await openJob(page, B);
    await page.click("settings-win-pc");
    await page.click("sleep");
    await wait(700);
    await page.click("confirm");
    await page.until(`document.body.innerText.includes("Putting win-pc to sleep")`);
    assert.doesNotMatch(await page.text(".menu"), /Waits for/, "its own row says so already");
    await page.click("settings-coordinator");
    assert.match(await page.text(".menu"), new RegExp(waits));
    const grey = await commands();
    for (const id of ["jobs", "interactive-cores-apply", "interactive-cores-reset", "check", "down", `cancel-${B}`, `down-${B}`, "retry-7", "dismiss-7", "wake-laptop"])
      assert.ok(grey.some(([found]) => found === id), id + " is one of them");
    assert.deepEqual(grey.filter(([, ok]) => !ok), []);
    await page.click("check");
    assert.equal(await page.has("confirm"), false);
    done({ code: 0, stdout: "" });
    await page.until(`!document.querySelector(".menu").innerText.includes("Waits for")`);
    assert.deepEqual((await commands()).filter(([, ok]) => ok), []);
    await page.click("check");
    assert.ok(await page.has("confirm"), "it asks again");
  });

  test("a Fleet command that ends leaves the Accounts tab's question alone", async t => {
    let done;
    const page = await open(t, { answers: { sleep: () => new Promise(resolve => { done = resolve; }) } });
    await page.click("settings-win-pc");
    await page.click("sleep");
    await wait(700);
    await page.click("confirm");
    await page.until(`document.body.innerText.includes("Putting win-pc to sleep")`);
    await page.js(`[...document.querySelectorAll(".tab")][1].click()`);
    await page.click("switch-1");
    done({ code: 0, stdout: "takt: win-pc is going to sleep.\n" });
    await wait(700);
    await page.click("confirm");
    await wait(100);
    assert.deepEqual(page.ran(), ["sleep win-pc --requeue", "accounts use claude home"]);
  });

  test("text marked in a log and the keyboard's place in it outlive the refreshes", async t => {
    let size = 0;
    const page = await open(t, { answers: { logs: () => { const text = "expected 200, got 500 " + size + "\n", at = size; size += text.length; return part(at, text); } } });
    await openJob(page, A);
    await page.click(`log-${A}`);
    await page.until("!!document.querySelector('.joblog')?.textContent");
    const tick = async ms => { for (const end = Date.now() + ms; Date.now() < end; await wait(200)) page.fleet.rows[1].host.busy = Math.random() * 100, page.fleet.wait = "wait " + Date.now(); };
    await page.js("document.querySelector('.joblog').focus()");
    await tick(4500);
    assert.equal(await page.js("document.activeElement.className"), "joblog");
    const { x, y } = await page.js(`(() => { const r = document.querySelector(".joblog").getBoundingClientRect(); return { x: r.x + 12, y: r.y + 15 }; })()`);
    const mouse = { button: "left", clickCount: 1 };
    await page.call("Input.dispatchMouseEvent", { ...mouse, type: "mousePressed", x, y });
    await page.call("Input.dispatchMouseEvent", { ...mouse, type: "mouseMoved", x: x + 80, y, buttons: 1 });
    await page.call("Input.dispatchMouseEvent", { ...mouse, type: "mouseReleased", x: x + 80, y });
    const marked = await page.js("String(getSelection())");
    assert.match(marked, /^expected/);
    await tick(4500);
    assert.equal(await page.js("String(getSelection())"), marked);
    // Their own click still shows what it does.
    await page.click(`cancel-${A}`);
    await page.until(`!!document.querySelector('[data-id="confirm"]')`, "the question beside marked text");
  });

  test("a log far behind is read from its end, with a pause between reads", async t => {
    // A job that writes 0.9 MB a second, and a takt that hands out 64 KB.
    const started = Date.now(), line = "x".repeat(127) + "\n", most = 65536;
    const page = await open(t, { answers: { logs: args => {
      const size = Math.floor((Date.now() - started) * 900 / 128) * 128, asked = args[4] === undefined ? Math.max(0, size - most) : Number(args[4]);
      const text = line.repeat(Math.min(most, size - asked) / 128);
      return part(asked, text, { size });
    } } });
    await openJob(page, A);
    await wait(1000);
    await page.click(`log-${A}`);
    await wait(6000);
    const reads = page.calls.filter(c => c.args[0] === "logs");
    assert.ok(reads.length >= 3 && reads.length <= 9, reads.length + " reads in 6 seconds");
    const last = reads.at(-1).args;
    const behind = Math.floor((Date.now() - started) * 900) - (last[4] === undefined ? 0 : Number(last[4]));
    assert.ok(last[4] === undefined || behind < 5e6, "it stays near the end: " + behind);
    assert.match(await page.text(".joblog-slot"), new RegExp("Earlier lines: takt logs " + A));
  });

  test("what a log is behind by is read with a pause between the reads", async t => {
    // 200 KB come at once, and a takt hands out 64 KB.
    const line = "x".repeat(127) + "\n", most = 65536;
    let size = 128;
    const page = await open(t, { answers: { logs: args => {
      const asked = Number(args[4] ?? 0), text = line.repeat(Math.min(most, size - asked) / 128), all = size;
      size = 128 * 1601;
      return part(asked, text, { size: all });
    } } });
    await openJob(page, A);
    await page.click(`log-${A}`);
    await wait(4000);
    const reads = page.calls.filter(c => c.args[0] === "logs").slice(1, 5);
    assert.deepEqual(reads.map(c => c.args[4]), [128, 65664, 131200, 196736].map(String));
    for (let i = 1; i < reads.length; i++) assert.ok(reads[i].at - reads[i - 1].at >= 240, `read ${i}: ${reads[i].at - reads[i - 1].at} ms after the last`);
  });
});
