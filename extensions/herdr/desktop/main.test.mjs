// Exercise the real mod with Herdr's command and timer boundary stubbed out.
// The native host still owns GPUI rendering, see ../README.md for that check.
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import { createContext, runInNewContext, SourceTextModule, SyntheticModule } from "node:vm";

const source = await readFile(new URL("mods/takt/main.js", import.meta.url), "utf8");

// An element of Herdr's that keeps what it was given: its calls by name, and
// its children. all lists every element below it.
function element() {
  const calls = {}, inside = [];
  const self = new Proxy({calls}, { get(own, name) {
    if (name in own) return own[name];
    if (name === "all") return inside.flatMap(c => c?.calls ? [c, ...c.all] : []);
    if (name === "text") return inside.map(c => c?.calls ? c.text : c ?? "").join(" ");
    if (name === "when") return (on, then) => (on && then(self), self);
    return (...args) => {
      calls[name] = args;
      if (name === "child" || name === "children") inside.push(...args.flat());
      return self;
    };
  } });
  return self;
}

async function setup(props = {}, checking = false) {
  const commands = [], tasks = [], timers = [];
  const host = { name: "remote", result: null, panes: [], visible: true, scroll: {
    y: 0, items: [], offset() { return {x: 0, y: this.y}; }, viewport_size: () => ({width: 300, height: 100}),
    content_size: () => ({width: 300, height: 400}), scroll_to_item(i) { this.items.push(i); } } };
  const cx = {
    spawn(task) { tasks.push(task(cx)); },
    notify() {},
    timer: { every() {}, after(ms, callback) { timers.push(() => callback(cx)); } },
  };
  const imports = {
    "gpui-kit": { View: class {}, div: element, svg: null, image: null, PathBuilder: null },
    "gpui-base": { Switch: null, h_flex: element, v_flex: element, ScrollHandle: { new: () => host.scroll }, InputState: { new: () => {
      const handlers = {};
      let text = "";
      return { on(event, fn) { handlers[event] = fn; }, value: () => text, set_value(next) { text = next; }, focus() {},
        fire(event) { handlers[event]?.({}, cx); } };
    } }, Input: { new: element } },
    "herdr": {
      layout:null, layouts:null, shared:null, appHome:null, readTextFile:null, closeOverlay:null,
      checking: () => checking,
      window: () => ({ visible: host.visible }),
      theme: () => ({}),
      props: () => props,
      spaces: () => [{ id: "s1", active: true, machine: host.name }, { id: "s2", machine: "other" }],
      panes: () => host.panes,
      run: (cmd, opts) => commands.push(cmd === "tab.new" ? [cmd, opts.space, ...opts.argv] : [cmd, opts.pane, opts.name]),
      exec: async (cmd, argv, options) => {
        commands.push([cmd, ...argv, options.on]);
        const data = { view: props.view || "fleet", rows: [
          { title: "Test", provider: "claude", account: "Work", name: "Work", switch: true, auto: false }
        ] };
        const answer = host.answers?.[argv[0]];
        if (answer) return typeof answer === "function" ? answer(argv) : answer;
        return host.result || { code: 0, stdout: JSON.stringify(data) };
      },
    },
  };
  const context = createContext();
  const mod = new SourceTextModule(source + "\nexport { priorityColor, shares, logSummary, summaryStats, statSpace, jobColumns, sidebarPlan, queueLabel, liveState, jobInfo, jobFields, memory, jobButtons, mergeLog, logHint, said };", { context });
  await mod.link(name => new SyntheticModule(Object.keys(imports[name]), function() {
    for (const [key, fn] of Object.entries(imports[name])) this.setExport(key, fn);
  }, { context }));
  await mod.evaluate();
  const view = new mod.namespace.default();
  // Herdr supplies layout props through props(), independently of init().
  view.init({}, cx);
  view.reset(host.name, view.view);
  view.fetchData(cx);
  await Promise.all(tasks);
  return { view, cx, commands, host, timers, tasks, helpers: mod.namespace };
}

test("view props reach the chosen remote host and demo controls cannot act", async () => {
  for (const name of ["accounts", "fleet"]) {
    const { view, cx, commands } = await setup({ view: name, demo: true });
    assert.deepEqual(commands, [["takt", "panel", "--demo", "--json", name, "remote"]]);
    view.ask(view.data.rows[0], false, cx);
    assert.equal(view.pending, null);
  }
  assert.deepEqual((await setup({}, true)).commands, []);
});

test("a hidden split loses its pending action when the machine changes", async () => {
  const { view, cx, commands, host, timers } = await setup({ view: "accounts" });
  view.ask(view.data.rows[0], false, cx);
  assert.ok(view.pending);
  host.name = null;
  timers.pop()();
  assert.equal(view.pending, null);
  assert.equal(commands.length, 1);
});

test("confirming a switch uses argv on its original host, then refreshes", async () => {
  for (const auto of [false, true]) {
    const { view, cx, commands, tasks } = await setup({ view: "accounts" });
    view.ask(view.data.rows[0], auto, cx);
    const action = view.pending;
    assert.ok(action);
    if (auto) assert.equal(action.title, "Turn on automatic account switching for Test?");
    else assert.match(action.title, /Switch Test to Work/);
    view.pending = null;
    view.fetchData(cx, action);
    await Promise.all(tasks);
    assert.deepEqual(commands, [
      ["takt", "panel", "--json", "accounts", "remote"],
      ["takt", "accounts", auto ? "auto" : "use", "claude", auto ? "on" : "Work", "remote"],
      ["takt", "panel", "--json", "accounts", "remote"]
    ]);
    view.fetchData(cx, action);
    assert.equal(commands.length, 3, "a stale confirmation must not replay");
  }
});

test("failed remote commands never retry locally or expose diagnostics", async () => {
  const { view, cx, commands, tasks, host } = await setup({ view: "accounts" });
  host.result = { code: 1, stderr: "private failure detail" };
  view.fetchData(cx);
  await Promise.all(tasks);
  assert.ok(view.problem);
  assert.doesNotMatch(view.problem, /private/);
  assert.equal(view.data, null);
  assert.deepEqual(commands.map(c => c.at(-1)), ["remote", "remote"]);
});
test("renaming an account sends the typed name once, and only when it is a new, valid one", async () => {
  const { view, cx, commands, tasks } = await setup({ view: "accounts" });
  const type = text => {
    view.startRename(view.data.rows[0], cx);
    const edit = view.rename;
    assert.equal(edit.input.value(), "Work", "the field starts with the current name");
    edit.input.set_value(text);
    return edit;
  };
  type("  Side   project (2) ").input.fire("submit");
  await Promise.all(tasks);
  assert.equal(view.rename, null);
  assert.deepEqual(commands.slice(1), [
    ["takt", "accounts", "rename", "claude", "Work", "Side project (2)", "remote"],
    ["takt", "panel", "--json", "accounts", "remote"]
  ]);
  for (const text of ["Work", "   ", "a;id", "$(id)", "x".repeat(49)]) {
    type(text).input.fire("submit");
    await Promise.all(tasks);
    assert.equal(view.rename, null);
  }
  assert.equal(commands.length, 3, "an unchanged or invalid name runs nothing");
  assert.match(view.notice, /Names take/);
  // Clicking away, once the field had the keyboard, leaves the name alone.
  const left = type("Elsewhere");
  left.input.fire("blur");
  assert.equal(view.rename, left, "a blur before the field was ever focused is the field appearing");
  left.input.fire("focus");
  left.input.fire("blur");
  assert.equal(view.rename, null);
  left.input.fire("submit");
  await Promise.all(tasks);
  assert.equal(commands.length, 3, "a field that was left cannot rename");
  // A row without a name comes from an older takt: nothing to rename.
  view.startRename({ ...view.data.rows[0], name: undefined }, cx);
  assert.equal(view.rename, null);
});

test("only unnamed Takt splits get a native title", async () => {
  const { host, commands, timers } = await setup({ view: "accounts" });
  host.panes = [{ pane: "terminal" }, { pane: "custom", mod: "takt", name: "Mine" }, { pane: "ours", mod: "takt" }];
  timers.shift()();
  assert.deepEqual(commands.slice(1), [["pane.rename", "ours", "⁄⁄⁄⁄  Takt"]]);
});

test("scratch review is read-only and confirmation is bound to the selected host", async () => {
  const { host, view, cx, commands, tasks } = await setup({ view: "accounts" });
  host.result = { code: 0, stdout: JSON.stringify({ dry_run: true, folders: [{ removed: true }, { removed: false }] }) };
  view.reviewScratch(cx);
  await Promise.all(tasks);
  assert.match(view.pending.impact, /^1 eligible/);
  const action = view.pending;
  view.pending = null;
  host.name = null;
  view.fetchData(cx, action);
  assert.deepEqual(commands.slice(1), [["takt", "gc", "--dry-run", "--json", "remote"]]);
  const demo = await setup({view:"accounts", demo:true});
  demo.view.reviewScratch(demo.cx);
  assert.equal(demo.commands.length, 1);
});

test("shared dock has a mark and palette splits use the native title", async () => {
  assert.equal((await setup()).view.docked, true);
  assert.equal((await setup()).view.view, "fleet");
  for (const view of ["accounts", "fleet"]) {
    assert.equal((await setup({ view })).view.docked, false);
  }
  assert.equal((await setup({ view: "fleet", docked: true })).view.docked, true);
});

test("failed filter includes lost jobs, sorts by time and respects search", async () => {
  const {view} = await setup();
  view.data.log = [
    {badge:"failed", title:"Package", at:1},
    {badge:"done", title:"Build", at:3},
    {badge:"lost", title:"Tests", detail:"Studio", at:2}
  ];
  assert.deepEqual(view.filteredLog().map(j => j.title), ["Tests", "Package"]);
  view.search = {value: () => " studio "};
  assert.deepEqual(view.filteredLog().map(j => j.title), ["Tests"]);
  view.reset(null,"fleet");
  assert.equal(view.search,null);
});

test("fleet changes need confirmation and cannot follow the user to another host", async () => {
  const {view, host, commands, cx, timers} = await setup();
  const machine = {kind:"machine",title:"mini"};
  view.data.rows = [machine];
  view.machineAction(machine, "Wake", ["wake","mini"], cx);
  assert.equal(view.pending.host, "remote");
  assert.equal(commands.length, 1);
  host.name = null;
  timers.pop()();
  assert.equal(view.pending,null);
  assert.equal(commands.length, 1);
  const demo = await setup({demo:true});
  demo.view.data.rows = [machine];
  demo.view.machineAction(machine,"Wake",["wake","mini"],demo.cx);
  assert.equal(demo.view.pending,null);
});

test("event actions require a supported coordinator and a current retryable event", async () => {
  const {view, cx, commands} = await setup();
  view.fetchData(cx); // event actions also work while polling
  const event = {id:"13",kind:"event",title:"image",retryable:true};
  view.data.log = [event];
  view.eventAction(event,"retry",cx);
  assert.equal(view.pending,null);
  view.data.panel_actions = true;
  view.eventAction({...event},"retry",cx);
  view.eventAction(event,"remove",cx);
  assert.equal(view.pending,null);
  view.eventAction(event,"retry",cx);
  assert.deepEqual([...view.pending.args], ["panel","retry","13"]);
  assert.equal(commands.length,2);
  assert.ok(commands.every(c => c[1] === "panel" && c[2] === "--json"));
});

test("job priorities keep the original palette across themes", async () => {
  const {helpers} = await setup();
  for (const dark of [true,false]) {
    const theme = {dark, accent:"#ffaa00", muted:"#888888"};
    assert.deepEqual(["P0","P1","P2","P3"].map(p => helpers.priorityColor(p,theme)),
      ["#ff6938","#63aafa","#31c9bd","#939aa8"]);
    assert.equal(helpers.priorityColor("unknown",theme),theme.muted);
  }
});

test("Fleet fits measured jobs, reservations and interactive space like the dashboard", async () => {
  const { helpers } = await setup();
  const html = await readFile(new URL("../../../internal/coord/dashboard.html", import.meta.url), "utf8");
  const start = html.indexOf("function allocParts(");
  const end = html.indexOf("\n}", start);
  assert.ok(start >= 0 && end > start);
  // Exercise the dashboard function with segment widths in place of HTML.
  const web = runInNewContext("(" + html.slice(start, end + 2) + ")", {
    fmtCores: String, fmtMem: String,
    segHTML: (_, n, total) => n / total * 100 + ",",
    keepHTML: (n, total, room) => String(Math.min(n, Math.max(0, room)) / total * 100),
  });
  const machine = { cores: 8, mem_total_mb: 8192, cpu_use_pct: 75, cpu_psi_measured: true,
    interactive_on: true, interactive_cores: 1, interactive_mem_mb: 512, jobs_budget_mb: 6144, mem_measured: true };
  const host = { busy: 75, reserved_cpu: 1, reserved_mem: 512, budget: 6144, cpu_live: true, mem_live: true };
  const reserved = { cpu: 6, memory: 4096 };
  const measured = { cpu: 7, memory: 7168, measured_cpu: true, measured_mem: true };
  for (const jobs of [[], [reserved, reserved], [reserved, measured], [measured, reserved],
    [{ ...measured, cpu: 0, memory: 0 }], [{ ...reserved, measured_cpu: true }]]) {
    const expected = web(machine, jobs.map(j => ({
      barCores: j.cpu, barMem: j.memory, cores: j.cpu, mem: j.memory,
      useCores: j.measured_cpu ? j.cpu : undefined, useMem: j.measured_mem ? j.memory : undefined,
    })));
    for (const [key, total, segments, live] of [["cpu", 8, expected.coreSegs, expected.cpuLive],
      ["memory", 8192, expected.memSegs, expected.memLive]]) {
      const actual = helpers.shares(key, total, jobs, host);
      assert.equal(actual.live, live);
      assert.deepEqual([...actual.widths, actual.keep], segments.split(",").map(Number));
    }
  }
});

test("small fleets open the log once and respect a manual collapse", async () => {
  const { view, host, tasks, cx } = await setup();
  async function refresh(n) {
    host.result = { code: 0, stdout: JSON.stringify({ view: "fleet", rows: [], log: Array(n).fill({kind:"recent"}) }) };
    view.fetchData(cx);
    await Promise.all(tasks);
  }
  await refresh(20);
  assert.equal(view.logOpen, false);
  await refresh(1);
  assert.equal(view.logOpen, true);
  assert.equal(view.filter, "all");
  view.toggleLog();
  await refresh(2);
  assert.equal(view.logOpen, false);
});

test("Fleet keeps one reading per resource and the busiest GPU", async () => {
  const { helpers } = await setup();
  const stats = ["CPU","MEM","GPU","GPU","DSK","NET"].map((name,i) => ({name,value:i+"%"}));
  assert.deepEqual(Array.from(helpers.summaryStats(stats, helpers.statSpace(360,"flow")), s => s.value), ["0%","1%","3%"]);
  assert.deepEqual(Array.from(helpers.summaryStats(stats, 604), s => s.name), ["CPU","MEM","GPU","DSK","NET"]);
  assert.deepEqual(Array.from(helpers.summaryStats(stats.filter(s=>s.name!=="GPU"), 270), s => s.name), ["CPU","MEM"]);
  assert.deepEqual(Array.from(helpers.summaryStats(stats, 980), s => s.name), ["CPU","MEM","GPU","DSK","NET"]);
});

test("Fleet counts machine events separately and preserves full job details", async () => {
  const { helpers } = await setup();
  const jobs = Array(50).fill({kind:"recent"});
  const results = [...jobs, ...Array(3).fill({kind:"event"})];
  assert.equal(helpers.logSummary(results, results, "failed"), "50 failed of the last 50 jobs · 3 events");
  const info = helpers.jobInfo({title:"Build", priority:"P1", tags:["cuda"], warning:"Needs 14G of GPU memory", facts:["worker"]});
  assert.deepEqual(Array.from(info), ["Build","P1 · cuda","Needs 14G of GPU memory","worker"]);
});

test("short names make space for more Fleet readings and job details", async () => {
  const {helpers: h} = await setup();
  const stats = ["CPU","MEM","GPU"].map(name => ({name,value:"1%"}));
  assert.equal(h.summaryStats(stats,h.statSpace(360,"long-host-name")).length,2);
  assert.ok(h.statSpace(322,"flow") >= 210);
  const j = {title:"Build", hint:"4m"};
  assert.ok(h.jobColumns(j,322).size);
  assert.ok(h.jobColumns(j,354).owner);
  assert.equal(h.jobColumns({...j,title:"long".repeat(12)},322).size,false);
  assert.ok(h.jobColumns({...j,title:"long".repeat(12)},472).size);
});

test("sidebar round trips personal layouts and rejects collisions",async () => {
  const {helpers:{sidebarPlan}} = await setup();
  for (const type of ["row","column"]) {
    const tree = {type,options:{custom:true}, children:[{id:"mine",size:{px:88}},{id:"work",content:{tab:"active"}}]};
    const before = JSON.stringify(tree);
    assert.equal(sidebarPlan(tree).remove,false);
    assert.equal(sidebarPlan(tree).remove,true);
    assert.equal(JSON.stringify(tree),before);
  }
  assert.throws(()=>sidebarPlan({type:"row",children:[{id:"takt"}]}),/Another/);
  assert.throws(()=>sidebarPlan({type:"row",children:[{id:"mine",content:{mod:"takt"}}]}),/already/);
});

test("both tabs have a connection indicator while loading and after refresh", async () => {
  const {helpers: h} = await setup();
  const t = {green:"ready", muted:"pending", amber:"warning"};
  for (const view of ["accounts","fleet"]) {
    const panel = {view,host:"chalk"};
    assert.equal(h.liveState(panel,t)[0],"pending");
    panel.data = {rows:[]};
    assert.equal(h.liveState(panel,t)[0],"ready");
    panel.problem = "offline";
    assert.equal(h.liveState(panel,t)[0],"warning");
  }
  assert.equal(h.queueLabel({wait_short:"Waits for the CPU on chalk"}),"CPU on chalk");
  assert.equal(h.queueLabel({wait_short:"Waits for room on a machine with browser"}),"capacity");
  assert.equal(h.queueLabel({wait_short:"Waits for CPU or RAM"}),"CPU or RAM");
  assert.equal(h.queueLabel({wait_short:"Waits for a machine with browser"}),"a machine with browser");
  assert.equal(h.queueLabel({warning:"Waiting for GPU memory"}),"GPU memory");
});

test("expanded jobs follow the web field order and values", async () => {
  const {helpers} = await setup();
  const html = await readFile(new URL("../../../internal/coord/dashboard.html", import.meta.url), "utf8");
  const start = html.indexOf("function jobDetails(");
  const web = runInNewContext("(" + html.slice(start, html.indexOf("\n}",start)+2) + ")", {
    esc: v => String(v || ""), requester: () => ({name:"Claude Code", session:"s1"}),
    projectOf: j => j.project, shortMachine: (_,name) => name, jobUse: (_,m) => m || {},
    fmtMem: helpers.memory, fmtCores: c => c.toFixed(1), isSet: Boolean,
    fmtHHMMSS: ms => new Date(ms).toTimeString().slice(0,8),
  });
  const base = {id:"test",project:"app",needs:{cores:2,mem_mb:2048,features:["on:host","cuda"]},created_at:1700000000000};
  const job = {requested_by:"Claude Code (s1)",project:"app",features:["cuda"],cores:2,memory:2048,created:base.created_at};
  for (const [j, use, row] of [
    [{state:"running",machine:"host"}, {cores:0,mem:512,gpu:1024},
      {kind:"job",machine:"host",measured_cpu:true,measured_mem:true,memory:512,job:{...job,gpu:1024}}],
    [{state:"queued",wait_reason:"CPU · memory"}, {}, {kind:"queue",warning:"CPU · memory",job}],
    [{state:"done",exit_code:0,peak_gpu_mem_mb:512}, {}, {kind:"recent",badge:"done",job:{...job,peak_gpu_mem_mb:512}}],
    [{state:"queued",attached_to:"one"}, {}, {kind:"queue",job:{...job,shares:"one"}}],
    [{state:"running",machine:"laptop",place_note:"on the fallback machine laptop: win-pc is offline"}, {},
      {kind:"job",machine:"laptop",job:{...job,placed:"on the fallback machine laptop: win-pc is offline"}}],
    [{state:"queued",place_note:"from its last run"}, {}, {kind:"queue",job:{...job,placed:"from its last run"}}],
    [{state:"done",exit_code:0,artifacts_missing:"no file matches dist"}, {},
      {kind:"recent",badge:"done",job:{...job,artifacts:"didn't come back: no file matches dist"}}],
    [{state:"running"}, {cores:1,mem:512}, {kind:"recent",badge:"running",cpu:1,memory:512,measured_cpu:true,measured_mem:true,job}],
  ]) {
    const fields = [...web({...base,...j},use).matchAll(/<dt>(.*?)<\/dt><dd[^>]*>(.*?)<\/dd>/g)];
    assert.deepEqual(Array.from(helpers.jobFields({id:base.id,...row}), pair=>Array.from(pair)),
      fields.map(([,key,value])=>[key,value.replaceAll("<br>","\n")]));
  }
  for (const badge of ["queued","running"]) assert.ok(!helpers.jobFields({id:base.id,kind:"recent",badge,job}).some(([key]) => key === "Exit"), "a live job has no exit code");
});

test("visible panel refreshes Fleet and Accounts every 2 seconds", async () => {
  for (const [name, delay] of [["fleet", 2000], ["accounts", 2000]]) {
    const start = Date.now();
    const {view} = await setup({view: name});
    assert.ok(view.due >= start + delay && view.due <= Date.now() + delay);
  }
});

test("sign-in opens a terminal only for the selected space and a current account", async () => {
  const {view, host, commands, cx, tasks} = await setup({view: "accounts"});
  const row = view.data.rows[0];
  commands.length = 0;
  view.manage("login", row);
  row.reauth = true;
  host.name = "different";
  view.manage("login", row);
  host.name = "remote";
  view.manage("login", {...row});
  row.account = "--other";
  view.manage("login", row);
  row.account = "Work";
  view.data.demo = true;
  view.manage("login", row);
  view.data.demo = false;
  assert.equal(commands.length, 0);
  view.manage("login", row);
  assert.deepEqual(commands, [["tab.new", "s1", "takt", "accounts", "manage", "login", "claude", "Work"]]);
  assert.ok(view.login);
  view.fetchData(cx);
  await Promise.all(tasks);
  assert.deepEqual(commands[1], ["takt", "panel", "--json", "accounts", "remote"]);
  assert.equal(view.login, null);
});

test("account actions target the current space with fixed argv", async () => {
  const {view, commands} = await setup({view: "accounts"});
  const row = view.data.rows[0];
  for (const provider of ["codex","grok","claude","pi","copilot","agy","cursor","amp","opencode"]) {
    row.provider = provider;
    row.reauth = true;
    for (const action of ["login","remove"]) {
      view.manage(action,row);
      assert.deepEqual(commands.at(-1), ["tab.new","s1","takt","accounts","manage",action,provider,"Work"]);
    }
  }
  view.manage("add");
  assert.deepEqual(commands.at(-1), ["tab.new","s1","takt","accounts","manage"]);
  const n=commands.length;
  // The selected profile, and a provider's only one, can be removed too.
  row.switch=false;
  row.highlight=true;
  view.manage("remove",row);
  assert.deepEqual(commands.at(-1), ["tab.new","s1","takt","accounts","manage","remove","opencode","Work"]);
  view.manage("other",row);
  assert.equal(commands.length,n+1);
});

test("permission changes require a supported agent and stay on the confirmed host", async () => {
  const {view,cx,host,commands}=await setup({view:"accounts"});
  view.fetchData(cx);
  const p={id:"codex",name:"Codex",skip:false,supported:false};
  view.data.permissions=[p];
  view.askPermission(p,cx);
  assert.equal(view.pending,null);
  p.supported=true;
  view.askPermission(p,cx);
  const action=view.pending;
  assert.deepEqual(Array.from(action.args),["accounts","skip-permissions","codex","on"]);
  assert.match(action.impact,/sandbox/);
  host.name="other";
  view.pending=null;
  view.fetchData(cx,action);
  assert.equal(commands.length,2);
  assert.ok(commands.every(c => c[1] === "panel"));
});

test("start pins one profile and opens instructions on the active host", async () => {
  const {view, commands, cx} = await setup({view:"accounts"});
  view.fetchData(cx);
  commands.length = 0;
  const row = view.data.rows[0];
  row.provider = "codex";
  row.reauth = false;
  view.manage("start",row);
  view.manage("instructions");
  row.reauth = true;
  view.manage("start",row);
  row.reauth = false;
  row.account = "--other";
  view.manage("start",row);
  view.demo = true;
  view.manage("instructions");
  assert.deepEqual(commands, [
    ["tab.new","s1","takt","agent","--account","Work","--","codex"],
    ["tab.new","s1","takt","accounts","edit-instructions"]
  ]);
});

test("the dashboard keeps update progress separate from setup fixes", async () => {
  const html = await readFile(new URL("../../../internal/coord/dashboard.html", import.meta.url), "utf8");
  const code = html.slice(html.indexOf("function upgradeStatus("), html.indexOf("// Wake an asleep machine"));
  const updateOpen = new Set();
  const web = runInNewContext(code + "\n({upgradeStatus, otherNotes})", {updateOpen, esc: String});
  const machine = {name:"atlas", online:true, readiness:[
    {what:"update to 1.2.3", detail:"unavailable", fix:"install"},
    {what:"Git", fix:"install git"}
  ]};
  assert.equal(web.otherNotes(machine).length, 1);
  assert.match(web.upgradeStatus(machine), /Couldn’t update to 1.2.3/);
  assert.doesNotMatch(web.upgradeStatus(machine), /unavailable/);
  updateOpen.add(machine.name);
  assert.match(web.upgradeStatus(machine), /unavailable.*install/);
  machine.upgrade = "Upgrading… 42%";
  assert.match(web.upgradeStatus(machine), /Upgrading… 42%/);
  assert.doesNotMatch(web.upgradeStatus(machine), /install/);
});

test("one Wake click during a refresh opens the confirmation and runs only once", async () => {
  const {view, host, cx, commands, tasks} = await setup();
  const machine = {kind:"machine", title:"mini", host:{can_wake:true}};
  view.data.rows = [machine];
  let release;
  host.result = new Promise(resolve => { release = resolve; });
  view.fetchData(cx);
  view.fetchData(cx);
  assert.equal(commands.length, 2, "one background read at a time");
  const wake = () => view.machineAction(machine, "Wake", ["wake","mini"], cx);
  wake();
  assert.equal(view.pending?.title, "Wake on mini?");
  const action = view.pending;
  view.pending = null;
  host.result = null;
  view.fetchData(cx, action);
  wake();
  assert.equal(view.pending, null, "still locked while executing the confirmed command");
  await tasks.at(-1);
  release({code:1, stdout:""});
  await Promise.all(tasks);
  assert.equal(view.problem, null, "an older read cannot overwrite the action result");
  assert.equal(view.data.rows[0].title, "Test");
  assert.deepEqual(commands.slice(2), [["takt","wake","mini","remote"], ["takt","panel","--json","fleet","remote"]]);
});

test("an account confirmation stays tied to the visible row through a background read", async () => {
  const {view, host, cx, tasks} = await setup({view:"accounts"});
  const row = view.data.rows[0];
  host.result = {code:0, stdout:JSON.stringify({view:"accounts", rows:[]})};
  view.fetchData(cx);
  view.ask(row, false, cx);
  await Promise.all(tasks);
  assert.equal(view.pending?.title, "Switch Test to Work?");
  assert.equal(view.data.rows[0], row);
});

const A = "20260101-000000-0000000a", B = "20260101-000000-0000000b", C = "20260101-000000-0000000c";
// A Fleet with one machine, a running job and two queued ones.
async function managed(data = {}) {
  const all = await setup();
  const rows = [
    {kind:"machine", title:"win-pc", host:{online:true, sleep_ask:"1 running job goes back.", jobs_off_ask:"1 running job goes back.", requeue:true}},
    {kind:"job", id:A, title:"build", badge:"running", machine:"win-pc", ask:"It runs on win-pc and stops now."},
    {kind:"queue", id:B, title:"lint", badge:"queued", down:C, ask:"It leaves the queue."},
    {kind:"queue", id:C, title:"docs", badge:"queued", up:B, ask:"It leaves the queue."},
  ];
  const fleet = {view:"fleet", admin:true, panel_actions:true, job_actions:true, rows, log:[], ...data};
  all.host.answers = {panel: () => ({code:0, stdout:JSON.stringify(fleet)})};
  all.settle = async () => { for (let n = 0; n < all.tasks.length; n++) await all.tasks[n]; };
  all.view.fetchData(all.cx);
  await all.settle();
  all.commands.length = all.timers.length = 0;
  all.row = id => all.view.data.rows.find(r => r.id === id || r.title === id);
  all.confirm = async () => {
    const action = all.view.pending;
    all.view.pending = null;
    all.view.fetchData(all.cx, action);
    await all.settle();
  };
  all.fleet = fleet;
  all.ran = () => all.commands.filter(c => c[1] !== "panel").map(c => c.slice(1).join(" "));
  return all;
}

test("job buttons follow the job and the coordinator", async () => {
  const {helpers} = await setup();
  const names = j => Array.from(helpers.jobButtons({id:A,...j}));
  assert.deepEqual(names({kind:"job",badge:"running"}), ["log","cancel"]);
  assert.deepEqual(names({kind:"queue",badge:"queued",up:B,down:C}), ["log","up","down","cancel"]);
  assert.deepEqual(names({kind:"queue",badge:"queued",down:C}), ["log","down","cancel"]);
  assert.deepEqual(names({kind:"recent",badge:"done"}), ["log"]);
  assert.deepEqual(names({kind:"recent",badge:"queued"}), [], "a live job has its buttons on its own row");
  assert.deepEqual(names({kind:"queue",id:undefined}), [], "an upload has no ID");
  assert.deepEqual(names({kind:"queue",id:"--help"}), []);
  for (const data of [{job_actions:false}, {demo:true}]) {
    const {view, cx, row, ran} = await managed(data);
    for (const what of ["log","up","down","cancel"]) view.jobAction(row(B), what, cx);
    assert.deepEqual([view.pending, view.log, view.acting], [null, null, null]);
    assert.deepEqual(ran(), []);
  }
});

test("moving a job is one click, past the neighbour the person saw", async () => {
  const {view, cx, row, ran, settle, host} = await managed();
  view.jobAction(row(B), "up", cx);
  assert.deepEqual(ran(), [], "nothing is above it");
  view.jobAction(row(B), "down", cx);
  assert.equal(view.acting.key, "j:"+B);
  view.jobAction(row(C), "up", cx);
  await settle();
  assert.deepEqual(ran(), [`move ${B} down --past ${C} remote`], "one action at a time");
  assert.equal(view.acting, null);
  host.answers.move = {code:1, stdout:"", stderr:"takt: the queue changed\n"};
  view.jobAction(row(C), "up", cx);
  await settle();
  assert.deepEqual({...view.said.get("j:"+C)}, {bad:true, text:"the queue changed"});
  assert.equal(view.data.rows.length, 4, "the fleet stays visible after a refusal");
  assert.equal(view.problem, null);
});

test("cancelling a job asks first, and the question expires", async () => {
  const {view, cx, row, ran, confirm, timers} = await managed();
  view.jobAction(row(A), "cancel", cx);
  assert.equal(view.pending.title, "Cancel build?");
  assert.equal(view.pending.note, "It runs on win-pc and stops now.");
  assert.deepEqual([view.pending.no, view.pending.yes], ["Keep it", "Cancel job"]);
  view.pending.expires = Date.now() - 1;
  timers.pop()();
  assert.equal(view.pending, null);
  assert.deepEqual(ran(), []);
  view.fetchData(cx);
  await Promise.resolve();
  view.jobAction(row(A), "cancel", cx);
  await confirm();
  assert.deepEqual(ran(), [`cancel ${A} remote`]);
});

test("a question takes a yes only once it could be read", async () => {
  const fleet = async open => { const all = await managed(); open(all); return all; };
  const account = async open => { const all = await setup({view:"accounts"}); all.commands.length = all.timers.length = 0; await open(all); return all; };
  for (const [what, all] of [
    ["cancelling a job", await fleet(({view, cx, row}) => view.jobAction(row(A), "cancel", cx))],
    ["sleeping", await fleet(({view, cx, row}) => view.sleep(row("win-pc"), cx))],
    ["turning jobs off", await fleet(({view, cx, row}) => view.machineAction(row("win-pc"), "", ["machine","set","win-pc","--jobs","off"], cx))],
    ["waking", await fleet(({view, cx, row}) => view.wake(row("win-pc"), cx))],
    ["switching accounts", await account(({view, cx}) => view.ask(view.data.rows[0], false, cx))],
    ["skipping permissions", await account(({view, cx}) => {
      const p = {id:"codex", name:"Codex", skip:false, supported:true};
      view.data.permissions = [p];
      view.askPermission(p, cx);
    })],
    ["cleaning up scratch", await account(async ({view, cx, host, tasks}) => {
      host.answers = {gc: argv => ({code:0, stdout:JSON.stringify({dry_run:argv.includes("--dry-run"), folders:[{removed:true}]})})};
      view.reviewScratch(cx);
      await Promise.all(tasks);
    })],
  ]) {
    const {view, cx, commands, timers} = all, action = view.pending;
    assert.ok(action, what);
    commands.length = 0;
    view.confirmation({});
    view.confirmed(action, cx);
    timers.pop()();
    view.confirmed(action, cx);
    assert.equal(view.pending, action, what + ": the question stays");
    assert.deepEqual(commands, [], what);
    action.since -= 500;
    timers.pop()();
    view.confirmed(action, cx);
    assert.equal(view.pending, null, what);
    assert.deepEqual(commands[0], ["takt", ...action.args, "remote"], what);
  }
});

test("a question waits from when it is first drawn, and starts over once its window is back", async () => {
  const {view, cx, row, host, timers, ran} = await managed();
  view.jobAction(row(A), "cancel", cx);
  const action = view.pending;
  const tick = () => { timers.pop()(); view.confirmed(action, cx); };
  // The window stalls and draws nothing.
  await new Promise(resolve => setTimeout(resolve, 550));
  tick();
  assert.equal(view.pending, action, "answered before it was drawn");
  view.confirmation({});
  tick();
  assert.equal(view.pending, action, "answered as soon as it was drawn");
  assert.ok(action.since);
  // Drawn a while ago: two draws often share one millisecond.
  const since = action.since -= 100;
  view.confirmation({});
  assert.equal(action.since, since, "drawing it again doesn't start its time over");
  // The window is hidden for longer than the wait. A panel hidden alone, by a
  // layout or another space, doesn't start over: see README.md.
  host.visible = false;
  action.since -= 500;
  tick();
  action.since -= 500;
  host.visible = true;
  tick();
  assert.equal(view.pending, action, "answered as soon as the window was back");
  action.since -= 500;
  tick();
  assert.equal(view.pending, null);
  assert.deepEqual(ran(), [`cancel ${A} remote`]);
});

test("while one command runs, the others are grey and say what they wait for", async () => {
  const {view, cx, row, host, tasks, fleet} = await managed({log:[{kind:"event",id:"7",title:"win-pc · image",detail:"The download failed",badge:"failed",retryable:true,at:1e12}]});
  const pc = row("win-pc"), mini = {kind:"machine", title:"mini", badge:"ready", host:{online:true, can_wake:true}};
  fleet.rows.push(mini);
  view.data.rows.push(mini);
  view.toggleLog();
  const t = {muted:"muted", green:"green"}, waits = "Waits for: Putting win-pc to sleep…";
  view.hovered = "mini";
  // Every button that runs a command: a menu's, a job's, an event's and Wake.
  const drawn = m => {
    view.menu = null;
    view.openMenu(m);
    const box = {menu:view.settings(m, t)};
    view.expanded.add("job-"+B);
    const content = element();
    view.fleet(content, t);
    const buttons = [box.menu, content].flatMap(e => e.all).filter(e => e.calls.on_click && /^(jobs|auto-sleep|interactive|fallback|trusted|check|sleep|up|down|.*-(apply|reset)|(cancel|down)-[0-9].*|(retry|dismiss)-7|wake-mini)$/.test(e.calls.id?.[0]));
    return {text: box.menu.text, buttons, ids: buttons.map(b => b.calls.id[0])};
  };
  let done;
  host.answers.sleep = () => new Promise(resolve => { done = resolve; });
  view.sleep(pc, cx);
  const action = view.pending;
  view.pending = null;
  view.fetchData(cx, action);
  assert.doesNotMatch(drawn(pc).text, /Waits for/, "its own row says so already");
  const busy = drawn(mini);
  assert.ok(busy.text.includes(waits));
  for (const id of ["jobs","interactive-cores-apply","interactive-cores-reset","check","sleep","up","cancel-"+B,"down-"+B,"retry-7","dismiss-7","wake-mini"])
    assert.ok(busy.ids.includes(id), id + " is one of them: " + busy.ids);
  for (const b of busy.buttons) assert.deepEqual([...b.calls.text_color, ...b.calls.tooltip], ["muted", waits], b.calls.id[0]);
  done({code:0, stdout:""});
  await Promise.all(tasks);
  const free = drawn(mini);
  assert.doesNotMatch(free.text, /Waits for/);
  for (const b of free.buttons) assert.notEqual(b.calls.tooltip?.[0], waits, b.calls.id[0]);
  assert.deepEqual([...free.buttons.find(b => b.calls.id[0] === "jobs").calls.text_color], ["green"]);
});

test("a Fleet command that ends leaves the Accounts tab's question alone", async () => {
  const {view, cx, row, host, tasks, commands} = await managed();
  let done;
  host.answers.sleep = () => new Promise(resolve => { done = resolve; });
  view.sleep(row("win-pc"), cx);
  const sleep = view.pending;
  view.pending = null;
  view.fetchData(cx, sleep);
  view.reset("remote", "accounts");
  host.answers.panel = {code:0, stdout:JSON.stringify({view:"accounts", rows:[{title:"Test", provider:"claude", account:"Work", switch:true}]})};
  view.fetchData(cx);
  await tasks.at(-1);
  view.ask(view.data.rows[0], false, cx);
  const action = view.pending;
  done({code:0, stdout:"takt: win-pc is going to sleep.\n"});
  await Promise.all(tasks);
  assert.equal(view.acting, null);
  assert.equal(view.pending, action);
  view.pending = null;
  view.fetchData(cx, action);
  await Promise.all(tasks);
  assert.ok(commands.some(c => c.join(" ") === "takt accounts use claude Work remote"));
});

test("a machine sleeps under its jobs only once they are back in the queue", async () => {
  for (const [data, want, note] of [[{}, "sleep win-pc --requeue remote", "1 running job goes back."], [{job_actions:false}, "sleep win-pc remote", ""]]) {
    const {view, cx, row, ran, confirm, host, fleet} = await managed(data);
    host.answers.sleep = () => { fleet.rows[0].badge = "asleep"; return sleeping; };
    const sleeping = {code:0, stdout:"takt: win-pc is going to sleep. The job it ran went back to the queue. 1 --here job was ended, and doesn't run again by itself (20260101-000000-0000000e). Run jobs here is off there now. takt wake win-pc brings it back, and takt machine set win-pc --jobs on lets it run jobs again.\n"};
    view.sleep(row("win-pc"), cx);
    assert.equal(view.pending.title, "Put win-pc to sleep?");
    assert.equal(view.pending.note, note);
    await confirm();
    assert.deepEqual(ran(), [want]);
    const {bad, text} = view.said.get("m:win-pc");
    assert.deepEqual([bad, text], [false, "win-pc is going to sleep. The job it ran went back to the queue. 1 --here job was ended, and doesn't run again by itself (20260101-000000-0000000e). Run jobs here is off there now."]);
    for (const [online, badge, said] of [[true, "asleep", true], [false, "Asleep", true], [true, "jobs off", false]]) {
      row("win-pc").host.online = online;
      row("win-pc").badge = badge;
      view.watchWaking();
      assert.equal(view.said.has("m:win-pc"), said, "it says so until the machine slept and is back");
    }
  }
});

test("going to sleep is over with that sleep, whatever the panel saw of it", async () => {
  // What each read says of win-pc after the command: its badge, when it fell asleep, and whether its link is up.
  for (const [what, ...reads] of [
    ["its link stayed up", ["asleep", 1, true], ["jobs off", 0, true]],
    ["its link dropped", ["asleep", 1, true], ["Asleep", 1, false], ["ready", 0, true]],
    ["an older takt says since when only then", ["asleep", 0, true], ["Asleep", 1, false], ["ready", 0, true]],
    ["it woke before the first read", ["ready", 0, true]],
    ["it sleeps again, unwatched", ["Asleep", 1, false], ["Asleep", 2, false]],
    ["it went offline meanwhile", ["Asleep · won't wake", 1, false], ["offline", 0, false]],
    ["it left the fleet", ["Asleep", 1, false], null],
  ]) {
    const {view, cx, row, confirm, host, fleet, settle} = await managed();
    const pc = fleet.rows[0];
    const next = read => {
      if (!read) return fleet.rows.shift();
      [pc.badge, pc.at, pc.host.online] = read;
    };
    host.answers.sleep = () => { next(reads[0]); return {code:0, stdout:"takt: win-pc is going to sleep.\n"}; };
    view.sleep(row("win-pc"), cx);
    await confirm();
    for (const [i, read] of reads.entries()) {
      if (i) { next(read); view.fetchData(cx); await settle(); }
      assert.equal(view.said.has("m:win-pc"), i < reads.length - 1, `${what}, read ${i + 1}`);
    }
  }
});

test("refreshes go on while a machine falls asleep, and another host shows none of it", async () => {
  const {view, cx, row, host, tasks, commands} = await managed();
  let done;
  host.answers.sleep = () => new Promise(resolve => { done = resolve; });
  view.sleep(row("win-pc"), cx);
  const action = view.pending;
  view.pending = null;
  view.fetchData(cx, action);
  assert.match(view.acting.text, /^Putting win-pc to sleep/);
  view.fetchData(cx);
  await tasks.at(-1);
  assert.equal(commands.at(-1)[1], "panel");
  assert.ok(view.acting, "a refresh doesn't end it");
  view.jobAction(row(A), "cancel", cx);
  assert.equal(view.pending, null, "one action at a time");
  view.reset("remote", "accounts");
  assert.ok(view.acting, "nor does the other tab");
  view.reset("other", "fleet");
  assert.equal(view.acting, null);
  done({code:1, stdout:"", stderr:"takt: it failed"});
  await Promise.all(tasks);
  assert.equal(view.said.size, 0, "what happened on one host isn't said on another");
});

test("jobs held on a machine out of reach are named", async () => {
  const {view, cx, row, host, confirm} = await managed();
  host.answers.machine = {code:0, stdout:`takt: jobs off on win-pc since 12:03: Takt starts nothing there and doesn't sleep or wake it; Takt can't reach it, and 1 job may still run there, so Takt doesn't start it twice (takt cancel ${A} gives it up). takt machine set win-pc --jobs on lets it run jobs again\n`};
  view.machineAction(row("win-pc"), "Turn Run jobs here off", ["machine","set","win-pc","--jobs","off"], cx, {tell:true});
  await confirm();
  const say = view.said.get("m:win-pc");
  assert.ok(say.bad);
  assert.match(say.text, new RegExp(`takt cancel ${A} gives it up\\)\\.$`));
});

test("waking goes on without the command, until the machine is there or its event says why not", async () => {
  for (const [change, want] of [
    [f => { f.rows[0].host.online = true; }, {text:"win-pc is awake"}],
    [f => { f.log.push({kind:"event",id:"8",machine:"win-pc",title:"win-pc",detail:"didn't come back"}); }, {bad:true,text:"didn't come back"}],
  ]) {
    const all = await managed({log:[{kind:"event",id:"7",machine:"win-pc",title:"win-pc",detail:"an older one"}]});
    const {view, cx, row, ran, confirm, fleet, settle} = all;
    fleet.rows[0].host.online = false;
    view.data.rows[0].host.online = false;
    view.wake(row("win-pc"), cx);
    await confirm();
    assert.deepEqual(ran(), ["wake win-pc --no-wait remote"]);
    assert.ok(view.waking.has("win-pc"));
    change(fleet);
    view.fetchData(cx);
    await settle();
    assert.equal(view.waking.size, 0);
    assert.deepEqual({...view.said.get("m:win-pc")}, want);
  }
  const {view, cx, row, ran, confirm} = await managed({job_actions:false});
  view.wake(row("win-pc"), cx);
  await confirm();
  assert.deepEqual(ran(), ["wake win-pc remote"], "an older coordinator knows no --no-wait");
});

test("a log is read once someone opens it, as text, from where it stopped", async () => {
  const {view, cx, row, ran, settle, host, timers} = await managed();
  const parts = [
    {offset:0, next:30, size:60, state:"running", text:"<img onerror=x>\n", open:""},
    {offset:30, next:60, size:60, state:"running", text:"two\n", open:"chunk 1"},
    {offset:60, next:60, size:60, state:"running", text:"", open:"chunk 2"},
    {offset:60, next:70, size:70, state:"done", text:"three\n", open:""},
  ];
  host.answers.logs = () => ({code:0, stdout:JSON.stringify(parts.shift())});
  assert.deepEqual(ran(), []);
  view.jobAction(row(A), "log", cx);
  const step = async () => { timers.pop()(); await settle(); };
  await settle();
  assert.equal(view.log.log.text, "<img onerror=x>\n");
  await step();
  assert.deepEqual([view.log.log.text, view.log.log.open], ["<img onerror=x>\ntwo\n", "chunk 1"]);
  assert.equal(host.scroll.items.length, 1, "someone who scrolled up stays there");
  host.scroll.y = 300;
  await step();
  assert.equal(host.scroll.items.length, 2, "at its end the log follows");
  assert.equal(view.log.log.open, "chunk 2", "the open line is replaced");
  await step();
  assert.equal(view.log.log.text, "<img onerror=x>\ntwo\nthree\n");
  assert.deepEqual(ran(), [`logs ${A} --json remote`, `logs ${A} --json --offset 30 remote`, `logs ${A} --json --offset 60 remote`, `logs ${A} --json --offset 60 remote`]);
  assert.equal(timers.length, 0, "a job that ended writes no more");
  view.jobAction(row(A), "log", cx);
  assert.equal(view.log, null, "the button closes it too");
});

test("a log far behind is read from its end, with a pause between reads", async () => {
  const {view, cx, row, ran, settle, host, timers} = await managed();
  const delays = [], after = cx.timer.after;
  cx.timer.after = (ms, callback) => { delays.push(ms); after(ms, callback); };
  const parts = [
    {offset:0, next:65536, size:327680, state:"running", text:"one\n"},
    {offset:65536, next:131072, size:900000, state:"running", text:"two\n"},
    {offset:834464, next:900000, size:900000, state:"running", text:"end\n"},
    {offset:900000, next:900004, size:900004, state:"running", text:"new\n"},
  ];
  host.answers.logs = () => ({code:0, stdout:JSON.stringify(parts.shift())});
  view.jobAction(row(A), "log", cx);
  for (let n = 0; n < 4; n++) { if (n) timers.pop()(); await settle(); }
  assert.deepEqual(ran(), [`logs ${A} --json remote`, `logs ${A} --json --offset 65536 remote`, `logs ${A} --json remote`, `logs ${A} --json --offset 900000 remote`]);
  assert.equal(view.log.log.text, "end\nnew\n");
  assert.equal(view.log.hint, "Earlier lines: takt logs " + A);
  assert.deepEqual(delays, [250, 250, 2000, 2000]);
});

test("a log ends with its host and says why it can't be read", async () => {
  const {view, cx, row, ran, settle, host, timers} = await managed();
  host.answers.logs = {code:0, stdout:JSON.stringify({offset:0, next:2, size:2, state:"running", text:"a\n"})};
  view.jobAction(row(A), "log", cx);
  await settle();
  host.visible = false;
  timers.pop()();
  assert.equal(ran().length, 1, "a hidden window reads nothing");
  host.visible = true;
  host.name = "other";
  timers.pop()();
  assert.equal(view.log, null);
  assert.equal(ran().length, 1);
  host.name = "remote";
  host.answers.logs = {code:1, stdout:"", stderr:"takt: the log was removed after 14 days\n"};
  view.jobAction(row(A), "log", cx);
  await settle();
  assert.equal(view.log.hint, "the log was removed after 14 days");
  assert.equal(timers.length, 0);
});

test("logs merge as on the web dashboard", async () => {
  const {helpers} = await setup();
  const html = await readFile(new URL("../../../internal/coord/dashboard.html", import.meta.url), "utf8");
  const start = html.indexOf("function mergeLog(");
  const web = runInNewContext("(" + html.slice(start, html.indexOf("\n}",start)+2) + ")");
  const before = {text:"one\n", next:4, cut:false};
  for (const [log, part] of [
    [null, {offset:0,next:4,size:9,state:"running",text:"one\n",open:"tw"}],
    [null, {offset:90,next:94,size:94,state:"done",text:"end\n"}],
    [before, {offset:4,next:8,size:8,state:"running",text:"two\n",open:"50%"}],
    [before, {offset:0,next:2,size:2,state:"queued",text:"a\n"}],
    [before, {offset:4,next:8,size:900000,state:"running",text:"two\n"}],
    [before, {offset:4,next:9000,size:9000,state:"done",text:"x\n".repeat(3000)}],
    [before, {offset:4,next:300004,size:300004,state:"done",text:"y".repeat(299000)+"\nlast\n"}],
  ]) assert.deepEqual({...helpers.mergeLog(log,part)}, {...web(log,part)});
  assert.equal(helpers.logHint(A,{text:"",open:"",over:true}), "It wrote no output");
  assert.equal(helpers.logHint(A,{text:"a",cut:true}), "Earlier lines: takt logs "+A);
});

test("a refusal is one plain line", async () => {
  const {helpers} = await setup();
  assert.equal(helpers.said("takt: \u001b[31mno\u001b[0m\n  such job\u202e\n"), "no such job");
  assert.equal(helpers.said(undefined), "");
  assert.equal(helpers.said("x".repeat(999)).length, 400);
});
