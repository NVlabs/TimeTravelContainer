// Copyright 2020 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 */

#define _GNU_SOURCE
#include <asm/prctl.h>
#include <asm/unistd_64.h>
#include <errno.h>
#include <linux/audit.h>
#include <linux/futex.h>
#include <linux/unistd.h>
#include <signal.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <sys/prctl.h>
#include <sys/ucontext.h>

#include "atomic.h"
#include "sysmsg.h"
#include "sysmsg_offsets.h"
#include "sysmsg_offsets_amd64.h"

#ifndef X86_TRAP_PF
#define X86_TRAP_PF 14
#endif

// TODO(b/271631387): These globals are shared between AMD64 and ARM64; move to
// sysmsg_lib.c.
struct arch_state __export_arch_state;
uint64_t __export_stub_start;
// __export_stub_code_end is the end of the stub's code, which starts at
// __export_stub_start. The application's code may lie above the stub, in an
// address space laid out with more addresses than systrap gives, as KVM's
// were.
uint64_t __export_stub_code_end;
uint64_t __export_disable_syscall_patching;

long __syscall(long n, long a1, long a2, long a3, long a4, long a5, long a6) {
  unsigned long ret;
  register long r10 __asm__("r10") = a4;
  register long r8 __asm__("r8") = a5;
  register long r9 __asm__("r9") = a6;
  __asm__ __volatile__("syscall"
                       : "=a"(ret)
                       : "a"(n), "D"(a1), "S"(a2), "d"(a3), "r"(r10), "r"(r8),
                         "r"(r9)
                       : "rcx", "r11", "memory");
  return ret;
}

long sys_futex(uint32_t* addr, int op, int val, struct __kernel_timespec* tv,
               uint32_t* addr2, int val3) {
  return __syscall(__NR_futex, (long)addr, (long)op, (long)val, (long)tv,
                   (long)addr2, (long)val3);
}

union csgsfs {
  uint64_t csgsfs;  // REG_CSGSFS
  struct {
    uint16_t cs;
    uint16_t gs;
    uint16_t fs;
    uint16_t ss;
  };
};

static void gregs_to_ptregs(ucontext_t* ucontext,
                            struct user_regs_struct* ptregs) {
  union csgsfs csgsfs = {.csgsfs = ucontext->uc_mcontext.gregs[REG_CSGSFS]};

  // Set all registers except:
  // * fs_base and gs_base, because they can be only changed by arch_prctl.
  // * DS and ES are not used on x86_64.
  ptregs->r15 = ucontext->uc_mcontext.gregs[REG_R15];
  ptregs->r14 = ucontext->uc_mcontext.gregs[REG_R14];
  ptregs->r13 = ucontext->uc_mcontext.gregs[REG_R13];
  ptregs->r12 = ucontext->uc_mcontext.gregs[REG_R12];
  ptregs->rbp = ucontext->uc_mcontext.gregs[REG_RBP];
  ptregs->rbx = ucontext->uc_mcontext.gregs[REG_RBX];
  ptregs->r11 = ucontext->uc_mcontext.gregs[REG_R11];
  ptregs->r10 = ucontext->uc_mcontext.gregs[REG_R10];
  ptregs->r9 = ucontext->uc_mcontext.gregs[REG_R9];
  ptregs->r8 = ucontext->uc_mcontext.gregs[REG_R8];
  ptregs->rax = ucontext->uc_mcontext.gregs[REG_RAX];
  ptregs->rcx = ucontext->uc_mcontext.gregs[REG_RCX];
  ptregs->rdx = ucontext->uc_mcontext.gregs[REG_RDX];
  ptregs->rsi = ucontext->uc_mcontext.gregs[REG_RSI];
  ptregs->rdi = ucontext->uc_mcontext.gregs[REG_RDI];
  ptregs->rip = ucontext->uc_mcontext.gregs[REG_RIP];
  ptregs->eflags = ucontext->uc_mcontext.gregs[REG_EFL];
  ptregs->rsp = ucontext->uc_mcontext.gregs[REG_RSP];

  ptregs->cs = csgsfs.cs;
  ptregs->ss = csgsfs.ss;
  ptregs->fs = csgsfs.fs;
  ptregs->gs = csgsfs.gs;
}

static void ptregs_to_gregs(ucontext_t* ucontext,
                            struct user_regs_struct* ptregs) {
  union csgsfs csgsfs = {.csgsfs = ucontext->uc_mcontext.gregs[REG_CSGSFS]};

  ucontext->uc_mcontext.gregs[REG_R15] = ptregs->r15;
  ucontext->uc_mcontext.gregs[REG_R14] = ptregs->r14;
  ucontext->uc_mcontext.gregs[REG_R13] = ptregs->r13;
  ucontext->uc_mcontext.gregs[REG_R12] = ptregs->r12;
  ucontext->uc_mcontext.gregs[REG_RBP] = ptregs->rbp;
  ucontext->uc_mcontext.gregs[REG_RBX] = ptregs->rbx;
  ucontext->uc_mcontext.gregs[REG_R11] = ptregs->r11;
  ucontext->uc_mcontext.gregs[REG_R10] = ptregs->r10;
  ucontext->uc_mcontext.gregs[REG_R9] = ptregs->r9;
  ucontext->uc_mcontext.gregs[REG_R8] = ptregs->r8;
  ucontext->uc_mcontext.gregs[REG_RAX] = ptregs->rax;
  ucontext->uc_mcontext.gregs[REG_RCX] = ptregs->rcx;
  ucontext->uc_mcontext.gregs[REG_RDX] = ptregs->rdx;
  ucontext->uc_mcontext.gregs[REG_RSI] = ptregs->rsi;
  ucontext->uc_mcontext.gregs[REG_RDI] = ptregs->rdi;
  ucontext->uc_mcontext.gregs[REG_RIP] = ptregs->rip;
  ucontext->uc_mcontext.gregs[REG_EFL] = ptregs->eflags;
  ucontext->uc_mcontext.gregs[REG_RSP] = ptregs->rsp;

  csgsfs.cs = ptregs->cs;
  csgsfs.ss = ptregs->ss;
  csgsfs.fs = ptregs->fs;
  csgsfs.gs = ptregs->gs;

  ucontext->uc_mcontext.gregs[REG_CSGSFS] = csgsfs.csgsfs;
}

// get_fsbase writes the current thread's fsbase value to ptregs.
static uint64_t get_fsbase(void) {
  uint64_t fsbase;
  if (__export_arch_state.fsgsbase) {
    asm volatile("rdfsbase %0" : "=r"(fsbase));
  } else {
    int ret =
        __syscall(__NR_arch_prctl, ARCH_GET_FS, (long)&fsbase, 0, 0, 0, 0);
    if (ret) {
      panic(STUB_ERROR_ARCH_PRCTL, ret);
    }
  }
  return fsbase;
}

// set_fsbase sets the current thread's fsbase to the fsbase value in ptregs.
static void set_fsbase(uint64_t fsbase) {
  if (__export_arch_state.fsgsbase) {
    asm volatile("wrfsbase %0" : : "r"(fsbase) : "memory");
  } else {
    int ret = __syscall(__NR_arch_prctl, ARCH_SET_FS, fsbase, 0, 0, 0, 0);
    if (ret) {
      panic(STUB_ERROR_ARCH_PRCTL, ret);
    }
  }
}

// get_gsbase returns the current thread's GS base. Unlike FS, which Linux uses
// for TLS, applications are free to use GS on x86-64. In particular, Firefox's
// RLBox/wasm2c runtime uses it as the base of a sandboxed Wasm linear memory.
static uint64_t get_gsbase(void) {
  uint64_t gsbase;
  if (__export_arch_state.fsgsbase) {
    asm volatile("rdgsbase %0" : "=r"(gsbase));
  } else {
    int ret =
        __syscall(__NR_arch_prctl, ARCH_GET_GS, (long)&gsbase, 0, 0, 0, 0);
    if (ret) {
      panic(STUB_ERROR_ARCH_PRCTL, ret);
    }
  }
  return gsbase;
}

static void set_gsbase(uint64_t gsbase) {
  if (__export_arch_state.fsgsbase) {
    asm volatile("wrgsbase %0" : : "r"(gsbase) : "memory");
  } else {
    int ret = __syscall(__NR_arch_prctl, ARCH_SET_GS, gsbase, 0, 0, 0, 0);
    if (ret) {
      panic(STUB_ERROR_ARCH_PRCTL, ret);
    }
  }
}

// switch_context_amd64 is a wrapper of switch_context() which does checks
// specific to amd64.
struct thread_context* switch_context_amd64(
    struct sysmsg* sysmsg, struct thread_context* ctx,
    enum context_state new_context_state) {
  // NOTE: Both ctx and old_ctx may not be valid and should not be dereferenced.
  struct thread_context* old_ctx = sysmsg->context;

  for (;;) {
    ctx = switch_context(sysmsg, ctx, new_context_state);

    // After setting THREAD_STATE_NONE, syshandled can be interrupted by
    // SIGCHLD. In this case, we consider that the current context contains
    // the actual state and sighandler can take control on it.
    atomic_store(&sysmsg->state, THREAD_STATE_NONE);
    if (atomic_load(&ctx->interrupt) != 0) {
      atomic_store(&sysmsg->state, THREAD_STATE_PREP);
      // This context got interrupted while it was waiting in the queue.
      // Setup all the necessary bits to let the sentry know this context has
      // switched back because of it.
      atomic_store(&ctx->interrupt, 0);
      new_context_state = CONTEXT_STATE_FAULT;
      ctx->signo = SIGCHLD;
      ctx->siginfo.si_signo = SIGCHLD;
      ctx->ptregs.orig_rax = -1;
    } else {
      break;
    }
  }
  if (old_ctx != ctx || ctx->last_thread_id != sysmsg->thread_id) {
    ctx->fpstate_changed = 1;
  }
  return ctx;
}

// is_stack_mov mirrors usertrap.isStackMov: whether the five bytes at code are
// a 64-bit mov between a register and an 8-bit displacement off %rsp or %r12,
// which does not load %rsp. Since glibc 2.41, its cancellable syscalls end
// with one of these and syscall, the syscall number in a register.
static int is_stack_mov(const uint8_t* code) {
  uint8_t rex = code[0], op = code[1], modrm = code[2], sib = code[3];
  if ((rex & 0xfa) != 0x48 || (op != 0x89 && op != 0x8b)) return 0;
  if ((modrm & 0xc7) != 0x44 || sib != 0x24) return 0;
  int reg = ((rex & 0x4) << 1) | ((modrm >> 3) & 0x7);
  return op != 0x8b || reg != 4;
}

static void prep_fpstate_for_sigframe(void* buf, uint32_t user_size,
                                      bool use_xsave);

// unwaited_futex_wake returns whether the system call sysno of ctx, a 64-bit
// one, is a private FUTEX_WAKE that would wake no one, which the stub thread
// then completes with 0 rather than the Sentry: the Sentry's futex.Manager
// returns 0 for it too, there being no waiter in the futex's bucket (see
// futex.WaiterBits). The Sentry allows it only for contexts whose system
// calls need not all reach it (see platform.UnwaitedFutexWaker).
static bool unwaited_futex_wake(struct thread_context *ctx, uint64_t sysno) {
  if (sysno != __NR_futex ||
      (uint32_t)ctx->ptregs.rsi != (FUTEX_WAKE | FUTEX_PRIVATE_FLAG) ||
      (ctx->ptregs.rdi & 3) != 0 || atomic_load(&ctx->stub_futex_wake) == 0) {
    return false;
  }
  // Order the application's change of the futex's value before the load of
  // the bucket's bit, which the Sentry sets before it checks the value.
  __atomic_thread_fence(__ATOMIC_SEQ_CST);
  return !private_futex_waiters(ctx->ptregs.rdi);
}

// store_user_uint32 stores val at addr, an address the application gave, and
// returns false if the store faulted or addr is not the application's.
static bool store_user_uint32(struct sysmsg *sysmsg, uint64_t addr,
                              uint32_t val) {
  // The stub process maps nothing below the stub but the application's
  // memory, and the stub's own memory is not the application's to store to.
  if (addr > __export_stub_start - sizeof(val)) {
    return false;
  }
  // fault_jump is set to the size of "mov %eax, (%rbx)" which is 2 bytes. A
  // fault clears it.
  atomic_store(&sysmsg->fault_jump, 2);
  asm volatile("movl %0, (%1)\n" : : "a"(val), "b"(addr) : "memory");
  bool stored = atomic_load(&sysmsg->fault_jump) != 0;
  atomic_store(&sysmsg->fault_jump, 0);
  return stored;
}

// stub_getcpu returns whether the system call sysno of ctx, a 64-bit one, is
// getcpu(2) and the stub thread answered it, as the Sentry's Getcpu would:
// it stores the CPU and node where the call's arguments point. The Sentry
// gives the answer, or has the stub thread read the host CPU it runs on, for
// contexts whose system calls need not all reach it (see
// platform.StubSyscalls). A store that faults leaves the call to the Sentry,
// which stores again or fails it with EFAULT.
static bool stub_getcpu(struct sysmsg *sysmsg, struct thread_context *ctx,
                        uint64_t sysno) {
  if (sysno != __NR_getcpu) {
    return false;
  }
  uint32_t v = atomic_load(&ctx->stub_getcpu);
  uint32_t cpu, node;
  if (v & STUB_GETCPU_FIXED) {
    cpu = v & STUB_GETCPU_CPU_MASK;
    node = (v >> STUB_GETCPU_NODE_SHIFT) & STUB_GETCPU_NODE_MASK;
  } else if (v & STUB_GETCPU_HOST) {
    uint32_t host = read_host_cpu();
    cpu = host & STUB_GETCPU_CPU_MASK;
    node = host >> STUB_GETCPU_NODE_SHIFT;
    if (cpu >= (v & STUB_GETCPU_CPU_MASK)) {
      return false;
    }
  } else {
    return false;
  }
  if (ctx->ptregs.rdi != 0 &&
      !store_user_uint32(sysmsg, ctx->ptregs.rdi, cpu)) {
    return false;
  }
  if (ctx->ptregs.rsi != 0 &&
      !store_user_uint32(sysmsg, ctx->ptregs.rsi, node)) {
    return false;
  }
  return true;
}

// load_user_uint64 loads the 8 bytes at addr, an address the application
// gave, into *val, and returns false if the load faulted or addr is not the
// application's.
static bool load_user_uint64(struct sysmsg *sysmsg, uint64_t addr,
                             uint64_t *val) {
  // See store_user_uint32.
  if (addr > __export_stub_start - sizeof(*val)) {
    return false;
  }
  uint64_t v = 0;
  // fault_jump is set to the size of "mov (%rbx), %rax" which is 3 bytes. A
  // fault clears it.
  atomic_store(&sysmsg->fault_jump, 3);
  asm volatile("movq (%1), %0\n" : "+a"(v) : "b"(addr) : "memory");
  bool loaded = atomic_load(&sysmsg->fault_jump) != 0;
  atomic_store(&sysmsg->fault_jump, 0);
  *val = v;
  return loaded;
}

// load_user_uint16 loads the 2 bytes at addr, an address the application
// gave, into *val, and returns false if the load faulted or addr is not the
// application's. Its caller handles a SIGSEGV, whose handler therefore has
// SA_NODEFER (see stubSIGSEGVFlags): the fault of a load, as when another
// thread unmapped the code, comes to the handler again rather than kills
// the process.
static bool load_user_uint16(struct sysmsg *sysmsg, uint64_t addr,
                             uint16_t *val) {
  // See store_user_uint32.
  if (addr > __export_stub_start - sizeof(*val)) {
    return false;
  }
  uint32_t v = 0;
  // fault_jump is set to the size of "movzwl (%rbx), %eax" which is 3 bytes.
  // A fault clears it.
  atomic_store(&sysmsg->fault_jump, 3);
  asm volatile("movzwl (%1), %0\n" : "+a"(v) : "b"(addr) : "memory");
  bool loaded = atomic_load(&sysmsg->fault_jump) != 0;
  atomic_store(&sysmsg->fault_jump, 0);
  *val = v;
  return loaded;
}

// stub_cpuid returns whether the fault of ctx, a SIGSEGV from SI_KERNEL, is
// a CPUID instruction that the stub thread answered, from the Sentry's
// answers in the context queue, as platform.TryCPUIDEmulate would: CPUID
// faulting makes CPUID raise #GP, which the host reports so. The Sentry
// writes there the answers that are the same for every task of the
// address space, and allows contexts whose tasks share them to use them
// (see subprocess.learnCPUID). An answer it has not written leaves the
// instruction to the Sentry.
static bool stub_cpuid(struct sysmsg *sysmsg, struct thread_context *ctx,
                       ucontext_t *ucontext) {
  if (atomic_load(&ctx->stub_cpuid) == 0) {
    return false;
  }
  uint64_t rip = ucontext->uc_mcontext.gregs[REG_RIP];
  uint16_t insn;
  // CPUID is 0f a2.
  if (!load_user_uint16(sysmsg, rip, &insn) || insn != 0xa20f) {
    return false;
  }
  uint32_t out[4];
  if (!stub_cpuid_answer((uint32_t)ucontext->uc_mcontext.gregs[REG_RAX],
                         (uint32_t)ucontext->uc_mcontext.gregs[REG_RCX],
                         out)) {
    return false;
  }
  ucontext->uc_mcontext.gregs[REG_RAX] = out[0];
  ucontext->uc_mcontext.gregs[REG_RBX] = out[1];
  ucontext->uc_mcontext.gregs[REG_RCX] = out[2];
  ucontext->uc_mcontext.gregs[REG_RDX] = out[3];
  ucontext->uc_mcontext.gregs[REG_RIP] = rip + 2;
  return true;
}

// Linux's clock IDs and struct __kernel_timespec, which the headers that
// declare them would declare again with glibc's.
#define STUB_CLOCK_REALTIME 0
#define STUB_CLOCK_MONOTONIC 1
#define STUB_CLOCK_BOOTTIME 7
struct stub_timespec {
  int64_t tv_sec;
  int64_t tv_nsec;
};

// stub_sleep returns whether the system call sysno of ctx, a 64-bit one, is
// a sleep that the stub thread completed by sleeping itself, as the Sentry
// lets it (see platform.StubSyscalls.Nanosleep): nanosleep(2), or
// clock_nanosleep(2) of a relative time on CLOCK_REALTIME, CLOCK_MONOTONIC
// or CLOCK_BOOTTIME, of at most STUB_SLEEP_MAX_NS. The Sentry's sleeps end a
// millisecond late or more, at the resolution of its host waits; the stub
// thread's end when the application's would natively. It sleeps on
// CLOCK_MONOTONIC: the Sentry's clocks run at the host's rate, and a
// relative sleep on the others lasts as long.
//
// It sleeps through signals: the Sentry's interrupts of the context, which
// the signal handler blocks and __syshandler postpones, wait until the sleep
// ends, as if they had come just after it. ctx->stub_sleeping tells the
// Sentry that the context's task sleeps meanwhile. It leaves the call to the
// Sentry if the time is not valid or cannot be read, which the Sentry fails
// as it should; if it is longer; and if the subprocess has as many stub
// threads sleeping as may (see stub_sleeper_enter).
static bool stub_sleep(struct sysmsg *sysmsg, struct thread_context *ctx,
                       uint64_t sysno) {
  uint64_t req;
  uint32_t allowed = atomic_load(&ctx->stub_sleep);
  if (sysno == __NR_nanosleep) {
    if ((allowed & STUB_SLEEP_NANOSLEEP) == 0) {
      return false;
    }
    req = ctx->ptregs.rdi;
  } else if (sysno == __NR_clock_nanosleep) {
    int32_t clock = (int32_t)ctx->ptregs.rdi;
    if ((allowed & STUB_SLEEP_CLOCK_NANOSLEEP) == 0 ||
        (int32_t)ctx->ptregs.rsi != 0 ||
        (clock != STUB_CLOCK_REALTIME && clock != STUB_CLOCK_MONOTONIC &&
         clock != STUB_CLOCK_BOOTTIME)) {
      return false;
    }
    req = ctx->ptregs.rdx;
  } else {
    return false;
  }
  struct stub_timespec ts;
  if (!load_user_uint64(sysmsg, req, (uint64_t *)&ts.tv_sec) ||
      !load_user_uint64(sysmsg, req + 8, (uint64_t *)&ts.tv_nsec)) {
    return false;
  }
  if (ts.tv_sec != 0 || ts.tv_nsec < 0 || ts.tv_nsec > STUB_SLEEP_MAX_NS) {
    return false;
  }
  if (!stub_sleeper_enter()) {
    return false;
  }
  atomic_store(&ctx->stub_sleeping, 1);
  // An interrupted sleep leaves what is left of it in ts.
  while (__syscall(__NR_clock_nanosleep, STUB_CLOCK_MONOTONIC, 0, (long)&ts,
                   (long)&ts, 0, 0) == -EINTR) {
  }
  atomic_store(&ctx->stub_sleeping, 0);
  stub_sleeper_exit();
  return true;
}

// getrandom(2)'s flags, which the headers that define them would define again
// with glibc's.
#define STUB_GRND_NONBLOCK 0x1
#define STUB_GRND_RANDOM 0x2
#define STUB_GRND_INSECURE 0x4

// stub_getrandom returns whether the system call sysno of ctx, a 64-bit one,
// is getrandom(2) of 1 to STUB_GETRANDOM_MAX bytes that the stub thread
// completed by calling the host's, as the Sentry lets it (see
// platform.StubSyscalls.Getrandom); *ret is then the call's result. The
// Sentry's reads the host's urandom pool too, whatever the flags, which it
// only checks; the stub thread's never blocks, and reads up to
// STUB_GETRANDOM_MAX bytes at once. It leaves the call to the Sentry, which
// reads again, if the host does not fill the whole buffer: one that is not
// the application's, or not mapped writable in the stub process yet.
static bool stub_getrandom(struct thread_context *ctx, uint64_t sysno,
                           long *ret) {
  if (sysno != __NR_getrandom || atomic_load(&ctx->stub_getrandom) == 0) {
    return false;
  }
  uint64_t addr = ctx->ptregs.rdi;
  uint64_t len = ctx->ptregs.rsi;
  // The Sentry reads the flags as an int.
  uint32_t flags = (uint32_t)ctx->ptregs.rdx;
  if ((flags & ~(STUB_GRND_NONBLOCK | STUB_GRND_RANDOM | STUB_GRND_INSECURE)) !=
          0 ||
      len == 0 || len > STUB_GETRANDOM_MAX) {
    return false;
  }
  // The stub process maps nothing below the stub but the application's
  // memory, and the stub's own memory is not the application's.
  if (addr > __export_stub_start - len) {
    return false;
  }
  if (__syscall(__NR_getrandom, addr, len, STUB_GRND_NONBLOCK, 0, 0, 0) !=
      (long)len) {
    return false;
  }
  *ret = len;
  return true;
}

// stub_sched_yield returns whether the system call sysno of ctx, a 64-bit
// one, is sched_yield(2) that the stub thread completed by yielding its own
// host CPU, as the Sentry lets it (see platform.StubSyscalls.SchedYield).
// The stub thread runs the application thread on the host: the host's
// scheduler then runs another thread waiting for that CPU, as it would for
// the application natively. Its result is 0, as Linux's always is.
static bool stub_sched_yield(struct thread_context *ctx, uint64_t sysno) {
  if (sysno != __NR_sched_yield || atomic_load(&ctx->stub_sched_yield) == 0) {
    return false;
  }
  __syscall(__NR_sched_yield, 0, 0, 0, 0, 0, 0);
  return true;
}

// stub_completes returns whether the stub thread completed the system call
// sysno of ctx, a 64-bit one, itself, rather than the Sentry; *ret is then
// the call's result.
static bool stub_completes(struct sysmsg *sysmsg, struct thread_context *ctx,
                           uint64_t sysno, long *ret) {
  *ret = 0;
  return unwaited_futex_wake(ctx, sysno) || stub_getcpu(sysmsg, ctx, sysno) ||
         stub_sleep(sysmsg, ctx, sysno) || stub_getrandom(ctx, sysno, ret) ||
         stub_sched_yield(ctx, sysno);
}

// record_frame records the frame the handler resumes a context from, unless
// the signal interrupted code on the alternate stack: its frame is below
// that code's.
static void record_frame(struct sysmsg *sysmsg, ucontext_t *ucontext,
                         siginfo_t *siginfo) {
  if (on_alt_stack(sysmsg, ucontext->uc_mcontext.gregs[REG_RSP])) {
    return;
  }
  sysmsg->frame = ucontext;
  sysmsg->frame_siginfo = siginfo;
  atomic_store(&sysmsg->frame_scrubbed, 0);
}

void __export_sighandler(int signo, siginfo_t* siginfo, void* _ucontext) {
  ucontext_t* ucontext = _ucontext;
  void* sp = sysmsg_sp();
  struct sysmsg* sysmsg = sysmsg_addr(sp);

  if (sysmsg != sysmsg->self) panic(STUB_ERROR_BAD_SYSMSG, 0);
  int32_t thread_state = atomic_load(&sysmsg->state);
  struct thread_context* ctx = NULL;
  enum context_state ctx_state = CONTEXT_STATE_INVALID;
  long fs_base = 0;
  // Syscall-patched contexts use GS for sysmsg. Guest-GS contexts instead
  // carry the application's GS base in ptregs. With FSGSBASE, read what GS
  // is rather than assume sysmsg: an application changes it with wrgsbase,
  // which nothing traps, as stress-ng's random opcodes do, and the stub then
  // resumed contexts with that GS, whose first patched syscall faulted in
  // the usertrap trampoline. Without FSGSBASE, only the Sentry changes it.
  uint64_t gs_base =
      __export_arch_state.fsgsbase ? get_gsbase() : (uint64_t)sysmsg;

  if (thread_state == THREAD_STATE_INITIALIZING) {
    record_frame(sysmsg, ucontext, siginfo);
    // Find a new context and exit to restore it.
    init_new_thread();
    goto init;
  }

  ctx = sysmsg->context;

  // If the current thread is in syshandler, an interrupt has to be postponed,
  // because sysmsg can't be changed.
  if (signo == SIGCHLD && thread_state != THREAD_STATE_NONE) {
    return;
  }

  // Handle faults in syshandler.
  if ((signo == SIGSEGV || signo == SIGBUS) && sysmsg->fault_jump) {
    ucontext->uc_mcontext.gregs[REG_RIP] += sysmsg->fault_jump;
    sysmsg->fault_jump = 0;
    return;
  }
  // A CPUID that the stub thread answers changes only the registers in the
  // signal frame, and the application goes on at once.
  if (signo == SIGSEGV && siginfo->si_code == SI_KERNEL &&
      stub_cpuid(sysmsg, ctx, ucontext)) {
    return;
  }
  record_frame(sysmsg, ucontext, siginfo);

  fs_base = get_fsbase();
  if (ctx->guest_gs) {
    gs_base = get_gsbase();
  }

  ctx->signo = signo;
  ctx->siginfo = *siginfo;
  // syshandler sets THREAD_STATE_NONE right before it starts resuming a
  // context. It means the context contains the actual state, and the state of
  // the stub thread is incomplete. That is so while the stub's code runs, not
  // the application's above the stub (see __export_stub_code_end): an
  // interrupt there that kept the context's state resumed the thread with the
  // registers of its last system call.
  uint64_t rip = ucontext->uc_mcontext.gregs[REG_RIP];
  if (signo != SIGCHLD || rip < __export_stub_start ||
      rip >= __export_stub_code_end) {
    ctx->ptregs.fs_base = fs_base;
    if (ctx->guest_gs) {
      ctx->ptregs.gs_base = gs_base;
    }
    ctx->err = 0;
    gregs_to_ptregs(ucontext, &ctx->ptregs);
    memcpy(ctx->fpstate, (uint8_t*)ucontext->uc_mcontext.fpregs,
           __export_arch_state.fp_len);
    // The host kernel's signal frame contains every XSAVE component enabled
    // by the host, including components that systrap deliberately does not
    // expose to the application. Keep the saved context consistent with the
    // mask used by the fast syscall path and XRSTOR. Otherwise an interrupt
    // on an AVX-512 host can make a completely ordinary guest context
    // unrestorable on an AVX-only host.
    if (__export_arch_state.xsave_mode != XSAVE_MODE_FXSAVE &&
        __export_arch_state.fp_len >= 520) {
      *(uint64_t *)(ctx->fpstate + 512) &= XCR0_EAX;
    }
  }

  switch (signo) {
    case SIGSYS: {
      ctx_state = CONTEXT_STATE_SYSCALL;

      // Check whether this syscall can be replaced on a function call or not.
      // If a syscall instruction set is "mov sysno, %eax, syscall", it can be
      // replaced on a function call which works much faster.
      // Look at pkg/sentry/usertrap for more details.
      if (__export_disable_syscall_patching == 0 &&
          siginfo->si_arch == AUDIT_ARCH_X86_64) {
        uint8_t* rip = (uint8_t*)ctx->ptregs.rip;
        // FIXME(b/144063246): Even if all five bytes before the syscall
        // instruction match the "mov sysno, %eax" instruction, they can be a
        // part of a longer instruction. Here is not easy way to decode x86
        // instructions in reverse.
        uint64_t syscall_code_int[2] = {0, 0};
        uint8_t* syscall_code = (uint8_t*)&syscall_code_int[0];

        // We need to receive 5 bytes before the syscall instruction, but they
        // are not aligned, so we can't read them atomically. Let's read them
        // twice. If the second copy will not contain the FAULT_OPCODE, this
        // will mean that the first copy is in the consistent state.
        //
        // Each copy holds the 7 bytes in bytes 1-7, from two 4-byte loads that
        // overlap at byte 4. No load reaches before the mov: the mov may
        // start a mapping whose preceding page this process has not mapped,
        // and a fault there would leave the syscall unpatched for good. A
        // load that faults leaves zeros.
        for (int i = 0; i < 2; i++) {
          uint32_t head = 0, tail = 0;
          // fault_jump is set to the size of "mov (%rbx), %eax" which is 2
          // bytes. A fault clears it.
          atomic_store(&sysmsg->fault_jump, 2);
          asm volatile("movl (%1), %0\n"
                       : "+a"(head)
                       : "b"(rip - 7)
                       : "cc", "memory");
          atomic_store(&sysmsg->fault_jump, 2);
          asm volatile("movl (%1), %0\n"
                       : "+a"(tail)
                       : "b"(rip - 4)
                       : "cc", "memory");
          atomic_store(&sysmsg->fault_jump, 0);
          uint8_t* copy = (uint8_t*)&syscall_code_int[i];
          for (int b = 0; b < 4; b++) copy[1 + b] = (uint8_t)(head >> (8 * b));
          for (int b = 0; b < 4; b++) copy[4 + b] = (uint8_t)(tail >> (8 * b));
        }
        // The mov instruction is 5 bytes:  b8 <sysno, 4 bytes>, or an
        // is_stack_mov instruction, also 5 bytes.
        // The syscall instruction is 2 bytes: 0f 05.
        uint32_t sysno = *(uint32_t*)(syscall_code + 2);
        int need_trap = *(syscall_code + 6) == 0x0f &&  // syscall
                        *(syscall_code + 7) == 0x05 &&
                        ((*(syscall_code + 1) == 0xb8 &&  // mov sysno, %eax
                          sysno == siginfo->si_syscall &&
                          sysno == ctx->ptregs.rax) ||
                         is_stack_mov(syscall_code + 1));
        // The read(2) of glibc 2.26 to 2.40: "xor %eax,%eax; syscall;
        // cmp $-4096,%rax" (usertrap's xorCmpCode). And the syscalls of Go
        // 1.19 and later's syscall package: "mov %rbx,%rdi; syscall; cmp
        // $-4095,%rax" (usertrap's goSyscallCode), below 2 GiB, which the
        // jmps back from its trap reach. The cmp, which their patches
        // replace too, is read as two loads within it.
        bool xor_cmp = !need_trap && siginfo->si_syscall == 0 &&
                       ctx->ptregs.rax == 0 &&
                       *(uint32_t*)(syscall_code + 4) == 0x050fc031;
        bool go_syscall = false;
        if (!need_trap && !xor_cmp && (uint64_t)rip + 6 <= 0x7fffffffUL) {
          // Go's mov is 3 bytes: the load at rip - 7 reads 2 bytes before it,
          // and leaves zeros where the mov starts a mapping whose preceding
          // page this process has not mapped. A load at rip - 5 reads the mov
          // and the first byte of the syscall, and nothing before them.
          uint32_t mov = 0;
          atomic_store(&sysmsg->fault_jump, 2);
          asm volatile("movl (%1), %0\n"
                       : "+a"(mov)
                       : "b"(rip - 5)
                       : "cc", "memory");
          atomic_store(&sysmsg->fault_jump, 0);
          go_syscall = mov == 0x0fdf8948 && *(syscall_code + 7) == 0x05;
        }
        if (xor_cmp || go_syscall) {
          uint32_t head = 0, tail = 0;
          atomic_store(&sysmsg->fault_jump, 2);
          asm volatile("movl (%1), %0\n"
                       : "+a"(head)
                       : "b"(rip)
                       : "cc", "memory");
          atomic_store(&sysmsg->fault_jump, 2);
          asm volatile("movl (%1), %0\n"
                       : "+a"(tail)
                       : "b"(rip + 2)
                       : "cc", "memory");
          atomic_store(&sysmsg->fault_jump, 0);
          need_trap = xor_cmp ? head == 0xf0003d48 && tail == 0xfffff000
                              : head == 0xf0013d48 && tail == 0xfffff001;
        }

        // Restart syscall if it has been patched by another thread.  When a
        // syscall instruction set is replaced on a function call, all threads
        // have to call it via the function call. Otherwise the syscall will not
        // be restarted properly if it will be interrupted by signal.
        syscall_code = (uint8_t*)&syscall_code_int[1];
        uint8_t syscall_opcode = *(syscall_code + 6);

        // A binary patch is built so that the first byte of the syscall
        // instruction is changed on the invalid instruction. If we meet this
        // case, this means that another thread has been patched this syscall
        // and we need to restart it. Restart at the invalid instruction: the
        // thread ran the mov, and the Sentry resumes it in the trap, after
        // the trap's copy of an is_stack_mov mov, whose store of %r11 must
        // not be repeated now that the syscall instruction changed %r11.
        if (syscall_opcode == FAULT_OPCODE) {
          ucontext->uc_mcontext.gregs[REG_RIP] -= 2;
          return;
        }

        if (need_trap) {
          // This syscall can be replaced on the function call.
          ctx_state = CONTEXT_STATE_SYSCALL_NEED_TRAP;
        }
      }
      long ret;
      // A syscall that the Sentry would patch goes to it, which patches it:
      // the patched syscall completes faster, in __syshandler.
      if (ctx_state == CONTEXT_STATE_SYSCALL &&
          siginfo->si_arch == AUDIT_ARCH_X86_64 &&
          stub_completes(sysmsg, ctx, ctx->ptregs.rax, &ret)) {
        ucontext->uc_mcontext.gregs[REG_RAX] = ret;
        return;
      }
      ctx->ptregs.orig_rax = ctx->ptregs.rax;
      ctx->ptregs.rax = (unsigned long)-ENOSYS;
      if (siginfo->si_arch != AUDIT_ARCH_X86_64)
        // gVisor doesn't support x32 system calls, so let's change the syscall
        // number so that it returns ENOSYS.
        ctx->ptregs.orig_rax += 0x86000000;
      break;
    }
    case SIGSEGV:
      if (ucontext->uc_mcontext.gregs[REG_TRAPNO] == X86_TRAP_PF) {
        ctx->err = ucontext->uc_mcontext.gregs[REG_ERR];
      }
    // fallthrough
    case SIGCHLD:
    case SIGBUS:
    case SIGFPE:
    case SIGTRAP:
    case SIGILL:
      ctx->ptregs.orig_rax = -1;
      ctx_state = CONTEXT_STATE_FAULT;
      break;
    default:
      return;
  }

  atomic_store(&ctx->fpstate_changed, 0);

init:
  ctx = switch_context_amd64(sysmsg, ctx, ctx_state);
  if (atomic_load(&sysmsg->frame_scrubbed)) {
    // The frame's own floating point state is zeroed.
    atomic_store(&ctx->fpstate_changed, 1);
  }
  if (fs_base != ctx->ptregs.fs_base) {
    set_fsbase(ctx->ptregs.fs_base);
  }

  uint64_t next_gs_base = ctx->guest_gs ? ctx->ptregs.gs_base : (uint64_t)sysmsg;
  if (gs_base != next_gs_base) {
    set_gsbase(next_gs_base);
  }

  if (atomic_load(&ctx->fpstate_changed)) {
    prep_fpstate_for_sigframe(
        ctx->fpstate, __export_arch_state.fp_len,
        __export_arch_state.xsave_mode != XSAVE_MODE_FXSAVE);
    ucontext->uc_mcontext.fpregs = (void*)ctx->fpstate;
  }
  ptregs_to_gregs(ucontext, &ctx->ptregs);
}

void __syshandler() {
  struct sysmsg* sysmsg;
  asm volatile("movq %%gs:0, %0\n" : "=r"(sysmsg) : :);
  // SYSMSG_STATE_PREP is set to postpone interrupts. Look at
  // __export_sighandler for more details.
  int state = atomic_load(&sysmsg->state);
  if (state != THREAD_STATE_PREP) panic(STUB_ERROR_BAD_THREAD_STATE, 0);

  struct thread_context* ctx = sysmsg->context;

  long fs_base = get_fsbase();
  ctx->ptregs.fs_base = fs_base;

  enum context_state ctx_state = CONTEXT_STATE_SYSCALL_TRAP;
  long ret;
  if (stub_completes(sysmsg, ctx, ctx->ptregs.rax, &ret)) {
    // Complete the system call here and resume the context, as
    // switch_context_amd64 does when the Sentry gives it back at once: from
    // THREAD_STATE_NONE, the signal handler can take the context, whose
    // state is complete; and an interrupt postponed meanwhile is the
    // Sentry's to handle.
    ctx->ptregs.rax = ret;
    atomic_store(&ctx->fpstate_changed, 0);
    atomic_store(&sysmsg->state, THREAD_STATE_NONE);
    if (atomic_load(&ctx->interrupt) == 0) {
      return;
    }
    atomic_store(&sysmsg->state, THREAD_STATE_PREP);
    atomic_store(&ctx->interrupt, 0);
    ctx_state = CONTEXT_STATE_FAULT;
    ctx->signo = SIGCHLD;
    ctx->siginfo.si_signo = SIGCHLD;
    ctx->ptregs.orig_rax = -1;
  } else {
    ctx->signo = SIGSYS;
    ctx->siginfo.si_addr = 0;
    ctx->siginfo.si_syscall = ctx->ptregs.rax;
    ctx->ptregs.rax = (unsigned long)-ENOSYS;
  }

  atomic_store(&ctx->fpstate_changed, 0);
  ctx = switch_context_amd64(sysmsg, ctx, ctx_state);
  // switch_context_amd64 changed sysmsg->state to THREAD_STATE_NONE, so we can
  // only resume the current process, all other actions are
  // prohibited after this point.

  if (fs_base != ctx->ptregs.fs_base) {
    set_fsbase(ctx->ptregs.fs_base);
  }
}

// asm_restore_state is implemented in syshandler_amd64.S
void asm_restore_state();
__attribute__((noreturn)) void asm_restore_state_guest_gs(
    struct thread_context *ctx);

// restore_state_guest_gs transfers from a GS-dependent fast syscall handler
// to a context that owns GS. Nothing after set_gsbase may depend on systrap's
// GS-relative sysmsg pointer.
__attribute__((noreturn)) void restore_state_guest_gs(
    struct thread_context *ctx) {
  set_fsbase(ctx->ptregs.fs_base);
  set_gsbase(ctx->ptregs.gs_base);
  asm_restore_state_guest_gs(ctx);
  __builtin_unreachable();
}

// On x86 restore_state jumps straight to user code and does not return.
void restore_state(struct sysmsg* sysmsg, struct thread_context* ctx,
                   void* unused) {
  set_fsbase(ctx->ptregs.fs_base);
  asm_restore_state();
}

void verify_offsets_amd64() {
#define PTREGS_OFFSET offsetof(struct thread_context, ptregs)
  BUILD_BUG_ON(offsetof_thread_context_ptregs != PTREGS_OFFSET);
  BUILD_BUG_ON(offsetof_thread_context_ptregs_r15 !=
               (offsetof(struct user_regs_struct, r15) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_r14 !=
               (offsetof(struct user_regs_struct, r14) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_r13 !=
               (offsetof(struct user_regs_struct, r13) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_r12 !=
               (offsetof(struct user_regs_struct, r12) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_rbp !=
               (offsetof(struct user_regs_struct, rbp) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_rbx !=
               (offsetof(struct user_regs_struct, rbx) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_r11 !=
               (offsetof(struct user_regs_struct, r11) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_r10 !=
               (offsetof(struct user_regs_struct, r10) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_r9 !=
               (offsetof(struct user_regs_struct, r9) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_r8 !=
               (offsetof(struct user_regs_struct, r8) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_rax !=
               (offsetof(struct user_regs_struct, rax) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_rcx !=
               (offsetof(struct user_regs_struct, rcx) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_rdx !=
               (offsetof(struct user_regs_struct, rdx) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_rsi !=
               (offsetof(struct user_regs_struct, rsi) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_rdi !=
               (offsetof(struct user_regs_struct, rdi) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_orig_rax !=
               (offsetof(struct user_regs_struct, orig_rax) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_rip !=
               (offsetof(struct user_regs_struct, rip) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_cs !=
               (offsetof(struct user_regs_struct, cs) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_eflags !=
               (offsetof(struct user_regs_struct, eflags) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_rsp !=
               (offsetof(struct user_regs_struct, rsp) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_ss !=
               (offsetof(struct user_regs_struct, ss) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_fs_base !=
               (offsetof(struct user_regs_struct, fs_base) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_gs_base !=
               (offsetof(struct user_regs_struct, gs_base) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_ds !=
               (offsetof(struct user_regs_struct, ds) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_es !=
               (offsetof(struct user_regs_struct, es) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_fs !=
               (offsetof(struct user_regs_struct, fs) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_ptregs_gs !=
               (offsetof(struct user_regs_struct, gs) + PTREGS_OFFSET));
  BUILD_BUG_ON(offsetof_thread_context_guest_gs !=
               offsetof(struct thread_context, guest_gs));
#undef PTREGS_OFFSET
}

// asm/sigcontext.h conflicts with signal.h.
struct __fpx_sw_bytes {
  uint32_t magic1;
  uint32_t extended_size;
  uint64_t xfeatures;
  uint32_t xstate_size;
  uint32_t padding[7];
};

struct __fpstate {
  uint16_t cwd;
  uint16_t swd;
  uint16_t twd;
  uint16_t fop;
  uint64_t rip;
  uint64_t rdp;
  uint32_t mxcsr;
  uint32_t mxcsr_mask;
  uint32_t st_space[32];
  uint32_t xmm_space[64];
  uint32_t reserved2[12];
  struct __fpx_sw_bytes sw_reserved;
};

void scrub_frame(struct sysmsg *sysmsg) {
  ucontext_t *ucontext = sysmsg->frame;
  if (ucontext == NULL) {
    return;
  }
  // The handler rewrites every register sigreturn restores from the context
  // it resumes (ptregs_to_gregs).
  zero(ucontext->uc_mcontext.gregs, sizeof(ucontext->uc_mcontext.gregs));
  // The frame's own floating point state, which uc_mcontext.fpregs points to
  // until the handler resumes a context from the context's (see
  // __export_sighandler).
  struct __fpstate *fpstate = (struct __fpstate *)ucontext->uc_mcontext.fpregs;
  if (fpstate != NULL) {
    // The legacy FXSAVE area, or the XSAVE area the frame describes.
    size_t size = 512;
    if (fpstate->sw_reserved.magic1 == FP_XSTATE_MAGIC1 &&
        fpstate->sw_reserved.xstate_size <= __export_arch_state.fp_len) {
      size = fpstate->sw_reserved.xstate_size;
    }
    zero(fpstate, size);
  }
  zero(sysmsg->frame_siginfo, sizeof(siginfo_t));
  atomic_store(&sysmsg->frame_scrubbed, 1);
}

// The kernel expects to see some additional info in an FPU state. More details
// can be found in arch/x86/kernel/fpu/signal.c:check_xstate_in_sigframe.
static void prep_fpstate_for_sigframe(void* buf, uint32_t user_size,
                                      bool use_xsave) {
  struct __fpstate* fpstate = buf;
  struct __fpx_sw_bytes* sw_bytes = &fpstate->sw_reserved;

  sw_bytes->magic1 = FP_XSTATE_MAGIC1;
  sw_bytes->extended_size = user_size + FP_XSTATE_MAGIC2_SIZE;
  sw_bytes->xfeatures = ~(0ULL) ^ (XCR0_DISABLED_MASK);
  sw_bytes->xstate_size = user_size;
  *(uint32_t*)(buf + user_size) = use_xsave ? FP_XSTATE_MAGIC2 : 0;
}
