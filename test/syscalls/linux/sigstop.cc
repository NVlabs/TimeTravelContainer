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

#include <linux/futex.h>
#include <poll.h>
#include <signal.h>
#include <stdlib.h>
#include <sys/select.h>
#include <sys/syscall.h>
#include <sys/time.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#include <algorithm>
#include <array>
#include <atomic>
#include <cerrno>
#include <cstdint>
#include <functional>
#include <memory>
#include <string>

#include "gmock/gmock.h"
#include "gtest/gtest.h"
#include "absl/flags/flag.h"
#include "absl/strings/str_cat.h"
#include "absl/time/clock.h"
#include "absl/time/time.h"
#include "test/util/cleanup.h"
#include "test/util/file_descriptor.h"
#include "test/util/fs_util.h"
#include "test/util/logging.h"
#include "test/util/multiprocess_util.h"
#include "test/util/posix_error.h"
#include "test/util/save_util.h"
#include "test/util/test_util.h"
#include "test/util/thread_util.h"

ABSL_FLAG(bool, sigstop_test_child, false,
          "If true, run the SigstopTest child workload.");

namespace gvisor {
namespace testing {

namespace {

constexpr absl::Duration kChildStartupDelay = absl::Seconds(5);
constexpr absl::Duration kChildMainThreadDelay = absl::Seconds(10);
constexpr absl::Duration kChildExtraThreadDelay = absl::Seconds(15);
constexpr absl::Duration kPostSIGSTOPDelay = absl::Seconds(20);

// Comparisons on absl::Duration aren't yet constexpr (2017-07-14), so we
// can't just use static_assert.
TEST(SigstopTest, TimesAreRelativelyConsistent) {
  EXPECT_LT(kChildStartupDelay, kChildMainThreadDelay)
      << "Child process will exit before the parent process attempts to stop "
         "it";
  EXPECT_LT(kChildMainThreadDelay, kChildExtraThreadDelay)
      << "Secondary thread in child process will exit before main thread, "
         "causing it to exit with the wrong code";
  EXPECT_LT(kChildExtraThreadDelay, kPostSIGSTOPDelay)
      << "Parent process stops waiting before child process may exit if "
         "improperly stopped, rendering the test ineffective";
}

// Exit codes communicated from the child workload to the parent test process.
constexpr int kChildMainThreadExitCode = 10;
constexpr int kChildExtraThreadExitCode = 11;

TEST(SigstopTest, Correctness) {
  pid_t child_pid = -1;
  int execve_errno = 0;
  auto cleanup = ASSERT_NO_ERRNO_AND_VALUE(
      ForkAndExec("/proc/self/exe", {"/proc/self/exe", "--sigstop_test_child"},
                  {}, nullptr, &child_pid, &execve_errno));

  ASSERT_GT(child_pid, 0);
  ASSERT_EQ(execve_errno, 0);

  // Wait for the child subprocess to start the second thread before stopping
  // it.
  absl::SleepFor(kChildStartupDelay);
  ASSERT_THAT(kill(child_pid, SIGSTOP), SyscallSucceeds());
  int status;
  EXPECT_THAT(RetryEINTR(waitpid)(child_pid, &status, WUNTRACED),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFSTOPPED(status));
  EXPECT_EQ(SIGSTOP, WSTOPSIG(status));

  // Sleep for longer than either of the sleeps in the child subprocess,
  // expecting the child to stay alive because it's stopped.
  absl::SleepFor(kPostSIGSTOPDelay);
  ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, WNOHANG),
              SyscallSucceedsWithValue(0));

  // Resume the child.
  ASSERT_THAT(kill(child_pid, SIGCONT), SyscallSucceeds());

  EXPECT_THAT(RetryEINTR(waitpid)(child_pid, &status, WCONTINUED),
              SyscallSucceedsWithValue(child_pid));
  EXPECT_TRUE(WIFCONTINUED(status));

  // Expect it to die.
  ASSERT_THAT(RetryEINTR(waitpid)(child_pid, &status, 0), SyscallSucceeds());
  ASSERT_TRUE(WIFEXITED(status));
  ASSERT_EQ(WEXITSTATUS(status), kChildMainThreadExitCode);
}

TEST(SigstopTest, WaitidCorrectness) {
  pid_t child_pid = -1;
  int execve_errno = 0;

  auto cleanup = ASSERT_NO_ERRNO_AND_VALUE(
      ForkAndExec("/proc/self/exe", {"/proc/self/exe", "--sigstop_test_child"},
                  {}, nullptr, &child_pid, &execve_errno));

  ASSERT_GT(child_pid, 0);
  ASSERT_EQ(execve_errno, 0);
  absl::SleepFor(kChildStartupDelay);

  ASSERT_THAT(kill(child_pid, SIGSTOP), SyscallSucceeds());

  siginfo_t info = {};
  EXPECT_THAT(RetryEINTR(waitid)(P_PID, child_pid, &info, WSTOPPED),
              SyscallSucceedsWithValue(0));

  EXPECT_EQ(info.si_signo, SIGCHLD);
  EXPECT_EQ(info.si_code, CLD_STOPPED);
  EXPECT_EQ(info.si_status, SIGSTOP);
  EXPECT_EQ(info.si_pid, child_pid);

  ASSERT_THAT(kill(child_pid, SIGCONT), SyscallSucceeds());
  EXPECT_THAT(RetryEINTR(waitid)(P_PID, child_pid, &info, WCONTINUED),
              SyscallSucceedsWithValue(0));
  EXPECT_EQ(info.si_code, CLD_CONTINUED);

  ASSERT_THAT(kill(child_pid, SIGKILL), SyscallSucceeds());
  EXPECT_THAT(RetryEINTR(waitid)(P_PID, child_pid, &info, WEXITED),
              SyscallSucceedsWithValue(0));
  EXPECT_EQ(info.si_code, CLD_KILLED);
}

TEST(SigstopTest, SIGCONTAbortsSIGSTOP) {
  DisableSave ds;  // Forks a lot across many threads.
  constexpr size_t kIterCount = 10;
  std::array<std::unique_ptr<ScopedThread>, 100> threads;
  std::atomic<bool> failed{false};

  // The race takes a while to manifest, hence we use many threads.
  for (size_t i = 0; i < threads.size(); ++i) {
    threads[i] = std::make_unique<ScopedThread>([&failed] {
      for (size_t j = 0; j < kIterCount; ++j) {
        if (failed.load(std::memory_order_relaxed)) {
          return;
        }

        int pid = fork();
        ASSERT_GE(pid, 0);
        if (pid == 0) {
          // Child just sits and waits for signals.
          // pause() is async-signal-safe and blocks until any signal arrives.
          while (true) pause();
        }

        ASSERT_THAT(kill(pid, SIGSTOP), SyscallSucceeds());
        ASSERT_THAT(kill(pid, SIGCONT), SyscallSucceeds());

        // Fire a SIGTERM:
        // - If the child is STOPPED, SIGTERM is queued.
        // - If the child is RUNNING, it dies.
        // Either way the waitpid below should not hang.
        ASSERT_THAT(kill(pid, SIGTERM), SyscallSucceeds());

        int status;
        EXPECT_THAT(RetryEINTR(waitpid)(pid, &status, WSTOPPED),
                    SyscallSucceeds());
        if (WIFSTOPPED(status)) {
          failed.store(true, std::memory_order_relaxed);
          // Clean up: kill and reap the stuck child.
          kill(pid, SIGKILL);
          RetryEINTR(waitpid)(pid, &status, 0);
          break;  // Test failed, don't continue this thread.
        } else {
          EXPECT_TRUE(WIFSIGNALED(status));
          EXPECT_EQ(WTERMSIG(status), SIGTERM);
        }
      }
    });
  }

  for (const auto& t : threads) {
    t->Join();
  }
  EXPECT_FALSE(failed.load(std::memory_order_relaxed));
}

// Like base:SleepFor, but tries to avoid counting time spent stopped due to a
// stop signal toward the sleep.
//
// This is required due to an inconsistency in how nanosleep(2) and stop signals
// interact on Linux. When nanosleep is interrupted, it writes the remaining
// time back to its second timespec argument, so that if nanosleep is
// interrupted by a signal handler then userspace can immediately call nanosleep
// again with that timespec. However, if nanosleep is automatically restarted
// (because it's interrupted by a signal that is not delivered to a handler,
// such as a stop signal), it's restarted based on the timer's former *absolute*
// expiration time (via ERESTART_RESTARTBLOCK => SYS_restart_syscall =>
// hrtimer_nanosleep_restart). This means that time spent stopped is effectively
// counted as time spent sleeping, resulting in less time spent sleeping than
// expected.
//
// Dividing the sleep into multiple smaller sleeps limits the impact of this
// effect to the length of each sleep during which a stop occurs; for example,
// if a sleeping process is only stopped once, SleepIgnoreStopped can
// under-sleep by at most 100ms.
void SleepIgnoreStopped(absl::Duration d) {
  absl::Duration const max_sleep = absl::Milliseconds(100);
  while (d > absl::ZeroDuration()) {
    absl::Duration to_sleep = std::min(d, max_sleep);
    absl::SleepFor(to_sleep);
    d -= to_sleep;
  }
}

TEST(SigstopTest, RestartSyscall) {
  pid_t pid;
  constexpr absl::Duration kStopDelay = absl::Seconds(5);
  constexpr absl::Duration kStartupDelay = absl::Seconds(5);
  constexpr int64_t kSleepDelay = 15;
  constexpr int64_t kErrorDelay = 3;

  const DisableSave ds;  // Timing-related.

  pid = fork();
  if (pid == 0) {
    struct timespec ts = {.tv_sec = kSleepDelay};
    struct timespec start, finish;
    TEST_CHECK(clock_gettime(CLOCK_MONOTONIC, &start) == 0);
    TEST_CHECK(nanosleep(&ts, nullptr) == 0);
    TEST_CHECK(clock_gettime(CLOCK_MONOTONIC, &finish) == 0);
    // Check that time spent stopped is counted as time spent sleeping.
    TEST_CHECK(finish.tv_sec - start.tv_sec >= kSleepDelay);
    TEST_CHECK(finish.tv_sec - start.tv_sec < kSleepDelay + kErrorDelay);
    _exit(kChildMainThreadExitCode);
  }
  ASSERT_THAT(pid, SyscallSucceeds());

  // Wait for the child subprocess to start sleeping before stopping it.
  absl::SleepFor(kStartupDelay);
  ASSERT_THAT(kill(pid, SIGSTOP), SyscallSucceeds());
  int status;
  EXPECT_THAT(RetryEINTR(waitpid)(pid, &status, WUNTRACED),
              SyscallSucceedsWithValue(pid));
  EXPECT_TRUE(WIFSTOPPED(status));
  EXPECT_EQ(SIGSTOP, WSTOPSIG(status));

  // Sleep for shorter than the sleep in the child subprocess.
  absl::SleepFor(kStopDelay);
  ASSERT_THAT(RetryEINTR(waitpid)(pid, &status, WNOHANG),
              SyscallSucceedsWithValue(0));

  // Resume the child.
  ASSERT_THAT(kill(pid, SIGCONT), SyscallSucceeds());

  EXPECT_THAT(RetryEINTR(waitpid)(pid, &status, WCONTINUED),
              SyscallSucceedsWithValue(pid));
  EXPECT_TRUE(WIFCONTINUED(status));

  // Expect it to die.
  ASSERT_THAT(RetryEINTR(waitpid)(pid, &status, 0), SyscallSucceeds());
  ASSERT_TRUE(WIFEXITED(status));
  ASSERT_EQ(WEXITSTATUS(status), kChildMainThreadExitCode);
}

// A wait that a stop interrupts: the child process of RunStoppedWait waits
// with a timeout of kStoppedWaitTimeout, and is stopped with SIGSTOP once it
// has waited for kStoppedWaitStopAfter, for kStoppedWaitStopFor.
constexpr absl::Duration kStoppedWaitTimeout = absl::Seconds(2);
constexpr absl::Duration kStoppedWaitStopAfter = absl::Milliseconds(300);
constexpr absl::Duration kStoppedWaitStopFor = absl::Milliseconds(1500);

// A stopped wait whose timeout the time spent stopped counts toward ends at
// its timeout. One whose timeout it does not ends at least kStoppedWaitLate,
// half of kStoppedWaitStopFor, after its timeout.
constexpr absl::Duration kStoppedWaitLate = absl::Milliseconds(750);

// kStoppedWaitEarly is how much earlier than its timeout a wait may seem to
// end, as the waiting process measures it.
constexpr absl::Duration kStoppedWaitEarly = absl::Milliseconds(50);

// WaitUntilSleeping waits until process pid sleeps, as it does in a wait.
void WaitUntilSleeping(pid_t pid) {
  const std::string path = absl::StrCat("/proc/", pid, "/stat");
  for (int i = 0; i < 1000; i++) {
    const std::string stat = ASSERT_NO_ERRNO_AND_VALUE(GetContents(path));
    // The state follows the command name, which is in parentheses.
    const size_t end = stat.rfind(')');
    ASSERT_NE(end, std::string::npos);
    ASSERT_GT(stat.size(), end + 2);
    if (stat[end + 2] == 'S') {
      return;
    }
    absl::SleepFor(absl::Milliseconds(10));
  }
  FAIL() << "process " << pid << " did not sleep";
}

// RunStoppedWait runs wait, which waits with a timeout of kStoppedWaitTimeout
// and returns true if the wait timed out as it should, in a child process
// that it stops during the wait (see kStoppedWaitStopAfter), and sets elapsed
// to how long the wait took.
void RunStoppedWait(const std::function<bool()>& wait,
                    absl::Duration* elapsed) {
  int pipe_fds[2];
  ASSERT_THAT(pipe(pipe_fds), SyscallSucceeds());
  FileDescriptor rfd(pipe_fds[0]);
  FileDescriptor wfd(pipe_fds[1]);

  const pid_t pid = fork();
  if (pid == 0) {
    // Tell the parent that the wait starts, then how long it took, or -1 if
    // it did not time out.
    struct timespec start, finish;
    TEST_PCHECK(clock_gettime(CLOCK_MONOTONIC, &start) == 0);
    const char c = 0;
    TEST_PCHECK(WriteFd(wfd.get(), &c, 1) == 1);
    const bool timed_out = wait();
    TEST_PCHECK(clock_gettime(CLOCK_MONOTONIC, &finish) == 0);
    int64_t ns = -1;
    if (timed_out) {
      ns = absl::ToInt64Nanoseconds(absl::DurationFromTimespec(finish) -
                                    absl::DurationFromTimespec(start));
    }
    TEST_PCHECK(WriteFd(wfd.get(), &ns, sizeof(ns)) == sizeof(ns));
    _exit(0);
  }
  ASSERT_THAT(pid, SyscallSucceeds());
  Cleanup kill_child([pid] {
    kill(pid, SIGKILL);
    waitpid(pid, nullptr, 0);
  });
  wfd.reset();

  char c;
  ASSERT_THAT(ReadFd(rfd.get(), &c, 1), SyscallSucceedsWithValue(1));
  ASSERT_NO_FATAL_FAILURE(WaitUntilSleeping(pid));
  absl::SleepFor(kStoppedWaitStopAfter);
  ASSERT_THAT(kill(pid, SIGSTOP), SyscallSucceeds());
  int status;
  ASSERT_THAT(RetryEINTR(waitpid)(pid, &status, WUNTRACED),
              SyscallSucceedsWithValue(pid));
  ASSERT_TRUE(WIFSTOPPED(status)) << status;
  absl::SleepFor(kStoppedWaitStopFor);
  ASSERT_THAT(kill(pid, SIGCONT), SyscallSucceeds());

  int64_t ns;
  ASSERT_THAT(ReadFd(rfd.get(), &ns, sizeof(ns)),
              SyscallSucceedsWithValue(sizeof(ns)));
  ASSERT_THAT(RetryEINTR(waitpid)(pid, &status, 0),
              SyscallSucceedsWithValue(pid));
  kill_child.Release();
  ASSERT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0) << status;
  ASSERT_GE(ns, 0) << "the wait did not time out";
  *elapsed = absl::Nanoseconds(ns);
}

// Linux restarts a poll(2) that a stop interrupts until the deadline that its
// timeout set (see do_restart_poll()), so the time spent stopped counts toward
// the timeout.
TEST(SigstopTest, PollRestartKeepsDeadline) {
#ifdef SYS_poll
  const DisableSave ds;  // Timing-related.
  absl::Duration elapsed;
  ASSERT_NO_FATAL_FAILURE(RunStoppedWait(
      [] {
        struct pollfd pfd = {};
        return syscall(SYS_poll, &pfd, 0,
                       absl::ToInt64Milliseconds(kStoppedWaitTimeout)) == 0;
      },
      &elapsed));
  EXPECT_GE(elapsed, kStoppedWaitTimeout - kStoppedWaitEarly);
  EXPECT_LT(elapsed, kStoppedWaitTimeout + kStoppedWaitLate);
#else
  GTEST_SKIP() << "no poll(2) on this architecture";
#endif
}

// So does a FUTEX_WAIT with a timeout (see futex_wait_restart()).
TEST(SigstopTest, FutexWaitRestartKeepsDeadline) {
  const DisableSave ds;  // Timing-related.
  absl::Duration elapsed;
  ASSERT_NO_FATAL_FAILURE(RunStoppedWait(
      [] {
        uint32_t word = 0;
        const struct timespec ts = absl::ToTimespec(kStoppedWaitTimeout);
        return syscall(SYS_futex, &word, FUTEX_WAIT_PRIVATE, 0, &ts, nullptr,
                       0) == -1 &&
               errno == ETIMEDOUT;
      },
      &elapsed));
  EXPECT_GE(elapsed, kStoppedWaitTimeout - kStoppedWaitEarly);
  EXPECT_LT(elapsed, kStoppedWaitTimeout + kStoppedWaitLate);
}

// Linux restarts a select(2), pselect6(2) or ppoll(2) that a stop interrupts
// with the time that remained when it stopped, which it copies out (see
// poll_select_finish()), so the time spent stopped does not count toward the
// timeout. gVisor keeps the deadline instead, as for the waits above: it does
// not tell a stop from a pause of the sandbox, such as one for a checkpoint,
// which must not make a wait late.
void ExpectStoppedSelectTimesOut(absl::Duration elapsed) {
  EXPECT_GE(elapsed, kStoppedWaitTimeout - kStoppedWaitEarly);
  if (IsRunningOnGvisor()) {
    EXPECT_LT(elapsed, kStoppedWaitTimeout + kStoppedWaitLate);
  } else {
    EXPECT_GE(elapsed, kStoppedWaitTimeout + kStoppedWaitLate);
  }
}

TEST(SigstopTest, SelectRestartTimesOut) {
#ifdef SYS_select
  const DisableSave ds;  // Timing-related.
  absl::Duration elapsed;
  ASSERT_NO_FATAL_FAILURE(RunStoppedWait(
      [] {
        struct timeval tv = absl::ToTimeval(kStoppedWaitTimeout);
        return syscall(SYS_select, 0, nullptr, nullptr, nullptr, &tv) == 0 &&
               tv.tv_sec == 0 && tv.tv_usec == 0;
      },
      &elapsed));
  ExpectStoppedSelectTimesOut(elapsed);
#else
  GTEST_SKIP() << "no select(2) on this architecture";
#endif
}

// The kernel's signal set, which pselect6(2) and ppoll(2) take with its size.
constexpr size_t kKernelSigsetSize = sizeof(uint64_t);

TEST(SigstopTest, PselectRestartTimesOut) {
  const DisableSave ds;  // Timing-related.
  absl::Duration elapsed;
  ASSERT_NO_FATAL_FAILURE(RunStoppedWait(
      [] {
        struct timespec ts = absl::ToTimespec(kStoppedWaitTimeout);
        sigset_t mask;
        sigemptyset(&mask);
        const struct {
          const sigset_t* mask;
          size_t size;
        } mask_arg = {&mask, kKernelSigsetSize};
        return syscall(SYS_pselect6, 0, nullptr, nullptr, nullptr, &ts,
                       &mask_arg) == 0 &&
               ts.tv_sec == 0 && ts.tv_nsec == 0;
      },
      &elapsed));
  ExpectStoppedSelectTimesOut(elapsed);
}

TEST(SigstopTest, PpollRestartTimesOut) {
  const DisableSave ds;  // Timing-related.
  absl::Duration elapsed;
  ASSERT_NO_FATAL_FAILURE(RunStoppedWait(
      [] {
        struct timespec ts = absl::ToTimespec(kStoppedWaitTimeout);
        sigset_t mask;
        sigemptyset(&mask);
        struct pollfd pfd = {};
        return syscall(SYS_ppoll, &pfd, 0, &ts, &mask, kKernelSigsetSize) ==
                   0 &&
               ts.tv_sec == 0 && ts.tv_nsec == 0;
      },
      &elapsed));
  ExpectStoppedSelectTimesOut(elapsed);
}

void RunChild() {
  // Start another thread that attempts to call exit_group with a different
  // error code, in order to verify that SIGSTOP stops this thread as well.
  ScopedThread t([] {
    SleepIgnoreStopped(kChildExtraThreadDelay);
    exit(kChildExtraThreadExitCode);
  });
  SleepIgnoreStopped(kChildMainThreadDelay);
  exit(kChildMainThreadExitCode);
}

}  // namespace

}  // namespace testing
}  // namespace gvisor

int main(int argc, char** argv) {
  gvisor::testing::TestInit(&argc, &argv);

  if (absl::GetFlag(FLAGS_sigstop_test_child)) {
    gvisor::testing::RunChild();
    return 1;
  }

  return gvisor::testing::RunAllTests();
}
