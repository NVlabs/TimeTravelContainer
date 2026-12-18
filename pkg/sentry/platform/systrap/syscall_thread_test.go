// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package systrap

import (
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// einval is the result of a system call that fails with EINVAL.
const einval = ^uint64(unix.EINVAL) + 1

// forgeResults writes result in the result of the syscall thread's message of
// sp, as the guest can through the stub's mapping of it, until the function
// that it returns is called.
func forgeResults(sp *subprocess, result uint64) (stop func()) {
	ret := &sp.syscallThread.stubMessage.ret
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			default:
			}
			for i := 0; i < 1000; i++ {
				atomic.StoreUint64(ret, result)
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

// TestSyscallThreadResultsAreItsOwn checks that the Sentry takes the results
// of a syscall thread with a seccomp listener from the thread's notifications,
// not from its message, which the guest can write.
func TestSyscallThreadResultsAreItsOwn(t *testing.T) {
	s, err := New(platform.Options{DisableSyscallPatching: true, DisableFastPath: true})
	if err != nil {
		t.Fatalf("failed to create Systrap platform: %v", err)
	}
	as, err := s.NewAddressSpace()
	if err != nil {
		t.Fatalf("NewAddressSpace: %v", err)
	}
	defer as.Release()
	sp := as.(*subprocess)
	if sp.replyForgeable() {
		t.Skip("the syscall thread has no seccomp listener")
	}
	// Nothing is mapped there, and munmap succeeds.
	stop := forgeResults(sp, einval)
	for i := 0; i < 1000; i++ {
		if err := sp.munmap(0x10000000, hostarch.PageSize); err != nil {
			stop()
			t.Fatalf("munmap %d with forged failures: %v", i, err)
		}
	}
	stop()
	// An unaligned address fails.
	stop = forgeResults(sp, 0)
	defer stop()
	for i := 0; i < 1000; i++ {
		if err := sp.munmap(0x10000001, hostarch.PageSize); err != unix.EINVAL {
			t.Fatalf("munmap %d of an unaligned address with forged successes: got %v, want %v", i, err, unix.EINVAL)
		}
	}
}

// TestForgedResultKillsTheStub checks that a munmap failure that the Sentry
// never causes, from a syscall thread without a seccomp listener, whose
// results the guest can write, kills the stub rather than the Sentry.
func TestForgedResultKillsTheStub(t *testing.T) {
	s, err := New(platform.Options{DisableSyscallPatching: true, DisableFastPath: true})
	if err != nil {
		t.Fatalf("failed to create Systrap platform: %v", err)
	}
	// A new subprocess, not a pooled one with a seccomp listener.
	for sp := globalPool.fetchAvailable(); sp != nil; sp = globalPool.fetchAvailable() {
		sp.destroy()
	}
	sp, err := newSubprocess(globalPool.source.createStub, s.memoryFile, false /* seccompNotify */)
	if err != nil {
		t.Fatalf("newSubprocess: %v", err)
	}
	defer func() {
		// Never pool it.
		sp.syscallThread.kill()
		sp.Release()
	}()
	if !sp.replyForgeable() {
		t.Fatalf("the results of a syscall thread without a seccomp listener are not forgeable")
	}
	stop := forgeResults(sp, einval)
	ar := hostarch.AddrRange{0x10000000, 0x10000000 + hostarch.PageSize}
	for i := 0; i < 1000 && sp.alive(); i++ {
		sp.hostMaps.mu.Lock()
		sp.unmapLocked(ar)
		sp.hostMaps.mu.Unlock()
	}
	stop()
	if sp.alive() {
		t.Fatalf("the stub survived 1000 munmaps whose results the guest forged")
	}
	// unmapLocked returned only once the stub had exited.
	if !sp.waitStubExit(0) {
		t.Errorf("the stub had not exited when unmapLocked returned")
	}
}
