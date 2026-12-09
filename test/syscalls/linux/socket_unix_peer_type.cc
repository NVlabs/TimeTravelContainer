/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 */

// connect(2) and sendto(2) of Unix sockets to an address whose socket is of
// another type, or closed. Linux's unix_find_other() fails them with
// EPROTOTYPE while a socket of another type lives at a path, and with
// ECONNREFUSED once the socket closed, whatever its type was. Abstract names
// are kept apart by socket type (the type is part of unix_abstract_hash()), so
// a socket of another type under an abstract name is not found: ECONNREFUSED.

#include <stddef.h>
#include <stdio.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

#include <string>

#include "gtest/gtest.h"
#include "absl/strings/str_cat.h"
#include "test/util/file_descriptor.h"
#include "test/util/posix_error.h"
#include "test/util/socket_util.h"
#include "test/util/temp_path.h"
#include "test/util/test_util.h"

namespace gvisor {
namespace testing {

namespace {

// The parameter is true for an abstract address, false for a path.
class UnixPeerTypeTest : public ::testing::TestWithParam<bool> {
 protected:
  void SetUp() override {
    addr_.sun_family = AF_UNIX;
    if (GetParam()) {
      snprintf(&addr_.sun_path[1], sizeof(addr_.sun_path) - 1,
               "unix_peer_type_%d_%p", getpid(), this);
      addr_len_ = offsetof(struct sockaddr_un, sun_path) + 1 +
                  strlen(&addr_.sun_path[1]);
    } else {
      path_ = NewTempAbsPath();
      ASSERT_LT(path_.size(), sizeof(addr_.sun_path));
      memcpy(addr_.sun_path, path_.c_str(), path_.size() + 1);
      addr_len_ = sizeof(addr_);
    }
  }

  void TearDown() override {
    if (!path_.empty()) {
      unlink(path_.c_str());
    }
  }

  // A socket of type bound to the address, listening if listen is true.
  PosixErrorOr<FileDescriptor> Bound(int type, bool listen) {
    ASSIGN_OR_RETURN_ERRNO(FileDescriptor s, Socket(AF_UNIX, type, 0));
    RETURN_ERROR_IF_SYSCALL_FAIL(bind(s.get(), AsSockAddr(&addr_), addr_len_));
    if (listen) {
      RETURN_ERROR_IF_SYSCALL_FAIL(::listen(s.get(), 4));
    }
    return s;
  }

  int Connect(int fd) { return connect(fd, AsSockAddr(&addr_), addr_len_); }

  // The error of connecting or sending to a live socket of another type.
  int MismatchErrno() const { return GetParam() ? ECONNREFUSED : EPROTOTYPE; }

  int SendTo(int fd) {
    return sendto(fd, "x", 1, MSG_DONTWAIT | MSG_NOSIGNAL, AsSockAddr(&addr_),
                  addr_len_);
  }

  struct sockaddr_un addr_ = {};
  socklen_t addr_len_;
  std::string path_;
};

TEST_P(UnixPeerTypeTest, DgramToStream) {
  for (bool listen : {true, false}) {
    for (int type : {SOCK_STREAM, SOCK_SEQPACKET}) {
      SCOPED_TRACE(absl::StrCat("type ", type, " listening ", listen));
      FileDescriptor s = ASSERT_NO_ERRNO_AND_VALUE(Bound(type, listen));
      FileDescriptor d =
          ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
      EXPECT_THAT(Connect(d.get()), SyscallFailsWithErrno(MismatchErrno()));
      EXPECT_THAT(SendTo(d.get()), SyscallFailsWithErrno(MismatchErrno()));
      s.reset();
      if (!path_.empty()) {
        ASSERT_THAT(unlink(path_.c_str()), SyscallSucceeds());
      }
    }
  }
}

TEST_P(UnixPeerTypeTest, StreamToDgram) {
  FileDescriptor d = ASSERT_NO_ERRNO_AND_VALUE(Bound(SOCK_DGRAM, false));
  for (int type : {SOCK_STREAM, SOCK_SEQPACKET}) {
    FileDescriptor s = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, type, 0));
    EXPECT_THAT(Connect(s.get()), SyscallFailsWithErrno(MismatchErrno()));
  }
}

TEST_P(UnixPeerTypeTest, SeqpacketToStreamListener) {
  FileDescriptor l = ASSERT_NO_ERRNO_AND_VALUE(Bound(SOCK_STREAM, true));
  FileDescriptor s =
      ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_SEQPACKET, 0));
  EXPECT_THAT(Connect(s.get()), SyscallFailsWithErrno(MismatchErrno()));
}

// A path keeps its socket file after the socket closes; connecting or
// sending to it is refused, as to an abstract address left free.
TEST_P(UnixPeerTypeTest, ToClosedDgram) {
  ASSERT_NO_ERRNO(Bound(SOCK_DGRAM, false));  // Closed at once.
  FileDescriptor d = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
  EXPECT_THAT(SendTo(d.get()), SyscallFailsWithErrno(ECONNREFUSED));
  EXPECT_THAT(Connect(d.get()), SyscallFailsWithErrno(ECONNREFUSED));
  for (int type : {SOCK_STREAM, SOCK_SEQPACKET}) {
    FileDescriptor s = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, type, 0));
    EXPECT_THAT(Connect(s.get()), SyscallFailsWithErrno(ECONNREFUSED));
  }
}

TEST_P(UnixPeerTypeTest, ToClosedStream) {
  ASSERT_NO_ERRNO(Bound(SOCK_STREAM, true));  // Closed at once.
  FileDescriptor d = ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_DGRAM, 0));
  EXPECT_THAT(SendTo(d.get()), SyscallFailsWithErrno(ECONNREFUSED));
  EXPECT_THAT(Connect(d.get()), SyscallFailsWithErrno(ECONNREFUSED));
  FileDescriptor s =
      ASSERT_NO_ERRNO_AND_VALUE(Socket(AF_UNIX, SOCK_SEQPACKET, 0));
  EXPECT_THAT(Connect(s.get()), SyscallFailsWithErrno(ECONNREFUSED));
}

INSTANTIATE_TEST_SUITE_P(PathAndAbstract, UnixPeerTypeTest,
                         ::testing::Values(false, true));

}  // namespace

}  // namespace testing
}  // namespace gvisor
