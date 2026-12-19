// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"fmt"

	"gvisor.dev/gvisor/pkg/sentry/mm"
)

// syslogKernErr is the facility and level of Linux's report of an
// out-of-memory kill: the kernel's, KERN_ERR.
const syslogKernErr = 3

// reportOOMKill reports, as Linux's out-of-memory killer reports a kill, that
// the family's memory limiter is killing tg, whose leader is leader and whose
// memory m is: a record in k's kernel log, which dmesg reads, and counts in
// memory.events, from which systemd tells a unit killed for memory (see
// Cgroup2.CountOOMKill). limitHit is whether the family reached a limit of its
// own, which its container's memory.max shows, rather than one it shares with
// other processes of the host, as a Linux cgroup's processes are killed when
// the whole machine, or a cgroup holding theirs, runs out of memory.
func (k *Kernel) reportOOMKill(tg *ThreadGroup, leader *Task, m *mm.MemoryManager, limitHit bool) {
	what := "Out of memory"
	if limitHit {
		what = "Memory cgroup out of memory"
	}
	anon, file := m.ResidentSetSizes()
	// Linux 4.4's format, whose file-rss counts shared memory, as the
	// Sentry's does, where later ones count it apart, as shmem-rss.
	msg := fmt.Sprintf("%s: Killed process %d (%s) total-vm:%dkB, anon-rss:%dkB, file-rss:%dkB",
		what, k.tasks.Root.IDOfThreadGroup(tg), leader.Name(), m.VirtualMemorySize()>>10, anon>>10, file>>10)
	k.syslog.Append(syslogKernErr, k.RealtimeClock().Now().Sub(k.Timekeeper().BootTime()), msg)
	if cg := leader.Cgroup2(); cg != nil {
		cg.CountOOMKill(k.SupervisorContext(), limitHit)
	}
}
