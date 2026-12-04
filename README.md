<p align="center">
  <img src="assets/readme-sand-cutout.png" width="760" alt="sand, with a golden sandcastle branching into three smaller copies above a turquoise wave">
</p>

# sand

A small orchestrator for experimental AI sandboxes: boot a container image in a
gVisor-family runtime, fork running sandboxes instead of cold-booting new ones,
and compare runtimes under the same commands.

Created in [T3 Code](https://t3.codes).

- **Library first.** `sand` is a Go package; the CLI is a thin layer over it and
  a daemon will be another.
- **Runtimes are external binaries.** An adapter drives each one. No runtime
  code is vendored here.
- **Rootless, daemonless, multi-instance.** All state lives under one root
  directory, written with atomic renames. No network inside sandboxes yet.

## Quick start

Needs Go and, for the gVisor adapter, `mkfs.erofs` (erofs-utils). On NixOS:
`nix shell nixpkgs#go nixpkgs#erofs-utils`.

```sh
go build -o sand ./cmd/sand
./sand doctor                         # what this host supports
./sand runtime install gvisor         # official release; `ttc` also available
docker save python:3.12-alpine | ./sand image import -

./sand run python python -c 'print(1)'            # cold single-shot run

T=$(./sand run -d python python -c 'import json, time; time.sleep(1e9)')
./sand pause $T                                    # freeze it into a template
./sand run -from $T python -c 'print("warm")'      # fork, exec, remove the child
./sand fork -n 100 $T                              # 100 running children
./sand ps                                          # or `./sand top` for the live view
./sand bench -n 100 -c 8 -from $T true             # latency and throughput
./sand rm -a
```

The root directory is `-root`, then `$SAND_ROOT`, then `~/.local/share/sand`.

## Model

A **sandbox** is booted from an **image** by a **runtime**. Sandboxes form a
tree: `fork` clones one with its processes, memory and filesystem. A paused
sandbox is a template; forking it is cheaper because its state cannot change.
Both uses are the same verb:

- template → N children: `pause` once, then `fork` or `run -from`.
- branching a live sandbox mid-task: `fork` a running one.

## Runtimes

| Name | Adapter | Fork | Isolation between forks |
|---|---|---|---|
| `gvisor` | `runsc` | checkpoint + restore | separate process per sandbox |
| gVisor with the fork RFC | `runsc` | copy-on-write from a native template; checkpoint + restore otherwise | separate process per sandbox |
| `ttc` | `ttc` | live copy-on-write | one shared Sentry per fork family |

`gvisor` is stock gVisor. Every sandbox is one gVisor process with an EROFS
root shared read-only across sandboxes and writes kept in its own memory.
Unprivileged users run it inside a single-ID user namespace.

`ttc` is [TimeTravelContainer](https://github.com/NVlabs/TimeTravelContainer).
Its own documentation says it is not a production security boundary, so use it
for experiments rather than for untrusted code.

A gVisor fork that keeps the `runsc` CLI needs no code, only an entry:

```sh
./sand runtime add myfork -adapter runsc -bin /path/to/runsc -platform kvm
```

### Copy-on-write fork (gVisor RFC)

The sibling repository `sand-gvisor` carries the upstream sandbox-fork RFC
([gvisor#17850](https://github.com/gvisor/gvisor/issues/17850)) plus
`runsc template` and `runsc fork` commands. Build it with its `sand-build.sh`
(needs Docker), then:

```sh
sand runtime add fork -adapter runsc -bin ../sand-gvisor/bin/runsc -platform kvm -- --directfs=false
T=$(sand run -d -rt fork -template python python -c 'import json')   # the command is warm-up
sand run -from $T python -c 'print("warm")'
sand fork -n 100 $T
```

A template boots with `-template` instead of being paused later, because the
RFC freezes a sandbox only when its own workload asks. The command runs as
warm-up and the sandbox freezes when it exits; this needs `/bin/sh` in the
image. A command that requests the checkpoint itself (it writes `1` to
`/proc/gvisor/checkpoint` and reads the same descriptor) stays alive as the
main process of every child.

Constraints of the RFC code: KVM only, and real root (or root in a user
namespace with a full ID range, such as a privileged rootless Docker
container), because it needs `--directfs=false`. Removing a template kills the
sandboxes forked from it. Forking a child of a template falls back to
checkpoint + restore, so live branching works on this runtime too.

A runtime with a different interface needs an adapter: one file that
implements `sand.Runtime` (and `Forker`, `Pauser`, `Logger` where it can) and
calls `sand.Register`. See `runtime/runsc` and `runtime/ttc`.

The platform defaults to `kvm` on bare metal and `systrap` inside a VM.

## Limits

`-m`, `-cpus` and `-pids` are enforced with cgroup v2; the runtime process is
created inside its cgroup. sand refuses to start a sandbox whose limits it
cannot enforce. Without root this needs a delegated cgroup, for example:

```sh
systemd-run --user --scope -p Delegate=yes ./sand run -m 256 alpine true
```

`sand doctor` reports whether limits work where it is run.

## Layout

```
sand.go, store.go     types, Runtime interface, the Sand instance
image.go              docker-save import, layer flattening
cgroup.go             limits
runtime/runsc, /ttc   adapters
cmd/sand              CLI, TUI (`top`) and runtime install recipes
```

## Not built yet

- Daemon with an HTTP API, and a web UI on top of it.
- Rootless copy-on-write fork: it needs one user namespace with a full ID
  range shared by all commands, which is a job for the daemon.
- Networking, TTY support, registry pulls, zstd layers, multi-host placement.
