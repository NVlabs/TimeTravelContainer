# TTC harness feature implementation

This document tracks the TTC capabilities requested by TimeTravelHarness. It
is an implementation checklist, not an end-user compatibility promise. Update
the status and test evidence in the same change that advances an item.

Status values are **planned**, **in progress**, **implemented**, and
**verified**.

## Standing regression rule

Changes to live fork, dehydration, persistent filesystems, exec sessions,
terminal state, or distributed operation are not complete after unit tests
alone. Before marking them verified, rerun the complex stress workload under:

- local systrap;
- KVM;
- an NFS-backed TTC data root (since 2026-09-27 a standalone daemon refuses
  a root on a network filesystem unless started with
  `--allow-network-filesystem-root`; a cluster's shared `TTC_ROOT` needs no
  flag);
- cooperating source and target daemons using remote fork; and
- fork, pause/resume, dehydration/rehydration, daemon restart, and forced
  process-death combinations relevant to the change.

The workload should include threads and child processes, anonymous and shared
memory, memory mappings, internal TCP and Unix sockets, pipes, epoll,
`SCM_RIGHTS`, active exec sessions, and a non-trivial filesystem tree.

## Progress

| Capability | Status | Acceptance criteria |
| --- | --- | --- |
| TTY observation channel | verified | `ttc tty stat TARGET --session NAME --json` exposes saved/forked queue counters, exact blocked readers, readiness waiters, termios/foreground/flush generations, process-group identity, and the Sentry monotonic clock. `ttc tty watch` uses Sentry-side change notification, coalesces bursts at 10 ms, and emits complete JSON `S` frames plus heartbeats without polling or a runsc subprocess. Each new internal console receives a durable `session_epoch`; live fork and dehydration preserve it. Verified through local fork/dehydrate/rehydrate, SDK protocol tests, and 50 concurrently watched hot PTYs. |
| Harness streaming and ancestry APIs | verified | `ttc tty watch --json` and `ttc events --json --follow` stream one JSON object per line, `ttc logs --follow` and `ttc attach` stream output, and `ttc exec -i` and `attach` take flow-controlled stdin until EOF. `ttc ls --json` exposes `parent`, so harnesses do not parse the human tree. (Until 2026-10-09, TypeScript, Python, and Rust SDKs and an MCP server exposed these streams too; programs now run the CLI.) |
| `ttc commit BRANCH IMAGE` | verified | Commit emits a runnable OCI image and accepts Docker-style author, message, pause, and `--change` options. `LABEL` changes and inherited OCI labels round-trip through `image inspect`. Verified on an NFS-backed data root, including `timetravel.usage` label round-trip. |
| `ttc stats` | verified | Reports per-branch private and CoW-shared resident mapped memory, durable sparse-memory backing, and persistent file-object bytes, plus non-double-counted family totals, in human and stable JSON forms. It deliberately excludes the Sentry Go heap and unmapped cache rather than presenting estimates as branch ownership. Verified under systrap, KVM, NFS, live remote fork, and cold remote/local fork. |
| Named durable exec sessions | verified | `ttc exec --session NAME -d` creates a reusable name; attach/logs/wait/kill work after client disconnect; retained output is bounded by the existing durable ring buffer. Verified on systrap, KVM, NFS, and while a resource-stress process was live. |
| `ttc cp` from dehydrated branch | verified | Read and write a dehydrated branch without changing its lifecycle state, including while peer branches are live. Verified on an NFS-backed data root across daemon restart. |
| `ttc diff BRANCH` | verified | Return changed paths and change kinds from TTC filesystem metadata without walking the guest tree. Verified after divergent writes in an NFS-backed branch family. |
| Batch local fork | verified | `ttc fork SOURCE a b c` pauses and validates the source once and creates all siblings atomically. Verified under systrap, KVM, NFS, and after a remote target was locally fanned out. |
| Fork dehydrated branch | verified | Local and remote batch fork accept a durable dehydrated source without first rehydrating it; children preserve CoW memory/filesystem sharing and source state. Verified under systrap and KVM, from an NFS-resident source, and in a cooperating two-daemon remote-fork topology. |

## TTY observation contract

The authoritative field definitions and harness rationale currently live in
`harness/docs/ttc-tty-observations.md`. TTC deliberately exposes observations,
not prompt matching or a command-completion policy. The implementation must
preserve counters and generations through live fork and dehydration. If an
implementation ever resets them, it must instead expose a changed
`session_epoch` so clients cannot mistake a reset for a stall.

## API compatibility

Every machine-oriented command added here must have a stable JSON form, which
programs read from the `ttc` CLI: later releases may add fields, but not
change or remove them. Since 2026-10-09 there are no language bindings to
update; the SDKs and MCP server were removed in favor of the CLI.

## Findings from complex regression runs

- 2026-08-16: the full matrix exercised local systrap, KVM, an NFS-backed data
  root, and token-authenticated source/target daemons on a trusted network. The
  workload included
  six threads, a child process, anonymous and shared mappings, loopback TCP,
  Unix datagrams, queued real `SCM_RIGHTS`, a pipe, epoll, 128 files, and an
  active named exec session. It crossed batch fork, pause/resume, dehydration,
  cold fork, rehydration, daemon restart, and cleanup. Python, TypeScript, Rust,
  and MCP protocol tests also passed.
- Sparse peer restore was missing `flock(LOCK_SH)` from the Sentry seccomp
  filter. Its first chunk read killed the family. The filter and regression test
  now cover the shared repository-reader lock.
- Restored peers initially allocated independent application memory files,
  turning durable shared pages into private resident copies. Peer restore now
  reuses the family's application `MemoryFile` with explicit owner references;
  `ttc stats` confirms shared resident bytes after cold fan-out.
- containerd's fs-verity capability probe leaked its test descriptor. On NFS,
  the resulting `.nfs` placeholder could delay daemon startup by minutes. TTC's
  pinned containerd dependency now closes the descriptor; a fresh NFS startup
  completed in 57 ms in the regression environment.
- Sparse chunk readers now hold renewable manifest leases until all donated
  readers close. Lease mutation uses descriptor-relative, seccomp-compatible
  operations. Garbage collection performs a short generic retry for transient
  `ENOTEMPTY` or `EBUSY`, but does not recognize or conceal `.nfs*` files.
- Branch destruction now records the irreversible exited state immediately
  after destroying the runtime and before reclaiming persistent artifacts. A
  later NFS or disk cleanup error therefore remains retryable instead of
  leaving metadata that falsely claims a deleted dehydration image is usable.
- A harness review found that terminal observation polled at 100 Hz, performed
  a foreground-process-group write-lock acquisition on every sample, and took
  the foreground mirror and remaining fields in separate critical sections.
  PTY mutations now notify a transient Sentry waiter; the Sentry performs the
  10 ms coalescing and one-second heartbeat, while `ttcd` opens one streaming
  uRPC directly instead of spawning runsc. The unchanged-foreground path uses
  only `termiosMu.RLock`, upgrades only after a mismatch, and constructs all
  mutable terminal fields in the same critical section. The human `tty stat`
  view now includes input consumption, every generation, `session_epoch`, and
  replica count.
- The scale regression ran 50 independently hot PTYs with 50 simultaneous
  watches. In two seconds all watches delivered 158--181 records, no
  `console-watch` runsc process existed, and all 50 streams remained connected
  while their source branch was batch-forked. An idle PTY emitted exactly the
  initial record and two heartbeats in 2.3 seconds. Pause/resume preserved its
  stream; dehydration terminated it with an explicit lifecycle error. Separate
  runs passed with rootless host isolation, the KVM platform, an NFS-backed
  data root, and a live remote-fork target served by a second clustered daemon.

## Live-fork failure audit

TTC deliberately keeps systematic rejection for invalid lifecycle requests:
the source must exist and be running, paused, or dehydrated; destination names
must be valid and unused; and the family must not have been created with
`--waive-live-fork`. Host networking is permitted only with that explicit
waiver and is therefore systematically non-forkable. Guest-created network
namespaces and their Sentry-managed netstacks are part of the branch and are
eligible. External TCP state is reset in the children rather than denying the
fork.

For an otherwise eligible running or paused source, the remaining
workload-dependent validation failures are narrow and fail closed:

- an unclassified filesystem, a writable external/shared filesystem, or a
  filesystem implementation that explicitly rejects live fork;
- an external host- or host-FUSE-backed descriptor, an anonymous/socket
  descriptor without a live-fork implementation, a host-bound Unix socket, or
  another Unix endpoint implementation outside the Sentry-owned transport
  graph;
- mapped io_uring rings, `PACKET_MMAP` rings, or KCOV memory; these mappings
  do not yet have branch-local backing (legacy AIO rings, which gVisor keeps
  zero and read-only, are shared by the branches); and
- a network stack without TTC containment, branch-owned endpoint, save, and
  child-reset hooks.

Ordinary pipes, epoll graphs, pidfds, inotify, internal TCP and Unix sockets,
and queued Sentry file descriptions passed through `SCM_RIGHTS` are validated
recursively and are forkable. TTC prevents most explicitly unsupported
host/device resources from entering a fork-eligible family at creation or
syscall time, so the validation list is intended as an invariant guard rather
than a normal harness decision point.

After validation succeeds, allocation failure, ENOSPC or filesystem I/O error,
NFS/server failure, remote transport failure, runtime process death, or a TTC
serialization defect may still fail the command. These are operational errors,
not changes in branch eligibility. The stress rule above exists specifically
to keep reducing that second category.
