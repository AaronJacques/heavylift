# Contributing

## Build and check

```sh
script/check   # gofmt, vet and build for Linux, macOS and Windows, then go test
CGO_ENABLED=0 go build -o ~/.local/bin/takt ./cmd/takt
```

The tests never see your home folder. `script/check` gives them an empty one
and fails when they leave something in it: a package whose tests write to the
home folder calls `testhome.Use` in its `TestMain` (`internal/testhome`).

It ends with how many tests were skipped on your computer and why. They don't
make it fail, but nothing checked what they test: Docker, systemd, Windows and
real hardware each need a computer that has them.

Run the check through Takt when Takt is running: `takt run --here -- script/check`.

## Try it on a simulated fleet

`script/simfleet` runs a coordinator, a Windows PC with a GPU (`win-pc`) and a
Mac laptop (`laptop`) on your computer, to see scheduling, sleep and wake, and
lost connections without other machines. It has only been run on macOS.

```sh
script/simfleet up       # prints the dashboard's address
script/simfleet status
cd ~/webapp              # a git repository with a Dockerfile
/path/to/takt/script/simfleet takt laptop run -- echo hello   # runs on win-pc
script/simfleet sleep win-pc                   # the next job wakes it
script/simfleet cut win-pc                     # restore brings its network back
script/simfleet set win-pc gpu=95 vram=9000 temp=83
script/simfleet up --fallback                  # the laptop stands in for a PC that is off
script/simfleet help     # the rest
script/simfleet down
```

Every machine has its own home in the fleet's folder and listens on 127.0.0.1
only. Your own Takt, its settings and your network are left alone, and wake
packets go to the fleet, never to a real machine. On its machines `tart`,
`docker`, `launchctl` and `sudo` are stand-ins that refuse, so nothing there
reaches your VMs, containers or services, and each reports a disk of its own,
however full yours is. Jobs do run on your computer, as you: a container job
without its container, a Windows job in a POSIX shell. There is no WSL, no Job
Object and no GPU behind the figures, so those still need a real machine.

To look at a panel, use the dashboard's address, or
`script/simfleet takt "" panel fleet` for the terminal one. For the Orca panel,
start a separate Orca with its own home folder and a program called `takt`
first on its PATH:

```sh
#!/bin/sh
exec /path/to/takt/script/simfleet takt laptop "$@"
```

A test starts a fleet with `simfleet.Start(t, simfleet.WinPC(),
simfleet.Laptop())`; `internal/simfleet/fleet_test.go` shows how. The fleet's
code is built with the `taktsim` tag and is never part of a release.

## Release

[PACKAGING.md](PACKAGING.md) has the release steps, signing and the packages.
