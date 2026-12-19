// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/usermem"
)

// ConsumedCopyContext is a Task as the context of the copies that its system
// call makes of what it has already taken from where it was, as a message
// that it received from a queue, which a restart of the call would lose:
// their I/O allocates all the memory that it needs, rather than stop short of
// the room left under the commit limit and have the call restart (see
// pgalloc.CtxSyscallMayRestart). It is a marshal.CopyContext and a
// context.Context.
type ConsumedCopyContext struct {
	*Task
}

// ConsumedCopyContext returns t as the context of the copies of what its
// system call has taken; see type ConsumedCopyContext.
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) ConsumedCopyContext() ConsumedCopyContext {
	return ConsumedCopyContext{t}
}

// Value implements context.Context.Value.
func (cc ConsumedCopyContext) Value(key any) any {
	if key == pgalloc.CtxSyscallMayRestart {
		return false
	}
	return cc.Task.Value(key)
}

// CopyOutBytes implements marshal.CopyContext.CopyOutBytes.
func (cc ConsumedCopyContext) CopyOutBytes(addr hostarch.Addr, src []byte) (int, error) {
	return cc.MemoryManager().CopyOut(cc, addr, src, usermem.IOOpts{})
}

// CopyInBytes implements marshal.CopyContext.CopyInBytes.
func (cc ConsumedCopyContext) CopyInBytes(addr hostarch.Addr, dst []byte) (int, error) {
	return cc.MemoryManager().CopyIn(cc, addr, dst, usermem.IOOpts{})
}
