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
  const { targetId } = await send("Target.createTarget", { url: "about:blank" });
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
    key: async (key, code) => {
      for (const type of ["keyDown", "keyUp"]) await call("Input.dispatchKeyEvent", { type, key, code: key, windowsVirtualKeyCode: code, ...(key === "Enter" && type === "keyDown" ? { text: "\r" } : {}) });
      await wait(30);
    },
  };
  await until("!!document.querySelector('.lane, .account')", "the panel shows its rows");
  if (dark) await js("document.documentElement.classList.add('dark')");
  return page;
}

// A job's row has no id of its own while it is closed.
async function openJob(page, id) {
  const title = page.fleet.rows.concat(page.fleet.log).find(r => r.id === id).title;
  await page.until(`(() => { const row = [...document.querySelectorAll(".job .line")].find(l => l.firstChild.textContent === ${JSON.stringify(title)}); if (row) row.setAttribute("data-row", ${JSON.stringify(id)}); return !!row; })()`, "the row of " + title);
  await page.press(await page.at(`[data-row="${id}"]`));
  await page.until(`!!document.querySelector('[data-id="log-${id}"]')`, "the buttons of " + title);
}

// Each in a page of its own, so they run side by side.
describe("the Orca panel", { skip, concurrency: 4 }, () => {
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

  test("a refusal is shown as one, and a success isn't", async t => {
    const page = await open(t, { answers: { move: { code: 1, stderr: "takt: the queue changed, look again\n" }, sleep: { stdout: "takt: win-pc is going to sleep.\n" } } });
    await openJob(page, B);
    await page.click(`down-${B}`);
    await page.until(`document.querySelector('.job.open [role="status"].amber')?.innerText.includes("the queue changed, look again")`, "the refusal in amber");
    await page.click("settings-win-pc");
    await page.click("sleep");
    await wait(700);
    await page.click("confirm");
    await page.until(`document.querySelector('[data-id="lane-win-pc"] [role="status"].muted')?.innerText.includes("is going to sleep")`, "what sleep did");
  });

});
