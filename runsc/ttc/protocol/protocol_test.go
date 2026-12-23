// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
)

func TestConnectionLostIsAnEndClosedOrReset(t *testing.T) {
	for _, test := range []struct {
		err  error
		want bool
	}{
		{err: &net.OpError{Op: "read", Net: "unix", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, want: true},
		{err: &net.OpError{Op: "write", Net: "unix", Err: os.NewSyscallError("write", syscall.EPIPE)}, want: true},
		{err: fmt.Errorf("reading daemon response: %w", io.EOF), want: true},
		{err: io.ErrUnexpectedEOF, want: true},
		{err: &net.OpError{Op: "read", Net: "unix", Err: os.ErrDeadlineExceeded}},
		{err: &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}},
		{err: errors.New("daemon API version mismatch")},
		{},
	} {
		if got := ConnectionLost(test.err); got != test.want {
			t.Errorf("ConnectionLost(%v)=%t, want %t", test.err, got, test.want)
		}
	}
}
