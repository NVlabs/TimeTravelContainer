// Copyright 2018 The gVisor Authors.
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

#if defined(__x86_64__)
#include <asm/prctl.h>
#endif
#include <elf.h>
#include <fcntl.h>
#include <grp.h>
#include <linux/capability.h>
#include <linux/prctl.h>
#include <sched.h>
#include <signal.h>
#include <stddef.h>
#include <sys/mman.h>
#include <sys/prctl.h>
#include <sys/ptrace.h>
#include <sys/socket.h>
#include <sys/syscall.h>
#include <sys/time.h>
#include <sys/types.h>
#include <sys/uio.h>
#include <sys/user.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#include <atomic>
#include <cerrno>
#include <cstdint>
#include <cstdio>
#include <cstring>
#include <iostream>
#include <memory>
#include <string>
#include <utility>
#include <vector>

#include "gmock/gmock.h"
#include "gtest/gtest.h"
#include "absl/flags/flag.h"
#include "absl/strings/numbers.h"
#include "absl/strings/str_cat.h"
#include "absl/strings/string_view.h"
#include "absl/time/clock.h"
#include "absl/time/time.h"
#include "test/util/capability_util.h"
#include "test/util/cleanup.h"
#include "test/util/file_descriptor.h"
#include "test/util/fs_util.h"
#include "test/util/linux_capability_util.h"
#include "test/util/logging.h"
#include "test/util/memory_util.h"
#include "test/util/multiprocess_util.h"
#include "test/util/platform_util.h"
#include "test/util/posix_error.h"
#include "test/util/proc_util.h"
#include "test/util/save_util.h"
#include "test/util/signal_util.h"
#include "test/util/temp_path.h"
#include "test/util/test_util.h"
#include "test/util/thread_util.h"
#include "test/util/time_util.h"
#include "test/util/timer_util.h"

ABSL_FLAG(bool, ptrace_test_execve_child, false,
          "If true, run the "
          "PtraceExecveTest_Execve_GetRegs_PeekUser_SIGKILL_TraceClone_"
          "TraceExit child workload.");
ABSL_FLAG(bool, ptrace_test_trace_descendants_allowed, false,
          "If set, run the child workload for "
          "PtraceTest_TraceDescendantsAllowed.");
ABSL_FLAG(bool, ptrace_test_ptrace_attacher, false,
          "If set, run the child workload for PtraceAttacherSubprocess.");
ABSL_FLAG(bool, ptrace_test_prctl_set_ptracer, false,
          "If set, run the child workload for PrctlSetPtracerSubprocess.");
ABSL_FLAG(bool, ptrace_test_prctl_set_ptracer_and_exit_tracee_thread, false,
          "If set, run the child workload for "
          "PtraceTest_PrctlSetPtracerPersistsPastTraceeThreadExit.");
ABSL_FLAG(bool, ptrace_test_prctl_set_ptracer_and_exec_non_leader, false,
          "If set, run the child workload for "
          "PtraceTest_PrctlSetPtracerDoesNotPersistPastNonLeaderExec.");
ABSL_FLAG(bool, ptrace_test_prctl_set_ptracer_and_exit_tracer_thread, false,
          "If set, run the child workload for "
          "PtraceTest_PrctlSetPtracerDoesNotPersistPastTracerThreadExit.");
ABSL_FLAG(int, ptrace_test_prctl_set_ptracer_and_exit_tracer_thread_tid, -1,
          "Specifies the tracee tid in the child workload for "
          "PtraceTest_PrctlSetPtracerDoesNotPersistPastTracerThreadExit.");
ABSL_FLAG(bool, ptrace_test_prctl_set_ptracer_respects_tracer_thread_id, false,
          "If set, run the child workload for PtraceTest_PrctlSetPtracePID.");
ABSL_FLAG(int, ptrace_test_prctl_set_ptracer_respects_tracer_thread_id_tid, -1,
          "Specifies the thread tid to be traced in the child workload "
          "for PtraceTest_PrctlSetPtracerRespectsTracerThreadID.");

ABSL_FLAG(bool, ptrace_test_tracee, false,
          "If true, run the tracee process for the "
          "PrctlSetPtracerDoesNotPersistPastLeaderExec and "
          "PrctlSetPtracerDoesNotPersistPastNonLeaderExec workloads.");
ABSL_FLAG(int, ptrace_test_trace_tid, -1,
          "If set, run a process to ptrace attach to the thread with the "
          "specified pid for the PrctlSetPtracerRespectsTracerThreadID "
          "workload.");
ABSL_FLAG(int, ptrace_test_fd, -1,
          "Specifies the fd used for communication between tracer and tracee "
          "processes across exec.");

namespace gvisor {
namespace testing {

namespace {

// PTRACE_GETSIGMASK and PTRACE_SETSIGMASK are not defined until glibc 2.23
// (fb53a27c5741 "Add new header definitions from Linux 4.4 (plus older ptrace
// definitions)").
constexpr auto kPtraceGetSigMask = static_cast<__ptrace_request>(0x420a);
constexpr auto kPtraceSetSigMask = static_cast<__ptrace_request>(0x420b);

// PTRACE_EVENT_STOP is not defined until glibc 2.26 (3f67d1a7021e "Add Linux
// PTRACE_EVENT_STOP").
constexpr int kPtraceEventStop = 128;

// Sends sig to the current process with tgkill(2).
//
// glibc's raise(2) may change the signal mask before sending the signal. These
// extra syscalls make tests of syscall, signal interception, etc. difficult to
// write.
void RaiseSignal(int sig) {
  pid_t pid = getpid();
  TEST_PCHECK(pid > 0);
  pid_t tid = gettid();
  TEST_PCHECK(tid > 0);
  TEST_PCHECK(tgkill(pid, tid, sig) == 0);
}

constexpr char kYamaPtraceScopePath[] = "/proc/sys/kernel/yama/ptrace_scope";

// Returns the Yama ptrace scope.
PosixErrorOr<int> YamaPtraceScope() {
  ASSIGN_OR_RETURN_ERRNO(bool exists, Exists(kYamaPtraceScopePath));
  if (!exists) {
    // File doesn't exist means no Yama, so the scope is disabled -> 0.
    return 0;
  }

  std::string contents;
  RETURN_IF_ERRNO(GetContents(kYamaPtraceScopePath, &contents));

  int scope;
  if (!absl::SimpleAtoi(contents, &scope)) {
    return PosixError(EINVAL, absl::StrCat(contents, ": not a valid number"));
  }

  return scope;
}

int CheckPtraceAttach(pid_t pid) {
  int ret = ptrace(PTRACE_ATTACH, pid, 0, 0);
  MaybeSave();
  if (ret < 0) {
    return ret;
  }

  int status;
  TEST_PCHECK(waitpid(pid, &status, 0) == pid);
  MaybeSave();
  TEST_CHECK(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP);
  TEST_PCHECK(ptrace(PTRACE_DETACH, pid, 0, 0) == 0);
  MaybeSave();
  return 0;
}

class SimpleSubprocess {
 public:
  explicit SimpleSubprocess(absl::string_view child_flag) {
    int sockets[2];
    TEST_PCHECK(socketpair(AF_UNIX, SOCK_STREAM, 0, sockets) == 0);

    // Allocate vector before forking (not async-signal-safe).
    ExecveArray const owned_child_argv = {"/proc/self/exe", child_flag,
                                          "--ptrace_test_fd",
                                          std::to_string(sockets[0])};
    char* const* const child_argv = owned_child_argv.get();

    pid_ = fork();
    if (pid_ == 0) {
      TEST_PCHECK(close(sockets[1]) == 0);
      execve(child_argv[0], child_argv, /* envp = */ nullptr);
      TEST_PCHECK_MSG(false, "Survived execve to test child");
    }
    TEST_PCHECK(pid_ > 0);
    TEST_PCHECK(close(sockets[0]) == 0);
    sockfd_ = sockets[1];
  }

  SimpleSubprocess(SimpleSubprocess&& orig)
      : pid_(orig.pid_), sockfd_(orig.sockfd_) {
    orig.pid_ = -1;
    orig.sockfd_ = -1;
  }

  SimpleSubprocess& operator=(SimpleSubprocess&& orig) {
    if (this != &orig) {
      this->~SimpleSubprocess();
      pid_ = orig.pid_;
      sockfd_ = orig.sockfd_;
      orig.pid_ = -1;
      orig.sockfd_ = -1;
    }
    return *this;
  }

  SimpleSubprocess(SimpleSubprocess const&) = delete;
  SimpleSubprocess& operator=(SimpleSubprocess const&) = delete;

  ~SimpleSubprocess() {
    if (pid_ < 0) {
      return;
    }
    EXPECT_THAT(shutdown(sockfd_, SHUT_RDWR), SyscallSucceeds());
    EXPECT_THAT(close(sockfd_), SyscallSucceeds());
    int status;
    EXPECT_THAT(waitpid(pid_, &status, 0), SyscallSucceedsWithValue(pid_));
    EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
        << " status " << status;
  }

  pid_t pid() const { return pid_; }

  // Sends the child process the given value, receives an errno in response, and
  // returns a PosixError corresponding to the received errno.
  template <typename T>
  PosixError Cmd(T val) {
    if (WriteFd(sockfd_, &val, sizeof(val)) < 0) {
      return PosixError(errno, "write failed");
    }
    return RecvErrno();
  }

 private:
  PosixError RecvErrno() {
    int resp_errno;
    if (ReadFd(sockfd_, &resp_errno, sizeof(resp_errno)) < 0) {
      return PosixError(errno, "read failed");
    }
    return PosixError(resp_errno);
  }

  pid_t pid_ = -1;
  int sockfd_ = -1;
};

TEST(PtraceTest, AttachSelf) {
  EXPECT_THAT(ptrace(PTRACE_ATTACH, gettid(), 0, 0),
              SyscallFailsWithErrno(EPERM));
}

TEST(PtraceTest, AttachSameThreadGroup) {
  pid_t const tid = gettid();
  ScopedThread([&] {
    EXPECT_THAT(ptrace(PTRACE_ATTACH, tid, 0, 0), SyscallFailsWithErrno(EPERM));
  });
}

// Memory access to a tracee that became non-dumpable after attach is governed
// by the tracer credentials captured when tracing began, not the tracer's
// current credentials; see Linux's kernel/ptrace.c:ptrace_access_vm().
volatile int64_t ptrace_access_vm_marker = 0x123456789abcdef;

void CheckPeekAfterEffectiveCapChange(bool cap_at_attach) {
  int fds[2];
  ASSERT_THAT(pipe2(fds, O_NONBLOCK), SyscallSucceeds());

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    close(fds[0]);
    raise(SIGSTOP);
    // Resumed by the (now attached) tracer.
    if (prctl(PR_SET_DUMPABLE, 0) != 0) {
      _exit(30);
    }
    if (write(fds[1], "r", 1) != 1) {
      _exit(31);
    }
    close(fds[1]);
    raise(SIGSTOP);
    _exit(0);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());
  close(fds[1]);
  auto cleanup = Cleanup([child_pid, &fds] {
    close(fds[0]);
    kill(child_pid, SIGKILL);
    RetryEINTR(waitpid)(child_pid, nullptr, 0);
  });

  int status;
  ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, WUNTRACED),
              SyscallSucceedsWithValue(child_pid));
  ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP) << status;

  {
    AutoCapability cap(CAP_SYS_PTRACE, cap_at_attach);
    ASSERT_THAT(ptrace(PTRACE_ATTACH, child_pid, 0, 0), SyscallSucceeds());
    ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
    ASSERT_TRUE(WIFSTOPPED(status)) << status;

    // Resume the tracee until it has made itself non-dumpable and stopped
    // again. It may stop several times first to have pending SIGSTOPs
    // delivered.
    bool ready = false;
    for (int i = 0; i < 5 && !ready; i++) {
      ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
      ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                  SyscallSucceedsWithValue(child_pid));
      ASSERT_TRUE(WIFSTOPPED(status)) << status;
      char b;
      ready = ReadFd(fds[0], &b, 1) == 1;
    }
    ASSERT_TRUE(ready) << "tracee never became non-dumpable";
  }

  {
    AutoCapability cap(CAP_SYS_PTRACE, !cap_at_attach);
    errno = 0;
    int64_t const peeked =
        ptrace(PTRACE_PEEKDATA, child_pid, &ptrace_access_vm_marker, 0);
    int64_t const peek_errno = (peeked == -1) ? errno : 0;
    errno = 0;
    int64_t const poked = ptrace(PTRACE_POKEDATA, child_pid,
                                 &ptrace_access_vm_marker, 0x11223344);
    int64_t const poke_errno = (poked == -1) ? errno : 0;
    if (cap_at_attach) {
      EXPECT_EQ(peek_errno, 0);
      EXPECT_EQ(poke_errno, 0);
    } else {
      EXPECT_EQ(peek_errno, EIO);
      EXPECT_EQ(poke_errno, EIO);
    }
  }
}

TEST(PtraceTest, AccessVmUsesAttachCreds_CapDroppedAfterAttach) {
  SKIP_IF(!ASSERT_NO_ERRNO_AND_VALUE(HaveCapability(CAP_SYS_PTRACE)));
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) > 2);
  CheckPeekAfterEffectiveCapChange(/*cap_at_attach=*/true);
}

TEST(PtraceTest, AccessVmUsesAttachCreds_CapGainedAfterAttach) {
  SKIP_IF(!ASSERT_NO_ERRNO_AND_VALUE(HaveCapability(CAP_SYS_PTRACE)));
  // The attach happens without effective CAP_SYS_PTRACE, which Yama scope 2
  // forbids.
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) > 1);
  CheckPeekAfterEffectiveCapChange(/*cap_at_attach=*/false);
}

// PTRACE_TRACEME performs no dumpability check: Linux authorizes it via
// security_ptrace_traceme() (commoncap.c:cap_ptrace_traceme()), not
// __ptrace_may_access(), so it succeeds even for a non-dumpable child whose mm
// belongs to an outer user namespace.
TEST(PtraceTest, TracemeNonDumpableInUserns) {
  SKIP_IF(!ASSERT_NO_ERRNO_AND_VALUE(HaveCapability(CAP_SETUID)));
  SKIP_IF(!ASSERT_NO_ERRNO_AND_VALUE(CanCreateUserNamespace()));

  // The helper must be single-threaded to unshare a user namespace, so fork
  // before dropping privileges.
  pid_t helper = fork();
  if (helper == 0) {
    if (setgroups(0, nullptr) != 0) _exit(20);
    if (setresgid(12345, 12345, 12345) != 0) _exit(21);
    if (setresuid(12345, 12345, 12345) != 0) _exit(22);
    if (unshare(CLONE_NEWUSER) != 0) _exit(23);
    if (prctl(PR_SET_DUMPABLE, 0) != 0) _exit(24);
    pid_t child = fork();
    if (child == 0) {
      _exit(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0 ? 0 : 1);
    }
    int status;
    if (waitpid(child, &status, 0) != child) _exit(25);
    _exit(WIFEXITED(status) ? WEXITSTATUS(status) : 26);
  }
  ASSERT_GT(helper, 0);
  int status;
  ASSERT_THAT(RetryEINTR(waitpid)(helper, &status, 0),
              SyscallSucceedsWithValue(helper));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << "helper status: " << status;
}

TEST(PtraceTest, TraceParentNotAllowed) {
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) < 1);
  AutoCapability cap(CAP_SYS_PTRACE, false);

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    TEST_CHECK(CheckPtraceAttach(getppid()) == -1);
    TEST_PCHECK(errno == EPERM);
    _exit(0);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());

  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0), SyscallSucceeds());
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
}

TEST(PtraceTest, TraceNonDescendantNotAllowed) {
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) < 1);
  AutoCapability cap(CAP_SYS_PTRACE, false);

  pid_t const tracee_pid = fork();
  if (tracee_pid == 0) {
    while (true) {
      SleepSafe(absl::Seconds(1));
    }
  }
  ASSERT_THAT(tracee_pid, SyscallSucceeds());

  pid_t const tracer_pid = fork();
  if (tracer_pid == 0) {
    TEST_CHECK(CheckPtraceAttach(tracee_pid) == -1);
    TEST_PCHECK(errno == EPERM);
    _exit(0);
  }
  EXPECT_THAT(tracer_pid, SyscallSucceeds());

  // Clean up tracer.
  int status;
  ASSERT_THAT(waitpid(tracer_pid, &status, 0), SyscallSucceeds());
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0);

  // Clean up tracee.
  ASSERT_THAT(kill(tracee_pid, SIGKILL), SyscallSucceeds());
  ASSERT_THAT(waitpid(tracee_pid, &status, 0),
              SyscallSucceedsWithValue(tracee_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

TEST(PtraceTest, TraceNonDescendantWithCapabilityAllowed) {
  SKIP_IF(!ASSERT_NO_ERRNO_AND_VALUE(HaveCapability(CAP_SYS_PTRACE)));
  // Skip if disallowed by YAMA despite having CAP_SYS_PTRACE.
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) > 2);

  pid_t const tracee_pid = fork();
  if (tracee_pid == 0) {
    while (true) {
      SleepSafe(absl::Seconds(1));
    }
  }
  ASSERT_THAT(tracee_pid, SyscallSucceeds());

  pid_t const tracer_pid = fork();
  if (tracer_pid == 0) {
    TEST_PCHECK(CheckPtraceAttach(tracee_pid) == 0);
    _exit(0);
  }
  ASSERT_THAT(tracer_pid, SyscallSucceeds());

  // Clean up tracer.
  int status;
  ASSERT_THAT(waitpid(tracer_pid, &status, 0), SyscallSucceeds());
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0);

  // Clean up tracee.
  ASSERT_THAT(kill(tracee_pid, SIGKILL), SyscallSucceeds());
  ASSERT_THAT(waitpid(tracee_pid, &status, 0),
              SyscallSucceedsWithValue(tracee_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

TEST(PtraceTest, TraceDescendantsAllowed) {
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) > 1);
  AutoCapability cap(CAP_SYS_PTRACE, false);

  // Use socket pair to communicate tids to this process from its grandchild.
  int sockets[2];
  ASSERT_THAT(socketpair(AF_UNIX, SOCK_STREAM, 0, sockets), SyscallSucceeds());

  // Allocate vector before forking (not async-signal-safe).
  ExecveArray const owned_child_argv = {
      "/proc/self/exe", "--ptrace_test_trace_descendants_allowed",
      "--ptrace_test_fd", std::to_string(sockets[0])};
  char* const* const child_argv = owned_child_argv.get();

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    TEST_PCHECK(close(sockets[1]) == 0);
    pid_t const grandchild_pid = fork();
    if (grandchild_pid == 0) {
      // This test will create a new thread in the grandchild process.
      // pthread_create(2) isn't async-signal-safe, so we execve() first.
      execve(child_argv[0], child_argv, /* envp = */ nullptr);
      TEST_PCHECK_MSG(false, "Survived execve to test child");
    }
    TEST_PCHECK(grandchild_pid > 0);
    MaybeSave();

    // Wait for grandchild. Our parent process will kill it once it's done.
    int status;
    TEST_PCHECK(waitpid(grandchild_pid, &status, 0) == grandchild_pid);
    TEST_CHECK(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL);
    MaybeSave();
    _exit(0);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());
  ASSERT_THAT(close(sockets[0]), SyscallSucceeds());

  // We should be able to attach to any thread in the grandchild.
  pid_t grandchild_tid1, grandchild_tid2;
  ASSERT_THAT(read(sockets[1], &grandchild_tid1, sizeof(grandchild_tid1)),
              SyscallSucceedsWithValue(sizeof(grandchild_tid1)));
  ASSERT_THAT(read(sockets[1], &grandchild_tid2, sizeof(grandchild_tid2)),
              SyscallSucceedsWithValue(sizeof(grandchild_tid2)));

  EXPECT_THAT(CheckPtraceAttach(grandchild_tid1), SyscallSucceeds());
  EXPECT_THAT(CheckPtraceAttach(grandchild_tid2), SyscallSucceeds());

  // Clean up grandchild.
  ASSERT_THAT(kill(grandchild_tid1, SIGKILL), SyscallSucceeds());

  // Clean up child.
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
}

[[noreturn]] void RunTraceDescendantsAllowed(int fd) {
  // Let the tracer know our tid through the socket fd.
  pid_t const tid = gettid();
  TEST_PCHECK(write(fd, &tid, sizeof(tid)) == sizeof(tid));
  MaybeSave();

  ScopedThread t([fd] {
    // See if any arbitrary thread (whose tid differs from the process id) can
    // be traced as well.
    pid_t const tid = gettid();
    TEST_PCHECK(write(fd, &tid, sizeof(tid)) == sizeof(tid));
    MaybeSave();
    while (true) {
      SleepSafe(absl::Seconds(1));
    }
  });

  while (true) {
    SleepSafe(absl::Seconds(1));
  }
}

TEST(PtraceTest, PrctlSetPtracerInvalidPID) {
  // EINVAL should also be returned if PR_SET_PTRACER is not supported.
  EXPECT_THAT(prctl(PR_SET_PTRACER, 123456789), SyscallFailsWithErrno(EINVAL));
}

SimpleSubprocess CreatePtraceAttacherSubprocess() {
  return SimpleSubprocess("--ptrace_test_ptrace_attacher");
}

[[noreturn]] static void RunPtraceAttacher(int sockfd) {
  // execve() may have restored CAP_SYS_PTRACE if we had real UID 0.
  TEST_CHECK(SetCapability(CAP_SYS_PTRACE, false).ok());
  // Perform PTRACE_ATTACH in a separate thread to verify that permissions
  // apply process-wide.
  ScopedThread t([&] {
    while (true) {
      pid_t pid;
      int rv = read(sockfd, &pid, sizeof(pid));
      if (rv == 0) {
        _exit(0);
      }
      if (rv < 0) {
        _exit(1);
      }
      int resp_errno = 0;
      if (CheckPtraceAttach(pid) < 0) {
        resp_errno = errno;
      }
      TEST_PCHECK(write(sockfd, &resp_errno, sizeof(resp_errno)) ==
                  sizeof(resp_errno));
    }
  });
  while (true) {
    SleepSafe(absl::Seconds(1));
  }
}

SimpleSubprocess CreatePrctlSetPtracerSubprocess() {
  return SimpleSubprocess("--ptrace_test_prctl_set_ptracer");
}

[[noreturn]] static void RunPrctlSetPtracer(int sockfd) {
  // Perform prctl in a separate thread to verify that it applies
  // process-wide.
  ScopedThread t([&] {
    while (true) {
      pid_t pid;
      int rv = read(sockfd, &pid, sizeof(pid));
      if (rv == 0) {
        _exit(0);
      }
      if (rv < 0) {
        _exit(1);
      }
      int resp_errno = 0;
      if (prctl(PR_SET_PTRACER, pid) < 0) {
        resp_errno = errno;
      }
      TEST_PCHECK(write(sockfd, &resp_errno, sizeof(resp_errno)) ==
                  sizeof(resp_errno));
    }
  });
  while (true) {
    SleepSafe(absl::Seconds(1));
  }
}

TEST(PtraceTest, PrctlSetPtracer) {
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) != 1);

  AutoCapability cap(CAP_SYS_PTRACE, false);

  // Ensure that initially, no tracer exception is set.
  ASSERT_THAT(prctl(PR_SET_PTRACER, 0), SyscallSucceeds());

  SimpleSubprocess tracee = CreatePrctlSetPtracerSubprocess();
  SimpleSubprocess tracer = CreatePtraceAttacherSubprocess();

  // By default, Yama should prevent tracer from tracing its parent (this
  // process) or siblings (tracee).
  EXPECT_THAT(tracer.Cmd(gettid()), PosixErrorIs(EPERM));
  EXPECT_THAT(tracer.Cmd(tracee.pid()), PosixErrorIs(EPERM));

  // If tracee invokes PR_SET_PTRACER on either tracer's pid, the pid of any of
  // its ancestors (i.e. us), or PR_SET_PTRACER_ANY, then tracer can trace it
  // (but not us).

  ASSERT_THAT(tracee.Cmd(tracer.pid()), PosixErrorIs(0));
  EXPECT_THAT(tracer.Cmd(tracee.pid()), PosixErrorIs(0));
  EXPECT_THAT(tracer.Cmd(gettid()), PosixErrorIs(EPERM));

  ASSERT_THAT(tracee.Cmd(gettid()), PosixErrorIs(0));
  EXPECT_THAT(tracer.Cmd(tracee.pid()), PosixErrorIs(0));
  EXPECT_THAT(tracer.Cmd(gettid()), PosixErrorIs(EPERM));

  ASSERT_THAT(tracee.Cmd(static_cast<pid_t>(PR_SET_PTRACER_ANY)),
              PosixErrorIs(0));
  EXPECT_THAT(tracer.Cmd(tracee.pid()), PosixErrorIs(0));
  EXPECT_THAT(tracer.Cmd(gettid()), PosixErrorIs(EPERM));

  // If tracee invokes PR_SET_PTRACER with pid 0, then tracer can no longer
  // trace it.
  ASSERT_THAT(tracee.Cmd(0), PosixErrorIs(0));
  EXPECT_THAT(tracer.Cmd(tracee.pid()), PosixErrorIs(EPERM));

  // If we invoke PR_SET_PTRACER with tracer's pid, then it can trace us (but
  // not our descendants).
  ASSERT_THAT(prctl(PR_SET_PTRACER, tracer.pid()), SyscallSucceeds());
  EXPECT_THAT(tracer.Cmd(gettid()), PosixErrorIs(0));
  EXPECT_THAT(tracer.Cmd(tracee.pid()), PosixErrorIs(EPERM));

  // If we invoke PR_SET_PTRACER with pid 0, then tracer can no longer trace us.
  ASSERT_THAT(prctl(PR_SET_PTRACER, 0), SyscallSucceeds());
  EXPECT_THAT(tracer.Cmd(gettid()), PosixErrorIs(EPERM));

  // Another thread in our thread group can invoke PR_SET_PTRACER instead; its
  // effect applies to the whole thread group.
  pid_t const our_tid = gettid();
  ScopedThread([&] {
    ASSERT_THAT(prctl(PR_SET_PTRACER, tracer.pid()), SyscallSucceeds());
    EXPECT_THAT(tracer.Cmd(gettid()), PosixErrorIs(0));
    EXPECT_THAT(tracer.Cmd(our_tid), PosixErrorIs(0));

    ASSERT_THAT(prctl(PR_SET_PTRACER, 0), SyscallSucceeds());
    EXPECT_THAT(tracer.Cmd(gettid()), PosixErrorIs(EPERM));
    EXPECT_THAT(tracer.Cmd(our_tid), PosixErrorIs(EPERM));
  }).Join();
}

// Tests that YAMA exceptions store tracees by thread group leader. Exceptions
// are preserved even after the tracee thread exits, as long as the tracee's
// thread group leader is still around.
TEST(PtraceTest, PrctlSetPtracerPersistsPastTraceeThreadExit) {
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) != 1);
  AutoCapability cap(CAP_SYS_PTRACE, false);

  // Use sockets to synchronize between tracer and tracee.
  int sockets[2];
  ASSERT_THAT(socketpair(AF_UNIX, SOCK_STREAM, 0, sockets), SyscallSucceeds());

  // Allocate vector before forking (not async-signal-safe).
  ExecveArray const owned_child_argv = {
      "/proc/self/exe",
      "--ptrace_test_prctl_set_ptracer_and_exit_tracee_thread",
      "--ptrace_test_fd", std::to_string(sockets[0])};
  char* const* const child_argv = owned_child_argv.get();

  pid_t const tracee_pid = fork();
  if (tracee_pid == 0) {
    // This test will create a new thread in the child process.
    // pthread_create(2) isn't async-signal-safe, so we execve() first.
    TEST_PCHECK(close(sockets[1]) == 0);
    execve(child_argv[0], child_argv, /* envp = */ nullptr);
    TEST_PCHECK_MSG(false, "Survived execve to test child");
  }
  ASSERT_THAT(tracee_pid, SyscallSucceeds());
  ASSERT_THAT(close(sockets[0]), SyscallSucceeds());

  pid_t const tracer_pid = fork();
  if (tracer_pid == 0) {
    // Wait until the tracee thread calling prctl has terminated.
    char done;
    TEST_PCHECK(read(sockets[1], &done, 1) == 1);
    MaybeSave();

    TEST_PCHECK(CheckPtraceAttach(tracee_pid) == 0);
    _exit(0);
  }
  ASSERT_THAT(tracer_pid, SyscallSucceeds());

  // Clean up tracer.
  int status;
  ASSERT_THAT(waitpid(tracer_pid, &status, 0), SyscallSucceeds());
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;

  // Clean up tracee.
  ASSERT_THAT(kill(tracee_pid, SIGKILL), SyscallSucceeds());
  ASSERT_THAT(waitpid(tracee_pid, &status, 0),
              SyscallSucceedsWithValue(tracee_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

[[noreturn]] void RunPrctlSetPtracerPersistsPastTraceeThreadExit(int fd) {
  ScopedThread t([] {
    TEST_PCHECK(prctl(PR_SET_PTRACER, PR_SET_PTRACER_ANY) == 0);
    MaybeSave();
  });
  t.Join();
  // Indicate that thread setting the prctl has exited.
  TEST_PCHECK(write(fd, "x", 1) == 1);
  MaybeSave();

  while (true) {
    SleepSafe(absl::Seconds(1));
  }
}

// Tests that YAMA exceptions store tracees by thread group leader. Exceptions
// are preserved across exec as long as the thread group leader does not change,
// even if the tracee thread is terminated.
TEST(PtraceTest, PrctlSetPtracerPersistsPastLeaderExec) {
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) != 1);
  AutoCapability cap(CAP_SYS_PTRACE, false);

  // Use sockets to synchronize between tracer and tracee.
  int sockets[2];
  ASSERT_THAT(socketpair(AF_UNIX, SOCK_STREAM, 0, sockets), SyscallSucceeds());

  // Allocate vector before forking (not async-signal-safe).
  ExecveArray const owned_child_argv = {
      "/proc/self/exe", "--ptrace_test_tracee", "--ptrace_test_fd",
      std::to_string(sockets[0])};
  char* const* const child_argv = owned_child_argv.get();

  pid_t const tracee_pid = fork();
  if (tracee_pid == 0) {
    TEST_PCHECK(close(sockets[1]) == 0);
    TEST_PCHECK(prctl(PR_SET_PTRACER, PR_SET_PTRACER_ANY) == 0);
    MaybeSave();

    // This test will create a new thread in the child process.
    // pthread_create(2) isn't async-signal-safe, so we execve() first.
    execve(child_argv[0], child_argv, /* envp = */ nullptr);
    TEST_PCHECK_MSG(false, "Survived execve to test child");
  }
  ASSERT_THAT(tracee_pid, SyscallSucceeds());
  ASSERT_THAT(close(sockets[0]), SyscallSucceeds());

  pid_t const tracer_pid = fork();
  if (tracer_pid == 0) {
    // Wait until the tracee has exec'd.
    char done;
    TEST_PCHECK(read(sockets[1], &done, 1) == 1);
    MaybeSave();

    TEST_PCHECK(CheckPtraceAttach(tracee_pid) == 0);
    _exit(0);
  }
  ASSERT_THAT(tracer_pid, SyscallSucceeds());

  // Clean up tracer.
  int status;
  ASSERT_THAT(waitpid(tracer_pid, &status, 0), SyscallSucceeds());
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;

  // Clean up tracee.
  ASSERT_THAT(kill(tracee_pid, SIGKILL), SyscallSucceeds());
  ASSERT_THAT(waitpid(tracee_pid, &status, 0),
              SyscallSucceedsWithValue(tracee_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

[[noreturn]] void RunTracee(int fd) {
  // Indicate that we have exec'd.
  TEST_PCHECK(write(fd, "x", 1) == 1);
  MaybeSave();

  while (true) {
    SleepSafe(absl::Seconds(1));
  }
}

// Tests that YAMA exceptions store tracees by thread group leader. Exceptions
// are cleared if the tracee process's thread group leader is terminated by
// exec.
TEST(PtraceTest, PrctlSetPtracerDoesNotPersistPastNonLeaderExec) {
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) != 1);
  AutoCapability cap(CAP_SYS_PTRACE, false);

  // Use sockets to synchronize between tracer and tracee.
  int sockets[2];
  ASSERT_THAT(socketpair(AF_UNIX, SOCK_STREAM, 0, sockets), SyscallSucceeds());

  // Allocate vector before forking (not async-signal-safe).
  ExecveArray const owned_child_argv = {
      "/proc/self/exe", "--ptrace_test_prctl_set_ptracer_and_exec_non_leader",
      "--ptrace_test_fd", std::to_string(sockets[0])};
  char* const* const child_argv = owned_child_argv.get();

  pid_t const tracee_pid = fork();
  if (tracee_pid == 0) {
    // This test will create a new thread in the child process.
    // pthread_create(2) isn't async-signal-safe, so we execve() first.
    TEST_PCHECK(close(sockets[1]) == 0);
    execve(child_argv[0], child_argv, /* envp = */ nullptr);
    TEST_PCHECK_MSG(false, "Survived execve to test child");
  }
  ASSERT_THAT(tracee_pid, SyscallSucceeds());
  ASSERT_THAT(close(sockets[0]), SyscallSucceeds());

  pid_t const tracer_pid = fork();
  if (tracer_pid == 0) {
    // Wait until the tracee has exec'd.
    char done;
    TEST_PCHECK(read(sockets[1], &done, 1) == 1);
    MaybeSave();

    TEST_CHECK(CheckPtraceAttach(tracee_pid) == -1);
    TEST_PCHECK(errno == EPERM);
    _exit(0);
  }
  ASSERT_THAT(tracer_pid, SyscallSucceeds());

  // Clean up tracer.
  int status;
  ASSERT_THAT(waitpid(tracer_pid, &status, 0), SyscallSucceeds());
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;

  // Clean up tracee.
  ASSERT_THAT(kill(tracee_pid, SIGKILL), SyscallSucceeds());
  ASSERT_THAT(waitpid(tracee_pid, &status, 0),
              SyscallSucceedsWithValue(tracee_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

[[noreturn]] void RunPrctlSetPtracerDoesNotPersistPastNonLeaderExec(int fd) {
  ScopedThread t([fd] {
    TEST_PCHECK(prctl(PR_SET_PTRACER, PR_SET_PTRACER_ANY) == 0);
    MaybeSave();

    ExecveArray const owned_child_argv = {
        "/proc/self/exe", "--ptrace_test_tracee", "--ptrace_test_fd",
        std::to_string(fd)};
    char* const* const child_argv = owned_child_argv.get();

    execve(child_argv[0], child_argv, /* envp = */ nullptr);
    TEST_PCHECK_MSG(false, "Survived execve to test child");
  });
  t.Join();
  TEST_CHECK_MSG(false, "Survived execve? (main)");
  _exit(1);
}

// Tests that YAMA exceptions store the tracer itself rather than the thread
// group leader. Exceptions are cleared when the tracer task exits, rather than
// when its thread group leader exits.
TEST(PtraceTest, PrctlSetPtracerDoesNotPersistPastTracerThreadExit) {
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) != 1);

  // Use sockets to synchronize between tracer and tracee.
  int sockets[2];
  ASSERT_THAT(socketpair(AF_UNIX, SOCK_STREAM, 0, sockets), SyscallSucceeds());

  pid_t const tracee_pid = fork();
  if (tracee_pid == 0) {
    TEST_PCHECK(close(sockets[1]) == 0);
    pid_t tracer_tid;
    TEST_PCHECK(read(sockets[0], &tracer_tid, sizeof(tracer_tid)) ==
                sizeof(tracer_tid));
    MaybeSave();

    TEST_PCHECK(prctl(PR_SET_PTRACER, tracer_tid) == 0);
    MaybeSave();
    // Indicate that the prctl has been set.
    TEST_PCHECK(write(sockets[0], "x", 1) == 1);
    MaybeSave();

    while (true) {
      SleepSafe(absl::Seconds(1));
    }
  }
  ASSERT_THAT(tracee_pid, SyscallSucceeds());
  ASSERT_THAT(close(sockets[0]), SyscallSucceeds());

  // Allocate vector before forking (not async-signal-safe).
  ExecveArray const owned_child_argv = {
      "/proc/self/exe",
      "--ptrace_test_prctl_set_ptracer_and_exit_tracer_thread",
      "--ptrace_test_prctl_set_ptracer_and_exit_tracer_thread_tid",
      std::to_string(tracee_pid),
      "--ptrace_test_fd",
      std::to_string(sockets[1])};
  char* const* const child_argv = owned_child_argv.get();

  pid_t const tracer_pid = fork();
  if (tracer_pid == 0) {
    // This test will create a new thread in the child process.
    // pthread_create(2) isn't async-signal-safe, so we execve() first.
    execve(child_argv[0], child_argv, /* envp = */ nullptr);
    TEST_PCHECK_MSG(false, "Survived execve to test child");
  }
  ASSERT_THAT(tracer_pid, SyscallSucceeds());

  // Clean up tracer.
  int status;
  ASSERT_THAT(waitpid(tracer_pid, &status, 0), SyscallSucceeds());
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;

  // Clean up tracee.
  ASSERT_THAT(kill(tracee_pid, SIGKILL), SyscallSucceeds());
  ASSERT_THAT(waitpid(tracee_pid, &status, 0),
              SyscallSucceedsWithValue(tracee_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

[[noreturn]] void RunPrctlSetPtracerDoesNotPersistPastTracerThreadExit(
    int tracee_tid, int fd) {
  AutoCapability cap(CAP_SYS_PTRACE, false);

  ScopedThread t([fd] {
    pid_t const tracer_tid = gettid();
    TEST_PCHECK(write(fd, &tracer_tid, sizeof(tracer_tid)) ==
                sizeof(tracer_tid));

    // Wait until the prctl has been set.
    char done;
    TEST_PCHECK(read(fd, &done, 1) == 1);
    MaybeSave();
  });
  t.Join();

  // The YAMA exception is dropped during __put_task_struct(), after an RCU
  // grace period. Joining the thread does not wait for that cleanup, so wait
  // for the observable denial rather than assuming a fixed delay is enough.
  const absl::Time deadline = Now(CLOCK_MONOTONIC) + absl::Seconds(5);
  int ret;
  do {
    ret = CheckPtraceAttach(tracee_tid);
    if (ret < 0) {
      break;
    }
    SleepSafe(absl::Milliseconds(10));
  } while (Now(CLOCK_MONOTONIC) < deadline);

  TEST_CHECK(ret == -1);
  TEST_PCHECK(errno == EPERM);
  _exit(0);
}

// Tests that YAMA exceptions store the tracer thread itself rather than the
// thread group leader. Exceptions are preserved across exec in the tracer
// thread, even if the thread group leader is terminated.
TEST(PtraceTest, PrctlSetPtracerRespectsTracerThreadID) {
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) != 1);

  // Use sockets to synchronize between tracer and tracee.
  int sockets[2];
  ASSERT_THAT(socketpair(AF_UNIX, SOCK_STREAM, 0, sockets), SyscallSucceeds());

  pid_t const tracee_pid = fork();
  if (tracee_pid == 0) {
    TEST_PCHECK(close(sockets[1]) == 0);
    pid_t tracer_tid;
    TEST_PCHECK(read(sockets[0], &tracer_tid, sizeof(tracer_tid)) ==
                sizeof(tracer_tid));
    MaybeSave();

    TEST_PCHECK(prctl(PR_SET_PTRACER, tracer_tid) == 0);
    MaybeSave();
    // Indicate that the prctl has been set.
    TEST_PCHECK(write(sockets[0], "x", 1) == 1);
    MaybeSave();

    while (true) {
      SleepSafe(absl::Seconds(1));
    }
  }
  ASSERT_THAT(tracee_pid, SyscallSucceeds());
  ASSERT_THAT(close(sockets[0]), SyscallSucceeds());

  // Allocate vector before forking (not async-signal-safe).
  ExecveArray const owned_child_argv = {
      "/proc/self/exe",
      "--ptrace_test_prctl_set_ptracer_respects_tracer_thread_id",
      "--ptrace_test_prctl_set_ptracer_respects_tracer_thread_id_tid",
      std::to_string(tracee_pid),
      "--ptrace_test_fd",
      std::to_string(sockets[1])};
  char* const* const child_argv = owned_child_argv.get();

  pid_t const tracer_pid = fork();
  if (tracer_pid == 0) {
    // This test will create a new thread in the child process.
    // pthread_create(2) isn't async-signal-safe, so we execve() first.
    execve(child_argv[0], child_argv, /* envp = */ nullptr);
    TEST_PCHECK_MSG(false, "Survived execve to test child");
  }
  ASSERT_THAT(tracer_pid, SyscallSucceeds());

  // Clean up tracer.
  int status;
  ASSERT_THAT(waitpid(tracer_pid, &status, 0), SyscallSucceeds());
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;

  // Clean up tracee.
  ASSERT_THAT(kill(tracee_pid, SIGKILL), SyscallSucceeds());
  ASSERT_THAT(waitpid(tracee_pid, &status, 0),
              SyscallSucceedsWithValue(tracee_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

[[noreturn]] void RunPrctlSetPtracerRespectsTracerThreadID(int tracee_tid,
                                                           int fd) {
  // Create a separate thread for tracing (i.e., not the thread group
  // leader). After the subsequent execve(), the current thread group leader
  // will no longer be exist, but the YAMA exception installed with this
  // thread should still be valid.
  ScopedThread t([tracee_tid, fd] {
    pid_t const tracer_tid = gettid();
    TEST_PCHECK(write(fd, &tracer_tid, sizeof(tracer_tid)));
    MaybeSave();

    // Wait until the tracee has made the PR_SET_PTRACER prctl.
    char done;
    TEST_PCHECK(read(fd, &done, 1) == 1);
    MaybeSave();

    ExecveArray const owned_child_argv = {
        "/proc/self/exe", "--ptrace_test_trace_tid", std::to_string(tracee_tid),
        "--ptrace_test_fd", std::to_string(fd)};
    char* const* const child_argv = owned_child_argv.get();

    execve(child_argv[0], child_argv, /* envp = */ nullptr);
    TEST_PCHECK_MSG(false, "Survived execve to test child");
  });
  t.Join();
  TEST_CHECK_MSG(false, "Survived execve? (main)");
  _exit(1);
}

[[noreturn]] void RunTraceTID(int tracee_tid, int fd) {
  TEST_PCHECK(SetCapability(CAP_SYS_PTRACE, false).ok());
  TEST_PCHECK(CheckPtraceAttach(tracee_tid) == 0);
  _exit(0);
}

// Tests that removing a YAMA exception does not affect a tracer that is already
// attached.
TEST(PtraceTest, PrctlClearPtracerDoesNotAffectCurrentTracer) {
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) != 1);
  AutoCapability cap(CAP_SYS_PTRACE, false);

  // Use sockets to synchronize between tracer and tracee.
  int sockets[2];
  ASSERT_THAT(socketpair(AF_UNIX, SOCK_STREAM, 0, sockets), SyscallSucceeds());

  pid_t const tracee_pid = fork();
  if (tracee_pid == 0) {
    TEST_PCHECK(close(sockets[1]) == 0);
    // /proc/PID/mem checks the tracer's effective capabilities against the
    // tracee's permitted set. AutoCapability only cleared the effective bit.
    TEST_CHECK(DropPermittedCapability(CAP_SYS_PTRACE).ok());
    TEST_PCHECK(prctl(PR_SET_PTRACER, PR_SET_PTRACER_ANY) == 0);
    MaybeSave();
    // Indicate that the prctl has been set.
    TEST_PCHECK(write(sockets[0], "x", 1) == 1);
    MaybeSave();

    // Wait until tracer has attached before clearing PR_SET_PTRACER.
    char done;
    TEST_PCHECK(read(sockets[0], &done, 1) == 1);
    MaybeSave();

    TEST_PCHECK(prctl(PR_SET_PTRACER, 0) == 0);
    MaybeSave();
    // Indicate that the prctl has been set.
    TEST_PCHECK(write(sockets[0], "x", 1) == 1);
    MaybeSave();

    while (true) {
      SleepSafe(absl::Seconds(1));
    }
  }
  ASSERT_THAT(tracee_pid, SyscallSucceeds());
  ASSERT_THAT(close(sockets[0]), SyscallSucceeds());

  std::string mem_path = "/proc/" + std::to_string(tracee_pid) + "/mem";
  pid_t const tracer_pid = fork();
  if (tracer_pid == 0) {
    // Wait until tracee has called prctl, or else we won't be able to attach.
    char done;
    TEST_PCHECK(read(sockets[1], &done, 1) == 1);
    MaybeSave();

    TEST_PCHECK(ptrace(PTRACE_ATTACH, tracee_pid, 0, 0) == 0);
    MaybeSave();
    // Indicate that we have attached.
    TEST_PCHECK(write(sockets[1], &done, 1) == 1);
    MaybeSave();

    // Block until tracee enters signal-delivery-stop as a result of the
    // SIGSTOP sent by PTRACE_ATTACH.
    int status;
    TEST_PCHECK(waitpid(tracee_pid, &status, 0) == tracee_pid);
    MaybeSave();
    TEST_CHECK(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP);
    MaybeSave();

    TEST_PCHECK(ptrace(PTRACE_CONT, tracee_pid, 0, 0) == 0);
    MaybeSave();

    // Wait until tracee has cleared PR_SET_PTRACER. Even though it was cleared,
    // we should still be able to access /proc/[pid]/mem because we are already
    // attached.
    TEST_PCHECK(read(sockets[1], &done, 1) == 1);
    MaybeSave();
    TEST_PCHECK(open(mem_path.c_str(), O_RDONLY) != -1);
    MaybeSave();
    _exit(0);
  }
  ASSERT_THAT(tracer_pid, SyscallSucceeds());

  // Clean up tracer.
  int status;
  ASSERT_THAT(waitpid(tracer_pid, &status, 0), SyscallSucceeds());
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;

  // Clean up tracee.
  ASSERT_THAT(kill(tracee_pid, SIGKILL), SyscallSucceeds());
  ASSERT_THAT(waitpid(tracee_pid, &status, 0),
              SyscallSucceedsWithValue(tracee_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

TEST(PtraceTest, PrctlNotInherited) {
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) != 1);
  AutoCapability cap(CAP_SYS_PTRACE, false);

  // Allow any ptracer. This should not affect the child processes.
  ASSERT_THAT(prctl(PR_SET_PTRACER, PR_SET_PTRACER_ANY), SyscallSucceeds());

  pid_t const tracee_pid = fork();
  if (tracee_pid == 0) {
    while (true) {
      SleepSafe(absl::Seconds(1));
    }
  }
  ASSERT_THAT(tracee_pid, SyscallSucceeds());

  pid_t const tracer_pid = fork();
  if (tracer_pid == 0) {
    TEST_CHECK(CheckPtraceAttach(tracee_pid) == -1);
    TEST_PCHECK(errno == EPERM);
    _exit(0);
  }
  ASSERT_THAT(tracer_pid, SyscallSucceeds());

  // Clean up tracer.
  int status;
  ASSERT_THAT(waitpid(tracer_pid, &status, 0), SyscallSucceeds());
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;

  // Clean up tracee.
  ASSERT_THAT(kill(tracee_pid, SIGKILL), SyscallSucceeds());
  ASSERT_THAT(waitpid(tracee_pid, &status, 0),
              SyscallSucceedsWithValue(tracee_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

TEST(PtraceTest, AttachParent_PeekData_PokeData_SignalSuppression) {
  // Yama prevents attaching to a parent. Skip the test if the scope is anything
  // except disabled.
  const int yama_scope = ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope());
  SKIP_IF(yama_scope > 1);
  if (yama_scope == 1) {
    // Allow child to trace us.
    ASSERT_THAT(prctl(PR_SET_PTRACER, PR_SET_PTRACER_ANY), SyscallSucceeds());
  }

  // Test PTRACE_POKE/PEEKDATA on both anonymous and file mappings.
  const auto file = ASSERT_NO_ERRNO_AND_VALUE(TempPath::CreateFile());
  ASSERT_NO_ERRNO(Truncate(file.path(), kPageSize));
  const FileDescriptor fd =
      ASSERT_NO_ERRNO_AND_VALUE(Open(file.path(), O_RDWR));
  const auto file_mapping = ASSERT_NO_ERRNO_AND_VALUE(Mmap(
      nullptr, kPageSize, PROT_READ | PROT_WRITE, MAP_SHARED, fd.get(), 0));

  constexpr long kBeforePokeDataAnonValue = 10;
  constexpr long kAfterPokeDataAnonValue = 20;
  constexpr long kBeforePokeDataFileValue = 0;  // implicit, due to truncate()
  constexpr long kAfterPokeDataFileValue = 30;

  volatile long anon_word = kBeforePokeDataAnonValue;
  auto* file_word_ptr = static_cast<volatile long*>(file_mapping.ptr());

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.

    // Attach to the parent.
    pid_t const parent_pid = getppid();
    TEST_PCHECK(ptrace(PTRACE_ATTACH, parent_pid, 0, 0) == 0);
    MaybeSave();

    // Block until the parent enters signal-delivery-stop as a result of the
    // SIGSTOP sent by PTRACE_ATTACH.
    int status;
    TEST_PCHECK(waitpid(parent_pid, &status, 0) == parent_pid);
    MaybeSave();
    TEST_CHECK(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP);

    // Replace the value of anon_word in the parent process with
    // kAfterPokeDataAnonValue.
    long parent_word = ptrace(PTRACE_PEEKDATA, parent_pid, &anon_word, 0);
    MaybeSave();
    TEST_CHECK(parent_word == kBeforePokeDataAnonValue);
    TEST_PCHECK(ptrace(PTRACE_POKEDATA, parent_pid, &anon_word,
                       kAfterPokeDataAnonValue) == 0);
    MaybeSave();

    // Replace the value pointed to by file_word_ptr in the mapped file with
    // kAfterPokeDataFileValue, via the parent process' mapping.
    parent_word = ptrace(PTRACE_PEEKDATA, parent_pid, file_word_ptr, 0);
    MaybeSave();
    TEST_CHECK(parent_word == kBeforePokeDataFileValue);
    TEST_PCHECK(ptrace(PTRACE_POKEDATA, parent_pid, file_word_ptr,
                       kAfterPokeDataFileValue) == 0);
    MaybeSave();

    // Detach from the parent and suppress the SIGSTOP. If the SIGSTOP is not
    // suppressed, the parent will hang in group-stop, causing the test to time
    // out.
    TEST_PCHECK(ptrace(PTRACE_DETACH, parent_pid, 0, 0) == 0);
    MaybeSave();
    _exit(0);
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Wait for the child to complete.
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;

  // Check that the child's PTRACE_POKEDATA was effective.
  EXPECT_EQ(kAfterPokeDataAnonValue, anon_word);
  EXPECT_EQ(kAfterPokeDataFileValue, *file_word_ptr);
}

// Peeking at memory that a tracee never used reads zeros and leaves the memory
// unallocated, as Linux reads it through its zero page.
TEST(PtraceTest, PeekOfUnusedMemoryLeavesItUnallocated) {
  constexpr size_t kSize = 64 << 20;
  Mapping const m = ASSERT_NO_ERRNO_AND_VALUE(
      MmapAnon(kSize, PROT_READ | PROT_WRITE, MAP_PRIVATE));
  // A word written before the fork reads as written.
  char* const written = reinterpret_cast<char*>(m.ptr()) + kSize / 2;
  constexpr long kWrittenValue = 0x1234;
  *reinterpret_cast<volatile long*>(written) = kWrittenValue;

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    MaybeSave();
    TEST_PCHECK(raise(SIGSTOP) == 0);
    _exit(0);
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());
  Cleanup const kill_child([child_pid] {
    EXPECT_THAT(kill(child_pid, SIGKILL), SyscallSucceeds());
    int status;
    EXPECT_THAT(waitpid(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
  });
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  auto const rss_kb = [&]() -> PosixErrorOr<size_t> {
    ASSIGN_OR_RETURN_ERRNO(auto const smaps, ReadProcSmaps(child_pid));
    ASSIGN_OR_RETURN_ERRNO(auto const entry,
                           FindUniqueSmapsEntry(smaps, m.addr()));
    return entry.rss_kb;
  };
  size_t const before_kb = ASSERT_NO_ERRNO_AND_VALUE(rss_kb());
  for (size_t off = 0; off < kSize; off += kPageSize) {
    char* const addr = reinterpret_cast<char*>(m.ptr()) + off;
    errno = 0;
    long const word = ptrace(PTRACE_PEEKDATA, child_pid, addr, 0);
    ASSERT_EQ(errno, 0) << "at offset " << off;
    ASSERT_EQ(word, addr == written ? kWrittenValue : 0) << "at offset " << off;
  }
  size_t const after_kb = ASSERT_NO_ERRNO_AND_VALUE(rss_kb());
  EXPECT_LE(after_kb, before_kb + (4 << 10));
}

TEST(PtraceTest, GetSigMask) {
  // glibc and the Linux kernel define a sigset_t with different sizes. To avoid
  // creating a kernel_sigset_t and recreating all the modification functions
  // (sigemptyset, etc), we just hardcode the kernel sigset size.
  constexpr int kSizeofKernelSigset = 8;
  constexpr int kBlockSignal = SIGUSR1;
  sigset_t blocked;
  sigemptyset(&blocked);
  sigaddset(&blocked, kBlockSignal);

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.

    // Install a signal handler for kBlockSignal to avoid termination and block
    // it.
    TEST_PCHECK(signal(kBlockSignal, +[](int signo) {}) != SIG_ERR);
    MaybeSave();
    TEST_PCHECK(sigprocmask(SIG_SETMASK, &blocked, nullptr) == 0);
    MaybeSave();

    // Enable tracing.
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    MaybeSave();

    // This should be blocked.
    RaiseSignal(kBlockSignal);

    // This should be suppressed by parent, who will change signal mask in the
    // meantime, which means kBlockSignal should be delivered once this resumes.
    RaiseSignal(SIGSTOP);

    _exit(0);
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Wait for the child to send itself SIGSTOP and enter signal-delivery-stop.
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // Get current signal mask.
  sigset_t set;
  EXPECT_THAT(ptrace(kPtraceGetSigMask, child_pid, kSizeofKernelSigset, &set),
              SyscallSucceeds());
  EXPECT_THAT(blocked, EqualsSigset(set));

  // Try to get current signal mask with bad size argument.
  EXPECT_THAT(ptrace(kPtraceGetSigMask, child_pid, 0, nullptr),
              SyscallFailsWithErrno(EINVAL));

  // Try to set bad signal mask.
  sigset_t* bad_addr = reinterpret_cast<sigset_t*>(-1);
  EXPECT_THAT(
      ptrace(kPtraceSetSigMask, child_pid, kSizeofKernelSigset, bad_addr),
      SyscallFailsWithErrno(EFAULT));

  // Set signal mask to empty set.
  sigset_t set1;
  sigemptyset(&set1);
  EXPECT_THAT(ptrace(kPtraceSetSigMask, child_pid, kSizeofKernelSigset, &set1),
              SyscallSucceeds());

  // Suppress SIGSTOP and resume the child. It should re-enter
  // signal-delivery-stop for kBlockSignal.
  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == kBlockSignal)
      << " status " << status;

  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  // Let's see that process exited normally.
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
}

TEST(PtraceTest, GetSiginfo_SetSiginfo_SignalInjection) {
  constexpr int kOriginalSigno = SIGUSR1;
  constexpr int kInjectedSigno = SIGUSR2;

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.

    // Override all signal handlers.
    struct sigaction sa = {};
    sa.sa_handler = +[](int signo) { _exit(signo); };
    TEST_PCHECK(sigfillset(&sa.sa_mask) == 0);
    for (int signo = 1; signo < 32; signo++) {
      if (signo == SIGKILL || signo == SIGSTOP) {
        continue;
      }
      TEST_PCHECK(sigaction(signo, &sa, nullptr) == 0);
    }
    for (int signo = SIGRTMIN; signo <= SIGRTMAX; signo++) {
      TEST_PCHECK(sigaction(signo, &sa, nullptr) == 0);
    }

    // Unblock all signals.
    TEST_PCHECK(sigprocmask(SIG_UNBLOCK, &sa.sa_mask, nullptr) == 0);
    MaybeSave();

    // Send ourselves kOriginalSignal while ptraced and exit with the signal we
    // actually receive via the signal handler, if any, or 0 if we don't receive
    // a signal.
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    MaybeSave();
    RaiseSignal(kOriginalSigno);
    _exit(0);
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Wait for the child to send itself kOriginalSigno and enter
  // signal-delivery-stop.
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == kOriginalSigno)
      << " status " << status;

  siginfo_t siginfo = {};
  ASSERT_THAT(ptrace(PTRACE_GETSIGINFO, child_pid, 0, &siginfo),
              SyscallSucceeds());
  EXPECT_EQ(kOriginalSigno, siginfo.si_signo);
  EXPECT_EQ(SI_TKILL, siginfo.si_code);

  // Replace the signal with kInjectedSigno, and check that the child exits
  // with kInjectedSigno, indicating that signal injection was successful.
  siginfo.si_signo = kInjectedSigno;
  ASSERT_THAT(ptrace(PTRACE_SETSIGINFO, child_pid, 0, &siginfo),
              SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_DETACH, child_pid, 0, kInjectedSigno),
              SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == kInjectedSigno)
      << " status " << status;
}

TEST(PtraceTest, SIGKILLDoesNotCauseSignalDeliveryStop) {
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    MaybeSave();
    RaiseSignal(SIGKILL);
    TEST_CHECK_MSG(false, "Survived SIGKILL?");
    _exit(1);
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Expect the child to die to SIGKILL without entering signal-delivery-stop.
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

TEST(PtraceTest, PtraceKill) {
  constexpr int kOriginalSigno = SIGUSR1;

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    MaybeSave();

    // PTRACE_KILL only works if tracee has entered signal-delivery-stop.
    RaiseSignal(kOriginalSigno);
    TEST_CHECK_MSG(false, "Failed to kill the process?");
    _exit(0);
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Wait for the child to send itself kOriginalSigno and enter
  // signal-delivery-stop.
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == kOriginalSigno)
      << " status " << status;

  ASSERT_THAT(ptrace(PTRACE_KILL, child_pid, 0, 0), SyscallSucceeds());

  // Expect the child to die with SIGKILL.
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

TEST(PtraceTest, GetRegSet) {
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.

    // Enable tracing.
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    MaybeSave();

    // Use kill explicitly because we check the syscall argument register below.
    kill(getpid(), SIGSTOP);

    _exit(0);
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Wait for the child to send itself SIGSTOP and enter signal-delivery-stop.
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // Get the general registers.
  struct user_regs_struct regs;
  struct iovec iov;
  iov.iov_base = &regs;
  iov.iov_len = sizeof(regs);
  EXPECT_THAT(ptrace(PTRACE_GETREGSET, child_pid, NT_PRSTATUS, &iov),
              SyscallSucceeds());

  // Read exactly the full register set.
  EXPECT_EQ(iov.iov_len, sizeof(regs));

#if defined(__x86_64__)
  // Child called kill(2), with SIGSTOP as arg 2.
  EXPECT_EQ(regs.rsi, SIGSTOP);
#elif defined(__aarch64__)
  EXPECT_EQ(regs.regs[1], SIGSTOP);
#endif

  // Suppress SIGSTOP and resume the child.
  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  // Let's see that process exited normally.
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
}

// PTRACE_GETREGSET with NT_PRSTATUS must accept a buffer smaller than
// sizeof(user_regs_struct) and write only the requested number of bytes,
// matching Linux kernel behavior (kernel/ptrace.c:ptrace_regset()).
TEST(PtraceTest, GetRegSetPartialRead) {
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    MaybeSave();
    kill(getpid(), SIGSTOP);
    _exit(0);
  }

  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // Read the full register set for reference.
  struct user_regs_struct full_regs;
  struct iovec full_iov;
  full_iov.iov_base = &full_regs;
  full_iov.iov_len = sizeof(full_regs);
  ASSERT_THAT(ptrace(PTRACE_GETREGSET, child_pid, NT_PRSTATUS, &full_iov),
              SyscallSucceeds());
  EXPECT_EQ(full_iov.iov_len, sizeof(full_regs));

  // Read only the first sizeof(uint64_t) bytes (e.g. just the first register).
  // This must succeed and return exactly the requested number of bytes,
  // which must match the beginning of the full register set.
  uint64_t first_reg = 0;
  struct iovec partial_iov;
  partial_iov.iov_base = &first_reg;
  partial_iov.iov_len = sizeof(first_reg);
  EXPECT_THAT(ptrace(PTRACE_GETREGSET, child_pid, NT_PRSTATUS, &partial_iov),
              SyscallSucceeds());
  EXPECT_EQ(partial_iov.iov_len, sizeof(first_reg));
  EXPECT_EQ(first_reg, *reinterpret_cast<uint64_t*>(&full_regs));

  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
}

#if defined(__aarch64__)
TEST(PtraceTest, SetRegSetKeepsTLS) {
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    uint64_t tls_before;
    __asm__ __volatile__("mrs %0, tpidr_el0" : "=r"(tls_before));
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    MaybeSave();
    kill(getpid(), SIGSTOP);
    uint64_t tls_after;
    __asm__ __volatile__("mrs %0, tpidr_el0" : "=r"(tls_after));
    _exit(tls_after == tls_before ? 0 : 1);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());

  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  struct user_regs_struct regs;
  struct iovec iov;
  iov.iov_base = &regs;
  iov.iov_len = sizeof(regs);
  ASSERT_THAT(ptrace(PTRACE_GETREGSET, child_pid, NT_PRSTATUS, &iov),
              SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_SETREGSET, child_pid, NT_PRSTATUS, &iov),
              SyscallSucceeds());

  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
}
#endif

#if defined(__x86_64__)
#define SYSNO_STR1(x) #x
#define SYSNO_STR(x) SYSNO_STR1(x)

// Check that ptrace works properly when a target process is stopped on a
// system call that is handled via the fast path.
TEST(PtraceTest, ChangeRegSetInOptSyscall) {
  constexpr uint64_t kTestRet = 0x111;
  constexpr uint64_t kTestRbx1 = 0x333;
  constexpr uint64_t kTestRbx2 = 0x333;
  constexpr uint64_t kTestRdi = 0x555;

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    uint64_t ret, rbx = 0, rdi = kTestRdi;

    // Enable tracing.
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    MaybeSave();

    // Use kill explicitly because we check the syscall argument register below.
    kill(getpid(), SIGSTOP);

    // A tested syscall has to be triggered twice, because the first call
    // doesn't trigger the fast path.
    for (int i = 0; i < 2; i++) {
      if (i == 1) rbx = kTestRbx1;
      __asm__ __volatile__(
                         "movl $" SYSNO_STR(SYS_getpid) ", %%eax\n"
                         "syscall\n"
                       : "=a"(ret), "=b"(rbx)
                       : "b"(rbx), "D"(rdi)
                       : "rcx", "r11", "memory");
    }

    TEST_CHECK(ret == kTestRet);
    TEST_CHECK(rbx == kTestRbx2);

    _exit(0);
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Wait for the child to send itself SIGSTOP and enter signal-delivery-stop.
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // Stop the child in the second getpid syscall.
  for (int i = 0; i < 2; i++) {
    ASSERT_THAT(ptrace(PTRACE_SYSEMU, child_pid, 0, 0), SyscallSucceeds());
    ASSERT_THAT(waitpid(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
  }

  // Get the general registers.
  struct user_regs_struct regs;
  struct iovec iov;
  iov.iov_base = &regs;
  iov.iov_len = sizeof(regs);
  EXPECT_THAT(ptrace(PTRACE_GETREGSET, child_pid, NT_PRSTATUS, &iov),
              SyscallSucceeds());

  // Read exactly the full register set.
  EXPECT_EQ(iov.iov_len, sizeof(regs));

  EXPECT_EQ(regs.rax, -ENOSYS);
  EXPECT_EQ(regs.orig_rax, SYS_getpid);
  EXPECT_EQ(regs.rdi, kTestRdi);
  EXPECT_EQ(regs.rbx, kTestRbx1);

  regs.rbx = kTestRbx2;
  regs.rax = kTestRet;
  EXPECT_THAT(ptrace(PTRACE_SETREGSET, child_pid, NT_PRSTATUS, &iov),
              SyscallSucceeds());

  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  // Let's see that process exited normally.
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
}

// What a tracee's GS base points to once its tracer sets it.
uint64_t tracee_gs_value = 0x1122334455667788;

// A tracer that sets its tracee's GS base, with PTRACE_POKEUSER or
// PTRACE_SETREGS, sets what the tracee's %gs reads, also once the tracee has
// made system calls that Systrap patches.
TEST(PtraceTest, SetGSBase) {
  for (const bool poke : {true, false}) {
    SCOPED_TRACE(poke ? "PTRACE_POKEUSER" : "PTRACE_SETREGS");
    pid_t const child_pid = fork();
    if (child_pid == 0) {
      // Systrap patches "mov $sysno, %eax; syscall" at its fourth trap.
      for (int i = 0; i < 10; i++) {
        long ret;
        asm volatile("mov %1, %%eax\n\tsyscall"
                     : "=a"(ret)
                     : "i"(SYS_getpid)
                     : "rcx", "r11", "memory");
      }
      TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
      MaybeSave();
      RaiseSignal(SIGSTOP);
      uint64_t value;
      asm volatile("movq %%gs:0, %0" : "=r"(value));
      _exit(value == tracee_gs_value ? 0 : 1);
    }
    ASSERT_THAT(child_pid, SyscallSucceeds());

    int status;
    ASSERT_THAT(waitpid(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
    EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
        << " status " << status;

    const uint64_t base = reinterpret_cast<uint64_t>(&tracee_gs_value);
    if (poke) {
      ASSERT_THAT(ptrace(PTRACE_POKEUSER, child_pid,
                         offsetof(struct user_regs_struct, gs_base), base),
                  SyscallSucceeds());
    } else {
      struct user_regs_struct regs = {};
      ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs),
                  SyscallSucceeds());
      regs.gs_base = base;
      ASSERT_THAT(ptrace(PTRACE_SETREGS, child_pid, 0, &regs),
                  SyscallSucceeds());
    }
    errno = 0;
    EXPECT_EQ(static_cast<uint64_t>(
                  ptrace(PTRACE_PEEKUSER, child_pid,
                         offsetof(struct user_regs_struct, gs_base), 0)),
              base);
    EXPECT_EQ(errno, 0);

    ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
    ASSERT_THAT(waitpid(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
    EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
        << " status " << status;
  }
}

// A tracer gets and sets its tracee's FS and GS bases with PTRACE_ARCH_PRCTL,
// which works as arch_prctl(2) with its arguments swapped. gdbserver gets
// each thread's thread pointer so.
TEST(PtraceTest, ArchPrctl) {
  uint64_t fs_base;
  ASSERT_THAT(syscall(SYS_arch_prctl, ARCH_GET_FS, &fs_base),
              SyscallSucceeds());

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    MaybeSave();
    RaiseSignal(SIGSTOP);
    uint64_t value;
    asm volatile("movq %%gs:0, %0" : "=r"(value));
    _exit(value == tracee_gs_value ? 0 : 1);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());
  bool reaped = false;
  Cleanup kill_child([&] {
    if (!reaped) {
      kill(child_pid, SIGKILL);
      waitpid(child_pid, nullptr, 0);
    }
  });

  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // The child has the thread pointer of the thread that forked it.
  uint64_t got = 0;
  ASSERT_THAT(ptrace(PTRACE_ARCH_PRCTL, child_pid, &got, ARCH_GET_FS),
              SyscallSucceeds());
  EXPECT_EQ(got, fs_base);
  got = 1;
  ASSERT_THAT(ptrace(PTRACE_ARCH_PRCTL, child_pid, &got, ARCH_GET_GS),
              SyscallSucceeds());
  errno = 0;
  EXPECT_EQ(got, static_cast<uint64_t>(ptrace(
                     PTRACE_PEEKUSER, child_pid,
                     offsetof(struct user_regs_struct, gs_base), 0)));
  EXPECT_EQ(errno, 0);

  // The FS base goes back before the child runs: its libc keeps its thread
  // pointer there.
  const uint64_t other_fs = fs_base + 4096;
  ASSERT_THAT(ptrace(PTRACE_ARCH_PRCTL, child_pid, other_fs, ARCH_SET_FS),
              SyscallSucceeds());
  errno = 0;
  EXPECT_EQ(static_cast<uint64_t>(
                ptrace(PTRACE_PEEKUSER, child_pid,
                       offsetof(struct user_regs_struct, fs_base), 0)),
            other_fs);
  EXPECT_EQ(errno, 0);
  ASSERT_THAT(ptrace(PTRACE_ARCH_PRCTL, child_pid, fs_base, ARCH_SET_FS),
              SyscallSucceeds());

  const uint64_t gs_base = reinterpret_cast<uint64_t>(&tracee_gs_value);
  ASSERT_THAT(ptrace(PTRACE_ARCH_PRCTL, child_pid, gs_base, ARCH_SET_GS),
              SyscallSucceeds());
  got = 0;
  ASSERT_THAT(ptrace(PTRACE_ARCH_PRCTL, child_pid, &got, ARCH_GET_GS),
              SyscallSucceeds());
  EXPECT_EQ(got, gs_base);

  // It fails as arch_prctl(2) does.
  const uint64_t kNonCanonicalBase = 0x4141414142424242;
  EXPECT_THAT(
      ptrace(PTRACE_ARCH_PRCTL, child_pid, kNonCanonicalBase, ARCH_SET_FS),
      SyscallFailsWithErrno(EPERM));
  EXPECT_THAT(
      ptrace(PTRACE_ARCH_PRCTL, child_pid, kNonCanonicalBase, ARCH_SET_GS),
      SyscallFailsWithErrno(EPERM));
  EXPECT_THAT(ptrace(PTRACE_ARCH_PRCTL, child_pid, &got, 0x1234),
              SyscallFailsWithErrno(EINVAL));
  EXPECT_THAT(ptrace(PTRACE_ARCH_PRCTL, child_pid, nullptr, ARCH_GET_FS),
              SyscallFailsWithErrno(EFAULT));

  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  reaped = true;
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
}

// ptrace_test_getppid_site is "mov $SYS_getppid, %eax; syscall; ret": a
// system call site that systrap patches, into a jump to a trampoline of its
// own, once it has run a few times.
asm(R"(
  .pushsection .text
  .globl ptrace_test_getppid_site
  .type ptrace_test_getppid_site, @function
ptrace_test_getppid_site:
  mov $110, %eax
  syscall
  ret
  .size ptrace_test_getppid_site, .-ptrace_test_getppid_site
  .popsection
)");
extern "C" void ptrace_test_getppid_site();

// A debugger reads a system call site, and breaks on its syscall instruction,
// as the process has the site, whether the platform patched it or not:
// PTRACE_PEEKTEXT, /proc/PID/mem and process_vm_readv read "mov; syscall",
// and an int3 written on the syscall instruction stops the process there.
// After the debugger restores the code and detaches, the process runs on.
TEST(PtraceTest, PatchedSyscallSite) {
  const uintptr_t site = reinterpret_cast<uintptr_t>(ptrace_test_getppid_site);
  constexpr uint8_t kCode[] = {0xb8, 0x6e, 0, 0, 0, 0x0f, 0x05};
  static_assert(SYS_getppid == 0x6e);
  // The child counts its calls of the site in shared memory.
  const Mapping counter_mapping = ASSERT_NO_ERRNO_AND_VALUE(
      MmapAnon(kPageSize, PROT_READ | PROT_WRITE, MAP_SHARED));
  auto* const calls =
      reinterpret_cast<std::atomic<uint64_t>*>(counter_mapping.ptr());
  int ready[2];
  ASSERT_THAT(pipe(ready), SyscallSucceeds());

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    close(ready[0]);
    for (int i = 0; i < 1000; i++) {
      ptrace_test_getppid_site();
      calls->fetch_add(1);
    }
    char c = 0;
    TEST_PCHECK(write(ready[1], &c, 1) == 1);
    for (;;) {
      ptrace_test_getppid_site();
      calls->fetch_add(1);
    }
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());
  auto kill_child = Cleanup([&] {
    kill(child_pid, SIGKILL);
    waitpid(child_pid, nullptr, 0);
  });
  close(ready[1]);
  char c;
  ASSERT_THAT(ReadFd(ready[0], &c, 1), SyscallSucceedsWithValue(1));
  close(ready[0]);

  ASSERT_THAT(ptrace(PTRACE_ATTACH, child_pid, 0, 0), SyscallSucceeds());
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // The code, as each of the three reads it.
  errno = 0;
  const long word = ptrace(PTRACE_PEEKTEXT, child_pid, site, 0);
  ASSERT_EQ(errno, 0);
  EXPECT_EQ(memcmp(&word, kCode, sizeof(kCode)), 0)
      << " PTRACE_PEEKTEXT read " << std::hex << word;
  const FileDescriptor mem = ASSERT_NO_ERRNO_AND_VALUE(
      Open(absl::StrCat("/proc/", child_pid, "/mem"), O_RDWR));
  uint8_t code[sizeof(kCode)] = {};
  ASSERT_THAT(pread(mem.get(), code, sizeof(code), site),
              SyscallSucceedsWithValue(sizeof(code)));
  EXPECT_EQ(memcmp(code, kCode, sizeof(kCode)), 0) << " /proc/PID/mem";
  // A read that starts in the site, as at the syscall instruction.
  uint8_t syscall_inst[2] = {};
  ASSERT_THAT(pread(mem.get(), syscall_inst, sizeof(syscall_inst), site + 5),
              SyscallSucceedsWithValue(sizeof(syscall_inst)));
  EXPECT_EQ(syscall_inst[0], 0x0f);
  EXPECT_EQ(syscall_inst[1], 0x05);
  memset(code, 0, sizeof(code));
  struct iovec local = {code, sizeof(code)};
  struct iovec remote = {reinterpret_cast<void*>(site), sizeof(code)};
  ASSERT_THAT(process_vm_readv(child_pid, &local, 1, &remote, 1, 0),
              SyscallSucceedsWithValue(sizeof(code)));
  EXPECT_EQ(memcmp(code, kCode, sizeof(kCode)), 0) << " process_vm_readv";

  // A breakpoint on the syscall instruction, written as debuggers write
  // breakpoints: a word of the code read with PTRACE_PEEKTEXT, changed.
  long breakpoint = word;
  reinterpret_cast<uint8_t*>(&breakpoint)[5] = 0xcc;
  ASSERT_THAT(ptrace(PTRACE_POKETEXT, child_pid, site, breakpoint),
              SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
      << " status " << status;
  struct user_regs_struct regs;
  ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs), SyscallSucceeds());
  EXPECT_EQ(regs.rip, site + 6);
  EXPECT_EQ(regs.rax, SYS_getppid);

  // Restore the code, run the syscall instruction, and let the child go.
  ASSERT_THAT(ptrace(PTRACE_POKETEXT, child_pid, site, word),
              SyscallSucceeds());
  regs.rip = site + 5;
  ASSERT_THAT(ptrace(PTRACE_SETREGS, child_pid, 0, &regs), SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_DETACH, child_pid, 0, 0), SyscallSucceeds());
  const uint64_t before = calls->load();
  const absl::Time deadline = absl::Now() + absl::Seconds(30);
  while (calls->load() < before + 1000 && absl::Now() < deadline) {
    absl::SleepFor(absl::Milliseconds(10));
  }
  EXPECT_GE(calls->load(), before + 1000);
}
#endif

TEST(PtraceTest, AttachingConvertsGroupStopToPtraceStop) {
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    while (true) {
      pause();
    }
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // SIGSTOP the child and wait for it to stop.
  ASSERT_THAT(kill(child_pid, SIGSTOP), SyscallSucceeds());
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, WUNTRACED),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // Attach to the child and expect it to re-enter a traced group-stop despite
  // already being stopped.
  ASSERT_THAT(ptrace(PTRACE_ATTACH, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // Verify that the child is ptrace-stopped by checking that it can receive
  // ptrace commands requiring a ptrace-stop.
  EXPECT_THAT(ptrace(PTRACE_SETOPTIONS, child_pid, 0, 0), SyscallSucceeds());

  // Group-stop is distinguished from signal-delivery-stop by PTRACE_GETSIGINFO
  // failing with EINVAL.
  siginfo_t siginfo = {};
  EXPECT_THAT(ptrace(PTRACE_GETSIGINFO, child_pid, 0, &siginfo),
              SyscallFailsWithErrno(EINVAL));

  // Detach from the child and expect it to stay stopped without a notification.
  ASSERT_THAT(ptrace(PTRACE_DETACH, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, WUNTRACED | WNOHANG),
              SyscallSucceedsWithValue(0));

  // Sending it SIGCONT should cause it to leave its stop.
  ASSERT_THAT(kill(child_pid, SIGCONT), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, WCONTINUED),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFCONTINUED(status)) << " status " << status;

  // Clean up the child.
  ASSERT_THAT(kill(child_pid, SIGKILL), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

// Fixture for tests parameterized by whether or not to use PTRACE_O_TRACEEXEC.
class PtraceExecveTest : public ::testing::TestWithParam<bool> {
 protected:
  bool TraceExec() const { return GetParam(); }
};

TEST_P(PtraceExecveTest, Execve_GetRegs_PeekUser_SIGKILL_TraceClone_TraceExit) {
  ExecveArray const owned_child_argv = {"/proc/self/exe",
                                        "--ptrace_test_execve_child"};
  char* const* const child_argv = owned_child_argv.get();

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process. The test relies on calling execve() in a non-leader
    // thread; pthread_create() isn't async-signal-safe, so the safest way to
    // do this is to execve() first, then enable tracing and run the expected
    // child process behavior in the new subprocess.
    execve(child_argv[0], child_argv, /* envp = */ nullptr);
    TEST_PCHECK_MSG(false, "Survived execve to test child");
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Wait for the child to send itself SIGSTOP and enter signal-delivery-stop.
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // Enable PTRACE_O_TRACECLONE so we can get the ID of the child's non-leader
  // thread, PTRACE_O_TRACEEXIT so we can observe the leader's death, and
  // PTRACE_O_TRACEEXEC if required by the test. (The leader doesn't call
  // execve, but options should be inherited across clone.)
  long opts = PTRACE_O_TRACECLONE | PTRACE_O_TRACEEXIT;
  if (TraceExec()) {
    opts |= PTRACE_O_TRACEEXEC;
  }
  ASSERT_THAT(ptrace(PTRACE_SETOPTIONS, child_pid, 0, opts), SyscallSucceeds());

  // Suppress the SIGSTOP and wait for the child's leader thread to report
  // PTRACE_EVENT_CLONE. Get the new thread's ID from the event.
  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_EQ(SIGTRAP | (PTRACE_EVENT_CLONE << 8), status >> 8);
  unsigned long eventmsg;
  ASSERT_THAT(ptrace(PTRACE_GETEVENTMSG, child_pid, 0, &eventmsg),
              SyscallSucceeds());
  pid_t const nonleader_tid = eventmsg;
  pid_t const leader_tid = child_pid;

  // The new thread should be ptraced and in signal-delivery-stop by SIGSTOP due
  // to PTRACE_O_TRACECLONE.
  //
  // Before bf959931ddb88c4e4366e96dd22e68fa0db9527c "wait/ptrace: assume __WALL
  // if the child is traced" (4.7) , waiting on it requires __WCLONE since, as a
  // non-leader, its termination signal is 0. After, a standard wait is
  // sufficient.
  ASSERT_THAT(waitpid(nonleader_tid, &status, __WCLONE),
              SyscallSucceedsWithValue(nonleader_tid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // Resume both child threads.
  for (pid_t const tid : {leader_tid, nonleader_tid}) {
    ASSERT_THAT(ptrace(PTRACE_CONT, tid, 0, 0), SyscallSucceeds());
  }

  // The non-leader child thread should call execve, causing the leader thread
  // to enter PTRACE_EVENT_EXIT with an apparent exit code of 0. At this point,
  // the leader has not yet exited, so the non-leader should be blocked in
  // execve.
  ASSERT_THAT(waitpid(leader_tid, &status, 0),
              SyscallSucceedsWithValue(leader_tid));
  EXPECT_EQ(SIGTRAP | (PTRACE_EVENT_EXIT << 8), status >> 8);
  ASSERT_THAT(ptrace(PTRACE_GETEVENTMSG, leader_tid, 0, &eventmsg),
              SyscallSucceeds());
  EXPECT_TRUE(WIFEXITED(eventmsg) && WEXITSTATUS(eventmsg) == 0)
      << " eventmsg " << eventmsg;
  EXPECT_THAT(waitpid(nonleader_tid, &status, __WCLONE | WNOHANG),
              SyscallSucceedsWithValue(0));

  // Allow the leader to continue exiting. This should allow the non-leader to
  // complete its execve, causing the original leader to be reaped without
  // further notice and the non-leader to steal its ID.
  ASSERT_THAT(ptrace(PTRACE_CONT, leader_tid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(leader_tid, &status, 0),
              SyscallSucceedsWithValue(leader_tid));
  if (TraceExec()) {
    // If PTRACE_O_TRACEEXEC was enabled, the execing thread should be in
    // PTRACE_EVENT_EXEC-stop, with the event message set to its old thread ID.
    EXPECT_EQ(SIGTRAP | (PTRACE_EVENT_EXEC << 8), status >> 8);
    ASSERT_THAT(ptrace(PTRACE_GETEVENTMSG, leader_tid, 0, &eventmsg),
                SyscallSucceeds());
    EXPECT_EQ(nonleader_tid, eventmsg);
  } else {
    // Otherwise, the execing thread should have received SIGTRAP and should now
    // be in signal-delivery-stop.
    EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
        << " status " << status;
  }

#ifdef __x86_64__
  {
    // CS should be 0x33, indicating an 64-bit binary.
    constexpr uint64_t kAMD64UserCS = 0x33;
    EXPECT_THAT(ptrace(PTRACE_PEEKUSER, leader_tid,
                       offsetof(struct user_regs_struct, cs), 0),
                SyscallSucceedsWithValue(kAMD64UserCS));
    struct user_regs_struct regs = {};
    ASSERT_THAT(ptrace(PTRACE_GETREGS, leader_tid, 0, &regs),
                SyscallSucceeds());
    EXPECT_EQ(kAMD64UserCS, regs.cs);
  }
#endif  // defined(__x86_64__)

  // PTRACE_O_TRACEEXIT should have been inherited across execve. Send SIGKILL,
  // which should end the PTRACE_EVENT_EXEC-stop or signal-delivery-stop and
  // leave the child in PTRACE_EVENT_EXIT-stop.
  ASSERT_THAT(kill(leader_tid, SIGKILL), SyscallSucceeds());
  ASSERT_THAT(waitpid(leader_tid, &status, 0),
              SyscallSucceedsWithValue(leader_tid));
  EXPECT_EQ(SIGTRAP | (PTRACE_EVENT_EXIT << 8), status >> 8);
  ASSERT_THAT(ptrace(PTRACE_GETEVENTMSG, leader_tid, 0, &eventmsg),
              SyscallSucceeds());
  EXPECT_TRUE(WIFSIGNALED(eventmsg) && WTERMSIG(eventmsg) == SIGKILL)
      << " eventmsg " << eventmsg;

  // End the PTRACE_EVENT_EXIT stop, allowing the child to exit.
  ASSERT_THAT(ptrace(PTRACE_CONT, leader_tid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(leader_tid, &status, 0),
              SyscallSucceedsWithValue(leader_tid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

[[noreturn]] void RunExecveChild() {
  // Enable tracing, then raise SIGSTOP and expect our parent to suppress it.
  TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
  MaybeSave();
  RaiseSignal(SIGSTOP);
  MaybeSave();

  // Call execve() in a non-leader thread. As long as execve() succeeds, what
  // exactly we execve() shouldn't really matter, since the tracer should kill
  // us after execve() completes.
  ScopedThread t([&] {
    ExecveArray const owned_child_argv = {"/proc/self/exe",
                                          "--this_flag_shouldnt_exist"};
    char* const* const child_argv = owned_child_argv.get();
    execve(child_argv[0], child_argv, /* envp = */ nullptr);
    TEST_PCHECK_MSG(false, "Survived execve? (thread)");
  });
  t.Join();
  TEST_CHECK_MSG(false, "Survived execve? (main)");
  _exit(1);
}

INSTANTIATE_TEST_SUITE_P(TraceExec, PtraceExecveTest, ::testing::Bool());

// This test has expectations on when syscall-enter/exit-stops occur that are
// violated if saving occurs, since saving interrupts all syscalls, causing
// premature syscall-exit.
TEST(PtraceTest, ExitWhenParentIsNotTracer_Syscall_TraceVfork_TraceVforkDone) {
  constexpr int kExitTraceeExitCode = 99;

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.

    // Block SIGCHLD so it doesn't interrupt wait4.
    sigset_t mask;
    TEST_PCHECK(sigemptyset(&mask) == 0);
    TEST_PCHECK(sigaddset(&mask, SIGCHLD) == 0);
    TEST_PCHECK(sigprocmask(SIG_SETMASK, &mask, nullptr) == 0);
    MaybeSave();

    // Enable tracing, then raise SIGSTOP and expect our parent to suppress it.
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    MaybeSave();
    RaiseSignal(SIGSTOP);
    MaybeSave();

    // Spawn a vfork child that exits immediately, and reap it. Don't save
    // after vfork since the parent expects to see wait4 as the next syscall.
    pid_t const pid = vfork();
    if (pid == 0) {
      _exit(kExitTraceeExitCode);
    }
    TEST_PCHECK_MSG(pid > 0, "vfork failed");

    int status;
    TEST_PCHECK(wait4(pid, &status, 0, nullptr) > 0);
    MaybeSave();
    TEST_CHECK(WIFEXITED(status) && WEXITSTATUS(status) == kExitTraceeExitCode);
    _exit(0);
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Wait for the child to send itself SIGSTOP and enter signal-delivery-stop.
  int status;
  ASSERT_THAT(child_pid, SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // Enable PTRACE_O_TRACEVFORK so we can get the ID of the grandchild,
  // PTRACE_O_TRACEVFORKDONE so we can observe PTRACE_EVENT_VFORK_DONE, and
  // PTRACE_O_TRACESYSGOOD so syscall-enter/exit-stops are unambiguously
  // indicated by a stop signal of SIGTRAP|0x80 rather than just SIGTRAP.
  ASSERT_THAT(ptrace(PTRACE_SETOPTIONS, child_pid, 0,
                     PTRACE_O_TRACEVFORK | PTRACE_O_TRACEVFORKDONE |
                         PTRACE_O_TRACESYSGOOD),
              SyscallSucceeds());

  // Suppress the SIGSTOP and wait for the child to report PTRACE_EVENT_VFORK.
  // Get the new process' ID from the event.
  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_EQ(SIGTRAP | (PTRACE_EVENT_VFORK << 8), status >> 8);
  unsigned long eventmsg;
  ASSERT_THAT(ptrace(PTRACE_GETEVENTMSG, child_pid, 0, &eventmsg),
              SyscallSucceeds());
  pid_t const grandchild_pid = eventmsg;

  // The grandchild should be traced by us and in signal-delivery-stop by
  // SIGSTOP due to PTRACE_O_TRACEVFORK. This allows us to wait on it even
  // though we're not its parent.
  ASSERT_THAT(waitpid(grandchild_pid, &status, 0),
              SyscallSucceedsWithValue(grandchild_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // Resume the child with PTRACE_SYSCALL. Since the grandchild is still in
  // signal-delivery-stop, the child should remain in vfork() waiting for the
  // grandchild to exec or exit.
  ASSERT_THAT(ptrace(PTRACE_SYSCALL, child_pid, 0, 0), SyscallSucceeds());
  absl::SleepFor(absl::Seconds(1));
  ASSERT_THAT(waitpid(child_pid, &status, WNOHANG),
              SyscallSucceedsWithValue(0));

  // Suppress the grandchild's SIGSTOP and wait for the grandchild to exit. Pass
  // WNOWAIT to waitid() so that we don't acknowledge the grandchild's exit yet.
  ASSERT_THAT(ptrace(PTRACE_CONT, grandchild_pid, 0, 0), SyscallSucceeds());
  siginfo_t siginfo = {};
  ASSERT_THAT(waitid(P_PID, grandchild_pid, &siginfo, WEXITED | WNOWAIT),
              SyscallSucceeds());
  EXPECT_EQ(SIGCHLD, siginfo.si_signo);
  EXPECT_EQ(CLD_EXITED, siginfo.si_code);
  EXPECT_EQ(kExitTraceeExitCode, siginfo.si_status);
  EXPECT_EQ(grandchild_pid, siginfo.si_pid);
  EXPECT_EQ(getuid(), siginfo.si_uid);

  // The child should now be in PTRACE_EVENT_VFORK_DONE stop. The event
  // message should still be the grandchild's PID.
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_EQ(SIGTRAP | (PTRACE_EVENT_VFORK_DONE << 8), status >> 8);
  ASSERT_THAT(ptrace(PTRACE_GETEVENTMSG, child_pid, 0, &eventmsg),
              SyscallSucceeds());
  EXPECT_EQ(grandchild_pid, eventmsg);

  // Resume the child with PTRACE_SYSCALL again and expect it to enter
  // syscall-exit-stop for vfork() or clone(), either of which should return the
  // grandchild's PID from the syscall. Aside from PTRACE_O_TRACESYSGOOD,
  // syscall-stops are distinguished from signal-delivery-stop by
  // PTRACE_GETSIGINFO returning a siginfo for which si_code == SIGTRAP or
  // SIGTRAP|0x80.
  ASSERT_THAT(ptrace(PTRACE_SYSCALL, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == (SIGTRAP | 0x80))
      << " status " << status;
  ASSERT_THAT(ptrace(PTRACE_GETSIGINFO, child_pid, 0, &siginfo),
              SyscallSucceeds());
  EXPECT_TRUE(siginfo.si_code == SIGTRAP || siginfo.si_code == (SIGTRAP | 0x80))
      << "si_code = " << siginfo.si_code;

  {
    struct user_regs_struct regs = {};
    struct iovec iov;
    iov.iov_base = &regs;
    iov.iov_len = sizeof(regs);
    EXPECT_THAT(ptrace(PTRACE_GETREGSET, child_pid, NT_PRSTATUS, &iov),
                SyscallSucceeds());
#if defined(__x86_64__)
    EXPECT_TRUE(regs.orig_rax == SYS_vfork || regs.orig_rax == SYS_clone)
        << "orig_rax = " << regs.orig_rax;
    EXPECT_EQ(grandchild_pid, regs.rax);
#elif defined(__aarch64__)
    EXPECT_TRUE(regs.regs[8] == SYS_clone) << "regs[8] = " << regs.regs[8];
    EXPECT_EQ(grandchild_pid, regs.regs[0]);
#endif  // defined(__x86_64__)
  }

  // After this point, the child will be making wait4 syscalls that will be
  // interrupted by saving, so saving is not permitted. Note that this is
  // explicitly released below once the grandchild exits.
  DisableSave ds;

  // Resume the child with PTRACE_SYSCALL again and expect it to enter
  // syscall-enter-stop for wait4().
  ASSERT_THAT(ptrace(PTRACE_SYSCALL, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == (SIGTRAP | 0x80))
      << " status " << status;
  ASSERT_THAT(ptrace(PTRACE_GETSIGINFO, child_pid, 0, &siginfo),
              SyscallSucceeds());
  EXPECT_TRUE(siginfo.si_code == SIGTRAP || siginfo.si_code == (SIGTRAP | 0x80))
      << "si_code = " << siginfo.si_code;
#ifdef __x86_64__
  {
    EXPECT_THAT(ptrace(PTRACE_PEEKUSER, child_pid,
                       offsetof(struct user_regs_struct, orig_rax), 0),
                SyscallSucceedsWithValue(SYS_wait4));
  }
#endif  // defined(__x86_64__)

  // Resume the child with PTRACE_SYSCALL again. Since the grandchild is
  // waiting for the tracer (us) to acknowledge its exit first, wait4 should
  // block.
  ASSERT_THAT(ptrace(PTRACE_SYSCALL, child_pid, 0, 0), SyscallSucceeds());
  absl::SleepFor(absl::Seconds(1));
  ASSERT_THAT(waitpid(child_pid, &status, WNOHANG),
              SyscallSucceedsWithValue(0));

  // Acknowledge the grandchild's exit.
  ASSERT_THAT(waitpid(grandchild_pid, &status, 0),
              SyscallSucceedsWithValue(grandchild_pid));
  ds.reset();

  // Now the child should enter syscall-exit-stop for wait4, returning with the
  // grandchild's PID.
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == (SIGTRAP | 0x80))
      << " status " << status;
  {
    struct user_regs_struct regs = {};
    struct iovec iov;
    iov.iov_base = &regs;
    iov.iov_len = sizeof(regs);
    EXPECT_THAT(ptrace(PTRACE_GETREGSET, child_pid, NT_PRSTATUS, &iov),
                SyscallSucceeds());
#if defined(__x86_64__)
    EXPECT_EQ(SYS_wait4, regs.orig_rax);
    EXPECT_EQ(grandchild_pid, regs.rax);
#elif defined(__aarch64__)
    EXPECT_EQ(SYS_wait4, regs.regs[8]);
    EXPECT_EQ(grandchild_pid, regs.regs[0]);
#endif  // defined(__x86_64__)
  }

  // Detach from the child and wait for it to exit.
  ASSERT_THAT(ptrace(PTRACE_DETACH, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
}

// These tests requires knowledge of architecture-specific syscall convention.
#ifdef __x86_64__
TEST(PtraceTest, Int3) {
  SKIP_IF(PlatformSupportInt3() == PlatformSupport::NotSupported);

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.

    // Enable tracing.
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);

    // Interrupt 3 - trap to debugger
    asm("int3");

    _exit(56);
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
      << " status " << status;

  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());

  // The child should validate the injected return value and then exit normally.
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 56)
      << " status " << status;
}

TEST(PtraceTest, Sysemu_PokeUser) {
  // PTRACE_SYSEMU is not defined until glibc 2.27 (c48831d0eebf "linux/x86:
  // sync sys/ptrace.h with Linux 4.14 [BZ #22433]").
  constexpr auto kPtraceSysemu = static_cast<__ptrace_request>(31);

  constexpr int kSysemuHelperFirstExitCode = 126;
  constexpr uint64_t kSysemuInjectedExitGroupReturn = 42;

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.

    // Enable tracing, then raise SIGSTOP and expect our parent to suppress it.
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    RaiseSignal(SIGSTOP);

    // Try to exit_group, expecting the tracer to skip the syscall and set its
    // own return value.
    int const rv = syscall(SYS_exit_group, kSysemuHelperFirstExitCode);
    TEST_PCHECK_MSG(rv == kSysemuInjectedExitGroupReturn,
                    "exit_group returned incorrect value");

    _exit(0);
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Wait for the child to send itself SIGSTOP and enter signal-delivery-stop.
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // Suppress the SIGSTOP and wait for the child to enter syscall-enter-stop
  // for its first exit_group syscall.
  ASSERT_THAT(ptrace(kPtraceSysemu, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
      << " status " << status;

  struct user_regs_struct regs = {};
  ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs), SyscallSucceeds());
  EXPECT_EQ(SYS_exit_group, regs.orig_rax);
  EXPECT_EQ(-ENOSYS, regs.rax);
  EXPECT_EQ(kSysemuHelperFirstExitCode, regs.rdi);

  // Replace the exit_group return value, then resume the child, which should
  // automatically skip the syscall.
  ASSERT_THAT(
      ptrace(PTRACE_POKEUSER, child_pid, offsetof(struct user_regs_struct, rax),
             kSysemuInjectedExitGroupReturn),
      SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_DETACH, child_pid, 0, 0), SyscallSucceeds());

  // The child should validate the injected return value and then exit normally.
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
}

// This test also cares about syscall-exit-stop.
TEST(PtraceTest, ERESTART) {
  constexpr int kSigno = SIGUSR1;

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.

    // Ignore, but unblock, kSigno.
    struct sigaction sa = {};
    sa.sa_handler = SIG_IGN;
    TEST_PCHECK(sigfillset(&sa.sa_mask) == 0);
    TEST_PCHECK(sigaction(kSigno, &sa, nullptr) == 0);
    MaybeSave();
    TEST_PCHECK(sigprocmask(SIG_UNBLOCK, &sa.sa_mask, nullptr) == 0);
    MaybeSave();

    // Enable tracing, then raise SIGSTOP and expect our parent to suppress it.
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    RaiseSignal(SIGSTOP);

    // Invoke the pause syscall, which normally should not return until we
    // receive a signal that "either terminates the process or causes the
    // invocation of a signal-catching function".
    pause();

    _exit(0);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Wait for the child to send itself SIGSTOP and enter signal-delivery-stop.
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // After this point, the child's pause syscall will be interrupted by saving,
  // so saving is not permitted. Note that this is explicitly released below
  // once the child is stopped.
  DisableSave ds;

  // Suppress the SIGSTOP and wait for the child to enter syscall-enter-stop for
  // its pause syscall.
  ASSERT_THAT(ptrace(PTRACE_SYSCALL, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
      << " status " << status;

  struct user_regs_struct regs = {};
  ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs), SyscallSucceeds());
  EXPECT_EQ(SYS_pause, regs.orig_rax);
  EXPECT_EQ(-ENOSYS, regs.rax);

  // Resume the child with PTRACE_SYSCALL and expect it to block in the pause
  // syscall.
  ASSERT_THAT(ptrace(PTRACE_SYSCALL, child_pid, 0, 0), SyscallSucceeds());
  absl::SleepFor(absl::Seconds(1));
  ASSERT_THAT(waitpid(child_pid, &status, WNOHANG),
              SyscallSucceedsWithValue(0));

  // Send the child kSigno, causing it to return ERESTARTNOHAND and enter
  // syscall-exit-stop from the pause syscall.
  constexpr int ERESTARTNOHAND = 514;
  ASSERT_THAT(kill(child_pid, kSigno), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
      << " status " << status;
  ds.reset();

  ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs), SyscallSucceeds());
  EXPECT_EQ(SYS_pause, regs.orig_rax);
  EXPECT_EQ(-ERESTARTNOHAND, regs.rax);

  // Replace the return value from pause with 0, causing pause to not be
  // restarted despite kSigno being ignored.
  ASSERT_THAT(ptrace(PTRACE_POKEUSER, child_pid,
                     offsetof(struct user_regs_struct, rax), 0),
              SyscallSucceeds());

  // Detach from the child and wait for it to exit.
  ASSERT_THAT(ptrace(PTRACE_DETACH, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
}
#endif  // defined(__x86_64__)

TEST(PtraceTest, Seize_Interrupt_Listen) {
  volatile long child_should_spin = 1;
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    while (child_should_spin) {
      SleepSafe(absl::Seconds(1));
    }
    _exit(1);
  }

  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Attach to the child with PTRACE_SEIZE; doing so should not stop the child.
  ASSERT_THAT(ptrace(PTRACE_SEIZE, child_pid, 0, 0), SyscallSucceeds());
  int status;
  EXPECT_THAT(waitpid(child_pid, &status, WNOHANG),
              SyscallSucceedsWithValue(0));

  // Stop the child with PTRACE_INTERRUPT.
  ASSERT_THAT(ptrace(PTRACE_INTERRUPT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_EQ(SIGTRAP | (kPtraceEventStop << 8), status >> 8);

  // Unset child_should_spin to verify that the child never leaves the spin
  // loop.
  ASSERT_THAT(ptrace(PTRACE_POKEDATA, child_pid, &child_should_spin, 0),
              SyscallSucceeds());

  // Send SIGSTOP to the child, then resume it, allowing it to proceed to
  // signal-delivery-stop.
  ASSERT_THAT(kill(child_pid, SIGSTOP), SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // Release the child from signal-delivery-stop without suppressing the
  // SIGSTOP, causing it to enter group-stop.
  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, SIGSTOP), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_EQ(SIGSTOP | (kPtraceEventStop << 8), status >> 8);

  // "The state of the tracee after PTRACE_LISTEN is somewhat of a gray area: it
  // is not in any ptrace-stop (ptrace commands won't work on it, and it will
  // deliver waitpid(2) notifications), but it also may be considered 'stopped'
  // because it is not executing instructions (is not scheduled), and if it was
  // in group-stop before PTRACE_LISTEN, it will not respond to signals until
  // SIGCONT is received." - ptrace(2).
  ASSERT_THAT(ptrace(PTRACE_LISTEN, child_pid, 0, 0), SyscallSucceeds());
  EXPECT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0),
              SyscallFailsWithErrno(ESRCH));
  EXPECT_THAT(waitpid(child_pid, &status, WNOHANG),
              SyscallSucceedsWithValue(0));
  EXPECT_THAT(kill(child_pid, SIGTERM), SyscallSucceeds());
  absl::SleepFor(absl::Seconds(1));
  EXPECT_THAT(waitpid(child_pid, &status, WNOHANG),
              SyscallSucceedsWithValue(0));

  // Send SIGCONT to the child, causing it to leave group-stop and re-trap due
  // to PTRACE_LISTEN.
  EXPECT_THAT(kill(child_pid, SIGCONT), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_EQ(SIGTRAP | (kPtraceEventStop << 8), status >> 8);

  // Detach the child and expect it to exit due to the SIGTERM we sent while
  // it was stopped by PTRACE_LISTEN.
  ASSERT_THAT(ptrace(PTRACE_DETACH, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGTERM)
      << " status " << status;
}

TEST(PtraceTest, Interrupt_Listen_RequireSeize) {
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    MaybeSave();
    raise(SIGSTOP);
    _exit(0);
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Wait for the child to send itself SIGSTOP and enter signal-delivery-stop.
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  // PTRACE_INTERRUPT and PTRACE_LISTEN should fail since the child wasn't
  // attached with PTRACE_SEIZE, leaving the child in signal-delivery-stop.
  EXPECT_THAT(ptrace(PTRACE_INTERRUPT, child_pid, 0, 0),
              SyscallFailsWithErrno(EIO));
  EXPECT_THAT(ptrace(PTRACE_LISTEN, child_pid, 0, 0),
              SyscallFailsWithErrno(EIO));

  // Suppress SIGSTOP and detach from the child, expecting it to exit normally.
  ASSERT_THAT(ptrace(PTRACE_DETACH, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
}

#ifdef __aarch64__
TEST(PtraceTest, Brk) {
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    asm volatile("brk #0");
    _exit(56);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());

  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
      << " status " << status;
  siginfo_t siginfo = {};
  ASSERT_THAT(ptrace(PTRACE_GETSIGINFO, child_pid, 0, &siginfo),
              SyscallSucceeds());
  EXPECT_EQ(SIGTRAP, siginfo.si_signo);
  EXPECT_EQ(TRAP_BRKPT, siginfo.si_code);

  // AArch64 reports ELR at the BRK instruction. A debugger normally restores
  // its hidden instruction at this PC; this standalone tracee has no hidden
  // instruction, so advance explicitly before continuing.
  struct user_regs_struct regs = {};
  struct iovec iov;
  iov.iov_base = &regs;
  iov.iov_len = sizeof(regs);
  ASSERT_THAT(ptrace(PTRACE_GETREGSET, child_pid, NT_PRSTATUS, &iov),
              SyscallSucceeds());
  regs.pc += 4;
  iov.iov_len = sizeof(regs);
  ASSERT_THAT(ptrace(PTRACE_SETREGSET, child_pid, NT_PRSTATUS, &iov),
              SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 56)
      << " status " << status;
}
#endif /* __aarch64__ */

#if defined(__x86_64__) || defined(__aarch64__)
TEST(PtraceTest, SingleStep) {
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
    MaybeSave();
    raise(SIGSTOP);
    while (true) {
    }
  }
  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Wait for the child to send itself SIGSTOP and enter signal-delivery-stop.
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;

  for (int i = 0; i < 5; i++) {
    EXPECT_THAT(ptrace(PTRACE_SINGLESTEP, child_pid, 0, 0), SyscallSucceeds());
    ASSERT_THAT(waitpid(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
    EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP);
    siginfo_t siginfo = {};
    ASSERT_THAT(ptrace(PTRACE_GETSIGINFO, child_pid, 0, &siginfo),
                SyscallSucceeds());
    EXPECT_EQ(SIGTRAP, siginfo.si_signo);
    EXPECT_EQ(TRAP_TRACE, siginfo.si_code);
  }
  ASSERT_THAT(ptrace(PTRACE_KILL, child_pid, SIGKILL, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}
#endif /* __x86_64__ || __aarch64__ */

#ifdef __x86_64__
// Errors that a system call that a signal interrupts returns within the
// kernel, to be restarted (include/linux/errno.h); a tracer that stops the
// task sees them in %rax.
constexpr int kERestartSys = 512;
constexpr int kERestartNoHand = 514;
constexpr int kERestartRestartBlock = 516;

// PtraceReadLoop(fd, buf, len) reads len bytes of fd into buf over and over,
// through one "mov $SYS_read, %eax; syscall" sequence, which Systrap patches
// once the loop has run it a few times. ptrace_read_loop_next is the
// instruction after it, a one-byte nop.
extern "C" void PtraceReadLoop(int fd, void* buf, size_t len);
extern "C" char ptrace_read_loop_next[];
asm(".text\n"
    ".globl PtraceReadLoop\n"
    ".type PtraceReadLoop, @function\n"
    "PtraceReadLoop:\n"
    "  mov $0, %eax\n"
    "  syscall\n"
    ".globl ptrace_read_loop_next\n"
    "ptrace_read_loop_next:\n"
    "  nop\n"
    "  jmp PtraceReadLoop\n");

// A tracee stopped as a system call returns, one that Systrap patched and
// that returned through the stub's fast handler, single-steps the instruction
// after the system call.
TEST(PtraceTest, SingleStepAfterPatchedSyscall) {
  constexpr size_t kLen = 4 << 20;
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    TEST_PCHECK(prctl(PR_SET_PDEATHSIG, SIGKILL) == 0);
    int fd = open("/dev/zero", O_RDONLY);
    TEST_PCHECK(fd >= 0);
    void* buf = mmap(nullptr, kLen, PROT_READ | PROT_WRITE,
                     MAP_PRIVATE | MAP_ANONYMOUS | MAP_POPULATE, -1, 0);
    TEST_PCHECK(buf != MAP_FAILED);
    PtraceReadLoop(fd, buf, kLen);
    _exit(1);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());
  auto cleanup = Cleanup([child_pid] {
    kill(child_pid, SIGKILL);
    RetryEINTR(waitpid)(child_pid, nullptr, 0);
  });

  // Systrap patches no system call of a traced task: the child reads a while
  // before the tracer seizes it.
  absl::SleepFor(absl::Milliseconds(200));
  ASSERT_THAT(ptrace(PTRACE_SEIZE, child_pid, 0, 0), SyscallSucceeds());

  // SIGUSR1 stops the child, most often as a read returns. From each stop
  // past a read, one step runs the nop.
  const uintptr_t next = reinterpret_cast<uintptr_t>(ptrace_read_loop_next);
  int steps = 0;
  for (int i = 0; i < 1000 && steps < 20; i++) {
    // Let the child go on before it is stopped again.
    absl::SleepFor(absl::Milliseconds(1));
    ASSERT_THAT(kill(child_pid, SIGUSR1), SyscallSucceeds());
    int status;
    ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
    ASSERT_TRUE(WIFSTOPPED(status)) << " status " << status;
    struct user_regs_struct regs = {};
    ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs),
                SyscallSucceeds());
    if (WSTOPSIG(status) != SIGUSR1 || regs.rip != next) {
      ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
      continue;
    }
    steps++;
    ASSERT_THAT(ptrace(PTRACE_SINGLESTEP, child_pid, 0, 0), SyscallSucceeds());
    ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
    EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
        << " status " << status;
    siginfo_t siginfo = {};
    ASSERT_THAT(ptrace(PTRACE_GETSIGINFO, child_pid, 0, &siginfo),
                SyscallSucceeds());
    EXPECT_EQ(TRAP_TRACE, siginfo.si_code);
    ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs),
                SyscallSucceeds());
    ASSERT_EQ(regs.rip, next + 1) << " step " << steps;
    ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  }
  EXPECT_GT(steps, 0);
}

// PtraceGetppidLoop calls getppid over and over, through one "mov
// $SYS_getppid, %eax; syscall" sequence, which Systrap patches once the loop
// has run it a few times, then counts the calls in %r12 and jumps back.
// ptrace_getppid_loop_end follows the loop.
extern "C" void PtraceGetppidLoop();
extern "C" char ptrace_getppid_loop_end[];
asm(".text\n"
    ".globl PtraceGetppidLoop\n"
    ".type PtraceGetppidLoop, @function\n"
    "PtraceGetppidLoop:\n"
    "  mov $110, %eax\n"
    "  syscall\n"
    "  inc %r12\n"
    "  jmp PtraceGetppidLoop\n"
    ".globl ptrace_getppid_loop_end\n"
    "ptrace_getppid_loop_end:\n");

// A tracer that seizes a running process steps it through system calls that
// Systrap patched before, as natively: each step stops in the loop.
TEST(PtraceTest, SingleStepThroughPatchedSyscall) {
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    TEST_PCHECK(prctl(PR_SET_PDEATHSIG, SIGKILL) == 0);
    PtraceGetppidLoop();
    _exit(1);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());
  auto cleanup = Cleanup([child_pid] {
    kill(child_pid, SIGKILL);
    RetryEINTR(waitpid)(child_pid, nullptr, 0);
  });

  // Systrap patches no system call of a traced task: the child runs its loop
  // a while before the tracer seizes it.
  absl::SleepFor(absl::Milliseconds(100));
  ASSERT_THAT(ptrace(PTRACE_SEIZE, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_INTERRUPT, child_pid, 0, 0), SyscallSucceeds());
  int status;
  ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  ASSERT_TRUE(WIFSTOPPED(status)) << " status " << status;

  const uintptr_t start = reinterpret_cast<uintptr_t>(PtraceGetppidLoop);
  const uintptr_t end = reinterpret_cast<uintptr_t>(ptrace_getppid_loop_end);
  int from_mov = 0;
  for (int i = 0; i < 100; i++) {
    struct user_regs_struct regs = {};
    ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs),
                SyscallSucceeds());
    if (regs.rip == start) {
      from_mov++;
    }
    ASSERT_THAT(ptrace(PTRACE_SINGLESTEP, child_pid, 0, 0), SyscallSucceeds());
    ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
    ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
        << " status " << status;
    ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs),
                SyscallSucceeds());
    ASSERT_GE(regs.rip, start) << " step " << i;
    ASSERT_LT(regs.rip, end) << " step " << i;
  }
  // The loop is four instructions: a quarter of the steps run the mov.
  EXPECT_GE(from_mov, 20);
}

// ptrace_step_scratch is code that a tracer overwrites: there the next test
// steps a copy of an instruction, as GDB's displaced stepping does.
extern "C" char ptrace_step_scratch[];
asm(".text\n"
    ".globl ptrace_step_scratch\n"
    "ptrace_step_scratch:\n"
    "  .fill 16, 1, 0x90\n");

// A tracer that seizes a running process, puts a breakpoint (int3) on a
// system call that Systrap patched before, and steps over the breakpoint as
// GDB's displaced stepping does, stepping a copy of the instruction elsewhere,
// then continues the process, which makes the system call and comes back to
// the breakpoint, as natively.
TEST(PtraceTest, DisplacedStepOverBreakpointAtPatchedSyscall) {
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    TEST_PCHECK(prctl(PR_SET_PDEATHSIG, SIGKILL) == 0);
    PtraceGetppidLoop();
    _exit(1);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());
  auto cleanup = Cleanup([child_pid] {
    kill(child_pid, SIGKILL);
    RetryEINTR(waitpid)(child_pid, nullptr, 0);
  });

  // Systrap patches no system call of a traced task: the child runs its loop
  // a while before the tracer seizes it.
  absl::SleepFor(absl::Milliseconds(100));
  ASSERT_THAT(ptrace(PTRACE_SEIZE, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_INTERRUPT, child_pid, 0, 0), SyscallSucceeds());
  int status;
  ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  ASSERT_TRUE(WIFSTOPPED(status)) << " status " << status;

  const uintptr_t start = reinterpret_cast<uintptr_t>(PtraceGetppidLoop);
  const uintptr_t scratch = reinterpret_cast<uintptr_t>(ptrace_step_scratch);
  errno = 0;
  const long code = ptrace(PTRACE_PEEKTEXT, child_pid, start, 0);
  ASSERT_EQ(errno, 0);
  // The first instruction of the loop is "mov $SYS_getppid, %eax", 5 bytes,
  // or the 7-byte jmp of a patch that replaced it and the syscall.
  const int len = (code & 0xff) == 0xb8 ? 5 : 7;
  ASSERT_THAT(ptrace(PTRACE_POKETEXT, child_pid, scratch, code),
              SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_POKETEXT, child_pid, start, (code & ~0xffL) | 0xcc),
              SyscallSucceeds());
  uint64_t calls = 0;
  for (int i = 0; i < 20; i++) {
    ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
    ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
    ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
        << " status " << status << " round " << i;
    struct user_regs_struct regs = {};
    ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs),
                SyscallSucceeds());
    ASSERT_EQ(regs.rip, start + 1) << " round " << i;
    // The loop ran once since the last breakpoint.
    if (i > 0) {
      ASSERT_EQ(regs.r12, calls + 1) << " round " << i;
    }
    calls = regs.r12;

    // Step the copy of the instruction, which the breakpoint replaced.
    regs.rip = scratch;
    ASSERT_THAT(ptrace(PTRACE_SETREGS, child_pid, 0, &regs),
                SyscallSucceeds());
    ASSERT_THAT(ptrace(PTRACE_SINGLESTEP, child_pid, 0, 0), SyscallSucceeds());
    ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
    ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
        << " status " << status << " round " << i;
    ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs),
                SyscallSucceeds());
    if (regs.rip == scratch + len) {
      // The mov: the process goes on after the original.
      regs.rip = start + len;
      ASSERT_THAT(ptrace(PTRACE_SETREGS, child_pid, 0, &regs),
                  SyscallSucceeds());
    }
    // Otherwise the patch's jmp went to its trap, where the process goes on.
  }
}

// A tracer that single-steps a process through a system call sees the step
// end as the system call returns, before the instruction past it runs, with
// the system call's result in %rax, as Linux reports it (TRAP_BRKPT, from
// syscall_exit_work()), rather than past that instruction.
TEST(PtraceTest, SingleStepOverSyscallStopsAtItsReturn) {
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    TEST_PCHECK(prctl(PR_SET_PDEATHSIG, SIGKILL) == 0);
    PtraceGetppidLoop();
    _exit(1);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());
  auto cleanup = Cleanup([child_pid] {
    kill(child_pid, SIGKILL);
    RetryEINTR(waitpid)(child_pid, nullptr, 0);
  });

  // The child runs its loop a while, and Systrap patches its system call,
  // before the tracer seizes it.
  absl::SleepFor(absl::Milliseconds(100));
  ASSERT_THAT(ptrace(PTRACE_SEIZE, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_INTERRUPT, child_pid, 0, 0), SyscallSucceeds());
  int status;
  ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  ASSERT_TRUE(WIFSTOPPED(status)) << " status " << status;
  struct user_regs_struct regs = {};
  ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs), SyscallSucceeds());

  // The loop's instructions are "mov $SYS_getppid, %eax" (5 bytes), "syscall"
  // (2 bytes), "inc %r12" (3 bytes) and the jmp back.
  const uintptr_t syscall_insn =
      reinterpret_cast<uintptr_t>(PtraceGetppidLoop) + 5;
  siginfo_t siginfo = {};
  auto step = [&] {
    ASSERT_THAT(ptrace(PTRACE_SINGLESTEP, child_pid, 0, 0), SyscallSucceeds());
    ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
    ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
        << " status " << status;
    ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs),
                SyscallSucceeds());
    ASSERT_THAT(ptrace(PTRACE_GETSIGINFO, child_pid, 0, &siginfo),
                SyscallSucceeds());
  };
  for (int round = 0; round < 3; round++) {
    for (int i = 0; i < 4 && regs.rip != syscall_insn; i++) {
      ASSERT_NO_FATAL_FAILURE(step());
    }
    ASSERT_EQ(regs.rip, syscall_insn) << " round " << round;

    // The step that makes the system call.
    ASSERT_NO_FATAL_FAILURE(step());
    EXPECT_EQ(regs.rip, syscall_insn + 2) << " round " << round;
    EXPECT_EQ(regs.rax, static_cast<uint64_t>(getpid())) << " round " << round;
    EXPECT_EQ(siginfo.si_signo, SIGTRAP);
    EXPECT_EQ(siginfo.si_code, TRAP_BRKPT) << " round " << round;
    EXPECT_EQ(reinterpret_cast<uintptr_t>(siginfo.si_addr), syscall_insn + 2);

    // The next step runs the instruction past the system call.
    const uint64_t calls = regs.r12;
    ASSERT_NO_FATAL_FAILURE(step());
    EXPECT_EQ(regs.rip, syscall_insn + 5) << " round " << round;
    EXPECT_EQ(regs.r12, calls + 1) << " round " << round;
    EXPECT_EQ(siginfo.si_code, TRAP_TRACE) << " round " << round;
  }
}

// A tracer that steps a process with PTRACE_SYSEMU_SINGLESTEP stops it as it
// enters a system call, which it then skips, and next past the instruction
// after the system call: as on Linux, no step ends as the skipped system call
// returns.
TEST(PtraceTest, SysemuSingleStepOverSyscall) {
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    TEST_PCHECK(prctl(PR_SET_PDEATHSIG, SIGKILL) == 0);
    PtraceGetppidLoop();
    _exit(1);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());
  auto cleanup = Cleanup([child_pid] {
    kill(child_pid, SIGKILL);
    RetryEINTR(waitpid)(child_pid, nullptr, 0);
  });

  // The child runs its loop a while, and Systrap patches its system call,
  // before the tracer seizes it.
  absl::SleepFor(absl::Milliseconds(100));
  ASSERT_THAT(ptrace(PTRACE_SEIZE, child_pid, 0, PTRACE_O_TRACESYSGOOD),
              SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_INTERRUPT, child_pid, 0, 0), SyscallSucceeds());
  int status;
  ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  ASSERT_TRUE(WIFSTOPPED(status)) << " status " << status;
  struct user_regs_struct regs = {};
  ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs), SyscallSucceeds());

  // The loop's instructions are "mov $SYS_getppid, %eax" (5 bytes), "syscall"
  // (2 bytes), "inc %r12" (3 bytes) and the jmp back.
  const uintptr_t syscall_insn =
      reinterpret_cast<uintptr_t>(PtraceGetppidLoop) + 5;
  auto step = [&](int sig) {
    ASSERT_THAT(ptrace(PTRACE_SYSEMU_SINGLESTEP, child_pid, 0, 0),
                SyscallSucceeds());
    ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
    ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == sig)
        << " status " << status;
    ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs),
                SyscallSucceeds());
  };
  for (int round = 0; round < 3; round++) {
    for (int i = 0; i < 4 && regs.rip != syscall_insn; i++) {
      ASSERT_NO_FATAL_FAILURE(step(SIGTRAP));
    }
    ASSERT_EQ(regs.rip, syscall_insn) << " round " << round;

    // The system call stops as it enters, and the tracer emulates it. In the
    // last round it returns ERESTARTNOHAND, which only a signal pending as
    // the system call returns would make a restart; none is.
    ASSERT_NO_FATAL_FAILURE(step(SIGTRAP | 0x80));
    EXPECT_EQ(regs.rip, syscall_insn + 2) << " round " << round;
    EXPECT_EQ(regs.orig_rax, static_cast<uint64_t>(SYS_getppid))
        << " round " << round;
    const uint64_t ret =
        round < 2 ? round : static_cast<uint64_t>(-kERestartNoHand);
    regs.rax = ret;
    ASSERT_THAT(ptrace(PTRACE_SETREGS, child_pid, 0, &regs),
                SyscallSucceeds());

    // The next step runs the instruction past the system call.
    const uint64_t calls = regs.r12;
    ASSERT_NO_FATAL_FAILURE(step(SIGTRAP));
    EXPECT_EQ(regs.rip, syscall_insn + 5) << " round " << round;
    EXPECT_EQ(regs.rax, ret) << " round " << round;
    EXPECT_EQ(regs.r12, calls + 1) << " round " << round;
  }
}

// PtraceExitWith42 exits with status 42, PtraceTrapAfterUd2 stops with
// SIGTRAP past its int3, and PtraceSpinAfterUd2 loops. Each follows a ud2,
// so that a task that its tracer moved to one, and that the restart of the
// system call it was stopped in backs up as if it had stayed there, dies of
// SIGILL.
extern "C" void PtraceExitWith42();
extern "C" void PtraceTrapAfterUd2();
extern "C" void PtraceSpinAfterUd2();
asm(".text\n"
    "  ud2\n"
    ".globl PtraceExitWith42\n"
    ".type PtraceExitWith42, @function\n"
    "PtraceExitWith42:\n"
    "  mov $60, %eax\n"
    "  mov $42, %edi\n"
    "  syscall\n"
    "  ud2\n"
    ".globl PtraceTrapAfterUd2\n"
    ".type PtraceTrapAfterUd2, @function\n"
    "PtraceTrapAfterUd2:\n"
    "  int3\n"
    "  ud2\n"
    ".globl PtraceSpinAfterUd2\n"
    ".type PtraceSpinAfterUd2, @function\n"
    "PtraceSpinAfterUd2:\n"
    "  jmp PtraceSpinAfterUd2\n");

// MonotonicNanos returns the time of CLOCK_MONOTONIC in nanoseconds.
int64_t MonotonicNanos() {
  struct timespec ts;
  TEST_PCHECK(clock_gettime(CLOCK_MONOTONIC, &ts) == 0);
  return ts.tv_sec * 1000000000LL + ts.tv_nsec;
}

// Attaches to child_pid with PTRACE_ATTACH or, if seize, PTRACE_SEIZE and
// PTRACE_INTERRUPT, waits for its stop, and returns its registers in regs.
void StopTracee(pid_t child_pid, bool seize, struct user_regs_struct* regs) {
  if (seize) {
    ASSERT_THAT(ptrace(PTRACE_SEIZE, child_pid, 0, 0), SyscallSucceeds());
    ASSERT_THAT(ptrace(PTRACE_INTERRUPT, child_pid, 0, 0), SyscallSucceeds());
  } else {
    ASSERT_THAT(ptrace(PTRACE_ATTACH, child_pid, 0, 0), SyscallSucceeds());
  }
  int status;
  ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  if (seize) {
    ASSERT_TRUE(WIFSTOPPED(status) &&
                status >> 8 == (SIGTRAP | (PTRACE_EVENT_STOP << 8)))
        << " status " << status;
  } else {
    ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
        << " status " << status;
  }
  ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, regs), SyscallSucceeds());
}

// A tracer that moves a task it stopped in an interrupted system call,
// setting orig_rax to -1 as gdb and vgdb do, has the task run where it moved
// it: no restart of the system call backs up the new instruction pointer,
// whether the task resumes as it was or to handle a signal (with SA_RESTART,
// which restarts the system calls it interrupts).
TEST(PtraceTest, TaskMovedFromInterruptedSyscallRunsWhereMoved) {
  for (const bool handle : {false, true}) {
    SCOPED_TRACE(handle ? "handled signal" : "no signal");
    int fds[2];
    ASSERT_THAT(pipe(fds), SyscallSucceeds());
    pid_t const child_pid = fork();
    if (child_pid == 0) {
      // In child process.
      TEST_PCHECK(prctl(PR_SET_PDEATHSIG, SIGKILL) == 0);
      struct sigaction sa = {};
      sa.sa_handler = +[](int) {};
      sa.sa_flags = SA_RESTART;
      TEST_PCHECK(sigaction(SIGUSR1, &sa, nullptr) == 0);
      char c;
      syscall(SYS_read, fds[0], &c, 1);
      _exit(1);
    }
    ASSERT_THAT(child_pid, SyscallSucceeds());
    auto cleanup = Cleanup([child_pid, fds] {
      kill(child_pid, SIGKILL);
      RetryEINTR(waitpid)(child_pid, nullptr, 0);
      close(fds[0]);
      close(fds[1]);
    });

    // The child blocks in its read, which the stop interrupts: it returns
    // ERESTARTSYS, to be restarted.
    absl::SleepFor(absl::Milliseconds(100));
    struct user_regs_struct regs = {};
    ASSERT_NO_FATAL_FAILURE(StopTracee(child_pid, false, &regs));
    EXPECT_EQ(regs.orig_rax, static_cast<uint64_t>(SYS_read));
    EXPECT_EQ(regs.rax, static_cast<uint64_t>(-kERestartSys));

    regs.rip = reinterpret_cast<uint64_t>(PtraceExitWith42);
    regs.orig_rax = -1;
    ASSERT_THAT(ptrace(PTRACE_SETREGS, child_pid, 0, &regs),
                SyscallSucceeds());
    ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, handle ? SIGUSR1 : 0),
                SyscallSucceeds());
    int status;
    ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
    EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 42)
        << " status " << status;
  }
}

// A tracer that calls a function in a task it stopped in an interrupted
// read, moving it there with orig_rax -1 as gdb's "call" does, and that puts
// back the registers it saved at the SIGTRAP stop that ends the function,
// has the read restart as the task resumes, as on Linux.
TEST(PtraceTest, ReadRestartsWithRegistersPutBack) {
  int fds[2], results[2];
  ASSERT_THAT(pipe(fds), SyscallSucceeds());
  ASSERT_THAT(pipe(results), SyscallSucceeds());
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    TEST_PCHECK(prctl(PR_SET_PDEATHSIG, SIGKILL) == 0);
    char c = 0;
    long rc = syscall(SYS_read, fds[0], &c, 1);
    long result[2] = {rc < 0 ? -errno : rc, c};
    TEST_PCHECK(write(results[1], result, sizeof(result)) == sizeof(result));
    _exit(0);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());
  auto cleanup = Cleanup([child_pid, fds, results] {
    kill(child_pid, SIGKILL);
    RetryEINTR(waitpid)(child_pid, nullptr, 0);
    for (int fd : {fds[0], fds[1], results[0], results[1]}) {
      close(fd);
    }
  });

  absl::SleepFor(absl::Milliseconds(100));
  struct user_regs_struct saved = {};
  ASSERT_NO_FATAL_FAILURE(StopTracee(child_pid, false, &saved));
  EXPECT_EQ(saved.orig_rax, static_cast<uint64_t>(SYS_read));
  EXPECT_EQ(saved.rax, static_cast<uint64_t>(-kERestartSys));

  struct user_regs_struct regs = saved;
  regs.rip = reinterpret_cast<uint64_t>(PtraceTrapAfterUd2);
  regs.orig_rax = -1;
  ASSERT_THAT(ptrace(PTRACE_SETREGS, child_pid, 0, &regs), SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  int status;
  ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
      << " status " << status;
  ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs), SyscallSucceeds());
  EXPECT_EQ(regs.rip, reinterpret_cast<uint64_t>(PtraceTrapAfterUd2) + 1);

  ASSERT_THAT(ptrace(PTRACE_SETREGS, child_pid, 0, &saved), SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(WriteFd(fds[1], "x", 1), SyscallSucceedsWithValue(1));
  ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
  long result[2] = {};
  ASSERT_THAT(ReadFd(results[0], result, sizeof(result)),
              SyscallSucceedsWithValue(sizeof(result)));
  EXPECT_EQ(result[0], 1);
  EXPECT_EQ(result[1], 'x');
}

// A tracer that moves a task it stopped in an interrupted nanosleep, then
// stops it again with PTRACE_INTERRUPT and puts back the registers it saved,
// has the sleep restart for the time left, as on Linux.
TEST(PtraceTest, SleepRestartsWithRegistersPutBack) {
  int results[2];
  ASSERT_THAT(pipe(results), SyscallSucceeds());
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    TEST_PCHECK(prctl(PR_SET_PDEATHSIG, SIGKILL) == 0);
    struct timespec ts = {1, 0};
    const int64_t start = MonotonicNanos();
    long rc = syscall(SYS_nanosleep, &ts, nullptr);
    int64_t result[3] = {rc < 0 ? -errno : rc, start, 0};
    result[2] = MonotonicNanos();
    TEST_PCHECK(write(results[1], result, sizeof(result)) == sizeof(result));
    _exit(0);
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());
  auto cleanup = Cleanup([child_pid, results] {
    kill(child_pid, SIGKILL);
    RetryEINTR(waitpid)(child_pid, nullptr, 0);
    close(results[0]);
    close(results[1]);
  });

  // The child's nanosleep returns ERESTART_RESTARTBLOCK at the stop. A stop
  // of the whole sandbox before it, a checkpoint's, restarted the sleep
  // through restart_syscall, as a stop of the task does on Linux.
  absl::SleepFor(absl::Milliseconds(100));
  struct user_regs_struct saved = {};
  ASSERT_NO_FATAL_FAILURE(StopTracee(child_pid, true, &saved));
  EXPECT_TRUE(saved.orig_rax == static_cast<uint64_t>(SYS_nanosleep) ||
              saved.orig_rax == static_cast<uint64_t>(SYS_restart_syscall))
      << " orig_rax " << saved.orig_rax;
  EXPECT_EQ(saved.rax, static_cast<uint64_t>(-kERestartRestartBlock));

  struct user_regs_struct regs = saved;
  regs.rip = reinterpret_cast<uint64_t>(PtraceSpinAfterUd2);
  regs.orig_rax = -1;
  ASSERT_THAT(ptrace(PTRACE_SETREGS, child_pid, 0, &regs), SyscallSucceeds());
  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  absl::SleepFor(absl::Milliseconds(800));
  ASSERT_THAT(ptrace(PTRACE_INTERRUPT, child_pid, 0, 0), SyscallSucceeds());
  int status;
  ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  ASSERT_TRUE(WIFSTOPPED(status) &&
              status >> 8 == (SIGTRAP | (PTRACE_EVENT_STOP << 8)))
      << " status " << status;
  ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs), SyscallSucceeds());
  EXPECT_EQ(regs.rip, reinterpret_cast<uint64_t>(PtraceSpinAfterUd2));

  ASSERT_THAT(ptrace(PTRACE_SETREGS, child_pid, 0, &saved), SyscallSucceeds());
  const int64_t restarted = MonotonicNanos();
  ASSERT_THAT(ptrace(PTRACE_CONT, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
  int64_t result[3] = {};
  ASSERT_THAT(ReadFd(results[0], result, sizeof(result)),
              SyscallSucceedsWithValue(sizeof(result)));
  EXPECT_EQ(result[0], 0);
  // The sleep ends 1 s after it began, not 1 s after it restarted.
  constexpr int64_t kSecond = 1000000000;
  EXPECT_GE(result[2] - result[1], kSecond - kSecond / 100);
  EXPECT_LT(result[2], restarted + kSecond);
}

// PtraceXorCmpReadLoop(fd, buf, len) reads len bytes of fd into buf over and
// over through "xor %eax,%eax; syscall; cmp $-4096,%rax", as glibc's read
// (2.26 to 2.40) does, which Systrap patches once the loop has run it a few
// times. The read returns to ptrace_xor_cmp_read_cmp, the cmp.
extern "C" void PtraceXorCmpReadLoop(int fd, void* buf, size_t len);
extern "C" char ptrace_xor_cmp_read_cmp[];
asm(".text\n"
    ".globl PtraceXorCmpReadLoop\n"
    ".type PtraceXorCmpReadLoop, @function\n"
    "PtraceXorCmpReadLoop:\n"
    "  .byte 0x31, 0xc0\n"  // xor %eax,%eax
    "  syscall\n"
    ".globl ptrace_xor_cmp_read_cmp\n"
    "ptrace_xor_cmp_read_cmp:\n"
    "  .byte 0x48, 0x3d, 0x00, 0xf0, 0xff, 0xff\n"  // cmp $-4096,%rax
    "  jmp PtraceXorCmpReadLoop\n");

// kGoSyscallReadLoop is code that reads len bytes of fd into buf over and
// over, called as void(int fd, void* buf, size_t len), through "mov
// %rbx,%rdi; syscall; cmp $-4095,%rax", as Go's syscall package makes every
// system call, which Systrap patches once the loop has run it a few times if
// it is below 2 GiB, as the code of a Go executable is (MapGoSyscallReadLoop).
// The read returns to the cmp, at kGoSyscallReadLoopCmp.
constexpr unsigned char kGoSyscallReadLoop[] = {
    0x48, 0x89, 0xfb,                    // mov %rdi,%rbx
    0x31, 0xc0,                          // 1: xor %eax,%eax
    0x48, 0x89, 0xdf,                    // mov %rbx,%rdi
    0x0f, 0x05,                          // syscall
    0x48, 0x3d, 0x01, 0xf0, 0xff, 0xff,  // cmp $-4095,%rax
    0xeb, 0xf1,                          // jmp 1b
};
constexpr uintptr_t kGoSyscallReadLoopCmp = 10;

// The length of the cmp after the read of both loops.
constexpr uintptr_t kReadLoopCmpLen = 6;

// MapGoSyscallReadLoop maps kGoSyscallReadLoop below 2 GiB.
PosixErrorOr<Mapping> MapGoSyscallReadLoop() {
  ASSIGN_OR_RETURN_ERRNO(
      Mapping m,
      Mmap(reinterpret_cast<void*>(0x30000000), kPageSize,
           PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0));
  if (m.addr() + m.len() > uintptr_t{1} << 31) {
    return PosixError(ENOMEM, "mapped above 2 GiB");
  }
  memcpy(m.ptr(), kGoSyscallReadLoop, sizeof(kGoSyscallReadLoop));
  if (mprotect(m.ptr(), m.len(), PROT_READ | PROT_EXEC) != 0) {
    return PosixError(errno, "mprotect");
  }
  return m;
}

// A loop of reads that Systrap patches with a trap whose read returns to the
// cmp after it, which the Sentry runs for the task (trapXorCmp) or of which
// the trap has a copy (trapGoSyscall).
struct ReadLoop {
  const char* name;
  // run reads len bytes of fd into buf over and over.
  void (*run)(int fd, void* buf, size_t len);
  // cmp is where the read returns.
  uintptr_t cmp;
};

// ReadLoops returns both loops, one in go_loop, which MapGoSyscallReadLoop
// mapped.
std::vector<ReadLoop> ReadLoops(const Mapping& go_loop) {
  return {
      {"xor cmp", PtraceXorCmpReadLoop,
       reinterpret_cast<uintptr_t>(ptrace_xor_cmp_read_cmp)},
      {"go syscall",
       reinterpret_cast<void (*)(int, void*, size_t)>(go_loop.ptr()),
       go_loop.addr() + kGoSyscallReadLoopCmp},
  };
}

// A tracer that stops a task as a read that Systrap patched returns, at its
// syscall-exit-stop, steps the cmp after the read, as natively. The step ran
// the instruction after the cmp too: the Sentry ran the cmp for the task, or
// the task ran the trap's copy of it.
TEST(PtraceTest, SingleStepFromSyscallExitRunsCmp) {
  const Mapping go_loop = ASSERT_NO_ERRNO_AND_VALUE(MapGoSyscallReadLoop());
  for (const ReadLoop& loop : ReadLoops(go_loop)) {
    SCOPED_TRACE(loop.name);
    const FileDescriptor zero =
        ASSERT_NO_ERRNO_AND_VALUE(Open("/dev/zero", O_RDONLY));
    pid_t const child_pid = fork();
    if (child_pid == 0) {
      // In child process.
      TEST_PCHECK(prctl(PR_SET_PDEATHSIG, SIGKILL) == 0);
      char buf[64];
      loop.run(zero.get(), buf, sizeof(buf));
      _exit(1);
    }
    ASSERT_THAT(child_pid, SyscallSucceeds());
    auto cleanup = Cleanup([child_pid] {
      kill(child_pid, SIGKILL);
      RetryEINTR(waitpid)(child_pid, nullptr, 0);
    });

    for (int round = 0; round < 3; round++) {
      SCOPED_TRACE(absl::StrCat("round ", round));
      // Systrap patches no system call of a traced task: the child reads a
      // while before the tracer seizes it, and again after it detached.
      absl::SleepFor(absl::Milliseconds(50));
      ASSERT_THAT(
          ptrace(PTRACE_SEIZE, child_pid, 0, PTRACE_O_TRACESYSGOOD),
          SyscallSucceeds());
      ASSERT_THAT(ptrace(PTRACE_INTERRUPT, child_pid, 0, 0),
                  SyscallSucceeds());
      int status;
      ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                  SyscallSucceedsWithValue(child_pid));
      ASSERT_TRUE(WIFSTOPPED(status) &&
                  status >> 8 == (SIGTRAP | (PTRACE_EVENT_STOP << 8)))
          << " status " << status;

      // The child's next read, from its syscall-enter-stop to its
      // syscall-exit-stop.
      for (int stop = 0; stop < 2; stop++) {
        ASSERT_THAT(ptrace(PTRACE_SYSCALL, child_pid, 0, 0),
                    SyscallSucceeds());
        ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                    SyscallSucceedsWithValue(child_pid));
        ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == (SIGTRAP | 0x80))
            << " status " << status;
      }
      struct user_regs_struct regs = {};
      ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs),
                  SyscallSucceeds());
      EXPECT_EQ(regs.orig_rax, static_cast<uint64_t>(SYS_read));
      EXPECT_EQ(regs.rax, 64u);
      ASSERT_EQ(regs.rip, loop.cmp);

      ASSERT_THAT(ptrace(PTRACE_SINGLESTEP, child_pid, 0, 0),
                  SyscallSucceeds());
      ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                  SyscallSucceedsWithValue(child_pid));
      ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
          << " status " << status;
      siginfo_t siginfo = {};
      ASSERT_THAT(ptrace(PTRACE_GETSIGINFO, child_pid, 0, &siginfo),
                  SyscallSucceeds());
      EXPECT_EQ(siginfo.si_code, TRAP_TRACE);
      ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs),
                  SyscallSucceeds());
      EXPECT_EQ(regs.rip, loop.cmp + kReadLoopCmpLen);
      ASSERT_THAT(ptrace(PTRACE_DETACH, child_pid, 0, 0), SyscallSucceeds());
    }
  }
}

// A tracer that stops a task in a blocking read that Systrap patched, which
// then restarts, steps the read, as natively: the step stops as the read
// returns (TRAP_BRKPT), at the cmp after it. In a trapXorCmp patch, the step
// ran the "and" that the patch's bytes make where the read restarts, and
// stopped in the patch.
TEST(PtraceTest, SingleStepOverRestartedPatchedSyscall) {
  const Mapping go_loop = ASSERT_NO_ERRNO_AND_VALUE(MapGoSyscallReadLoop());
  for (const ReadLoop& loop : ReadLoops(go_loop)) {
    SCOPED_TRACE(loop.name);
    int fds[2];
    ASSERT_THAT(pipe(fds), SyscallSucceeds());
    // The child reads these a byte at a time, and Systrap patches its read,
    // before the child blocks in it.
    ASSERT_THAT(WriteFd(fds[1], "abcdefgh", 8), SyscallSucceedsWithValue(8));
    pid_t const child_pid = fork();
    if (child_pid == 0) {
      // In child process.
      TEST_PCHECK(prctl(PR_SET_PDEATHSIG, SIGKILL) == 0);
      char c;
      loop.run(fds[0], &c, 1);
      _exit(1);
    }
    ASSERT_THAT(child_pid, SyscallSucceeds());
    auto cleanup = Cleanup([child_pid, fds] {
      kill(child_pid, SIGKILL);
      RetryEINTR(waitpid)(child_pid, nullptr, 0);
      close(fds[0]);
      close(fds[1]);
    });

    absl::SleepFor(absl::Milliseconds(100));
    struct user_regs_struct regs = {};
    ASSERT_NO_FATAL_FAILURE(StopTracee(child_pid, true, &regs));
    EXPECT_EQ(regs.orig_rax, static_cast<uint64_t>(SYS_read));
    EXPECT_EQ(regs.rax, static_cast<uint64_t>(-kERestartSys));
    ASSERT_EQ(regs.rip, loop.cmp);

    // The read restarts, and the step stops as it returns the byte written
    // while it blocked. One that a stop of the whole sandbox (a checkpoint)
    // interrupts returns to be restarted, as for a signal, and the step
    // stops there; the next step restarts it.
    ASSERT_THAT(ptrace(PTRACE_SINGLESTEP, child_pid, 0, 0), SyscallSucceeds());
    absl::SleepFor(absl::Milliseconds(20));
    ASSERT_THAT(WriteFd(fds[1], "x", 1), SyscallSucceedsWithValue(1));
    for (int step = 0;; step++) {
      int status;
      ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0),
                  SyscallSucceedsWithValue(child_pid));
      ASSERT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGTRAP)
          << " status " << status;
      siginfo_t siginfo = {};
      ASSERT_THAT(ptrace(PTRACE_GETSIGINFO, child_pid, 0, &siginfo),
                  SyscallSucceeds());
      EXPECT_EQ(siginfo.si_code, TRAP_BRKPT);
      ASSERT_THAT(ptrace(PTRACE_GETREGS, child_pid, 0, &regs),
                  SyscallSucceeds());
      EXPECT_EQ(regs.rip, loop.cmp);
      if (regs.rax != static_cast<uint64_t>(-kERestartSys) || step == 3) {
        break;
      }
      ASSERT_THAT(ptrace(PTRACE_SINGLESTEP, child_pid, 0, 0),
                  SyscallSucceeds());
    }
    EXPECT_EQ(regs.rax, 1u);
  }
}
#endif  // __x86_64__

TEST(PtraceTest, SeizeSetOptions) {
  pid_t const child_pid = fork();
  if (child_pid == 0) {
    // In child process.
    while (true) {
      SleepSafe(absl::Seconds(1));
    }
  }

  // In parent process.
  ASSERT_THAT(child_pid, SyscallSucceeds());

  // Attach to the child with PTRACE_SEIZE while setting PTRACE_O_TRACESYSGOOD.
  ASSERT_THAT(ptrace(PTRACE_SEIZE, child_pid, 0, PTRACE_O_TRACESYSGOOD),
              SyscallSucceeds());

  // Stop the child with PTRACE_INTERRUPT.
  ASSERT_THAT(ptrace(PTRACE_INTERRUPT, child_pid, 0, 0), SyscallSucceeds());
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_EQ(SIGTRAP | (kPtraceEventStop << 8), status >> 8);

  // Resume the child with PTRACE_SYSCALL and wait for it to enter
  // syscall-enter-stop. The stop signal status from the syscall stop should be
  // SIGTRAP|0x80, reflecting PTRACE_O_TRACESYSGOOD.
  ASSERT_THAT(ptrace(PTRACE_SYSCALL, child_pid, 0, 0), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == (SIGTRAP | 0x80))
      << " status " << status;

  // Clean up the child.
  ASSERT_THAT(kill(child_pid, SIGKILL), SyscallSucceeds());
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  if (WIFSTOPPED(status) && WSTOPSIG(status) == (SIGTRAP | 0x80)) {
    // "SIGKILL kills even within system calls (syscall-exit-stop is not
    // generated prior to death by SIGKILL). The net effect is that SIGKILL
    // always kills the process (all its threads), even if some threads of the
    // process are ptraced." - ptrace(2). This is technically true, but...
    //
    // When we send SIGKILL to the child, kernel/signal.c:complete_signal() =>
    // signal_wake_up(resume=1) kicks the tracee out of the syscall-enter-stop.
    // The pending SIGKILL causes the syscall to be skipped, but the child
    // thread still reports syscall-exit before checking for pending signals; in
    // current kernels, this is
    // arch/x86/entry/common.c:syscall_return_slowpath() =>
    // syscall_slow_exit_work() =>
    // include/linux/tracehook.h:tracehook_report_syscall_exit() =>
    // ptrace_report_syscall() => kernel/signal.c:ptrace_notify() =>
    // ptrace_do_notify() => ptrace_stop().
    //
    // ptrace_stop() sets the task's state to TASK_TRACED and the task's
    // exit_code to SIGTRAP|0x80 (passed by ptrace_report_syscall()), then calls
    // freezable_schedule(). freezable_schedule() eventually reaches
    // __schedule(), which detects signal_pending_state() due to the pending
    // SIGKILL, sets the task's state back to TASK_RUNNING, and returns without
    // descheduling. Thus, the task never enters syscall-exit-stop. However, if
    // our wait4() => kernel/exit.c:wait_task_stopped() racily observes the
    // TASK_TRACED state and the non-zero exit code set by ptrace_stop() before
    // __schedule() sets the state back to TASK_RUNNING, it will return the
    // task's exit_code as status W_STOPCODE(SIGTRAP|0x80). So we get a spurious
    // syscall-exit-stop notification, and need to wait4() again for task exit.
    //
    // gVisor is not susceptible to this race because
    // kernel.Task.waitCollectTraceeStopLocked() checks specifically for an
    // active ptraceStop, which is not initiated if SIGKILL is pending.
    std::cout << "Observed syscall-exit after SIGKILL" << std::endl;
    ASSERT_THAT(waitpid(child_pid, &status, 0),
                SyscallSucceedsWithValue(child_pid));
  }
  EXPECT_TRUE(WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
      << " status " << status;
}

TEST(PtraceTest, SetYAMAPtraceScope) {
  // Do not modify the ptrace scope on the host.
  SKIP_IF(GvisorPlatform() == Platform::kNative);
  SKIP_IF(!ASSERT_NO_ERRNO_AND_VALUE(HaveCapability(CAP_SYS_PTRACE)));

  const FileDescriptor fd = ASSERT_NO_ERRNO_AND_VALUE(
      Open(std::string(kYamaPtraceScopePath), O_RDWR));

  ASSERT_THAT(write(fd.get(), "0", 1), SyscallSucceedsWithValue(1));

  ASSERT_THAT(lseek(fd.get(), 0, SEEK_SET), SyscallSucceeds());
  std::vector<char> buf(10);
  EXPECT_THAT(read(fd.get(), buf.data(), buf.size()), SyscallSucceeds());
  EXPECT_STREQ(buf.data(), "0\n");

  {
    // Test that a child can attach to its parent when ptrace_scope is 0.
    AutoCapability cap(CAP_SYS_PTRACE, false);
    pid_t const child_pid = fork();
    if (child_pid == 0) {
      TEST_PCHECK(CheckPtraceAttach(getppid()) == 0);
      _exit(0);
    }
    ASSERT_THAT(child_pid, SyscallSucceeds());

    int status;
    ASSERT_THAT(waitpid(child_pid, &status, 0), SyscallSucceeds());
    EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
        << " status " << status;

    // Only CAP_SYS_PTRACE may change ptrace_scope.
    ASSERT_THAT(lseek(fd.get(), 0, SEEK_SET), SyscallSucceeds());
    EXPECT_THAT(write(fd.get(), "1", 1), SyscallFailsWithErrno(EPERM));
  }

  // Set ptrace_scope back to 1 (and try writing with a newline).
  ASSERT_THAT(lseek(fd.get(), 0, SEEK_SET), SyscallSucceeds());
  ASSERT_THAT(write(fd.get(), "1\n", 2), SyscallSucceedsWithValue(2));

  ASSERT_THAT(lseek(fd.get(), 0, SEEK_SET), SyscallSucceeds());
  EXPECT_THAT(read(fd.get(), buf.data(), buf.size()), SyscallSucceeds());
  EXPECT_STREQ(buf.data(), "1\n");
}

// At ptrace_scope 2, a tracer needs CAP_SYS_PTRACE to attach, even to its
// child, and a child's PTRACE_TRACEME needs it in its parent.
TEST(PtraceTest, YAMAPtraceScopeCapability) {
  // Do not modify the ptrace scope on the host.
  SKIP_IF(GvisorPlatform() == Platform::kNative);
  SKIP_IF(!ASSERT_NO_ERRNO_AND_VALUE(HaveCapability(CAP_SYS_PTRACE)));
  const int scope = ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope());
  // Once 3, ptrace_scope stays 3.
  SKIP_IF(scope == 3);

  const FileDescriptor fd = ASSERT_NO_ERRNO_AND_VALUE(
      Open(std::string(kYamaPtraceScopePath), O_RDWR));
  ASSERT_THAT(write(fd.get(), "2", 1), SyscallSucceedsWithValue(1));
  Cleanup restore([&] {
    const std::string old = absl::StrCat(scope);
    EXPECT_THAT(pwrite(fd.get(), old.data(), old.size(), 0),
                SyscallSucceedsWithValue(old.size()));
  });
  EXPECT_EQ(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()), 2);

  pid_t const child_pid = fork();
  if (child_pid == 0) {
    while (true) {
      pause();
    }
  }
  ASSERT_THAT(child_pid, SyscallSucceeds());
  Cleanup kill_child([&] {
    kill(child_pid, SIGKILL);
    waitpid(child_pid, nullptr, 0);
  });
  {
    AutoCapability cap(CAP_SYS_PTRACE, false);
    EXPECT_THAT(ptrace(PTRACE_ATTACH, child_pid, 0, 0),
                SyscallFailsWithErrno(EPERM));
  }
  ASSERT_THAT(ptrace(PTRACE_ATTACH, child_pid, 0, 0), SyscallSucceeds());
  int status;
  ASSERT_THAT(waitpid(child_pid, &status, 0),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP)
      << " status " << status;
  ASSERT_THAT(ptrace(PTRACE_DETACH, child_pid, 0, 0), SyscallSucceeds());

  for (const bool with_cap : {false, true}) {
    SCOPED_TRACE(with_cap ? "with CAP_SYS_PTRACE" : "without CAP_SYS_PTRACE");
    // The parent's capability counts when the child calls PTRACE_TRACEME, so
    // the parent keeps it as it is until the child has exited.
    AutoCapability cap(CAP_SYS_PTRACE, with_cap);
    pid_t const pid = fork();
    if (pid == 0) {
      if (with_cap) {
        TEST_PCHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == 0);
      } else {
        TEST_CHECK(ptrace(PTRACE_TRACEME, 0, 0, 0) == -1 && errno == EPERM);
      }
      _exit(0);
    }
    ASSERT_THAT(pid, SyscallSucceeds());
    ASSERT_THAT(waitpid(pid, &status, 0), SyscallSucceedsWithValue(pid));
    EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
        << " status " << status;
  }
}

// Launch a bunch of ptracers vying for the execveCredsMutex to stress the lock
// implementation.
TEST(PtraceTest, ExecvePtraceLockStress) {
  SKIP_IF(ASSERT_NO_ERRNO_AND_VALUE(YamaPtraceScope()) < 1);
  const DisableSave ds;  // Too many threads
  constexpr int kThreadCount = 20;
  constexpr int kAttachAttempts = 100;
  std::unique_ptr<ScopedThread> threads[kThreadCount];

  int sockets[2];
  ASSERT_THAT(socketpair(AF_UNIX, SOCK_STREAM, 0, sockets), SyscallSucceeds());

  const ExecveArray traceeArgv = {"/bin/true"};
  const pid_t tracee_pid = fork();
  if (tracee_pid == 0) {
    TEST_PCHECK(close(sockets[1]) == 0);
    TEST_PCHECK(prctl(PR_SET_PTRACER, PR_SET_PTRACER_ANY) == 0);
    TEST_PCHECK(WriteFd(sockets[0], "x", 1) == 1);  // tracers can trace

    char done;
    // block on parent's go ahead
    TEST_PCHECK(ReadFd(sockets[0], &done, 1) == 1);

    execve(traceeArgv.get()[0], traceeArgv.get(), nullptr);
    TEST_PCHECK_MSG(false, "survived execve");
  }
  ASSERT_THAT(tracee_pid, SyscallSucceeds());
  ASSERT_THAT(close(sockets[0]), SyscallSucceeds());

  char done;
  ASSERT_EQ(ReadFd(sockets[1], &done, 1), 1);  // wait till tracee is ready

  for (int i = 0; i < kThreadCount; i++) {
    threads[i] = std::make_unique<ScopedThread>([&]() {
      for (int j = 0; j < kAttachAttempts; j++) {
        if (ptrace(PTRACE_ATTACH, tracee_pid, 0, 0) == 0) {
          waitpid(tracee_pid, nullptr, 0);
          ASSERT_THAT(ptrace(PTRACE_DETACH, tracee_pid, 0, 0),
                      SyscallSucceeds());
        }
      }
    });
  }
  for (int i = 0; i < kThreadCount; i++) {
    threads[i]->Join();
  }

  TEST_PCHECK(write(sockets[1], "x", 1) == 1);  // Ask the tracee to exec.
  // The tracee was able to get the exceveCredsMutex lock, proving that the
  // last ptracer released it correctly.
  EXPECT_THAT(waitpid(tracee_pid, nullptr, 0), SyscallSucceeds());
}

}  // namespace

}  // namespace testing
}  // namespace gvisor

using gvisor::testing::RunPrctlSetPtracerDoesNotPersistPastNonLeaderExec;

int main(int argc, char** argv) {
  gvisor::testing::TestInit(&argc, &argv);

  if (absl::GetFlag(FLAGS_ptrace_test_execve_child)) {
    gvisor::testing::RunExecveChild();
  }

  int fd = absl::GetFlag(FLAGS_ptrace_test_fd);

  if (absl::GetFlag(FLAGS_ptrace_test_trace_descendants_allowed)) {
    gvisor::testing::RunTraceDescendantsAllowed(fd);
  }

  if (absl::GetFlag(FLAGS_ptrace_test_ptrace_attacher)) {
    gvisor::testing::RunPtraceAttacher(fd);
  }

  if (absl::GetFlag(FLAGS_ptrace_test_prctl_set_ptracer)) {
    gvisor::testing::RunPrctlSetPtracer(fd);
  }

  if (absl::GetFlag(
          FLAGS_ptrace_test_prctl_set_ptracer_and_exit_tracee_thread)) {
    gvisor::testing::RunPrctlSetPtracerPersistsPastTraceeThreadExit(fd);
  }

  if (absl::GetFlag(FLAGS_ptrace_test_prctl_set_ptracer_and_exec_non_leader)) {
    RunPrctlSetPtracerDoesNotPersistPastNonLeaderExec(fd);
  }

  if (absl::GetFlag(
          FLAGS_ptrace_test_prctl_set_ptracer_and_exit_tracer_thread)) {
    gvisor::testing::RunPrctlSetPtracerDoesNotPersistPastTracerThreadExit(
        absl::GetFlag(
            FLAGS_ptrace_test_prctl_set_ptracer_and_exit_tracer_thread_tid),
        fd);
  }

  if (absl::GetFlag(
          FLAGS_ptrace_test_prctl_set_ptracer_respects_tracer_thread_id)) {
    gvisor::testing::RunPrctlSetPtracerRespectsTracerThreadID(
        absl::GetFlag(
            FLAGS_ptrace_test_prctl_set_ptracer_respects_tracer_thread_id_tid),
        fd);
  }

  if (absl::GetFlag(FLAGS_ptrace_test_tracee)) {
    gvisor::testing::RunTracee(fd);
  }

  int pid = absl::GetFlag(FLAGS_ptrace_test_trace_tid);
  if (pid != -1) {
    gvisor::testing::RunTraceTID(pid, fd);
  }

  return gvisor::testing::RunAllTests();
}
