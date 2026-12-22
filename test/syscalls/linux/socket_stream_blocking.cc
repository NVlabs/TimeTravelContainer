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

#include "test/syscalls/linux/socket_stream_blocking.h"

#include <pthread.h>
#include <signal.h>
#include <stdio.h>
#include <sys/socket.h>
#include <sys/types.h>
#include <sys/un.h>
#include <unistd.h>

#include <atomic>
#include <cerrno>
#include <climits>
#include <functional>
#include <vector>

#include "gmock/gmock.h"
#include "gtest/gtest.h"
#include "absl/time/clock.h"
#include "absl/time/time.h"
#include "test/syscalls/linux/unix_domain_socket_test_util.h"
#include "test/util/posix_error.h"
#include "test/util/save_util.h"
#include "test/util/signal_util.h"
#include "test/util/socket_util.h"
#include "test/util/test_util.h"
#include "test/util/thread_util.h"
#include "test/util/timer_util.h"

namespace gvisor {
namespace testing {

TEST_P(BlockingStreamSocketPairTest, BlockPartialWriteClosed) {
  // FIXME(b/35921550): gVisor doesn't support SO_SNDBUF on UDS, nor does it
  // enforce any limit; it will write arbitrary amounts of data without
  // blocking.
  SKIP_IF(IsRunningOnGvisor());

  auto sockets = ASSERT_NO_ERRNO_AND_VALUE(NewSocketPair());

  // Set the send buffer size which will disable auto tuning and will block the
  // partial write while sending the data more than the send buffer size.
  constexpr int kSndBufSz = INT_MAX;
  ASSERT_THAT(setsockopt(sockets->first_fd(), SOL_SOCKET, SO_SNDBUF, &kSndBufSz,
                         sizeof(kSndBufSz)),
              SyscallSucceeds());

  int buffer_size;
  socklen_t length = sizeof(buffer_size);
  ASSERT_THAT(getsockopt(sockets->first_fd(), SOL_SOCKET, SO_SNDBUF,
                         &buffer_size, &length),
              SyscallSucceeds());

  int wfd = sockets->first_fd();
  ScopedThread t([wfd, buffer_size]() {
    std::vector<char> buf(2 * buffer_size);
    // Write more than fits in the buffer. Blocks then returns partial write
    // when the other end is closed. The next call returns EPIPE.
    //
    // N.B. writes occur in chunks, so we may see less than buffer_size from
    // the first call.
    ASSERT_THAT(write(wfd, buf.data(), buf.size()),
                SyscallSucceedsWithValue(::testing::Gt(0)));
    ASSERT_THAT(write(wfd, buf.data(), buf.size()),
                ::testing::AnyOf(SyscallFailsWithErrno(EPIPE),
                                 SyscallFailsWithErrno(ECONNRESET)));
  });

  // Leave time for write to become blocked.
  absl::SleepFor(absl::Seconds(1));

  ASSERT_THAT(close(sockets->release_second_fd()), SyscallSucceeds());
}

// Random save may interrupt the call to sendmsg() in SendLargeSendMsg(),
// causing the write to be incomplete and the test to hang.
TEST_P(BlockingStreamSocketPairTest, SendMsgTooLarge) {
  auto sockets = ASSERT_NO_ERRNO_AND_VALUE(NewSocketPair());

  int sndbuf;
  socklen_t length = sizeof(sndbuf);
  ASSERT_THAT(
      getsockopt(sockets->first_fd(), SOL_SOCKET, SO_SNDBUF, &sndbuf, &length),
      SyscallSucceeds());

  // Make the call too large to fit in the send buffer.
  const int buffer_size = 3 * sndbuf;

  EXPECT_THAT(SendLargeSendMsg(sockets, buffer_size, true /* reader */),
              SyscallSucceedsWithValue(buffer_size));
}

TEST_P(BlockingStreamSocketPairTest, RecvLessThanBuffer) {
  auto sockets = ASSERT_NO_ERRNO_AND_VALUE(NewSocketPair());

  char sent_data[100];
  RandomizeBuffer(sent_data, sizeof(sent_data));

  ASSERT_THAT(write(sockets->first_fd(), sent_data, sizeof(sent_data)),
              SyscallSucceedsWithValue(sizeof(sent_data)));

  char received_data[200] = {};
  ASSERT_THAT(RetryEINTR(recv)(sockets->second_fd(), received_data,
                               sizeof(received_data), 0),
              SyscallSucceedsWithValue(sizeof(sent_data)));
}

// Test that MSG_WAITALL causes recv to block until all requested data is
// received. Random save can interrupt blocking and cause received data to be
// returned, even if the amount received is less than the full requested amount.
TEST_P(BlockingStreamSocketPairTest, RecvLessThanBufferWaitAll) {
  auto sockets = ASSERT_NO_ERRNO_AND_VALUE(NewSocketPair());

  char sent_data[100];
  RandomizeBuffer(sent_data, sizeof(sent_data));

  ASSERT_THAT(write(sockets->first_fd(), sent_data, sizeof(sent_data)),
              SyscallSucceedsWithValue(sizeof(sent_data)));

  constexpr auto kDuration = absl::Milliseconds(200);
  auto before = Now(CLOCK_MONOTONIC);

  const ScopedThread t([&]() {
    absl::SleepFor(kDuration);

    // Don't let saving after the write interrupt the blocking recv.
    const DisableSave ds;

    ASSERT_THAT(write(sockets->first_fd(), sent_data, sizeof(sent_data)),
                SyscallSucceedsWithValue(sizeof(sent_data)));
  });

  char received_data[sizeof(sent_data) * 2] = {};
  ASSERT_THAT(RetryEINTR(recv)(sockets->second_fd(), received_data,
                               sizeof(received_data), MSG_WAITALL),
              SyscallSucceedsWithValue(sizeof(received_data)));

  auto after = Now(CLOCK_MONOTONIC);
  EXPECT_GE(after - before, kDuration);
}

TEST_P(BlockingStreamSocketPairTest, SendTimeout) {
  auto sockets = ASSERT_NO_ERRNO_AND_VALUE(NewSocketPair());

  struct timeval tv{.tv_sec = 0, .tv_usec = 10};
  EXPECT_THAT(
      setsockopt(sockets->first_fd(), SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv)),
      SyscallSucceeds());

  std::vector<char> buf(kPageSize);
  // We don't know how much data the socketpair will buffer, so we may do an
  // arbitrarily large number of writes; saving after each write causes this
  // test's time to explode.
  const DisableSave ds;
  for (;;) {
    int ret;
    ASSERT_THAT(
        ret = RetryEINTR(send)(sockets->first_fd(), buf.data(), buf.size(), 0),
        ::testing::AnyOf(SyscallSucceeds(), SyscallFailsWithErrno(EAGAIN)));
    if (ret == -1) {
      break;
    }
  }
}

// A write waits no longer than the send timeout (SO_SNDTIMEO) for room, and
// then fails with EAGAIN, as on Linux.
TEST_P(BlockingStreamSocketPairTest, WriteSendTimeout) {
  auto sockets = ASSERT_NO_ERRNO_AND_VALUE(NewSocketPair());

  const struct timeval tv = absl::ToTimeval(absl::Milliseconds(200));
  ASSERT_THAT(
      setsockopt(sockets->first_fd(), SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv)),
      SyscallSucceeds());

  // A write that ignores the timeout gets room after five seconds, so that
  // the test fails rather than hangs.
  std::atomic<bool> done(false);
  const ScopedThread reader([&] {
    for (int i = 0; i < 500 && !done.load(); i++) {
      absl::SleepFor(absl::Milliseconds(10));
    }
    std::vector<char> buf(kPageSize);
    while (!done.load() && recv(sockets->second_fd(), buf.data(), buf.size(),
                                MSG_DONTWAIT) > 0) {
    }
  });

  // Write until the buffers are full and a write waits out the timeout.
  const DisableSave ds;
  std::vector<char> buf(kPageSize);
  for (;;) {
    const absl::Time start = absl::Now();
    const int ret = write(sockets->first_fd(), buf.data(), buf.size());
    const int err = errno;
    const absl::Duration waited = absl::Now() - start;
    ASSERT_LT(waited, absl::Seconds(2));
    if (ret < 0) {
      EXPECT_EQ(err, EAGAIN);
      // Linux counts the timeout in jiffies, and may wake one jiffy early.
      EXPECT_GE(waited, absl::Milliseconds(150));
      break;
    }
  }
  done.store(true);
}

// A write waits for room past the receive timeout (SO_RCVTIMEO), which
// bounds reads only.
TEST_P(BlockingStreamSocketPairTest, WriteWaitsPastRecvTimeout) {
  auto sockets = ASSERT_NO_ERRNO_AND_VALUE(NewSocketPair());

  const struct timeval tv = absl::ToTimeval(absl::Milliseconds(100));
  ASSERT_THAT(
      setsockopt(sockets->first_fd(), SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv)),
      SyscallSucceeds());

  // Fill the buffers.
  const DisableSave ds;
  std::vector<char> buf(kPageSize);
  int ret;
  while ((ret = send(sockets->first_fd(), buf.data(), buf.size(),
                     MSG_DONTWAIT)) > 0) {
  }
  ASSERT_THAT(ret, SyscallFailsWithErrno(EAGAIN));

  // The peer reads after half a second.
  const ScopedThread reader([&] {
    absl::SleepFor(absl::Milliseconds(500));
    std::vector<char> rbuf(kPageSize);
    while (recv(sockets->second_fd(), rbuf.data(), rbuf.size(),
                MSG_DONTWAIT) > 0) {
    }
  });
  EXPECT_THAT(write(sockets->first_fd(), buf.data(), buf.size()),
              SyscallSucceedsWithValue(buf.size()));
}

// ExpectSignalEndsTimedWait expects op, a socket call that waits with a
// timeout of its socket (SO_RCVTIMEO or SO_SNDTIMEO) of 3 seconds, to fail
// with EINTR when a signal handler installed with SA_RESTART runs half a
// second into the wait: on Linux, such a call does not restart (see
// sock_intr_errno()).
void ExpectSignalEndsTimedWait(const std::function<int()>& op) {
  struct sigaction sa = {};
  sa.sa_handler = +[](int) {};
  sa.sa_flags = SA_RESTART;
  sigemptyset(&sa.sa_mask);
  const auto cleanup =
      ASSERT_NO_ERRNO_AND_VALUE(ScopedSigaction(SIGUSR1, sa));
  const pthread_t target = pthread_self();
  const ScopedThread signaler([&] {
    absl::SleepFor(absl::Milliseconds(500));
    ASSERT_EQ(pthread_kill(target, SIGUSR1), 0);
  });
  EXPECT_THAT(op(), SyscallFailsWithErrno(EINTR));
}

TEST_P(BlockingStreamSocketPairTest, RecvTimeoutSignalFailsWithEINTR) {
  auto sockets = ASSERT_NO_ERRNO_AND_VALUE(NewSocketPair());
  const struct timeval tv = absl::ToTimeval(absl::Seconds(3));
  ASSERT_THAT(
      setsockopt(sockets->first_fd(), SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv)),
      SyscallSucceeds());
  char buf[16];
  ExpectSignalEndsTimedWait(
      [&] { return recv(sockets->first_fd(), buf, sizeof(buf), 0); });
  ExpectSignalEndsTimedWait(
      [&] { return read(sockets->first_fd(), buf, sizeof(buf)); });
}

TEST_P(BlockingStreamSocketPairTest, WriteSendTimeoutSignalFailsWithEINTR) {
  auto sockets = ASSERT_NO_ERRNO_AND_VALUE(NewSocketPair());
  const struct timeval tv = absl::ToTimeval(absl::Seconds(3));
  ASSERT_THAT(
      setsockopt(sockets->first_fd(), SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv)),
      SyscallSucceeds());

  // Fill the buffers, twice for TCP, whose acknowledgments may make room.
  const DisableSave ds;
  std::vector<char> buf(kPageSize);
  for (int i = 0; i < 2; i++) {
    int ret;
    while ((ret = send(sockets->first_fd(), buf.data(), buf.size(),
                       MSG_DONTWAIT)) > 0) {
    }
    ASSERT_THAT(ret, SyscallFailsWithErrno(EAGAIN));
    absl::SleepFor(absl::Milliseconds(100));
  }
  ExpectSignalEndsTimedWait(
      [&] { return write(sockets->first_fd(), buf.data(), buf.size()); });
}

}  // namespace testing
}  // namespace gvisor
