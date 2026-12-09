/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 */

#include <fcntl.h>
#include <linux/capability.h>
#include <linux/kcmp.h>
#include <sched.h>
#include <sys/epoll.h>
#include <sys/ipc.h>
#include <sys/sem.h>
#include <sys/syscall.h>
#include <sys/wait.h>
#include <unistd.h>

#include <atomic>
#include <climits>

#include "gtest/gtest.h"
#include "absl/synchronization/notification.h"
#include "test/util/capability_util.h"
#include "test/util/epoll_util.h"
#include "test/util/file_descriptor.h"
#include "test/util/posix_error.h"
#include "test/util/test_util.h"
#include "test/util/thread_util.h"

namespace gvisor {
namespace testing {

namespace {

int Kcmp(pid_t pid1, pid_t pid2, int type, unsigned long idx1,
         unsigned long idx2) {
  return syscall(SYS_kcmp, pid1, pid2, type, idx1, idx2);
}

// Expects kcmp(2) to say that two objects differ: 1 or 2, which order them,
// or 3, which does not.
void ExpectDiffer(pid_t pid1, pid_t pid2, int type, unsigned long idx1,
                  unsigned long idx2) {
  const int ret = Kcmp(pid1, pid2, type, idx1, idx2);
  ASSERT_THAT(ret, SyscallSucceeds());
  EXPECT_GE(ret, 1);
  EXPECT_LE(ret, 3);
  // The comparison the other way round agrees.
  const int rev = Kcmp(pid2, pid1, type, idx2, idx1);
  EXPECT_EQ(rev, ret == 3 ? 3 : 3 - ret);
}

// A child process that waits, holding a file of its own open, until it is
// released.
class WaitingChild {
 public:
  WaitingChild() {
    int ready[2], release[2];
    TEST_PCHECK(pipe(ready) == 0);
    TEST_PCHECK(pipe(release) == 0);
    pid_ = fork();
    if (pid_ == 0) {
      close(ready[0]);
      close(release[1]);
      int fd = open("/dev/null", O_RDONLY);
      TEST_PCHECK(fd >= 0);
      TEST_PCHECK(write(ready[1], &fd, sizeof(fd)) == sizeof(fd));
      char c;
      TEST_PCHECK(read(release[0], &c, 1) == 0);
      _exit(0);
    }
    TEST_PCHECK(pid_ > 0);
    close(ready[1]);
    close(release[0]);
    release_ = release[1];
    TEST_PCHECK(ReadFd(ready[0], &own_fd_, sizeof(own_fd_)) ==
                sizeof(own_fd_));
    close(ready[0]);
  }

  ~WaitingChild() {
    close(release_);
    int status;
    TEST_PCHECK(RetryEINTR(waitpid)(pid_, &status, 0) == pid_);
  }

  pid_t pid() const { return pid_; }
  int own_fd() const { return own_fd_; }

 private:
  pid_t pid_;
  int release_;
  int own_fd_;
};

TEST(KcmpTest, File) {
  const pid_t pid = getpid();
  const FileDescriptor fd = ASSERT_NO_ERRNO_AND_VALUE(Open("/dev/null", O_RDONLY));
  const FileDescriptor dup = ASSERT_NO_ERRNO_AND_VALUE(fd.Dup());
  const FileDescriptor other =
      ASSERT_NO_ERRNO_AND_VALUE(Open("/dev/null", O_RDONLY));

  EXPECT_THAT(Kcmp(pid, pid, KCMP_FILE, fd.get(), fd.get()),
              SyscallSucceedsWithValue(0));
  EXPECT_THAT(Kcmp(pid, pid, KCMP_FILE, fd.get(), dup.get()),
              SyscallSucceedsWithValue(0));
  ExpectDiffer(pid, pid, KCMP_FILE, fd.get(), other.get());
}

TEST(KcmpTest, FileNotOpen) {
  const pid_t pid = getpid();
  const FileDescriptor fd = ASSERT_NO_ERRNO_AND_VALUE(Open("/dev/null", O_RDONLY));
  int closed;
  {
    const FileDescriptor gone =
        ASSERT_NO_ERRNO_AND_VALUE(Open("/dev/null", O_RDONLY));
    closed = gone.get();
  }
  EXPECT_THAT(Kcmp(pid, pid, KCMP_FILE, fd.get(), closed),
              SyscallFailsWithErrno(EBADF));
  EXPECT_THAT(Kcmp(pid, pid, KCMP_FILE, closed, fd.get()),
              SyscallFailsWithErrno(EBADF));
  EXPECT_THAT(Kcmp(pid, pid, KCMP_FILE, fd.get(), 1UL << 31),
              SyscallFailsWithErrno(EBADF));
  // Only an index's low 32 bits count.
  EXPECT_THAT(Kcmp(pid, pid, KCMP_FILE, fd.get(), (1UL << 40) | fd.get()),
              SyscallSucceedsWithValue(0));
}

// A child shares the files it inherits, but not those it opens, nor its
// address space, file table, filesystem context or signal handlers.
TEST(KcmpTest, Child) {
  const pid_t pid = getpid();
  const FileDescriptor fd = ASSERT_NO_ERRNO_AND_VALUE(Open("/dev/null", O_RDONLY));
  WaitingChild child;

  EXPECT_THAT(Kcmp(pid, child.pid(), KCMP_FILE, fd.get(), fd.get()),
              SyscallSucceedsWithValue(0));
  ExpectDiffer(pid, child.pid(), KCMP_FILE, fd.get(), child.own_fd());
  ExpectDiffer(pid, child.pid(), KCMP_VM, 0, 0);
  ExpectDiffer(pid, child.pid(), KCMP_FILES, 0, 0);
  ExpectDiffer(pid, child.pid(), KCMP_FS, 0, 0);
  ExpectDiffer(pid, child.pid(), KCMP_SIGHAND, 0, 0);
}

// The threads of a process share all of these.
TEST(KcmpTest, Thread) {
  std::atomic<pid_t> tid = 0;
  absl::Notification done;
  ScopedThread thread([&] {
    tid = gettid();
    done.WaitForNotification();
  });
  while (tid == 0) {
    sched_yield();
  }
  const pid_t pid = getpid();
  for (int type : {KCMP_VM, KCMP_FILES, KCMP_FS, KCMP_SIGHAND, KCMP_SYSVSEM}) {
    EXPECT_THAT(Kcmp(pid, tid, type, 0, 0), SyscallSucceedsWithValue(0))
        << "type " << type;
  }
  done.Notify();
}

// A task has an I/O context and a System V semaphore undo list only once it
// needs one, and two tasks that have none compare equal: two children that
// have not needed them, unlike their address spaces.
TEST(KcmpTest, ObjectsNeitherTaskHas) {
  WaitingChild child1;
  WaitingChild child2;
  EXPECT_THAT(Kcmp(child1.pid(), child2.pid(), KCMP_IO, 0, 0),
              SyscallSucceedsWithValue(0));
  EXPECT_THAT(Kcmp(child1.pid(), child2.pid(), KCMP_SYSVSEM, 0, 0),
              SyscallSucceedsWithValue(0));
  ExpectDiffer(child1.pid(), child2.pid(), KCMP_VM, 0, 0);
}

// Setting a task's I/O priority gives it an I/O context of its own.
TEST(KcmpTest, IOPriorityGivesIOContext) {
  WaitingChild child1;
  WaitingChild child2;
  constexpr int kIOPrioWhoProcess = 1;
  constexpr int kIOPrioBestEffort4 = (2 << 13) | 4;
  ASSERT_THAT(syscall(SYS_ioprio_set, kIOPrioWhoProcess, child1.pid(),
                      kIOPrioBestEffort4),
              SyscallSucceeds());
  ExpectDiffer(child1.pid(), child2.pid(), KCMP_IO, 0, 0);
  EXPECT_THAT(Kcmp(child1.pid(), child1.pid(), KCMP_IO, 0, 0),
              SyscallSucceedsWithValue(0));
}

// A semop(2) with SEM_UNDO gives a task an undo list, which a child cloned
// with CLONE_SYSVSEM shares and a forked child does not.
TEST(KcmpTest, SemUndoGivesUndoList) {
  const int sem = semget(IPC_PRIVATE, 1, 0600 | IPC_CREAT);
  ASSERT_THAT(sem, SyscallSucceeds());
  const pid_t pid = fork();
  if (pid == 0) {
    // A forked process has no undo list, as its own forked child has none.
    {
      WaitingChild child;
      TEST_CHECK(Kcmp(getpid(), child.pid(), KCMP_SYSVSEM, 0, 0) == 0);
    }
    struct sembuf op = {0, 1, SEM_UNDO};
    TEST_PCHECK(semop(sem, &op, 1) == 0);
    {
      WaitingChild child;
      const int ret = Kcmp(getpid(), child.pid(), KCMP_SYSVSEM, 0, 0);
      TEST_CHECK(ret >= 1 && ret <= 3);
    }
    int release[2];
    TEST_PCHECK(pipe(release) == 0);
    const pid_t sharer =
        syscall(SYS_clone, CLONE_SYSVSEM | SIGCHLD, 0, 0, 0, 0);
    if (sharer == 0) {
      close(release[1]);
      char c;
      TEST_PCHECK(read(release[0], &c, 1) == 0);
      _exit(0);
    }
    TEST_PCHECK(sharer > 0);
    close(release[0]);
    TEST_CHECK(Kcmp(getpid(), sharer, KCMP_SYSVSEM, 0, 0) == 0);
    close(release[1]);
    int status;
    TEST_PCHECK(RetryEINTR(waitpid)(sharer, &status, 0) == sharer);
    TEST_CHECK(WIFEXITED(status) && WEXITSTATUS(status) == 0);
    _exit(0);
  }
  ASSERT_THAT(pid, SyscallSucceeds());
  int status;
  ASSERT_THAT(RetryEINTR(waitpid)(pid, &status, 0),
              SyscallSucceedsWithValue(pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0)
      << " status " << status;
  EXPECT_THAT(semctl(sem, 0, IPC_RMID), SyscallSucceeds());
}

TEST(KcmpTest, SameTask) {
  const pid_t pid = getpid();
  for (int type : {KCMP_VM, KCMP_FILES, KCMP_FS, KCMP_SIGHAND, KCMP_IO,
                   KCMP_SYSVSEM}) {
    EXPECT_THAT(Kcmp(pid, pid, type, 0, 0), SyscallSucceedsWithValue(0))
        << "type " << type;
  }
}

TEST(KcmpTest, EpollTarget) {
  const pid_t pid = getpid();
  const FileDescriptor ep = ASSERT_NO_ERRNO_AND_VALUE(NewEpollFD());
  const FileDescriptor fd = ASSERT_NO_ERRNO_AND_VALUE(Open("/dev/null", O_RDONLY));
  const FileDescriptor other =
      ASSERT_NO_ERRNO_AND_VALUE(Open("/dev/null", O_RDONLY));
  int p[2];
  ASSERT_THAT(pipe(p), SyscallSucceeds());
  const FileDescriptor rfd(p[0]);
  const FileDescriptor wfd(p[1]);
  ASSERT_NO_ERRNO(RegisterEpollFD(ep.get(), rfd.get(), EPOLLIN, 0));

  struct kcmp_epoll_slot slot = {};
  slot.efd = ep.get();
  slot.tfd = rfd.get();
  slot.toff = 0;
  const auto slot_addr = reinterpret_cast<unsigned long>(&slot);
  EXPECT_THAT(Kcmp(pid, pid, KCMP_EPOLL_TFD, rfd.get(), slot_addr),
              SyscallSucceedsWithValue(0));
  ExpectDiffer(pid, pid, KCMP_FILE, other.get(), rfd.get());
  const int ret = Kcmp(pid, pid, KCMP_EPOLL_TFD, other.get(), slot_addr);
  EXPECT_THAT(ret, SyscallSucceeds());
  EXPECT_NE(ret, 0);

  // No second target under the number, nor any under another.
  slot.toff = 1;
  EXPECT_THAT(Kcmp(pid, pid, KCMP_EPOLL_TFD, rfd.get(), slot_addr),
              SyscallFailsWithErrno(ENOENT));
  slot.toff = 0;
  slot.tfd = wfd.get();
  EXPECT_THAT(Kcmp(pid, pid, KCMP_EPOLL_TFD, rfd.get(), slot_addr),
              SyscallFailsWithErrno(ENOENT));

  // efd must be an epoll file that is open, and the slot readable.
  slot.tfd = rfd.get();
  slot.efd = fd.get();
  EXPECT_THAT(Kcmp(pid, pid, KCMP_EPOLL_TFD, rfd.get(), slot_addr),
              SyscallFailsWithErrno(EINVAL));
  slot.efd = INT_MAX;
  EXPECT_THAT(Kcmp(pid, pid, KCMP_EPOLL_TFD, rfd.get(), slot_addr),
              SyscallFailsWithErrno(EBADF));
  EXPECT_THAT(Kcmp(pid, pid, KCMP_EPOLL_TFD, rfd.get(), 8),
              SyscallFailsWithErrno(EFAULT));
}

TEST(KcmpTest, Errors) {
  const pid_t pid = getpid();
  EXPECT_THAT(Kcmp(pid, INT_MAX, KCMP_VM, 0, 0), SyscallFailsWithErrno(ESRCH));
  EXPECT_THAT(Kcmp(INT_MAX, pid, KCMP_VM, 0, 0), SyscallFailsWithErrno(ESRCH));
  EXPECT_THAT(Kcmp(pid, pid, 100, 0, 0), SyscallFailsWithErrno(EINVAL));
}

// The caller needs the access to both tasks that reading their state through
// ptrace(2) would need.
TEST(KcmpTest, NeedsAccess) {
  SKIP_IF(!ASSERT_NO_ERRNO_AND_VALUE(HaveCapability(CAP_SETUID)));
  WaitingChild child;
  const pid_t parent = getpid();
  const pid_t pid = fork();
  if (pid == 0) {
    // Give up root, and with it the right to inspect child and parent.
    TEST_PCHECK(setresgid(65534, 65534, 65534) == 0);
    TEST_PCHECK(setresuid(65534, 65534, 65534) == 0);
    TEST_PCHECK(Kcmp(child.pid(), parent, KCMP_VM, 0, 0) == -1);
    TEST_PCHECK(errno == EPERM);
    TEST_PCHECK(Kcmp(getpid(), getpid(), KCMP_VM, 0, 0) == 0);
    _exit(0);
  }
  ASSERT_THAT(pid, SyscallSucceeds());
  int status;
  ASSERT_THAT(RetryEINTR(waitpid)(pid, &status, 0), SyscallSucceedsWithValue(pid));
  EXPECT_TRUE(WIFEXITED(status) && WEXITSTATUS(status) == 0) << status;
}

}  // namespace

}  // namespace testing
}  // namespace gvisor
