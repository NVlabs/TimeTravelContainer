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

#include <signal.h>
#include <sys/resource.h>
#include <sys/syscall.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#include <cerrno>
#include <csignal>
#include <cstdint>
#include <cstring>
#include <string>
#include <utility>
#include <vector>

#include "gmock/gmock.h"
#include "gtest/gtest.h"
#include "absl/strings/numbers.h"
#include "absl/strings/str_cat.h"
#include "absl/strings/str_split.h"
#include "absl/strings/string_view.h"
#include "absl/strings/strip.h"
#include "test/util/cleanup.h"
#include "test/util/fs_util.h"
#include "test/util/logging.h"
#include "test/util/posix_error.h"
#include "test/util/signal_util.h"
#include "test/util/test_util.h"

namespace gvisor {
namespace testing {

namespace {

// saved_info is set by the handler.
siginfo_t saved_info;

// has_saved_info is set to true by the handler.
volatile bool has_saved_info;

void SigHandler(int sig, siginfo_t* info, void* context) {
  // Copy to the given info.
  saved_info = *info;
  has_saved_info = true;
}

void ClearSavedInfo() {
  // Clear the cached info.
  memset(&saved_info, 0, sizeof(saved_info));
  has_saved_info = false;
}

PosixErrorOr<Cleanup> SetupSignalHandler(int sig) {
  struct sigaction sa;
  sa.sa_sigaction = SigHandler;
  sigfillset(&sa.sa_mask);
  sa.sa_flags = SA_SIGINFO;
  return ScopedSigaction(sig, sa);
}

class RtSignalTest : public ::testing::Test {
 protected:
  void SetUp() override {
    action_cleanup_ = ASSERT_NO_ERRNO_AND_VALUE(SetupSignalHandler(SIGUSR1));
    mask_cleanup_ =
        ASSERT_NO_ERRNO_AND_VALUE(ScopedSignalMask(SIG_UNBLOCK, SIGUSR1));
  }

  void TearDown() override { ClearSavedInfo(); }

 private:
  Cleanup action_cleanup_;
  Cleanup mask_cleanup_;
};

static int rt_sigqueueinfo(pid_t tgid, int sig, siginfo_t* uinfo) {
  int ret;
  do {
    // NOTE(b/25434735): rt_sigqueueinfo(2) could return EAGAIN for RT signals.
    ret = syscall(SYS_rt_sigqueueinfo, tgid, sig, uinfo);
  } while (ret == -1 && errno == EAGAIN);
  return ret;
}

TEST_F(RtSignalTest, InvalidTID) {
  siginfo_t uinfo = {};
  // Depending on the kernel version, these calls may fail with
  // ESRCH (goobunutu machines) or EPERM (production machines). Thus,
  // the test simply ensures that they do fail.
  EXPECT_THAT(rt_sigqueueinfo(-1, SIGUSR1, &uinfo), SyscallFails());
  EXPECT_FALSE(has_saved_info);
  EXPECT_THAT(rt_sigqueueinfo(0, SIGUSR1, &uinfo), SyscallFails());
  EXPECT_FALSE(has_saved_info);
}

TEST_F(RtSignalTest, InvalidCodes) {
  siginfo_t uinfo = {};

  // We need a child for the code checks to apply. If the process is delivering
  // to itself, then it can use whatever codes it wants and they will go
  // through.
  pid_t child = fork();
  if (child == 0) {
    _exit(1);
  }
  ASSERT_THAT(child, SyscallSucceeds());

  // These are not allowed for child processes.
  uinfo.si_code = 0;  // SI_USER.
  EXPECT_THAT(rt_sigqueueinfo(child, SIGUSR1, &uinfo),
              SyscallFailsWithErrno(EPERM));
  uinfo.si_code = 0x80;  // SI_KERNEL.
  EXPECT_THAT(rt_sigqueueinfo(child, SIGUSR1, &uinfo),
              SyscallFailsWithErrno(EPERM));
  uinfo.si_code = -6;  // SI_TKILL.
  EXPECT_THAT(rt_sigqueueinfo(child, SIGUSR1, &uinfo),
              SyscallFailsWithErrno(EPERM));
  uinfo.si_code = -1;  // SI_QUEUE (allowed).
  EXPECT_THAT(rt_sigqueueinfo(child, SIGUSR1, &uinfo), SyscallSucceeds());

  // Join the child process.
  EXPECT_THAT(waitpid(child, nullptr, 0), SyscallSucceeds());
}

TEST_F(RtSignalTest, ValueDelivered) {
  siginfo_t uinfo = {};
  uinfo.si_code = -1;  // SI_QUEUE (allowed).
  uinfo.si_errno = 0x1234;

  EXPECT_EQ(saved_info.si_errno, 0x0);
  EXPECT_THAT(rt_sigqueueinfo(getpid(), SIGUSR1, &uinfo), SyscallSucceeds());
  EXPECT_TRUE(has_saved_info);
  EXPECT_EQ(saved_info.si_errno, 0x1234);
}

TEST_F(RtSignalTest, SignoMatch) {
  auto action2_cleanup = ASSERT_NO_ERRNO_AND_VALUE(SetupSignalHandler(SIGUSR2));
  auto mask2_cleanup =
      ASSERT_NO_ERRNO_AND_VALUE(ScopedSignalMask(SIG_UNBLOCK, SIGUSR2));

  siginfo_t uinfo = {};
  uinfo.si_code = -1;  // SI_QUEUE (allowed).

  EXPECT_THAT(rt_sigqueueinfo(getpid(), SIGUSR1, &uinfo), SyscallSucceeds());
  EXPECT_TRUE(has_saved_info);
  EXPECT_EQ(saved_info.si_signo, SIGUSR1);

  ClearSavedInfo();

  EXPECT_THAT(rt_sigqueueinfo(getpid(), SIGUSR2, &uinfo), SyscallSucceeds());
  EXPECT_TRUE(has_saved_info);
  EXPECT_EQ(saved_info.si_signo, SIGUSR2);
}

// QueuedSignals returns the number of signals queued to the caller's user and
// the caller's RLIMIT_SIGPENDING, as /proc/self/status reports them.
PosixErrorOr<std::pair<uint64_t, uint64_t>> QueuedSignals() {
  ASSIGN_OR_RETURN_ERRNO(std::string status, GetContents("/proc/self/status"));
  for (absl::string_view line : absl::StrSplit(status, '\n')) {
    if (!absl::ConsumePrefix(&line, "SigQ:\t")) {
      continue;
    }
    std::vector<absl::string_view> parts = absl::StrSplit(line, '/');
    uint64_t queued, limit;
    if (parts.size() != 2 || !absl::SimpleAtoi(parts[0], &queued) ||
        !absl::SimpleAtoi(parts[1], &limit)) {
      return PosixError(EINVAL, absl::StrCat("SigQ: ", line));
    }
    return std::make_pair(queued, limit);
  }
  return PosixError(ENOENT, "no SigQ in /proc/self/status");
}

// ScopedQueueLimit sets the caller's soft RLIMIT_SIGPENDING to extra more than
// the signals queued to its user, and restores it at cleanup.
PosixErrorOr<Cleanup> ScopedQueueLimit(uint64_t extra) {
  ASSIGN_OR_RETURN_ERRNO(auto queued, QueuedSignals());
  struct rlimit old;
  RETURN_ERROR_IF_SYSCALL_FAIL(getrlimit(RLIMIT_SIGPENDING, &old));
  struct rlimit lim = old;
  lim.rlim_cur = queued.first + extra;
  if (old.rlim_max != RLIM_INFINITY && lim.rlim_cur > old.rlim_max) {
    return PosixError(EPERM, "RLIMIT_SIGPENDING's hard limit is too low");
  }
  RETURN_ERROR_IF_SYSCALL_FAIL(setrlimit(RLIMIT_SIGPENDING, &lim));
  return Cleanup(
      [old] { TEST_PCHECK(setrlimit(RLIMIT_SIGPENDING, &old) == 0); });
}

// Other processes of the user may queue or dequeue signals while a test runs
// on Linux.
constexpr int kQueueSlack = 10;

// Queue queues sig with value v to the thread group tgid, or to its thread tid
// if tid is not 0, without retrying.
int Queue(pid_t tgid, pid_t tid, int sig, int v) {
  siginfo_t info = {};
  info.si_code = SI_QUEUE;
  info.si_pid = getpid();
  info.si_uid = getuid();
  info.si_value.sival_int = v;
  if (tid == 0) {
    return syscall(SYS_rt_sigqueueinfo, tgid, sig, &info);
  }
  return syscall(SYS_rt_tgsigqueueinfo, tgid, tid, sig, &info);
}

// Fill queues sig to tgid (or its thread tid) until that fails with EAGAIN, at
// most max times, and returns how many it queued.
int Fill(pid_t tgid, pid_t tid, int sig, int max) {
  int n = 0;
  for (; n < max; n++) {
    if (Queue(tgid, tid, sig, n) < 0) {
      EXPECT_EQ(errno, EAGAIN);
      break;
    }
  }
  return n;
}

struct Drained {
  // n is the number of signals dequeued.
  int n = 0;
  // queued is how many of them were queued with values in order from 0.
  int queued = 0;
  // user is how many of them came with the information of kill(2) from no
  // process: signals sent without their own.
  int user = 0;
};

// Drain dequeues every pending instance of sig, which is blocked.
Drained Drain(int sig) {
  sigset_t set;
  sigemptyset(&set);
  sigaddset(&set, sig);
  struct timespec zero = {};
  Drained d;
  siginfo_t info;
  while (sigtimedwait(&set, &info, &zero) == sig) {
    if (info.si_code == SI_QUEUE && info.si_value.sival_int == d.queued) {
      d.queued++;
    } else if (info.si_code == SI_USER && info.si_pid == 0) {
      d.user++;
    }
    d.n++;
  }
  EXPECT_EQ(errno, EAGAIN);
  return d;
}

// Linux queues as many realtime signals as RLIMIT_SIGPENDING allows the user
// queued, in all of its processes together.
TEST(RtSignalQueueTest, QueuesUpToRlimitSigpending) {
  constexpr int kLimit = 100;
  auto limit = ASSERT_NO_ERRNO_AND_VALUE(ScopedQueueLimit(kLimit));
  // The second round finds the signals of the first dequeued, so no longer
  // counted.
  for (int round = 0; round < 2; round++) {
    int n = Fill(getpid(), 0, SIGRTMIN, 2 * kLimit);
    EXPECT_GE(n, kLimit - kQueueSlack);
    EXPECT_LE(n, kLimit + kQueueSlack);
    // kill(2) still sends the signal, which is pending.
    EXPECT_THAT(kill(getpid(), SIGRTMIN), SyscallSucceeds());
    Drained d = Drain(SIGRTMIN);
    EXPECT_EQ(d.n, n);
    EXPECT_EQ(d.queued, n);
  }
}

// Past RLIMIT_SIGPENDING, Linux refuses a realtime signal sent with other
// information than kill(2)'s, and sends the others without their information.
TEST(RtSignalQueueTest, SendsPastRlimitSigpendingWithoutInformation) {
  auto limit = ASSERT_NO_ERRNO_AND_VALUE(ScopedQueueLimit(10));
  int n = Fill(getpid(), 0, SIGRTMIN, 100);
  ASSERT_GT(n, 0);
  ASSERT_LT(n, 100);

  EXPECT_THAT(kill(getpid(), SIGRTMIN + 1), SyscallSucceeds());
  EXPECT_THAT(kill(getpid(), SIGRTMIN + 1), SyscallSucceeds());
  EXPECT_THAT(Queue(getpid(), 0, SIGRTMIN + 1, 0),
              SyscallFailsWithErrno(EAGAIN));
  EXPECT_THAT(syscall(SYS_tgkill, getpid(), syscall(SYS_gettid), SIGRTMIN + 2),
              SyscallFailsWithErrno(EAGAIN));
  EXPECT_THAT(Queue(getpid(), 0, SIGUSR2, 0), SyscallSucceeds());

  // The two kill(2)s sent one signal.
  Drained d = Drain(SIGRTMIN + 1);
  EXPECT_EQ(d.n, 1);
  EXPECT_EQ(d.user, 1);
  EXPECT_EQ(Drain(SIGRTMIN + 2).n, 0);
  d = Drain(SIGUSR2);
  EXPECT_EQ(d.n, 1);
  EXPECT_EQ(d.user, 1);
  d = Drain(SIGRTMIN);
  EXPECT_EQ(d.n, n);
  EXPECT_EQ(d.queued, n);
}

// The signals queued to a process stop counting against RLIMIT_SIGPENDING when
// it is reaped.
TEST(RtSignalQueueTest, ReapingReleasesQueuedSignals) {
  constexpr int kLimit = 40;
  auto limit = ASSERT_NO_ERRNO_AND_VALUE(ScopedQueueLimit(kLimit));
  int fds[2];
  ASSERT_THAT(pipe(fds), SyscallSucceeds());
  pid_t child = fork();
  if (child == 0) {
    // SIGRTMIN is blocked, as in the parent. Exit with the signals queued.
    TEST_PCHECK(close(fds[1]) == 0);
    char c;
    TEST_PCHECK(read(fds[0], &c, 1) == 1);
    _exit(0);
  }
  ASSERT_THAT(child, SyscallSucceeds());
  ASSERT_THAT(close(fds[0]), SyscallSucceeds());

  // Queue to the child's thread group, then to its thread.
  int n = Fill(child, 0, SIGRTMIN, kLimit / 2);
  n += Fill(child, child, SIGRTMIN, 2 * kLimit);
  EXPECT_GE(n, kLimit - kQueueSlack);
  EXPECT_LE(n, kLimit + kQueueSlack);
  EXPECT_THAT(Queue(getpid(), 0, SIGRTMIN, 0), SyscallFailsWithErrno(EAGAIN));

  ASSERT_THAT(WriteFd(fds[1], "x", 1), SyscallSucceedsWithValue(1));
  ASSERT_THAT(close(fds[1]), SyscallSucceeds());
  int status;
  ASSERT_THAT(RetryEINTR(waitpid)(child, &status, 0),
              SyscallSucceedsWithValue(child));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0) << status;

  n = Fill(getpid(), 0, SIGRTMIN, 2 * kLimit);
  EXPECT_GE(n, kLimit - kQueueSlack);
  EXPECT_LE(n, kLimit + kQueueSlack);
  EXPECT_EQ(Drain(SIGRTMIN).n, n);
}

}  // namespace

}  // namespace testing
}  // namespace gvisor

int main(int argc, char** argv) {
  // These tests depend on delivering SIGUSR1/2 to the main thread (so they can
  // synchronously check has_saved_info). Block these so that any other threads
  // created by TestInit will also have them blocked. The tests of queued
  // signals keep the realtime signals they queue pending.
  sigset_t set;
  sigemptyset(&set);
  sigaddset(&set, SIGUSR1);
  sigaddset(&set, SIGUSR2);
  for (int sig = SIGRTMIN; sig <= SIGRTMIN + 2; sig++) {
    sigaddset(&set, sig);
  }
  TEST_PCHECK(sigprocmask(SIG_BLOCK, &set, nullptr) == 0);

  gvisor::testing::TestInit(&argc, &argv);
  return gvisor::testing::RunAllTests();
}
