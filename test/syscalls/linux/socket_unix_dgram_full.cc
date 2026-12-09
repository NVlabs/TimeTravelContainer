/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 */

// A Unix datagram socket that sends into another socket's full receive queue
// waits for room in it: a blocking send, or poll(2) for POLLOUT, must end
// when the receiver reads. The receiver's queue is shared by every socket
// that sends into it, so its reads must wake each sender waiting for it, as
// Linux's peer_wait queue does.

#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <sys/un.h>
#include <unistd.h>

#include <cstddef>
#include <cstdio>
#include <cstring>
#include <memory>

#include "gtest/gtest.h"
#include "absl/time/clock.h"
#include "absl/time/time.h"
#include "test/util/file_descriptor.h"
#include "test/util/posix_error.h"
#include "test/util/socket_util.h"
#include "test/util/test_util.h"
#include "test/util/thread_util.h"

namespace gvisor {
namespace testing {

namespace {

constexpr int kDatagramSize = 1024;

// The parameter is true if the sender connects to the receiver, and false if
// it sends to the receiver's address with each sendto(2).
class DgramFullQueueTest : public ::testing::TestWithParam<bool> {
 protected:
  void SetUp() override {
    addr_.sun_family = AF_UNIX;
    // An abstract address, unique to this test.
    snprintf(&addr_.sun_path[1], sizeof(addr_.sun_path) - 1,
             "dgram_full_%d_%p", getpid(), this);
    addr_len_ =
        offsetof(struct sockaddr_un, sun_path) + 1 + strlen(&addr_.sun_path[1]);
    receiver_ = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
    ASSERT_THAT(bind(receiver_.get(), AsSockAddr(&addr_), addr_len_),
                SyscallSucceeds());
    sender_ = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
    if (GetParam()) {
      ASSERT_THAT(connect(sender_.get(), AsSockAddr(&addr_), addr_len_),
                  SyscallSucceeds());
    }
    // A send that is never woken fails after 10 s instead of hanging.
    struct timeval tv = {.tv_sec = 10};
    ASSERT_THAT(
        setsockopt(sender_.get(), SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv)),
        SyscallSucceeds());
  }

  ssize_t Send(int flags) {
    char buf[kDatagramSize] = {};
    if (GetParam()) {
      return send(sender_.get(), buf, sizeof(buf), flags);
    }
    return sendto(sender_.get(), buf, sizeof(buf), flags, AsSockAddr(&addr_),
                  addr_len_);
  }

  // Fill sends datagrams until the next one would block.
  void Fill() {
    for (int i = 0; i < 100000; i++) {
      if (Send(MSG_DONTWAIT) < 0) {
        ASSERT_EQ(errno, EAGAIN);
        return;
      }
    }
    FAIL() << "the receive queue never filled";
  }

  // Drain receives every queued datagram.
  void Drain() {
    char buf[kDatagramSize];
    while (recv(receiver_.get(), buf, sizeof(buf), MSG_DONTWAIT) > 0) {
    }
  }

  struct sockaddr_un addr_ = {};
  socklen_t addr_len_;
  FileDescriptor receiver_;
  FileDescriptor sender_;
};

TEST_P(DgramFullQueueTest, BlockedSendWokenByReceive) {
  ASSERT_NO_FATAL_FAILURE(Fill());
  ssize_t sent = 0;
  int err = 0;
  ScopedThread t([&] {
    sent = Send(0);
    err = errno;
  });
  // Let the send block; if the drain wins the race, the send does not block.
  absl::SleepFor(absl::Milliseconds(300));
  Drain();
  t.Join();
  EXPECT_EQ(sent, kDatagramSize) << "errno " << err;
}

TEST_P(DgramFullQueueTest, PollOutWokenByReceive) {
  ASSERT_NO_FATAL_FAILURE(Fill());
  int ret = 0;
  struct pollfd pfd = {.fd = sender_.get(), .events = POLLOUT};
  ScopedThread t([&] { ret = RetryEINTR(poll)(&pfd, 1, 10000); });
  absl::SleepFor(absl::Milliseconds(300));
  Drain();
  t.Join();
  EXPECT_EQ(ret, 1);
  EXPECT_EQ(pfd.revents, POLLOUT);
  EXPECT_THAT(Send(MSG_DONTWAIT), SyscallSucceedsWithValue(kDatagramSize));
}

// A connected sender polls writable only while the queue it is connected to
// has room.
TEST_P(DgramFullQueueTest, PollOutWhileFull) {
  if (!GetParam()) {
    // An unconnected socket's writability depends on its own send buffer on
    // Linux, which the receiver's queue limit may stop filling first.
    GTEST_SKIP();
  }
  struct pollfd pfd = {.fd = sender_.get(), .events = POLLOUT};
  EXPECT_THAT(poll(&pfd, 1, 0), SyscallSucceedsWithValue(1));
  ASSERT_NO_FATAL_FAILURE(Fill());
  EXPECT_THAT(poll(&pfd, 1, 0), SyscallSucceedsWithValue(0));
  Drain();
  EXPECT_THAT(poll(&pfd, 1, 0), SyscallSucceedsWithValue(1));
}

// Every sender waiting for the queue is woken, not one of them.
TEST_P(DgramFullQueueTest, EverySenderWoken) {
  constexpr int kSenders = 3;
  ASSERT_NO_FATAL_FAILURE(Fill());
  FileDescriptor others[kSenders];
  for (auto& o : others) {
    o = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
    if (GetParam()) {
      ASSERT_THAT(connect(o.get(), AsSockAddr(&addr_), addr_len_),
                  SyscallSucceeds());
    }
    struct timeval tv = {.tv_sec = 10};
    ASSERT_THAT(setsockopt(o.get(), SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv)),
                SyscallSucceeds());
  }
  ssize_t sent[kSenders] = {};
  int errs[kSenders] = {};
  {
    std::unique_ptr<ScopedThread> threads[kSenders];
    for (int i = 0; i < kSenders; i++) {
      threads[i] = std::make_unique<ScopedThread>([&, i] {
        char buf[kDatagramSize] = {};
        sent[i] = GetParam() ? send(others[i].get(), buf, sizeof(buf), 0)
                             : sendto(others[i].get(), buf, sizeof(buf), 0,
                                      AsSockAddr(&addr_), addr_len_);
        errs[i] = errno;
      });
    }
    absl::SleepFor(absl::Milliseconds(300));
    Drain();
  }
  for (int i = 0; i < kSenders; i++) {
    EXPECT_EQ(sent[i], kDatagramSize) << "sender " << i << ": errno " << errs[i];
  }
}

INSTANTIATE_TEST_SUITE_P(ConnectedAndNot, DgramFullQueueTest,
                         ::testing::Values(true, false));

}  // namespace

}  // namespace testing
}  // namespace gvisor
