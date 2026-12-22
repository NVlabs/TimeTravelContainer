// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64

package systrap

import (
	"sync/atomic"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// emulateCPUID emulates the CPUID instruction that the application thread of
// c faulted at, if it did, as platform.TryCPUIDEmulate does. If tag is the
// CPUIDTag of the task's platform.StubSyscalls, the stub threads of s learn
// the answer, to give the contexts of that tag themselves the next time
// (see sighandler_amd64.c:stub_cpuid), if every task of the tag gets it on
// every CPU; and the thread of c gives them from now on.
func (s *subprocess) emulateCPUID(ctx context.Context, c *platformContext, mm platform.MemoryManager, ac *arch.Context64, tag uint64) bool {
	regs := &ac.StateData().Regs
	in := cpuid.In{Eax: uint32(regs.Rax), Ecx: uint32(regs.Rcx)}
	if !platform.TryCPUIDEmulate(ctx, mm, ac) {
		return false
	}
	if tag == 0 {
		return true
	}
	shareable, anyEcx := cpuid.FromContext(ctx).StubShareable(in)
	if !shareable {
		return true
	}
	e := stubCPUIDEntry{
		leaf:    in.Eax,
		subleaf: in.Ecx,
		eax:     uint32(regs.Rax),
		ebx:     uint32(regs.Rbx),
		ecx:     uint32(regs.Rcx),
		edx:     uint32(regs.Rdx),
	}
	if anyEcx {
		e.subleaf, e.anySubleaf = 0, 1
	}
	s.learnCPUID(tag, e)
	if sc := c.sharedContext.Load(); sc != nil && atomic.LoadUint32(&sc.shared.StubCPUID) == 0 {
		atomic.StoreUint32(&sc.shared.StubCPUID, 1)
	}
	return true
}

// learnCPUID adds e, an answer to CPUID of the tasks of tag, to those that
// the stub threads of s give. It first drops the answers s has if they are
// another tag's: the address space that s served before was another
// kernel's, whose contexts are gone, and no context of the current one
// gives them.
func (s *subprocess) learnCPUID(tag uint64, e stubCPUIDEntry) {
	s.cpuidMu.Lock()
	defer s.cpuidMu.Unlock()
	q := s.contextQueue
	if s.cpuidTag.Load() != tag {
		atomic.StoreUint32(&q.cpuidCount, 0)
		s.cpuidAnswers = s.cpuidAnswers[:0]
		s.cpuidTag.Store(tag)
	}
	for _, a := range s.cpuidAnswers {
		if a.leaf == e.leaf && (a.anySubleaf != 0 || a.subleaf == e.subleaf) {
			// A context asked before its stub thread could answer.
			return
		}
	}
	n := len(s.cpuidAnswers)
	if n == len(q.cpuid) {
		return
	}
	// The answer, then the count that makes stub threads read it.
	q.cpuid[n] = e
	s.cpuidAnswers = append(s.cpuidAnswers, e)
	atomic.StoreUint32(&q.cpuidCount, uint32(n+1))
}
