/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 */

// Tests of system calls made with the instruction sequences, other than
// "mov $sysno, %eax; syscall", that Systrap replaces with a jump to a
// trampoline: a 64-bit mov between a register and a stack slot, then syscall.
// glibc 2.41 and later makes every cancellable system call with one of two
// such sequences, and syscall(3) ends with a third. And "xor %eax,%eax;
// syscall; cmp $-4096,%rax", with which the read(2) of glibc 2.26 to 2.40
// reads, and "mov %rbx,%rdi; syscall; cmp $-4095,%rax", with which Go 1.19
// and later makes the system calls of its syscall package, which Systrap
// patches below 2 GiB. Every test holds on Linux; under Systrap, the sequences
// run patched, unless it patches no system call.

#include <asm/prctl.h>
#include <fcntl.h>
#include <sched.h>
#include <setjmp.h>
#include <signal.h>
#include <sys/mman.h>
#include <sys/syscall.h>
#include <sys/wait.h>
#include <time.h>
#include <ucontext.h>
#include <unistd.h>

#include <atomic>
#include <cerrno>
#include <cstdint>
#include <cstring>
#include <thread>  // NOLINT
#include <vector>

#include "gtest/gtest.h"
#include "absl/time/clock.h"
#include "absl/time/time.h"
#include "test/util/cleanup.h"
#include "test/util/file_descriptor.h"
#include "test/util/logging.h"
#include "test/util/posix_error.h"
#include "test/util/signal_util.h"
#include "test/util/test_util.h"

// glibc does not provide a prototype for arch_prctl() so declare it here.
extern "C" int arch_prctl(int code, uintptr_t addr);

namespace gvisor {
namespace testing {

namespace {

// PatchArgs holds the registers that PatchCall passes to a sequence, at the
// offsets PatchCall reads them from.
struct PatchArgs {
  long nr;     // %rax
  long a1;     // %rdi
  long a2;     // %rsi
  long a3;     // %rdx
  char* sp;    // The sequence runs with %rsp at sp - 8.
  void* code;  // The sequence.
  long r11;    // %r11
  long r9;     // %r9 after the sequence, which PatchCall zeroes before it.
  long rbx;    // %rbx
};

extern "C" {
// PatchCall calls args->code with the registers in args, on the stack at
// args->sp, and returns %rax.
long PatchCall(PatchArgs* args);
// The sequences, each followed by ret.
void PatchStore();    // mov %r11, 0x8(%rsp); syscall
void PatchLoadRax();  // mov 0x20(%rsp), %rax; syscall
void PatchLoadR9();   // mov 0x8(%rsp), %r9; syscall
// xor %eax,%eax; syscall; cmp $-4096,%rax; then RFLAGS in %r9.
void PatchXorCmp();
// mov %rbx,%rdi; syscall; cmp $-4095,%rax; then RFLAGS in %r9.
void PatchGo();
// CmpFlags returns RFLAGS after "cmp $-4096, v".
uint64_t CmpFlags(long v);
// CmpFlagsGo returns RFLAGS after "cmp $-4095, v".
uint64_t CmpFlagsGo(long v);
}

asm(R"(
  .pushsection .text
  .globl PatchCall
  .type PatchCall, @function
PatchCall:
  push %rbp
  push %rbx
  push %r12
  mov %rsp, %rbp
  mov %rdi, %r12
  mov 0x20(%r12), %rsp
  mov 0x00(%r12), %rax
  mov 0x08(%r12), %rdi
  mov 0x10(%r12), %rsi
  mov 0x18(%r12), %rdx
  mov 0x30(%r12), %r11
  mov 0x40(%r12), %rbx
  xor %r9d, %r9d
  call *0x28(%r12)
  mov %r9, 0x38(%r12)
  mov %rbp, %rsp
  pop %r12
  pop %rbx
  pop %rbp
  ret
  .size PatchCall, .-PatchCall

  .p2align 4
  .globl PatchStore
  .type PatchStore, @function
PatchStore:
  mov %r11, 0x8(%rsp)
  syscall
  ret
  .size PatchStore, .-PatchStore

  .p2align 4
  .globl PatchLoadRax
  .type PatchLoadRax, @function
PatchLoadRax:
  mov 0x20(%rsp), %rax
  syscall
  ret
  .size PatchLoadRax, .-PatchLoadRax

  .p2align 4
  .globl PatchLoadR9
  .type PatchLoadR9, @function
PatchLoadR9:
  mov 0x8(%rsp), %r9
  syscall
  ret
  .size PatchLoadR9, .-PatchLoadR9

  .p2align 4
  .globl PatchXorCmp
  .type PatchXorCmp, @function
PatchXorCmp:
  xor %eax, %eax
  syscall
  cmp $-4096, %rax
  pushfq
  pop %r9
  ret
  .size PatchXorCmp, .-PatchXorCmp

  .p2align 4
  .globl PatchGo
  .type PatchGo, @function
PatchGo:
  mov %rbx, %rdi
  syscall
  cmp $-4095, %rax
  pushfq
  pop %r9
  ret
  .size PatchGo, .-PatchGo

  .p2align 4
  .globl CmpFlags
  .type CmpFlags, @function
CmpFlags:
  cmp $-4096, %rdi
  pushfq
  pop %rax
  ret
  .size CmpFlags, .-CmpFlags

  .p2align 4
  .globl CmpFlagsGo
  .type CmpFlagsGo, @function
CmpFlagsGo:
  cmp $-4095, %rdi
  pushfq
  pop %rax
  ret
  .size CmpFlagsGo, .-CmpFlagsGo
  .popsection
)");

// The kinds of sequences: those with a mov from or to the stack first,
// kNumMovKinds of them, then kXorCmp, which always makes read(2), and kGo.
enum Kind { kStore, kLoadRax, kLoadR9, kXorCmp, kGo, kNumKinds };
constexpr int kNumMovKinds = kXorCmp;

// kCode is the code of each sequence, as the assembler encodes it above, and
// kCodeLen its length.
constexpr uint8_t kCode[kNumKinds][16] = {
    {0x4c, 0x89, 0x5c, 0x24, 0x08, 0x0f, 0x05, 0xc3},
    {0x48, 0x8b, 0x44, 0x24, 0x20, 0x0f, 0x05, 0xc3},
    {0x4c, 0x8b, 0x4c, 0x24, 0x08, 0x0f, 0x05, 0xc3},
    {0x31, 0xc0, 0x0f, 0x05, 0x48, 0x3d, 0x00, 0xf0, 0xff, 0xff, 0x9c, 0x41,
     0x59, 0xc3},
    {0x48, 0x89, 0xdf, 0x0f, 0x05, 0x48, 0x3d, 0x01, 0xf0, 0xff, 0xff, 0x9c,
     0x41, 0x59, 0xc3},
};
constexpr size_t kCodeLen[kNumKinds] = {8, 8, 8, 14, 15};

// kSyscallAt is the offset of each sequence's syscall instruction, and
// kPatchLen the length of the code that Systrap replaces.
constexpr int kSyscallAt[kNumKinds] = {5, 5, 5, 2, 3};
constexpr int kPatchLen[kNumKinds] = {7, 7, 7, 10, 11};

const char* const kName[kNumKinds] = {
    "mov %r11,0x8(%rsp)",
    "mov 0x20(%rsp),%rax",
    "mov 0x8(%rsp),%r9",
    "xor %eax,%eax; syscall; cmp $-4096,%rax",
    "mov %rbx,%rdi; syscall; cmp $-4095,%rax",
};

// The arithmetic flags of RFLAGS: CF, PF, AF, ZF, SF and OF.
constexpr uint64_t kArithFlags = 0x8d5;

// LowPage returns a writable page below 2 GiB, where Systrap patches kGo
// too: the jmps back from its trampoline have 32-bit displacements.
char* LowPage() {
  char* const page = static_cast<char*>(
      mmap(nullptr, kPageSize, PROT_READ | PROT_WRITE,
           MAP_PRIVATE | MAP_ANONYMOUS | MAP_32BIT, -1, 0));
  TEST_PCHECK(page != MAP_FAILED);
  return page;
}

// Linked returns the sequence of kind linked into the test; for kGo, which
// may be linked above 2 GiB, a copy of it below, the same for every caller.
void* Linked(Kind kind) {
  switch (kind) {
    case kStore:
      return reinterpret_cast<void*>(PatchStore);
    case kLoadRax:
      return reinterpret_cast<void*>(PatchLoadRax);
    case kLoadR9:
      return reinterpret_cast<void*>(PatchLoadR9);
    case kXorCmp:
      return reinterpret_cast<void*>(PatchXorCmp);
    default: {
      static void* const low = [] {
        char* const page = LowPage();
        memcpy(page, reinterpret_cast<void*>(PatchGo), kCodeLen[kGo]);
        TEST_PCHECK(mprotect(page, kPageSize, PROT_READ | PROT_EXEC) == 0);
        return static_cast<void*>(page);
      }();
      return low;
    }
  }
}

// The value PatchCall gives %r11, and Call stores at the stack slot it loads
// %r9 from.
constexpr long kR11 = 0x1111222233334444;
constexpr long kSlot = 0x5555666677778888;

// Stack is a stack for PatchCall. The sequences access sp, or sp + 0x18.
class Stack {
 public:
  Stack()
      : base_(static_cast<char*>(mmap(nullptr, kSize, PROT_READ | PROT_WRITE,
                                      MAP_PRIVATE | MAP_ANONYMOUS, -1, 0))) {
    TEST_PCHECK(base_ != MAP_FAILED);
  }
  ~Stack() { munmap(base_, kSize); }
  Stack(const Stack&) = delete;
  Stack& operator=(const Stack&) = delete;

  char* sp() const { return base_ + kSize - 0x40; }

 private:
  // Signal handlers run below sp too.
  static constexpr size_t kSize = 256 << 10;
  char* const base_;
};

// Result is the result of a system call made with a sequence.
struct Result {
  long ret;
  // mov_ok is whether the sequence's mov did what it does, and once: it
  // stored %r11 at sp, or loaded the system call number or %r9 from the
  // stack. For kXorCmp and kGo, it is whether its cmp left the flags that it
  // sets for ret; kGo's mov gives the system call its first argument.
  bool mov_ok;
};

// Call makes system call nr with the sequence of kind at code, on the stack
// at sp, and returns the raw result. kXorCmp makes read(2), whatever nr.
Result Call(Kind kind, void* code, char* sp, long nr, long a1 = 0,
            long a2 = 0, long a3 = 0) {
  const long slot = kSlot;
  memcpy(sp, &slot, sizeof(slot));
  memcpy(sp + 0x18, &nr, sizeof(nr));
  // kLoadRax must load the number itself, kXorCmp make it 0, and kGo move
  // a1 from %rbx.
  PatchArgs args = {kind == kLoadRax || kind == kXorCmp ? -1 : nr,
                    kind == kGo ? -1 : a1,
                    a2,
                    a3,
                    sp,
                    code,
                    kR11,
                    0,
                    a1};
  const long ret = PatchCall(&args);
  long stored;
  memcpy(&stored, sp, sizeof(stored));
  bool ok;
  switch (kind) {
    case kStore:
      // The syscall changes %r11: storing it again would store another
      // value.
      ok = stored == kR11;
      break;
    case kLoadRax:
      ok = stored == kSlot;
      break;
    case kLoadR9:
      ok = stored == kSlot && args.r9 == kSlot;
      break;
    case kXorCmp:
      ok = stored == kSlot &&
           (static_cast<uint64_t>(args.r9) & kArithFlags) ==
               (CmpFlags(ret) & kArithFlags);
      break;
    default:
      ok = stored == kSlot &&
           (static_cast<uint64_t>(args.r9) & kArithFlags) ==
               (CmpFlagsGo(ret) & kArithFlags);
      break;
  }
  return {ret, ok};
}

// CallSimple makes a system call with the sequence of kind that returns
// SimpleRet(kind): getppid(2), or read(2) of fd -1 for kXorCmp.
Result CallSimple(Kind kind, void* code, char* sp) {
  if (kind == kXorCmp) {
    return Call(kind, code, sp, SYS_read, -1);
  }
  return Call(kind, code, sp, SYS_getppid);
}

long SimpleRet(Kind kind) { return kind == kXorCmp ? -EBADF : getppid(); }

// Systrap patches a system call site at its fourth trap in an address space
// (usertrap's patchAtTrap).
constexpr int kTrapsToPatch = 4;

// Patch makes system calls with the sequence of kind at code, after which
// Systrap, which patches a sequence at its kTrapsToPatch-th system call, runs
// it patched.
void Patch(Kind kind, void* code, char* sp) {
  for (int i = 0; i < kTrapsToPatch; i++) {
    CallSimple(kind, code, sp);
  }
}

// InterruptedIP returns the IP at which a signal handler sees a system call
// made with the sequence of kind at code that the signal interrupted, and
// that restarts if restart: as on Linux, at the syscall instruction, or after
// it. But the syscall of a patched kGo sequence returns to its trampoline's
// copy of the cmp, and restarts at a jmp before it: Go's signal handlers act
// on Go's code only (usertrap's goSyscallTrapCode).
uintptr_t InterruptedIP(Kind kind, const void* code, bool restart) {
  const uint8_t* const c = static_cast<const uint8_t*>(code);
  if (kind == kGo && c[0] == 0xff) {
    uint32_t trap;
    memcpy(&trap, c + 3, sizeof(trap));
    return trap + (restart ? 62 : 64);
  }
  return reinterpret_cast<uintptr_t>(c + kSyscallAt[kind] + (restart ? 0 : 2));
}

// FreshCode returns a page below 2 GiB with a copy of each sequence, at 64 *
// kind, which Systrap has not patched.
char* FreshCode() {
  char* const code = LowPage();
  for (int k = 0; k < kNumKinds; k++) {
    memcpy(code + 64 * k, kCode[k], kCodeLen[k]);
  }
  TEST_PCHECK(mprotect(code, kPageSize, PROT_READ | PROT_EXEC) == 0);
  return code;
}

bool OnSystrap() {
  return IsRunningOnGvisor() && GvisorPlatform() == Platform::kSystrap;
}

// PatchesSyscalls returns whether Systrap patches system calls in this
// process, as it patches "mov $sysno, %eax; syscall" at its kTrapsToPatch-th
// trap: not with --systrap-disable-syscall-patching, nor once the process set
// GS.
bool PatchesSyscalls() {
  if (!OnSystrap()) {
    return false;
  }
  // mov $SYS_getpid, %eax; syscall; ret
  const uint8_t getpid_code[] = {0xb8, SYS_getpid, 0, 0, 0, 0x0f, 0x05, 0xc3};
  char* const code = static_cast<char*>(mmap(nullptr, kPageSize,
                                             PROT_READ | PROT_WRITE,
                                             MAP_PRIVATE | MAP_ANONYMOUS, -1, 0));
  TEST_PCHECK(code != MAP_FAILED);
  memcpy(code, getpid_code, sizeof(getpid_code));
  TEST_PCHECK(mprotect(code, kPageSize, PROT_READ | PROT_EXEC) == 0);
  for (int i = 0; i < kTrapsToPatch; i++) {
    TEST_CHECK(reinterpret_cast<pid_t (*)()>(code)() == getpid());
  }
  const bool patched = static_cast<uint8_t>(code[0]) == 0xff;
  TEST_PCHECK(munmap(code, kPageSize) == 0);
  return patched;
}

// The sequences are kCode, or, once Systrap patched them, a jmp through the
// address of a trampoline below 0x70000, invalid instructions up to the end of
// the code it replaced, and the rest of the sequence.
TEST(SyscallPatchTest, SequencesMatchTheirCode) {
  for (int k = 0; k < kNumKinds; k++) {
    const uint8_t* const linked =
        static_cast<uint8_t*>(Linked(static_cast<Kind>(k)));
    if (linked[0] != 0xff) {
      EXPECT_EQ(memcmp(linked, kCode[k], kCodeLen[k]), 0) << kName[k];
      continue;
    }
    EXPECT_TRUE(OnSystrap()) << kName[k];
    const uint8_t jmp[] = {0xff, 0x24, 0x25};
    EXPECT_EQ(memcmp(linked, jmp, sizeof(jmp)), 0) << kName[k];
    EXPECT_EQ(linked[5], 0x06) << kName[k];
    EXPECT_EQ(linked[6], 0x00) << kName[k];
    for (int i = 7; i < kPatchLen[k]; i++) {
      EXPECT_EQ(linked[i], 0x06) << kName[k] << ": byte " << i;
    }
    EXPECT_EQ(memcmp(linked + kPatchLen[k], kCode[k] + kPatchLen[k],
                     kCodeLen[k] - kPatchLen[k]),
              0)
        << kName[k];
  }
  for (int k = 0; k < kNumKinds; k++) {
    char* code = FreshCode();
    EXPECT_EQ(memcmp(code + 64 * k, kCode[k], kCodeLen[k]), 0) << k;
    munmap(code, kPageSize);
  }
  // Linked(kGo) is a copy of PatchGo, which runs nowhere.
  EXPECT_EQ(memcmp(reinterpret_cast<void*>(PatchGo), kCode[kGo], kCodeLen[kGo]),
            0);
}

// The sequences make system calls and run their mov, including once Systrap
// has patched them, whatever the system call.
TEST(SyscallPatchTest, Sequences) {
  Stack stack;
  const FileDescriptor zero =
      ASSERT_NO_ERRNO_AND_VALUE(Open("/dev/zero", O_RDONLY));
  const FileDescriptor null =
      ASSERT_NO_ERRNO_AND_VALUE(Open("/dev/null", O_RDONLY));
  for (int k = 0; k < kNumKinds; k++) {
    const Kind kind = static_cast<Kind>(k);
    for (int i = 0; i < 10; i++) {
      Result r = CallSimple(kind, Linked(kind), stack.sp());
      EXPECT_EQ(r.ret, SimpleRet(kind)) << kName[kind];
      EXPECT_TRUE(r.mov_ok) << kName[kind];
      if (kind == kXorCmp || kind == kGo) {
        char buf[3] = {1, 1, 1};
        r = Call(kind, Linked(kind), stack.sp(), SYS_read, zero.get(),
                 reinterpret_cast<long>(buf), sizeof(buf));
        EXPECT_EQ(r.ret, static_cast<long>(sizeof(buf))) << kName[kind];
        EXPECT_EQ(buf[0] | buf[1] | buf[2], 0) << kName[kind];
        EXPECT_TRUE(r.mov_ok) << kName[kind];
        r = Call(kind, Linked(kind), stack.sp(), SYS_read, null.get(),
                 reinterpret_cast<long>(buf), sizeof(buf));
        EXPECT_EQ(r.ret, 0) << kName[kind];
        EXPECT_TRUE(r.mov_ok) << kName[kind];
        if (kind == kXorCmp) {
          continue;
        }
      }
      r = Call(kind, Linked(kind), stack.sp(), SYS_close, -1);
      EXPECT_EQ(r.ret, -EBADF) << kName[kind];
      EXPECT_TRUE(r.mov_ok) << kName[kind];
    }
    if (PatchesSyscalls()) {
      // Systrap patches a sequence at its kTrapsToPatch-th system call.
      EXPECT_EQ(*static_cast<uint8_t*>(Linked(kind)), 0xff) << kName[kind];
    }
  }
}

sigjmp_buf fault_jmp;
volatile uintptr_t fault_ip;
volatile uintptr_t fault_addr;

void FaultHandler(int sig, siginfo_t* info, void* context) {
  fault_ip = static_cast<ucontext_t*>(context)->uc_mcontext.gregs[REG_RIP];
  fault_addr = reinterpret_cast<uintptr_t>(info->si_addr);
  siglongjmp(fault_jmp, 1);
}

// A fault in the mov of a sequence is reported at the mov, also when Systrap
// runs a copy of the mov in a trampoline.
TEST(SyscallPatchTest, FaultInMovReportedAtMov) {
  char* const base = static_cast<char*>(
      mmap(nullptr, 2 * kPageSize, PROT_READ | PROT_WRITE,
           MAP_PRIVATE | MAP_ANONYMOUS, -1, 0));
  ASSERT_NE(base, MAP_FAILED);
  const Cleanup unmap([&] { munmap(base, 2 * kPageSize); });
  char* const guard = base + kPageSize;
  ASSERT_THAT(mprotect(guard, kPageSize, PROT_NONE), SyscallSucceeds());

  std::vector<char> altstack(256 << 10);
  stack_t ss = {};
  ss.ss_sp = altstack.data();
  ss.ss_size = altstack.size();
  stack_t old_ss;
  ASSERT_THAT(sigaltstack(&ss, &old_ss), SyscallSucceeds());
  const Cleanup restore_ss([&] { sigaltstack(&old_ss, nullptr); });
  struct sigaction sa = {};
  sa.sa_sigaction = FaultHandler;
  sa.sa_flags = SA_SIGINFO | SA_ONSTACK;
  const auto restore_sa =
      ASSERT_NO_ERRNO_AND_VALUE(ScopedSigaction(SIGSEGV, sa));

  Stack stack;
  for (int k = 0; k < kNumMovKinds; k++) {
    const Kind kind = static_cast<Kind>(k);
    void* const code = Linked(kind);
    // Patch the sequence.
    ASSERT_EQ(Call(kind, code, stack.sp(), SYS_getppid).ret, getppid());
    // The mov accesses sp, or sp + 0x18, the first byte of the guard page.
    PatchArgs args = {SYS_getppid, 0, 0, 0,
                      kind == kLoadRax ? guard - 0x18 : guard,
                      code, kR11, 0};
    fault_ip = 0;
    fault_addr = 0;
    if (sigsetjmp(fault_jmp, 1) == 0) {
      PatchCall(&args);
      ADD_FAILURE() << kName[kind] << ": no fault";
      continue;
    }
    EXPECT_EQ(fault_ip, reinterpret_cast<uintptr_t>(code)) << kName[kind];
    EXPECT_EQ(fault_addr, reinterpret_cast<uintptr_t>(guard)) << kName[kind];
  }
}

// A page fault in the mov of a sequence that the kernel handles, at the first
// access to a stack page, resumes the sequence.
TEST(SyscallPatchTest, FaultInMovHandled) {
  Stack stack;
  for (int k = 0; k < kNumMovKinds; k++) {
    const Kind kind = static_cast<Kind>(k);
    void* const code = Linked(kind);
    ASSERT_EQ(Call(kind, code, stack.sp(), SYS_getppid).ret, getppid());
    for (int i = 0; i < 16; i++) {
      char* const base = static_cast<char*>(
          mmap(nullptr, 2 * kPageSize, PROT_READ | PROT_WRITE,
               MAP_PRIVATE | MAP_ANONYMOUS, -1, 0));
      ASSERT_NE(base, MAP_FAILED);
      // The return address goes on the first page; the mov makes the first
      // access to the second.
      char* const page = base + kPageSize;
      PatchArgs args = {SYS_getppid, -1, 0, 0,
                        kind == kLoadRax ? page - 0x18 : page,
                        code, kR11, 0};
      const long ret = PatchCall(&args);
      long stored;
      memcpy(&stored, page, sizeof(stored));
      switch (kind) {
        case kStore:
          EXPECT_EQ(ret, getppid());
          EXPECT_EQ(stored, kR11);
          break;
        case kLoadRax:
          // The mov loads 0, SYS_read: read(-1, ...).
          EXPECT_EQ(ret, -EBADF);
          break;
        default:
          EXPECT_EQ(ret, getppid());
          EXPECT_EQ(args.r9, 0);
          break;
      }
      munmap(base, 2 * kPageSize);
    }
  }
}

std::atomic<int> usr1_count;
std::atomic<uintptr_t> usr1_ip;

void Usr1Handler(int sig, siginfo_t* info, void* context) {
  usr1_ip.store(static_cast<ucontext_t*>(context)->uc_mcontext.gregs[REG_RIP]);
  usr1_count.fetch_add(1);
}

// A signal that interrupts a blocking system call made with a sequence
// restarts it, with SA_RESTART, or fails it with EINTR, and its handler sees
// the interrupted IP that Linux reports: the syscall instruction that the
// handler's return restarts, or the instruction after it. glibc 2.41 and later
// relies on the former to act on a pthread_cancel of a thread blocked in a
// cancellable system call.
TEST(SyscallPatchTest, SignalInterruptsBlockedSyscall) {
  for (bool restart : {true, false}) {
    for (int k = 0; k < kNumKinds; k++) {
      const Kind kind = static_cast<Kind>(k);
      char* const code = static_cast<char*>(Linked(kind));
      struct sigaction sa = {};
      sa.sa_sigaction = Usr1Handler;
      sa.sa_flags = SA_SIGINFO | (restart ? SA_RESTART : 0);
      const auto restore_sa =
          ASSERT_NO_ERRNO_AND_VALUE(ScopedSigaction(SIGUSR1, sa));
      int fds[2];
      ASSERT_THAT(pipe(fds), SyscallSucceeds());
      const FileDescriptor rfd(fds[0]);
      const FileDescriptor wfd(fds[1]);
      usr1_count.store(0);
      usr1_ip.store(0);
      std::atomic<pid_t> tid(0);
      std::atomic<bool> done(false);
      std::atomic<long> ret(0);
      std::atomic<bool> mov_ok(false);
      char c = 0;
      std::thread reader([&] {
        Stack stack;
        // Patch the sequence; kGo's before its read, which then runs in
        // its trampoline.
        if (kind == kGo) {
          Patch(kind, code, stack.sp());
        } else {
          CallSimple(kind, code, stack.sp());
        }
        tid.store(gettid());
        const Result r = Call(kind, code, stack.sp(), SYS_read, rfd.get(),
                              reinterpret_cast<long>(&c), 1);
        ret.store(r.ret);
        mov_ok.store(r.mov_ok);
        done.store(true);
      });
      while (tid.load() == 0) {
        absl::SleepFor(absl::Milliseconds(1));
      }
      const uintptr_t want_ip = InterruptedIP(kind, code, restart);
      // Signal until a signal interrupts the read: the reader may not have
      // reached it.
      for (int i = 0; i < 100 && !done.load(); i++) {
        absl::SleepFor(absl::Milliseconds(20));
        if (restart && usr1_ip.load() == want_ip) {
          break;
        }
        if (!done.load()) {
          ASSERT_THAT(syscall(SYS_tgkill, getpid(), tid.load(), SIGUSR1),
                      SyscallSucceeds());
        }
      }
      if (restart) {
        EXPECT_EQ(usr1_ip.load(), want_ip) << kName[kind];
        EXPECT_FALSE(done.load()) << kName[kind];
        ASSERT_THAT(write(wfd.get(), "x", 1), SyscallSucceedsWithValue(1));
        reader.join();
        EXPECT_EQ(ret.load(), 1) << kName[kind];
        EXPECT_EQ(c, 'x') << kName[kind];
      } else {
        reader.join();
        EXPECT_EQ(ret.load(), -EINTR) << kName[kind];
        EXPECT_EQ(usr1_ip.load(), want_ip) << kName[kind];
      }
      EXPECT_TRUE(mov_ok.load()) << kName[kind];
      EXPECT_GE(usr1_count.load(), 1) << kName[kind];
    }
  }
}

// A stop and continue during a nanosleep made with a sequence resume it
// through restart_syscall, and during a read made with kXorCmp, restart it.
TEST(SyscallPatchTest, RestartSyscallAfterStop) {
  for (int k = 0; k < kNumKinds; k++) {
    const Kind kind = static_cast<Kind>(k);
    void* const code = Linked(kind);
    // A save and restore during the parent's sleep (the suites run tests
    // under repeated ones) can let the child's sleep end first. Such an
    // attempt stops nothing, and is made again.
    bool stopped = false;
    for (int attempt = 0; attempt < 5 && !stopped; attempt++) {
      int fds[2];
      ASSERT_THAT(pipe(fds), SyscallSucceeds());
      FileDescriptor rfd(fds[0]);
      FileDescriptor wfd(fds[1]);
      const pid_t pid = fork();
      if (pid == 0) {
        Stack stack;
        // Patch the sequence.
        if (CallSimple(kind, code, stack.sp()).ret != SimpleRet(kind)) {
          _exit(2);
        }
        if (kind == kXorCmp) {
          char c = 0;
          const Result r = Call(kind, code, stack.sp(), SYS_read, rfd.get(),
                                reinterpret_cast<long>(&c), 1);
          _exit(r.ret == 1 && c == 'x' && r.mov_ok ? 0 : 1);
        }
        struct timespec ts = {.tv_sec = 0, .tv_nsec = 400 * 1000 * 1000};
        const absl::Time start = absl::Now();
        const Result r = Call(kind, code, stack.sp(), SYS_nanosleep,
                              reinterpret_cast<long>(&ts), 0);
        _exit(r.ret == 0 && r.mov_ok &&
                      absl::Now() - start >= absl::Milliseconds(400)
                  ? 0
                  : 1);
      }
      ASSERT_THAT(pid, SyscallSucceeds());
      rfd.reset();
      absl::SleepFor(absl::Milliseconds(150));
      ASSERT_THAT(kill(pid, SIGSTOP), SyscallSucceeds());
      int status;
      ASSERT_THAT(RetryEINTR(waitpid)(pid, &status, WUNTRACED),
                  SyscallSucceedsWithValue(pid));
      if (WIFSTOPPED(status)) {
        stopped = true;
        absl::SleepFor(absl::Milliseconds(50));
        ASSERT_THAT(kill(pid, SIGCONT), SyscallSucceeds());
        if (kind == kXorCmp) {
          absl::SleepFor(absl::Milliseconds(50));
          ASSERT_THAT(write(wfd.get(), "x", 1), SyscallSucceedsWithValue(1));
        }
        ASSERT_THAT(RetryEINTR(waitpid)(pid, &status, 0),
                    SyscallSucceedsWithValue(pid));
      }
      EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
          << kName[kind] << ": status " << status;
    }
    EXPECT_TRUE(stopped) << kName[kind]
                         << ": each child's sleep ended before its stop";
  }
}

// PatchRace has threads make system calls with fresh copies of the sequences,
// which Systrap patches while the others run them, and returns 0 if every
// call returned what it should and ran its mov once.
int PatchRace() {
  constexpr int kThreads = 8;
  constexpr int kCalls = 100;
  char* const code = FreshCode();
  const pid_t ppid = getppid();
  std::atomic<int> ready(0);
  std::atomic<int> failures(0);
  std::vector<std::thread> threads;
  for (int t = 0; t < kThreads; t++) {
    threads.emplace_back([&, t] {
      Stack stack;
      const Kind kind = static_cast<Kind>(t % kNumKinds);
      ready.fetch_add(1);
      while (ready.load() < kThreads) {
        sched_yield();
      }
      const long want = kind == kXorCmp ? -EBADF : ppid;
      for (int i = 0; i < kCalls; i++) {
        const Result r = CallSimple(kind, code + 64 * kind, stack.sp());
        if (r.ret != want || !r.mov_ok) {
          failures.fetch_add(1);
        }
      }
    });
  }
  for (auto& t : threads) {
    t.join();
  }
  if (PatchesSyscalls()) {
    for (int k = 0; k < kNumKinds; k++) {
      if (static_cast<uint8_t>(code[64 * k]) != 0xff) {
        return 3;
      }
    }
  }
  return failures.load() == 0 ? 0 : 1;
}

// Threads that make system calls with a sequence while Systrap patches it, on
// another thread's system call, all complete them, and run the mov once.
TEST(SyscallPatchTest, ConcurrentPatching) {
  // Each round patches the sequences in a child of its own.
  for (int round = 0; round < 30; round++) {
    const pid_t pid = fork();
    if (pid == 0) {
      _exit(PatchRace());
    }
    ASSERT_THAT(pid, SyscallSucceeds());
    int status;
    ASSERT_THAT(RetryEINTR(waitpid)(pid, &status, 0),
                SyscallSucceedsWithValue(pid));
    ASSERT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
        << "round " << round << ": status " << status;
  }
}

// RetireRound has threads make system calls with fresh copies of the
// sequences while another sets GS, which ends Systrap's syscall patching. It
// returns 0 if every call returned what it should and ran its mov once, and
// the copies are as they were.
int RetireRound() {
  constexpr int kThreads = 8;
  char* const code = FreshCode();
  const pid_t ppid = getppid();
  std::atomic<bool> stop(false);
  std::atomic<int> failures(0);
  std::vector<std::thread> threads;
  for (int t = 0; t < kThreads; t++) {
    threads.emplace_back([&, t] {
      Stack stack;
      const Kind kind = static_cast<Kind>(t % kNumKinds);
      const long want = kind == kXorCmp ? -EBADF : ppid;
      while (!stop.load()) {
        const Result r = CallSimple(kind, code + 64 * kind, stack.sp());
        if (r.ret != want || !r.mov_ok) {
          failures.fetch_add(1);
        }
      }
    });
  }
  absl::SleepFor(absl::Milliseconds(30));
  uint64_t value = 0;
  if (arch_prctl(ARCH_SET_GS, reinterpret_cast<uintptr_t>(&value)) != 0) {
    failures.fetch_add(1);
  }
  absl::SleepFor(absl::Milliseconds(30));
  stop.store(true);
  for (auto& t : threads) {
    t.join();
  }
  for (int k = 0; k < kNumKinds; k++) {
    if (memcmp(code + 64 * k, kCode[k], kCodeLen[k]) != 0) {
      return 3;
    }
  }
  return failures.load() == 0 ? 0 : 1;
}

// Retiring patches while threads make system calls with them leaves every call
// and mov intact and restores the original code.
TEST(SyscallPatchTest, RetireWhileRunning) {
  uintptr_t orig;
  if (arch_prctl(ARCH_GET_GS, reinterpret_cast<uintptr_t>(&orig)) == -1 &&
      errno == EINVAL) {
    GTEST_SKIP() << "execution platform reserves GS";
  }
  // Each round sets GS in a child of its own, whose address space has syscall
  // patching enabled until then.
  for (int round = 0; round < 10; round++) {
    const pid_t pid = fork();
    if (pid == 0) {
      _exit(RetireRound());
    }
    ASSERT_THAT(pid, SyscallSucceeds());
    int status;
    ASSERT_THAT(RetryEINTR(waitpid)(pid, &status, 0),
                SyscallSucceedsWithValue(pid));
    ASSERT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
        << "round " << round << ": status " << status;
  }
}

}  // namespace

}  // namespace testing
}  // namespace gvisor
