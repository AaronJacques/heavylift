# Takt for Orca

Takt's Fleet and Accounts in [Orca](https://orca.dev)'s right sidebar. The
panel is a port of the [Herdr desktop panel](../herdr/README.md), which is
its source of truth: the same two tabs, rows, readings, charts, menus,
wording, confirmations and two-second refresh. Change both together.

The page (`src/panel.ts`) draws what `takt panel --json VIEW` returns. A
frame in Orca cannot start a program, so it asks the plugin's worker
(`src/worker.ts`), which runs `takt` on the computer Orca runs on. The
worker runs only the commands the Herdr panel runs (`allowed` and
`allowedTab` in `src/logic.ts`) and refuses anything else. For jobs these are
`cancel`, `move ... --past`, and `logs ... --json`, each with a full job ID.

A job's log is read only once someone selects **Log**, a part at a time, and
goes into the page as text, never as HTML. A command that ends jobs has 90
seconds (`patience`), more than the 45 a machine's jobs get to stop. The
panel keeps refreshing meanwhile, and shows what Takt says if it refuses.

## Try it

Orca 1.4.248 or newer, with Takt installed on the same computer.

```sh
orca plugin dev load extensions/orca
```

Orca lists what the plugin may do and prints the command that approves it.
The panel then appears as **Takt** in the right sidebar.

## Orca's plugin directory

Orca's community directory lists a repository that carries the
`orca-plugin` topic, from its newest `vX.Y.Z` tag. `orca-catalog.json` at
the repository's root tells it the plugin lives in `extensions/orca`, as
`aaronjacques.takt`, and pins each version to a commit and a hash of its
files. The first half of that id is the repository's owner in lower case, the
second the `id` in `orca-plugin.json`. The directory shows the plugin as
**Heavylift**, which builds on [Takt](https://github.com/crmne/takt). Its
panel is still called **Takt**, after the program it runs.

A change to anything in `extensions/orca`, this file included, changes that
hash. Before the release that ships it:

1. Raise `version` in `orca-plugin.json` and commit everything in
   `extensions/orca`.
2. Put what `release-entry` prints first in the entry's `releases`, above the
   older ones. Add `license`, `repository` and `homepage`, which it leaves out.
3. Validate the catalog and commit it on its own.

```sh
orca plugin release-entry extensions/orca
orca plugin validate orca-catalog.json
```

The entry names the first commit, so don't amend, rebase or squash that one
afterwards: Orca downloads exactly it. `logic.test.mjs` fails between the two
commits, while the catalog still names the older version. The release's tag
goes on the second commit or a later one on `main`.

Orca asks for three kinds of access:

- **Run its own code**: the worker that runs `takt`.
- **Read workspaces** and **open terminals**: Add account, Remove, Sign in
  again, Edit AGENTS.md and the start button open a terminal in the
  focused workspace, as the Herdr panel opens a tab.
- **Focus terminals**: to show that terminal once it opens.

## Check the panel

```sh
node --experimental-vm-modules --test extensions/orca/logic.test.mjs
node --test extensions/orca/panel.test.mjs
orca plugin validate extensions/orca
```

`logic.test.mjs` runs the port's rules against the Herdr panel's own functions
on the same inputs, so a change to one that the other does not follow fails.
`panel.test.mjs` runs the panel in headless Chromium with real mouse and key
events and a stand-in for Orca. It is skipped without `chromium` or
`google-chrome` on the PATH.

For screenshots use a separate Orca with its own home folder, and a `takt`
on its PATH that answers `panel --json VIEW` with `takt panel --demo --json
VIEW`, so no real account or job is captured. `orca plugin shot local.takt
--width 354` saves the panel as Orca draws it. Compare narrow (280, 354)
and wide (over 980) captures in both themes with the Herdr panel at the
same widths.

## Differences from the Herdr panel

Each of these is forced by Orca. Anything else that differs is a bug.

- **Always this computer.** Orca runs a plugin's worker on the desktop,
  whatever host the focused workspace is on. The panel reads the desktop's
  Takt, and confirmations say "This computer". Herdr's panel follows the
  selected space's machine.
- **No Takt Sidebar command.** Orca places panels in its right sidebar
  itself, so there is no layout to edit, and no pane to rename.
- **Provider icons ship with the plugin.** Herdr supplies the provider
  icons to its panel. Orca gives a frame none, so the plugin carries
  Herdr's own in `images/providers`, with their notices, and draws them
  the same way.
- **Terminals for tabs.** Account commands open in a terminal of the
  focused workspace. With no workspace focused they do nothing, as in
  Herdr with no active space.
- **Waking on an older coordinator.** Without `takt wake --no-wait` the
  command waits for the machine, and Orca lets a page wait two minutes at
  most. The panel then says it got no answer, though the machine may still
  wake. Herdr waits longer.
- **Orca's fonts, tooltips and scrollbar.** Surfaces, text, borders and
  fonts come from Orca's theme, as Herdr's do in its panel. Priority, chart
  and status colors are Takt's, the same in both.
- **No demo setting.** Herdr's `demo` prop exists for its gallery preview.
  The Orca panel shows the Demo state only when Takt itself returns demo
  data.
