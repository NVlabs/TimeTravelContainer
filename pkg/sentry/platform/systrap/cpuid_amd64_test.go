// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64

package systrap

import (
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	pkgcontext "gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

// lastTestCPUIDTag is the last tag that newTestCPUIDTag returned.
var lastTestCPUIDTag atomic.Uint64

// newTestCPUIDTag returns a CPUID tag that no test had: the subprocess of a
// test, from the pool, may have the answers of another's.
func newTestCPUIDTag() uint64 {
	return lastTestCPUIDTag.Add(1) + 1000
}

// stubAnswers returns the answers to CPUID that stub threads of s read.
func stubAnswers(s *subprocess) []stubCPUIDEntry {
	q := s.contextQueue
	n := min(atomic.LoadUint32(&q.cpuidCount), stubCPUIDEntries)
	return append([]stubCPUIDEntry(nil), q.cpuid[:n]...)
}

// TestLearnCPUID checks the answers to CPUID that a subprocess's stub
// threads give: those of one tag at a time, each once, as many as the
// context queue holds; and, after the subprocess's application changed
// them, those the Sentry gave for its next address space.
func TestLearnCPUID(t *testing.T) {
	s := &subprocess{contextQueue: &contextQueue{}}
	leaf0 := stubCPUIDEntry{leaf: 0, anySubleaf: 1, eax: 0x1f, ebx: 0x756e6547}
	leaf4 := stubCPUIDEntry{leaf: 4, subleaf: 1, eax: 0x4004122}
	s.learnCPUID(1, leaf0)
	s.learnCPUID(1, leaf4)
	s.learnCPUID(1, leaf0)
	if got := stubAnswers(s); len(got) != 2 || got[0] != leaf0 || got[1] != leaf4 {
		t.Fatalf("answers of tag 1 = %+v, want leaves 0 and 4 once", got)
	}
	if s.cpuidTag.Load() != 1 {
		t.Errorf("tag = %d, want 1", s.cpuidTag.Load())
	}

	// Another kernel's address space, whose answers differ.
	other := leaf0
	other.eax = 0x20
	s.learnCPUID(2, other)
	if got := stubAnswers(s); len(got) != 1 || got[0] != other || s.cpuidTag.Load() != 2 {
		t.Fatalf("answers after tag 2's = %+v of tag %d, want only its leaf 0", got, s.cpuidTag.Load())
	}

	// Up to the length of the queue's table.
	for i := uint32(1); i < stubCPUIDEntries+10; i++ {
		s.learnCPUID(2, stubCPUIDEntry{leaf: 7, subleaf: i, ebx: i})
	}
	if got := stubAnswers(s); len(got) != stubCPUIDEntries || got[stubCPUIDEntries-1].subleaf != stubCPUIDEntries-1 {
		t.Fatalf("%d answers, the last of subleaf %d; want %d, the last of subleaf %d", len(got), got[len(got)-1].subleaf, stubCPUIDEntries, stubCPUIDEntries-1)
	}

	// The application changes the answers and the count; the next address
	// space gets the Sentry's.
	want := stubAnswers(s)
	q := s.contextQueue
	q.cpuid[0].eax = 0xbad
	q.cpuid[5] = stubCPUIDEntry{leaf: 0x80000002, anySubleaf: 1}
	atomic.StoreUint32(&q.cpuidCount, 1000)
	s.restoreCPUIDAnswers()
	got := stubAnswers(s)
	if len(got) != len(want) {
		t.Fatalf("%d answers restored, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("answer %d restored = %+v, want %+v", i, got[i], want[i])
		}
	}

	// Fewer answers leave none of the application's behind the count.
	s2 := &subprocess{contextQueue: &contextQueue{}}
	s2.learnCPUID(1, leaf0)
	s2.contextQueue.cpuid[3] = stubCPUIDEntry{leaf: 0xd, eax: 0xbad}
	s2.restoreCPUIDAnswers()
	if got := s2.contextQueue.cpuid[3]; got != (stubCPUIDEntry{}) {
		t.Errorf("entry 3 behind the count after a restore = %+v, want zeros", got)
	}
}

// cpuidCode is user code that executes CPUID with the leaf in %eax and the
// subleaf in %ecx, keeps the answer's %eax and %ecx in %edi and %esi, which
// the system call that follows keeps, and calls getpid(): forever.
var cpuidCode = []byte{
	0x0f, 0xa2, // cpuid
	0x89, 0xc7, // mov %eax, %edi
	0x89, 0xce, // mov %ecx, %esi
	0xb8, 0x27, 0x00, 0x00, 0x00, // mov $SYS_getpid, %eax
	0x0f, 0x05, // syscall
	0xeb, 0xf1, // jmp back to cpuid
}

// cpuidContext is a stubSyscallsContext whose task has the feature set fs,
// and runs on the CPU of view.
type cpuidContext struct {
	stubSyscallsContext
	fs   cpuid.FeatureSet
	view cpuid.CPUTopologyView
}

// Value implements pkgcontext.Context.Value.
func (ctx *cpuidContext) Value(key any) any {
	switch key {
	case cpuid.CtxFeatureSet:
		return ctx.fs
	case cpuid.CtxCPUTopology:
		return ctx.view
	}
	return ctx.stubSyscallsContext.Value(key)
}

// TestStubCPUID runs cpuidCode in a stub process: a stub thread answers the
// CPUID of a context itself, with the answer that the Sentry gave the tasks
// of the context's tag, where the Sentry lets it. It leaves the instruction
// to the Sentry when the answer depends on the task's CPU, when the task has
// no tag or not the subprocess's, and when it cannot read the instruction.
func TestStubCPUID(t *testing.T) {
	cpuinfo, err := os.ReadFile("/proc/cpuinfo")
	if err != nil || !strings.Contains(string(cpuinfo), " cpuid_fault") {
		t.Skip("the host does not fault CPUID instructions")
	}
	s, as, pctx, ac := newSystrapTest(t)
	sp := as.(*subprocess)
	code, err := s.memoryFile.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Kind: usage.System})
	if err != nil {
		t.Fatalf("allocating the code page: %v", err)
	}
	// HLT faults as CPUID does, at hltOffset.
	const hltOffset = 0x100
	page := make([]byte, hltOffset+1)
	copy(page, cpuidCode)
	page[hltOffset] = 0xf4
	writePage(t, s, code, page)
	mapCode := func(at hostarch.AccessType) {
		t.Helper()
		as.Unmap(userCodeAddr, hostarch.PageSize)
		if err := as.MapFile(userCodeAddr, s.memoryFile, code, at, false); err != nil {
			t.Fatalf("mapping the code page: %v", err)
		}
	}
	mapCode(hostarch.AccessType{Read: true, Execute: true})
	mm := &emulationCountingMemoryManager{codeMemoryManager: codeMemoryManager{testMemoryManager: testMemoryManager{as: as}, addr: userCodeAddr, code: page}}
	fs := cpuid.HostFeatureSet().ToStatic().ToFeatureSet()
	view := cpuid.CPUTopologyView{CPU: 1, NumCPUs: 4, APICID: 1}
	regs := &ac.StateData().Regs

	// run executes CPUID with leaf and subleaf for a task of tag, and
	// returns the answer, and whether the Sentry gave it.
	contextOf := func(tag uint64) *cpuidContext {
		return &cpuidContext{
			stubSyscallsContext: stubSyscallsContext{Context: pkgcontext.Background(), ss: platform.StubSyscalls{CPUIDTag: tag}},
			fs:                  fs,
			view:                view,
		}
	}
	run := func(tag uint64, leaf, subleaf uint32) (cpuid.Out, bool) {
		t.Helper()
		ctx := contextOf(tag)
		regs.Rax, regs.Rcx = uint64(leaf), uint64(subleaf)
		ac.SetIP(uintptr(userCodeAddr))
		reads := mm.reads
		if err := switchApp(ctx, pctx, mm, ac); err != nil {
			t.Fatalf("CPUID(%#x, %#x) for tag %d: Switch: %v", leaf, subleaf, tag, err)
		}
		if got := ac.SyscallNo(); got != unix.SYS_GETPID {
			t.Fatalf("CPUID(%#x, %#x) for tag %d: system call %d, want getpid", leaf, subleaf, tag, got)
		}
		ac.SetReturn(0)
		return cpuid.Out{Eax: uint32(regs.Rdi), Ebx: uint32(regs.Rbx), Ecx: uint32(regs.Rsi), Edx: uint32(regs.Rdx)}, mm.reads != reads
	}
	want := func(leaf, subleaf uint32) cpuid.Out {
		in := cpuid.In{Eax: leaf, Ecx: subleaf}
		return view.Fix(fs, in, fs.Function.Query(in))
	}
	check := func(name string, tag uint64, leaf, subleaf uint32, bySentry bool) {
		t.Helper()
		got, gotBySentry := run(tag, leaf, subleaf)
		if w := want(leaf, subleaf); got != w {
			t.Errorf("%s: CPUID(%#x, %#x) = %+v, want %+v", name, leaf, subleaf, got, w)
		}
		if gotBySentry != bySentry {
			t.Errorf("%s: CPUID(%#x, %#x) answered by the Sentry: %t, want %t", name, leaf, subleaf, gotBySentry, bySentry)
		}
	}

	tag, other := newTestCPUIDTag(), newTestCPUIDTag()
	for _, tc := range []struct {
		name          string
		tag           uint64
		leaf, subleaf uint32
		bySentry      bool
	}{
		{"leaf 0, first", tag, 0, 0x5ca1, true},
		{"leaf 0, any subleaf", tag, 0, 0x1234, false},
		{"cache leaf, first", tag, 4, 1, true},
		{"cache leaf, again", tag, 4, 1, false},
		{"cache leaf, another subleaf", tag, 4, 2, true},
		{"cache leaf, first subleaf again", tag, 4, 1, false},
		{"APIC ID leaf", tag, 1, 0, true},
		{"APIC ID leaf, again", tag, 1, 0, true},
		{"no tag", 0, 0, 0, true},
		{"another tag", other, 0, 0, true},
		{"another tag, again", other, 0, 0, false},
		{"another tag, the cache leaf", other, 4, 1, true},
		{"the first tag after another", tag, 4, 1, true},
		{"the first tag after another, again", tag, 4, 1, false},
	} {
		check(tc.name, tc.tag, tc.leaf, tc.subleaf, tc.bySentry)
	}

	// The application changes an answer, and its stub threads give that,
	// until the Sentry gives the subprocess's next address space its own.
	q := sp.contextQueue
	if n := atomic.LoadUint32(&q.cpuidCount); n != 1 || q.cpuid[0].leaf != 4 {
		t.Fatalf("%d answers, the first of leaf %#x; want 1, of leaf 4", n, q.cpuid[0].leaf)
	}
	q.cpuid[0].eax ^= 0xffff
	if got, bySentry := run(tag, 4, 1); bySentry || got.Eax != want(4, 1).Eax^0xffff {
		t.Errorf("CPUID(4, 1) after the application changed it = %+v, by the Sentry: %t; want its EAX %#x from the stub thread", got, bySentry, want(4, 1).Eax^0xffff)
	}
	sp.restoreCPUIDAnswers()
	check("restored", tag, 4, 1, false)

	// A count beyond the queue's answers: a stub thread reads no further.
	atomic.StoreUint32(&q.cpuidCount, ^uint32(0))
	check("beyond the count", tag, 2, 0, true)
	check("beyond the count, again", tag, 2, 0, false)

	// Another instruction that faults so is not CPUID, whatever %eax is.
	regs.Rax, regs.Rcx = 4, 1
	hlt := userCodeAddr + hltOffset
	ac.SetIP(uintptr(hlt))
	for {
		si, _, err := pctx.Switch(contextOf(tag), mm, ac, 0)
		if err == platform.ErrContextInterrupt || err == platform.ErrContextSignal && int(si.Signo) == int(platform.SignalInterrupt) {
			continue
		}
		if err != platform.ErrContextSignal || linux.Signal(si.Signo) != linux.SIGSEGV || hostarch.Addr(ac.IP()) != hlt {
			t.Fatalf("HLT: Switch returned %v, signal %+v, at %#x; want SIGSEGV at %#x", err, si, ac.IP(), hlt)
		}
		break
	}

	// A stub thread that cannot read the instruction leaves it to the
	// Sentry, as when another thread unmapped the code. The host's
	// protection keys keep it from reading code it may only execute.
	mapCode(hostarch.AccessType{Execute: true})
	check("execute-only code", tag, 4, 1, strings.Contains(string(cpuinfo), " ospke"))
	mapCode(hostarch.AccessType{Read: true, Execute: true})
	check("readable code again", tag, 4, 1, false)
}
