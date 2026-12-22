// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64
// +build amd64

package systrap

import (
	"math/rand"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	pkgcontext "gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/usage"
	"gvisor.dev/gvisor/pkg/usermem"
)

// cpuidLoopCode is user code that executes CPUID forever, and makes no system
// call: for (;;) cpuid(0);
var cpuidLoopCode = []byte{
	0x31, 0xc0, // xorl %eax, %eax
	0x0f, 0xa2, // cpuid
	0xeb, 0xfa, // jmp back to xorl
}

// codeMemoryManager is a testMemoryManager from which code, mapped at addr,
// can be copied in, as CPUID emulation reads the instruction.
type codeMemoryManager struct {
	testMemoryManager
	addr hostarch.Addr
	code []byte
}

// CopyIn implements usermem.IO.CopyIn.
func (mm *codeMemoryManager) CopyIn(_ pkgcontext.Context, addr hostarch.Addr, dst []byte, _ usermem.IOOpts) (int, error) {
	if addr < mm.addr || addr-mm.addr+hostarch.Addr(len(dst)) > hostarch.Addr(len(mm.code)) {
		return 0, unix.EFAULT
	}
	return copy(dst, mm.code[addr-mm.addr:]), nil
}

// emulationCountingMemoryManager is a codeMemoryManager that counts the
// instructions that the Sentry read to emulate.
type emulationCountingMemoryManager struct {
	codeMemoryManager
	reads int
}

// CopyIn implements usermem.IO.CopyIn.
func (mm *emulationCountingMemoryManager) CopyIn(ctx pkgcontext.Context, addr hostarch.Addr, dst []byte, opts usermem.IOOpts) (int, error) {
	mm.reads++
	return mm.codeMemoryManager.CopyIn(ctx, addr, dst, opts)
}

// interruptedContext is a task to Switch for, interrupted as a task is: it
// reports that it is interrupted before its platform context is. The task
// has the feature set fs, if set, and the CPUID tag tag (see
// platform.StubSyscalls.CPUIDTag); otherwise the host's, and none.
type interruptedContext struct {
	pkgcontext.Context
	interrupted atomic.Bool
	fs          *cpuid.FeatureSet
	tag         uint64
}

// Interrupted implements pkgcontext.Context.Interrupted.
func (ctx *interruptedContext) Interrupted() bool {
	return ctx.interrupted.Load()
}

// Value implements pkgcontext.Context.Value.
func (ctx *interruptedContext) Value(key any) any {
	if key == cpuid.CtxFeatureSet {
		if ctx.fs != nil {
			return *ctx.fs
		}
		return cpuid.HostFeatureSet()
	}
	return ctx.Context.Value(key)
}

// StubSyscalls implements platform.StubSyscallContext.StubSyscalls.
func (ctx *interruptedContext) StubSyscalls() platform.StubSyscalls {
	return platform.StubSyscalls{CPUIDTag: ctx.tag}
}

// A context that executes CPUID forever is interrupted, at times that vary,
// as a task is for the signal its alarm sends. Each CPUID faults, and is
// emulated, by the Sentry or, from the Sentry's answers, by the stub thread;
// an interrupt that comes as one does still ends the Switch. The context
// ran the application again after emulating an instruction, and a loop of
// them was never told of its alarm, nor stopped for a checkpoint.
func TestInterruptEndsACPUIDLoop(t *testing.T) {
	if cpuinfo, err := os.ReadFile("/proc/cpuinfo"); err != nil || !strings.Contains(string(cpuinfo), " cpuid_fault") {
		t.Skip("the host does not fault CPUID instructions")
	}
	static := cpuid.HostFeatureSet().ToStatic().ToFeatureSet()
	t.Run("Sentry", func(t *testing.T) {
		interruptCPUIDLoop(t, &interruptedContext{Context: pkgcontext.Background()})
	})
	t.Run("stub", func(t *testing.T) {
		interruptCPUIDLoop(t, &interruptedContext{Context: pkgcontext.Background(), fs: &static, tag: newTestCPUIDTag()})
	})
}

// interruptCPUIDLoop interrupts a context of the task of ctx that executes
// CPUID forever.
func interruptCPUIDLoop(t *testing.T, ctx *interruptedContext) {
	s, as, _, _ := newSystrapTest(t)
	fr, err := s.memoryFile.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Kind: usage.System})
	if err != nil {
		t.Fatalf("failed to allocate code page: %v", err)
	}
	bs, err := s.memoryFile.MapInternal(fr, hostarch.Write)
	if err != nil {
		t.Fatalf("failed to map code page: %v", err)
	}
	if _, err := safemem.CopySeq(bs, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(cpuidLoopCode))); err != nil {
		t.Fatalf("failed to write code: %v", err)
	}
	codeAddr := userCodeAddr + hostarch.PageSize
	if err := as.MapFile(codeAddr, s.memoryFile, fr, hostarch.AccessType{Read: true, Execute: true}, false); err != nil {
		t.Fatalf("failed to map code into the stub address space: %v", err)
	}
	mm := &emulationCountingMemoryManager{codeMemoryManager: codeMemoryManager{testMemoryManager: testMemoryManager{as: as}, addr: codeAddr, code: cpuidLoopCode}}
	pctx := s.NewContext(ctx).(*platformContext)
	t.Cleanup(pctx.Release)
	ac := arch.New(arch.Host)
	ac.SetIP(uintptr(codeAddr))

	for round := 0; round < 100; round++ {
		ctx.interrupted.Store(false)
		go func() {
			time.Sleep(time.Duration(rand.Intn(2000)) * time.Microsecond)
			ctx.interrupted.Store(true)
			pctx.Interrupt()
		}()
		switched := make(chan error, 1)
		go func() {
			si, _, err := pctx.Switch(ctx, mm, ac, 0)
			if err == platform.ErrContextSignal && int(si.Signo) == int(platform.SignalInterrupt) {
				err = platform.ErrContextInterrupt
			}
			switched <- err
		}()
		select {
		case err := <-switched:
			if err != platform.ErrContextInterrupt {
				t.Fatalf("round %d: Switch returned %v, want %v", round, err, platform.ErrContextInterrupt)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("round %d: the interrupted context still executes CPUID after 10s", round)
		}
		if ip := hostarch.Addr(ac.IP()); ip < codeAddr || ip >= codeAddr+hostarch.Addr(len(cpuidLoopCode)) {
			t.Fatalf("round %d: the context left its loop, at %#x", round, ip)
		}
	}
	// The stub thread answered every CPUID after the Sentry's first.
	if ctx.tag != 0 && mm.reads != 1 {
		t.Errorf("the Sentry emulated %d CPUIDs, want 1", mm.reads)
	}
}
