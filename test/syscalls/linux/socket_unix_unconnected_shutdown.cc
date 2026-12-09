/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 */

// shutdown(2) of Unix sockets that are not connected: unbound, bound and
// listening stream and seqpacket sockets, and unbound and bound datagram
// sockets. Linux's unix_shutdown() records the shutdown in any state; on a
// listener, SHUT_RD refuses connections and fails accept(2) once no
// connection is left to accept, which servers use to end the accept calls
// blocked on it, and on a datagram socket it ends the receives blocked on it
// and fails sends into it.

#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <signal.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <sys/wait.h>
#include <unistd.h>

#include <cstddef>
#include <cstdio>
#include <cstring>
#include <vector>

#include "gtest/gtest.h"
#include "absl/time/clock.h"
#include "absl/time/time.h"
#include "test/util/file_descriptor.h"
#include "test/util/posix_error.h"
#include "test/util/socket_util.h"
#include "test/util/test_util.h"

namespace gvisor {
namespace testing {

namespace {

constexpr short kAllEvents = POLLIN | POLLOUT | POLLRDHUP | POLLPRI;

// The events ready on fd, of kAllEvents, without waiting.
short ReadyEvents(int fd) {
  struct pollfd pfd = {.fd = fd, .events = kAllEvents};
  if (poll(&pfd, 1, 0) < 0) {
    return -1;
  }
  return pfd.revents;
}

class UnconnectedShutdownTest : public ::testing::TestWithParam<int> {
 protected:
  void SetUp() override {
    addr_.sun_family = AF_UNIX;
    // An abstract address, unique to this test.
    snprintf(&addr_.sun_path[1], sizeof(addr_.sun_path) - 1,
             "unconnected_shutdown_%d_%p", getpid(), this);
    addr_len_ =
        offsetof(struct sockaddr_un, sun_path) + 1 + strlen(&addr_.sun_path[1]);
  }

  PosixErrorOr<FileDescriptor> NewSocket() {
    return Socket(AF_UNIX, GetParam(), 0);
  }

  PosixErrorOr<FileDescriptor> NewListener() {
    ASSIGN_OR_RETURN_ERRNO(FileDescriptor l, NewSocket());
    RETURN_ERROR_IF_SYSCALL_FAIL(
        bind(l.get(), AsSockAddr(&addr_), addr_len_));
    RETURN_ERROR_IF_SYSCALL_FAIL(listen(l.get(), 8));
    return l;
  }

  int Connect(int fd) { return connect(fd, AsSockAddr(&addr_), addr_len_); }

  struct sockaddr_un addr_ = {};
  socklen_t addr_len_;
};

TEST_P(UnconnectedShutdownTest, Succeeds) {
  for (int how : {SHUT_RD, SHUT_WR, SHUT_RDWR}) {
    FileDescriptor unbound = ASSERT_NO_ERRNO_AND_VALUE(NewSocket());
    EXPECT_THAT(shutdown(unbound.get(), how), SyscallSucceeds());
    FileDescriptor listener = ASSERT_NO_ERRNO_AND_VALUE(NewListener());
    EXPECT_THAT(shutdown(listener.get(), how), SyscallSucceeds());
  }
  FileDescriptor s = ASSERT_NO_ERRNO_AND_VALUE(NewSocket());
  EXPECT_THAT(shutdown(s.get(), 7), SyscallFailsWithErrno(EINVAL));
}

// A socket that is neither connected nor listening polls writable and hung
// up, and readable and read-hung-up once shut down for reading.
TEST_P(UnconnectedShutdownTest, PollUnconnected) {
  FileDescriptor s = ASSERT_NO_ERRNO_AND_VALUE(NewSocket());
  EXPECT_EQ(ReadyEvents(s.get()), POLLOUT | POLLHUP);
  ASSERT_THAT(shutdown(s.get(), SHUT_WR), SyscallSucceeds());
  EXPECT_EQ(ReadyEvents(s.get()), POLLOUT | POLLHUP);
  ASSERT_THAT(shutdown(s.get(), SHUT_RD), SyscallSucceeds());
  EXPECT_EQ(ReadyEvents(s.get()), POLLIN | POLLOUT | POLLHUP | POLLRDHUP);
}

TEST_P(UnconnectedShutdownTest, PollListener) {
  FileDescriptor l = ASSERT_NO_ERRNO_AND_VALUE(NewListener());
  EXPECT_EQ(ReadyEvents(l.get()), 0);
  ASSERT_THAT(shutdown(l.get(), SHUT_RD), SyscallSucceeds());
  EXPECT_EQ(ReadyEvents(l.get()), POLLIN | POLLRDHUP);
  ASSERT_THAT(shutdown(l.get(), SHUT_WR), SyscallSucceeds());
  EXPECT_EQ(ReadyEvents(l.get()), POLLIN | POLLRDHUP | POLLHUP);
}

// SHUT_RD on a listener ends the accept calls blocked on it, each with EINVAL.
TEST_P(UnconnectedShutdownTest, ShutdownEndsBlockedAccepts) {
  constexpr int kAcceptors = 4;
  FileDescriptor l = ASSERT_NO_ERRNO_AND_VALUE(NewListener());
  std::vector<pid_t> pids;
  for (int i = 0; i < kAcceptors; i++) {
    pid_t pid = fork();
    if (pid == 0) {
      int r = accept(l.get(), nullptr, nullptr);
      _exit(r < 0 && errno == EINVAL ? 0 : 1);
    }
    ASSERT_THAT(pid, SyscallSucceeds());
    pids.push_back(pid);
  }
  // Let the acceptors block. One that has not yet when the listener is shut
  // down fails with EINVAL as well.
  absl::SleepFor(absl::Milliseconds(200));
  // Not ASSERT: the acceptors left are killed below.
  EXPECT_THAT(shutdown(l.get(), SHUT_RD), SyscallSucceeds());

  // Wait up to 10 s for every acceptor, then kill those left.
  int ok = 0;
  for (int tries = 0; !pids.empty() && tries < 1000; tries++) {
    for (auto it = pids.begin(); it != pids.end();) {
      int status;
      if (waitpid(*it, &status, WNOHANG) == *it) {
        if (WIFEXITED(status) && WEXITSTATUS(status) == 0) {
          ok++;
        }
        it = pids.erase(it);
      } else {
        ++it;
      }
    }
    if (!pids.empty()) {
      absl::SleepFor(absl::Milliseconds(10));
    }
  }
  for (pid_t pid : pids) {
    kill(pid, SIGKILL);
    waitpid(pid, nullptr, 0);
  }
  EXPECT_EQ(ok, kAcceptors);
}

// A listener shut down for reading still hands out the connections queued
// before, then fails accept and refuses connections, also after it listens
// again.
TEST_P(UnconnectedShutdownTest, ListenerAfterShutdown) {
  FileDescriptor l = ASSERT_NO_ERRNO_AND_VALUE(NewListener());
  FileDescriptor queued = ASSERT_NO_ERRNO_AND_VALUE(NewSocket());
  ASSERT_THAT(Connect(queued.get()), SyscallSucceeds());
  ASSERT_THAT(shutdown(l.get(), SHUT_RD), SyscallSucceeds());

  FileDescriptor accepted =
      ASSERT_NO_ERRNO_AND_VALUE(Accept(l.get(), nullptr, nullptr));
  char c = 'x';
  ASSERT_THAT(send(queued.get(), &c, 1, 0), SyscallSucceedsWithValue(1));
  char got = 0;
  ASSERT_THAT(recv(accepted.get(), &got, 1, 0), SyscallSucceedsWithValue(1));
  EXPECT_EQ(got, 'x');

  EXPECT_THAT(accept(l.get(), nullptr, nullptr), SyscallFailsWithErrno(EINVAL));
  int flags;
  ASSERT_THAT(flags = fcntl(l.get(), F_GETFL), SyscallSucceeds());
  ASSERT_THAT(fcntl(l.get(), F_SETFL, flags | O_NONBLOCK), SyscallSucceeds());
  EXPECT_THAT(accept(l.get(), nullptr, nullptr), SyscallFailsWithErrno(EAGAIN));
  ASSERT_THAT(fcntl(l.get(), F_SETFL, flags), SyscallSucceeds());

  FileDescriptor refused = ASSERT_NO_ERRNO_AND_VALUE(NewSocket());
  EXPECT_THAT(Connect(refused.get()), SyscallFailsWithErrno(ECONNREFUSED));
  ASSERT_THAT(listen(l.get(), 8), SyscallSucceeds());
  EXPECT_THAT(Connect(refused.get()), SyscallFailsWithErrno(ECONNREFUSED));
  EXPECT_THAT(accept(l.get(), nullptr, nullptr), SyscallFailsWithErrno(EINVAL));
}

// SHUT_WR alone leaves a listener accepting.
TEST_P(UnconnectedShutdownTest, ListenerAfterShutdownWrite) {
  FileDescriptor l = ASSERT_NO_ERRNO_AND_VALUE(NewListener());
  ASSERT_THAT(shutdown(l.get(), SHUT_WR), SyscallSucceeds());
  EXPECT_EQ(ReadyEvents(l.get()), 0);
  FileDescriptor c = ASSERT_NO_ERRNO_AND_VALUE(NewSocket());
  ASSERT_THAT(Connect(c.get()), SyscallSucceeds());
  EXPECT_EQ(ReadyEvents(l.get()), POLLIN);
  EXPECT_NO_ERRNO(Accept(l.get(), nullptr, nullptr));
}

// A socket shut down for reading before it connects reads EOF, and its
// peer's sends fail with EPIPE.
TEST_P(UnconnectedShutdownTest, ShutdownReadBeforeConnect) {
  FileDescriptor l = ASSERT_NO_ERRNO_AND_VALUE(NewListener());
  FileDescriptor c = ASSERT_NO_ERRNO_AND_VALUE(NewSocket());
  ASSERT_THAT(shutdown(c.get(), SHUT_RD), SyscallSucceeds());
  ASSERT_THAT(Connect(c.get()), SyscallSucceeds());
  FileDescriptor s =
      ASSERT_NO_ERRNO_AND_VALUE(Accept(l.get(), nullptr, nullptr));

  EXPECT_EQ(ReadyEvents(c.get()), POLLIN | POLLOUT | POLLRDHUP);
  EXPECT_EQ(ReadyEvents(s.get()), POLLOUT);
  char b;
  EXPECT_THAT(recv(c.get(), &b, 1, MSG_DONTWAIT), SyscallSucceedsWithValue(0));
  EXPECT_THAT(send(s.get(), "y", 1, MSG_NOSIGNAL | MSG_DONTWAIT),
              SyscallFailsWithErrno(EPIPE));
  // Its own sends still reach the peer.
  ASSERT_THAT(send(c.get(), "z", 1, MSG_DONTWAIT), SyscallSucceedsWithValue(1));
  EXPECT_THAT(recv(s.get(), &b, 1, MSG_DONTWAIT), SyscallSucceedsWithValue(1));
}

// A socket shut down for writing before it connects cannot send, and its
// peer sees no end of file: the shutdown is the socket's own.
TEST_P(UnconnectedShutdownTest, ShutdownWriteBeforeConnect) {
  FileDescriptor l = ASSERT_NO_ERRNO_AND_VALUE(NewListener());
  FileDescriptor c = ASSERT_NO_ERRNO_AND_VALUE(NewSocket());
  ASSERT_THAT(shutdown(c.get(), SHUT_WR), SyscallSucceeds());
  ASSERT_THAT(Connect(c.get()), SyscallSucceeds());
  FileDescriptor s =
      ASSERT_NO_ERRNO_AND_VALUE(Accept(l.get(), nullptr, nullptr));

  EXPECT_EQ(ReadyEvents(c.get()), POLLOUT);
  EXPECT_THAT(send(c.get(), "z", 1, MSG_NOSIGNAL | MSG_DONTWAIT),
              SyscallFailsWithErrno(EPIPE));
  char b;
  EXPECT_THAT(recv(s.get(), &b, 1, MSG_DONTWAIT),
              SyscallFailsWithErrno(EAGAIN));
  // The peer's sends still reach it.
  ASSERT_THAT(send(s.get(), "y", 1, MSG_DONTWAIT), SyscallSucceedsWithValue(1));
  EXPECT_THAT(recv(c.get(), &b, 1, MSG_DONTWAIT), SyscallSucceedsWithValue(1));
}

INSTANTIATE_TEST_SUITE_P(StreamAndSeqpacket, UnconnectedShutdownTest,
                         ::testing::Values(SOCK_STREAM, SOCK_SEQPACKET));

// Datagram sockets that are not connected: a bound receiver, and senders that
// name it in each sendto(2).
class UnconnectedDgramShutdownTest : public ::testing::Test {
 protected:
  void SetUp() override {
    addr_.sun_family = AF_UNIX;
    snprintf(&addr_.sun_path[1], sizeof(addr_.sun_path) - 1,
             "unconnected_dgram_shutdown_%d_%p", getpid(), this);
    addr_len_ =
        offsetof(struct sockaddr_un, sun_path) + 1 + strlen(&addr_.sun_path[1]);
  }

  PosixErrorOr<FileDescriptor> NewReceiver() {
    ASSIGN_OR_RETURN_ERRNO(FileDescriptor r, Socket(AF_UNIX, SOCK_DGRAM, 0));
    RETURN_ERROR_IF_SYSCALL_FAIL(
        bind(r.get(), AsSockAddr(&addr_), addr_len_));
    return r;
  }

  int SendTo(int fd, char c) {
    return sendto(fd, &c, 1, MSG_DONTWAIT | MSG_NOSIGNAL, AsSockAddr(&addr_),
                  addr_len_);
  }

  struct sockaddr_un addr_ = {};
  socklen_t addr_len_;
};

TEST_F(UnconnectedDgramShutdownTest, Succeeds) {
  for (int how : {SHUT_RD, SHUT_WR, SHUT_RDWR}) {
    FileDescriptor unbound =
        ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
    EXPECT_THAT(shutdown(unbound.get(), how), SyscallSucceeds());
    FileDescriptor bound = ASSERT_NO_ERRNO_AND_VALUE(NewReceiver());
    EXPECT_THAT(shutdown(bound.get(), how), SyscallSucceeds());
  }
}

// Unlike a stream socket, a datagram socket that is not connected polls
// hung up only once shut down both ways.
TEST_F(UnconnectedDgramShutdownTest, Poll) {
  FileDescriptor s = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
  EXPECT_EQ(ReadyEvents(s.get()), POLLOUT);
  ASSERT_THAT(shutdown(s.get(), SHUT_WR), SyscallSucceeds());
  EXPECT_EQ(ReadyEvents(s.get()), POLLOUT);
  ASSERT_THAT(shutdown(s.get(), SHUT_RD), SyscallSucceeds());
  EXPECT_EQ(ReadyEvents(s.get()), POLLIN | POLLOUT | POLLHUP | POLLRDHUP);

  FileDescriptor r = ASSERT_NO_ERRNO_AND_VALUE(NewReceiver());
  ASSERT_THAT(shutdown(r.get(), SHUT_RD), SyscallSucceeds());
  EXPECT_EQ(ReadyEvents(r.get()), POLLIN | POLLOUT | POLLRDHUP);
}

// SHUT_RD ends the receives blocked on the socket, each with end of file.
TEST_F(UnconnectedDgramShutdownTest, ShutdownEndsBlockedReceives) {
  constexpr int kReceivers = 4;
  FileDescriptor r = ASSERT_NO_ERRNO_AND_VALUE(NewReceiver());
  std::vector<pid_t> pids;
  for (int i = 0; i < kReceivers; i++) {
    pid_t pid = fork();
    if (pid == 0) {
      char c;
      _exit(recv(r.get(), &c, 1, 0) == 0 ? 0 : 1);
    }
    ASSERT_THAT(pid, SyscallSucceeds());
    pids.push_back(pid);
  }
  // Let the receivers block. One that has not yet when the socket is shut
  // down reads end of file as well.
  absl::SleepFor(absl::Milliseconds(200));
  // Not ASSERT: the receivers left are killed below.
  EXPECT_THAT(shutdown(r.get(), SHUT_RD), SyscallSucceeds());

  // Wait up to 10 s for every receiver, then kill those left.
  int ok = 0;
  for (int tries = 0; !pids.empty() && tries < 1000; tries++) {
    for (auto it = pids.begin(); it != pids.end();) {
      int status;
      if (waitpid(*it, &status, WNOHANG) == *it) {
        if (WIFEXITED(status) && WEXITSTATUS(status) == 0) {
          ok++;
        }
        it = pids.erase(it);
      } else {
        ++it;
      }
    }
    if (!pids.empty()) {
      absl::SleepFor(absl::Milliseconds(10));
    }
  }
  for (pid_t pid : pids) {
    kill(pid, SIGKILL);
    waitpid(pid, nullptr, 0);
  }
  EXPECT_EQ(ok, kReceivers);
}

// A receiver shut down for reading still hands out the datagrams queued
// before, then reads end of file; sends into it fail with EPIPE, also from a
// socket that connects to it after, while its own sends go on.
TEST_F(UnconnectedDgramShutdownTest, ShutdownRead) {
  FileDescriptor r = ASSERT_NO_ERRNO_AND_VALUE(NewReceiver());
  FileDescriptor s = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
  ASSERT_THAT(SendTo(s.get(), 'a'), SyscallSucceedsWithValue(1));
  ASSERT_THAT(shutdown(r.get(), SHUT_RD), SyscallSucceeds());

  EXPECT_THAT(SendTo(s.get(), 'b'), SyscallFailsWithErrno(EPIPE));
  FileDescriptor c = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
  ASSERT_THAT(connect(c.get(), AsSockAddr(&addr_), addr_len_),
              SyscallSucceeds());
  EXPECT_THAT(send(c.get(), "c", 1, MSG_DONTWAIT | MSG_NOSIGNAL),
              SyscallFailsWithErrno(EPIPE));

  char got = 0;
  ASSERT_THAT(recv(r.get(), &got, 1, 0), SyscallSucceedsWithValue(1));
  EXPECT_EQ(got, 'a');
  // Empty, it reads end of file when blocking and fails with EAGAIN when not,
  // unlike a stream or seqpacket socket.
  EXPECT_THAT(recv(r.get(), &got, 1, MSG_DONTWAIT),
              SyscallFailsWithErrno(EAGAIN));
  EXPECT_THAT(recv(r.get(), &got, 1, 0), SyscallSucceedsWithValue(0));
  int flags;
  ASSERT_THAT(flags = fcntl(r.get(), F_GETFL), SyscallSucceeds());
  ASSERT_THAT(fcntl(r.get(), F_SETFL, flags | O_NONBLOCK), SyscallSucceeds());
  EXPECT_THAT(read(r.get(), &got, 1), SyscallFailsWithErrno(EAGAIN));
  ASSERT_THAT(fcntl(r.get(), F_SETFL, flags), SyscallSucceeds());
  EXPECT_THAT(read(r.get(), &got, 1), SyscallSucceedsWithValue(0));

  // Its own sends still reach other sockets.
  struct sockaddr_un other_addr = addr_;
  other_addr.sun_path[1] = 'o';
  FileDescriptor other =
      ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
  ASSERT_THAT(bind(other.get(), AsSockAddr(&other_addr), addr_len_),
              SyscallSucceeds());
  ASSERT_THAT(sendto(r.get(), "d", 1, MSG_DONTWAIT, AsSockAddr(&other_addr),
                     addr_len_),
              SyscallSucceedsWithValue(1));
  ASSERT_THAT(recv(other.get(), &got, 1, MSG_DONTWAIT),
              SyscallSucceedsWithValue(1));
  EXPECT_EQ(got, 'd');
}

// A socket shut down for reading before it is bound fails the sends into it
// once it is.
TEST_F(UnconnectedDgramShutdownTest, ShutdownReadBeforeBind) {
  FileDescriptor r = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
  ASSERT_THAT(shutdown(r.get(), SHUT_RD), SyscallSucceeds());
  ASSERT_THAT(bind(r.get(), AsSockAddr(&addr_), addr_len_), SyscallSucceeds());
  FileDescriptor s = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
  EXPECT_THAT(SendTo(s.get(), 'a'), SyscallFailsWithErrno(EPIPE));
  EXPECT_EQ(ReadyEvents(r.get()), POLLIN | POLLOUT | POLLRDHUP);
}

// A socket shut down for writing cannot send, to an address or after it
// connects, while sends into it go on: the shutdown is its own.
TEST_F(UnconnectedDgramShutdownTest, ShutdownWrite) {
  FileDescriptor r = ASSERT_NO_ERRNO_AND_VALUE(NewReceiver());
  FileDescriptor s = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
  ASSERT_THAT(shutdown(s.get(), SHUT_WR), SyscallSucceeds());
  EXPECT_THAT(SendTo(s.get(), 'a'), SyscallFailsWithErrno(EPIPE));
  ASSERT_THAT(connect(s.get(), AsSockAddr(&addr_), addr_len_),
              SyscallSucceeds());
  EXPECT_THAT(send(s.get(), "b", 1, MSG_DONTWAIT | MSG_NOSIGNAL),
              SyscallFailsWithErrno(EPIPE));
  char got;
  EXPECT_THAT(recv(r.get(), &got, 1, MSG_DONTWAIT),
              SyscallFailsWithErrno(EAGAIN));

  ASSERT_THAT(shutdown(r.get(), SHUT_WR), SyscallSucceeds());
  FileDescriptor t = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
  ASSERT_THAT(SendTo(t.get(), 'c'), SyscallSucceedsWithValue(1));
  ASSERT_THAT(recv(r.get(), &got, 1, MSG_DONTWAIT),
              SyscallSucceedsWithValue(1));
  EXPECT_EQ(got, 'c');
}

}  // namespace

}  // namespace testing
}  // namespace gvisor
