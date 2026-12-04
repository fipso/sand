# Benchmarks

Cold boot against fork-based warm start, measured with `sand bench` on bare
metal. These replace earlier numbers from a nested 8-core VM, which were not
representative.

## Setup

| | |
|---|---|
| CPU | AMD Ryzen 7 5800X3D, 8 cores / 16 threads, 1 socket |
| Memory | 31 GiB RAM, 15 GiB swap |
| Kernel | Linux 6.18.64 (NixOS), bare metal; `sand doctor` auto-selects kvm |
| Date | 2026-12-04 |

| Runtime | Version | Fork mechanism |
|---|---|---|
| `fork` | gvisor-catalyzer `ef1a92647` (`runsc 0.0.0`), `--directfs=false` | copy-on-write from a native template |
| `gvisor` | release-20261130.0 | checkpoint + restore |
| `ttc` | TimeTravelContainer daily-20261203-c74cf77c5a | live copy-on-write, shared Sentry |

Images: `alpine:3.20` and `python:3.12-alpine`. "true" runs `true` in alpine,
"py" runs `python -c "import json"`. n = 200 at concurrency 1 and n = 400 at
concurrency 8 and 16 (= nproc). Each cell is p50 / p99 / rate.

`fork` was measured as root, and so were `gvisor` (kvm) cold, warm, limits and
fork-then-exec. Everything else, `gvisor` with systrap, the `gvisor` heap and
scale runs and all of `ttc`, was measured rootless (uid 1000). ttc is a
rootless runtime by design and does not work when started as root (see
[Failures](#failures)). Where both exist, gvisor rootless and as root agree
within a few percent at c=1 and c=8 and within about 10% at c=16 (cold `true`
p50 27.7 vs 27.8 ms), so the columns are comparable.

## Summary

| | fork (CoW) | gvisor | ttc |
|---|---|---|---|
| Cold boot, trivial command | 29 ms | 28 ms (17 ms systrap) | 119 ms |
| Cold boot, Python import | 235 ms | 233 ms | 295 ms |
| Clone alone (`sand fork`) | **14 ms** | 40 ms | 20 ms |
| Warm start, trivial command | **20 ms** | 44 ms | 88 ms |
| Warm start, Python import | **77 ms** | 247 ms | 208 ms |
| Warm Python runs/s at c=16 | **121/s** | 28/s | 12/s |
| Bulk clone, `fork -n 1000` | 2.4 s | 5.7 s | 1.2 s |
| Host memory per idle clone | ~7.7 MB | ~13 MB | ~0 visible |
| Clone of a 1 GiB template | ~0 extra | +1 GiB each | ~0 extra |
| Host threads per clone | ~15 | ~15 | ~0 |

- Cold boot is already about 30 ms on gVisor. With stock gVisor a warm start
  (checkpoint + restore) is slower than a cold boot; it pays off only when the
  template holds state worth keeping.
- Copy-on-write fork pays off most for interpreter-heavy workloads: a warm
  Python start skips about 160 ms of startup, 3x faster than cold, and gives
  4x gVisor's warm throughput.
- The first exec in a fresh clone is slow except on `fork`: 45 vs 38 ms there,
  but 135–220 vs about 40 ms on `gvisor` and `ttc`.
- ttc clones quickly but its latency degrades badly under concurrency (warm
  p99 of 2–6 s at c=16), and its daemon slows down as a fork family grows.
- With about 15 host threads per clone, `fork` and `gvisor` reach systemd's
  default task limit for a scope (`TasksMax=38338`) at about 2,400 clones.

## Cold and warm start

| case | fork | gvisor kvm | gvisor systrap | ttc kvm | ttc systrap |
|---|---|---|---|---|---|
| cold true c=1 | 29 / 38 ms / 34/s | 28 / 37 ms / 36/s | 17 / 20 ms / 57/s | 119 / 135 ms / 8.3/s | 183 / 211 ms / 5.5/s |
| cold true c=8 | 34 / 47 ms / 231/s | 34 / 46 ms / 228/s | 25 / 30 ms / 319/s | 203 / 261 ms / 39/s | 394 / 489 ms / 20/s |
| cold true c=16 | 54 / 88 ms / 285/s | 52 / 75 ms / 301/s | 43 / 62 ms / 362/s | 890 / 1081 ms / 18/s | 875 / 1063 ms / 18/s |
| cold py c=1 | 235 / 251 ms / 4.2/s | 233 / 252 ms / 4.3/s | 244 / 257 ms / 4.1/s | 295 / 318 ms / 3.4/s | 398 / 470 ms / 2.5/s |
| cold py c=8 | 285 / 309 ms / 28/s | 289 / 315 ms / 28/s | 391 / 407 ms / 20/s | 394 / 486 ms / 20/s | 723 / 943 ms / 11/s |
| cold py c=16 | 472 / 589 ms / 33/s | 480 / 654 ms / 32/s | 593 / 952 ms / 26/s | 1081 / 1360 ms / 15/s | 1163 / 1596 ms / 13/s |
| warm true c=1 | 20 / 48 ms / 48/s | 44 / 53 ms / 23/s | 31 / 33 ms / 32/s | 88 / 107 ms / 11/s | 87 / 104 ms / 12/s |
| warm true c=8 | 27 / 65 ms / 218/s | 53 / 64 ms / 148/s | 43 / 51 ms / 182/s | 474 / 1729 ms / 14/s | 455 / 1841 ms / 13/s |
| warm true c=16 | 66 / 91 ms / 251/s | 95 / 127 ms / 167/s | 77 / 101 ms / 204/s | 803 / 5905 ms / 14/s | 365 / 2020 ms / 32/s |
| warm py c=1 | 77 / 98 ms / 12.7/s | 247 / 270 ms / 4.0/s | 250 / 265 ms / 4.0/s | 208 / 228 ms / 4.8/s | 296 / 314 ms / 3.4/s |
| warm py c=8 | 88 / 106 ms / 89/s | 311 / 335 ms / 26/s | 430 / 470 ms / 19/s | 677 / 1011 ms / 12/s | 754 / 883 ms / 11/s |
| warm py c=16 | 128 / 168 ms / 121/s | 551 / 718 ms / 28/s | 701 / 1033 ms / 22/s | 1265 / 2320 ms / 12/s | 1156 / 1418 ms / 14/s |

Templates: `gvisor` and `ttc` use `sand run -d IMAGE cmd` followed by
`sand pause`; `fork` uses `sand run -d -rt fork -template IMAGE [warm-up]`.

## Fork, then first and second exec

`sand fork TEMPLATE`, then `sand exec` of the Python import twice in the new
child. p50 over 30 runs, in ms.

| runtime | fork | 1st exec | 2nd exec |
|---|---|---|---|
| fork | 14 | 45 | 38 |
| gvisor kvm | 40 | 203 | 41 |
| gvisor systrap | 39 | 222 | 45 |
| ttc kvm | 20 | 134 | 34 |
| ttc systrap | 19 | 211 | 42 |

On nested KVM the first exec was 6x slower than the second. On bare metal it
is still about 5x on checkpoint/restore and ttc, but only 1.2x on `fork`.

## Template with a 1 GiB Python heap

The template holds `bytes(range(256)) * (4*1024*1024)` in a live Python
process. For `fork` the workload freezes itself through
`/proc/gvisor/checkpoint`, so the heap stays in every child.

| case | fork | gvisor kvm | gvisor systrap | ttc kvm | ttc systrap |
|---|---|---|---|---|---|
| warm py c=1 | 255 / 262 ms / 3.9/s | 438 / 449 ms / 2.3/s | 488 / 509 ms / 2.0/s | 174 / 185 ms / 5.7/s | 236 / 248 ms / 4.2/s |
| warm py c=8 | 304 / 444 ms / 25/s | 997 / 1613 ms / 7.4/s | 1185 / 1320 ms / 6.7/s | 399 / 504 ms / 20/s | 664 / 845 ms / 12/s |
| warm py c=16 | 460 / 723 ms / 31/s | 2167 / 3064 ms / 7.2/s | 2071 / 2928 ms / 7.4/s | 697 / 1030 ms / 22/s | 960 / 1248 ms / 16/s |
| lowest available host memory at c=16 | −140 MB | −16.6 GB | −16.9 GB | ~0 | ~0 |

Copy-on-write works as intended: on `fork` and `ttc` host memory stays flat,
while every `gvisor` child is a full 1 GiB restore. Not yet explained: on
`fork`, warm starts from the heap template are 3x slower than from a plain one
(255 vs 77 ms), and its first exec takes about 190 ms instead of 45 ms.

## Fork at scale

`sand fork -n 1000` repeatedly from one idle alpine template, stopping before
available host memory would drop below 4 GiB.

| runtime | per 1000 forks | memory per clone | threads per clone | result |
|---|---|---|---|---|
| fork | 2.4 s | ~7.7 MB | ~15.4 | broke at ~2,400 clones (see below) |
| gvisor | 5.7 s | ~13 MB | ~15 | stopped at 1,000 by the memory guard |
| ttc | 1.2 s | ~0 visible | ~0 | 8,000 reached; removal is the bottleneck |

`fork` broke on the third batch with
`urpc method "SandboxTemplate.Fork" failed: connection reset by peer`. The
kernel logged `cgroup: fork rejected by pids controller` for the terminal's
systemd scope, whose `TasksMax` is 38,338 (`DefaultTasksMax`, 15% of the
kernel thread limit). The failed fork took down the template, and with it all
2,000 live clones. To go further, raise `TasksMax` or run sand in its own scope
with a higher limit.

sand starts fork templates with one fork worker; at about 2.4 ms per clone the
batches look serialized, consistent with that limit.

## Limits

Warm Python start with `-m 512 -pids 512`, p50 / p99 / rate:

| case | fork | gvisor kvm | gvisor systrap | ttc kvm | ttc systrap |
|---|---|---|---|---|---|
| c=1 | 74 / 82 ms / 13.4/s | 247 / 258 ms / 4.0/s | 256 / 279 ms / 3.9/s | 172 / 191 ms / 5.8/s | 257 / 290 ms / 3.9/s |
| c=8 | 85 / 104 ms / 91/s | 312 / 341 ms / 25/s | 448 / 487 ms / 18/s | 417 / 558 ms / 19/s | 761 / 906 ms / 10.5/s |

Limits cost nothing measurable. These runs show only that commands succeed
with the limits set; that the cgroup values are enforced was not verified.

## Failures

- **ttc as root (outside its documented use).** TTC is a rootless runtime by
  design: its README says it "does **not** require … root privileges" and
  "runs rootlessly", and its docs do not cover running the daemon as host
  root. Started as root anyway, the sandbox exits right after it starts; ttcd
  logs `connecting to control server at PID …: connection refused` and
  "Sandbox isn't running anymore", the Sentry panic log is empty, and
  `ttc run` hangs instead of returning an error. ttc should be run rootless,
  as in the numbers above.
- **ttc with large fork families.** Every ttcd operation reloads the family's
  whole record, so removing clones slowed to about 24 per minute at 7,000.
  After the family's Sentry died, ttcd's reconcile re-read the record once per
  exited branch (`finalizeObservedInitExit` → `LoadRuntimeContainer`), spun at
  100% CPU for more than 28 minutes and answered no requests. `sand rm` now
  removes a whole family in one ttc call (1,801 clones in 3.3 s), but that
  does not help once the Sentry has died.
- **`fork` without root.** `fork/exec …/gvisor-sentry-prewarmer: operation not
  permitted`, as documented: the fork RFC needs real root.
- **`fork` binaries in a 0700 home directory.** As root,
  `fork/exec …/gvisor-sentry-prewarmer: permission denied`: the sandbox runs
  as an unprivileged user and execs its `gvisor-bin/` sidecars by path. Put
  the build where every user can read it.
- **`fork` at about 2,400 clones.** Hitting the scope's task limit crashed the
  template and every clone of it (see [Fork at scale](#fork-at-scale)).

## Not measured

- gvisor with systrap at all, and gvisor kvm with the heap template and at
  scale, as root (the rootless numbers above stand in).
- Whether `-m` and `-pids` are enforced in the cgroup.
- The `fork` runtime with more than one fork worker.
