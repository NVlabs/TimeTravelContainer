// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64
// +build amd64

package kvm

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/ring0"
	"gvisor.dev/gvisor/pkg/ring0/pagetables"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/platform/kvm/testutil"
)

// hostCallFile returns an open file of 8 KiB of known data.
func hostCallFile(t testing.TB) (*os.File, []byte) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 512)
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	t.Cleanup(func() { f.Close() })
	return f, data
}

// hostCallResults is what the calls of hostCallSequence returned.
type hostCallResults struct {
	readN    int
	readErr  error
	readBuf  [100]byte
	writeN   int
	writeErr error
	seekOff  int64
	seekErr  error
	stat     unix.Stat_t
	statErr  error
	pipeErr  error
	served   uint64
}

// hostCallSequence makes each kind of host call once, and one that fails, each
// in a stint of its own, as the Sentry makes each for an application's system
// call of its own (see vCPU.newHostCallStint).
func hostCallSequence(c *vCPU, fd, pipeFD int, r *hostCallResults) {
	before := c.hostCallsServed.Load()
	c.newHostCallStint()
	r.readN, r.readErr = unix.Pread(fd, r.readBuf[:], 4000)
	c.newHostCallStint()
	r.writeN, r.writeErr = unix.Pwrite(fd, []byte("XYZ"), 10)
	c.newHostCallStint()
	r.seekOff, r.seekErr = unix.Seek(fd, 0, unix.SEEK_END)
	c.newHostCallStint()
	r.statErr = unix.Fstat(fd, &r.stat)
	c.newHostCallStint()
	_, r.pipeErr = unix.Pread(pipeFD, r.readBuf[:1], 0)
	r.served = c.hostCallsServed.Load() - before
}

// check reports what r got wrong, given that the file held data.
func (r *hostCallResults) check(t *testing.T, f *os.File, data []byte) {
	t.Helper()
	if r.readErr != nil || r.readN != len(r.readBuf) || !bytes.Equal(r.readBuf[:], data[4000:4100]) {
		t.Errorf("pread: got %d, %v, %q; want %d, %q", r.readN, r.readErr, r.readBuf[:], len(r.readBuf), data[4000:4100])
	}
	if r.writeErr != nil || r.writeN != 3 {
		t.Errorf("pwrite: got %d, %v; want 3", r.writeN, r.writeErr)
	}
	if r.seekErr != nil || r.seekOff != int64(len(data)) {
		t.Errorf("lseek: got %d, %v; want %d", r.seekOff, r.seekErr, len(data))
	}
	if r.statErr != nil || r.stat.Size != int64(len(data)) {
		t.Errorf("fstat: got size %d, %v; want %d", r.stat.Size, r.statErr, len(data))
	}
	if r.pipeErr != unix.ESPIPE {
		t.Errorf("pread of a pipe: got %v, want %v", r.pipeErr, unix.ESPIPE)
	}
	got := make([]byte, 16)
	if _, err := f.ReadAt(got, 0); err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	if want := []byte("0123456789XYZdef"); !bytes.Equal(got, want) {
		t.Errorf("file after pwrite: got %q, want %q", got, want)
	}
}

func hostCallPipe(t *testing.T) int {
	var p [2]int
	if err := unix.Pipe(p[:]); err != nil {
		t.Fatalf("Pipe: %v", err)
	}
	t.Cleanup(func() {
		unix.Close(p[0])
		unix.Close(p[1])
	})
	return p[0]
}

// TestHostCalls checks that the bluepill handler makes reads and writes at an
// offset, lseek and fstat for a Sentry thread in guest mode, which stays in
// guest mode, and that their results and errors are those of the calls.
func TestHostCalls(t *testing.T) {
	// The Go runtime may take the thread out of guest mode between the
	// calls (to park it, say), after which they are made in host mode:
	// try a few times for a sequence that stays in guest mode.
	for attempt := 1; ; attempt++ {
		f, data := hostCallFile(t)
		pipeFD := hostCallPipe(t)
		var r hostCallResults
		bluepillTest(t, func(c *vCPU) {
			// Leave the vCPU as the Sentry does while it serves a
			// system call: in guest mode, and not held for user
			// mode.
			c.unlock()
			hostCallSequence(c, int(f.Fd()), pipeFD, &r)
			c.lock()
		})
		r.check(t, f, data)
		if r.served == 5 {
			return
		}
		if attempt == 3 {
			t.Fatalf("host calls served: got %d, want 5", r.served)
		}
		t.Logf("attempt %d: %d host calls served of 5", attempt, r.served)
	}
}

// TestHostCallsDeclined checks that the calls are made in host mode, with the
// same results, when the vCPU is held for user mode and when the most host
// calls run.
func TestHostCallsDeclined(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(c *vCPU) func()
	}{
		{
			name:  "held",
			setup: func(c *vCPU) func() { return func() {} },
		},
		{
			name: "limit",
			setup: func(c *vCPU) func() {
				c.unlock()
				c.machine.hostCalls.Add(c.machine.maxHostCalls)
				return func() {
					c.machine.hostCalls.Add(-c.machine.maxHostCalls)
					c.lock()
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, data := hostCallFile(t)
			pipeFD := hostCallPipe(t)
			var r hostCallResults
			bluepillTest(t, func(c *vCPU) {
				done := tc.setup(c)
				hostCallSequence(c, int(f.Fd()), pipeFD, &r)
				done()
			})
			r.check(t, f, data)
			if r.served != 0 {
				t.Errorf("host calls served: got %d, want 0", r.served)
			}
		})
	}
}

// TestHostCallsBounce checks that BounceToHost returns while the thread makes
// host calls in a loop that the handler serves: a call that finds a waiter
// is declined, and its thread leaves guest mode.
func TestHostCallsBounce(t *testing.T) {
	f, _ := hostCallFile(t)
	fd := int(f.Fd())
	// As TestHostCalls: the Go runtime may take the thread out of guest
	// mode before the handler serves the calls.
	for attempt := 1; ; attempt++ {
		// The thread in guest mode gives the bouncer its vCPU, and the
		// count of host calls served before its loop.
		type loop struct {
			c      *vCPU
			before uint64
		}
		var (
			l       loop
			started atomic.Pointer[loop]
			served  uint64
		)
		done := make(chan struct{})
		// The bouncer starts before the thread enters guest mode: one
		// that the thread started there would make it leave guest mode,
		// as the runtime wakes a thread to run it with a futex call.
		go func() {
			defer close(done)
			// Bounce once the handler serves the calls, or a second
			// on, if the thread left guest mode first.
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				if p := started.Load(); p != nil && p.c.hostCallsServed.Load()-p.before >= 100 {
					break
				}
				runtime.Gosched()
			}
			if p := started.Load(); p != nil {
				p.c.BounceToHost()
			}
		}()
		bluepillTest(t, func(c *vCPU) {
			c.unlock()
			l.c, l.before = c, c.hostCallsServed.Load()
			started.Store(&l)
			var buf [64]byte
			for {
				c.newHostCallStint()
				unix.Pread(fd, buf[:], 0)
				select {
				case <-done:
					served = c.hostCallsServed.Load() - l.before
					c.lock()
					return
				default:
				}
			}
		})
		if served >= 100 {
			return
		}
		if attempt == 3 {
			t.Fatalf("host calls served before the bounce: got %d, want 100 or more", served)
		}
		t.Logf("attempt %d: %d host calls served before the bounce", attempt, served)
	}
}

// TestHostCallsInARow checks that of the reads that a thread in guest mode
// makes in a stint, only the first is a host call, and all return the file's
// data; that the first read of the next stint halts the vCPU at once, as the
// reads came in a row; and that the first read of one stint in hostCallProbe
// is a host call again, after which a stint of one read shows the reads no
// longer come in a row, and the next stint's read is a host call.
func TestHostCallsInARow(t *testing.T) {
	f, data := hostCallFile(t)
	fd := int(f.Fd())
	// As TestHostCalls: the Go runtime may take the thread out of guest
	// mode before a call that the handler would serve.
	for attempt := 1; ; attempt++ {
		var (
			row     uint64
			stints  [hostCallProbe + 1]uint64
			badRead bool
		)
		bluepillTest(t, func(c *vCPU) {
			// stint makes n reads in a stint of their own, as the
			// Sentry makes them for one system call, and returns how
			// many of them the handler served.
			stint := func(n int) uint64 {
				bluepill(c)
				c.newHostCallStint()
				c.unlock()
				before := c.hostCallsServed.Load()
				var buf [100]byte
				for i := 0; i < n; i++ {
					if got, err := unix.Pread(fd, buf[:], 4000); err != nil || got != len(buf) || !bytes.Equal(buf[:], data[4000:4100]) {
						badRead = true
					}
				}
				served := c.hostCallsServed.Load() - before
				c.lock()
				return served
			}
			c.hostCallRowProbes = 0
			row = stint(3)
			for i := range stints {
				stints[i] = stint(1)
			}
		})
		if badRead {
			t.Fatalf("a read returned other than the file's data")
		}
		var want [hostCallProbe + 1]uint64
		want[hostCallProbe-1], want[hostCallProbe] = 1, 1
		if row == 1 && stints == want {
			return
		}
		if attempt == 3 {
			t.Fatalf("host calls served: %d of 3 reads in a row, then %v of a read a stint; want 1, then %v", row, stints, want)
		}
		t.Logf("attempt %d: host calls served: %d of 3 reads in a row, then %v of a read a stint", attempt, row, stints)
	}
}

// TestSwitchToUserStartsHostCallStint checks that a vCPU starts a stint of
// host calls as it enters user mode, after it learns from the stint that
// ends.
func TestSwitchToUserStartsHostCallStint(t *testing.T) {
	applicationTest(t, true, testutil.AddrOfSyscallLoop(), func(c *vCPU, regs *arch.Registers, pt *pagetables.PageTables) bool {
		// A stint that made a host call and a second host-callable
		// call.
		c.hostCallStint, c.hostCallStintServed, c.hostCallRow = 2, true, false
		var si linux.SignalInfo
		if _, err := c.SwitchToUser(ring0.SwitchOpts{
			Registers:          regs,
			FloatingPointState: &dummyFPState,
			PageTables:         pt,
			FullRestore:        true,
		}, &si); err == platform.ErrContextInterrupt {
			return true // Retry.
		} else if err != nil {
			t.Errorf("application syscall failed: %v", err)
		}
		if c.hostCallStint != 0 || c.hostCallStintServed || !c.hostCallRow {
			t.Errorf("after SwitchToUser: stint %d, served %t, row %t; want 0, false, true", c.hostCallStint, c.hostCallStintServed, c.hostCallRow)
		}
		return false
	})
}

// benchmarkHostCalls measures an fstat made by a thread in guest mode, which
// enters guest mode before each with the vCPU held, starts a stint of host
// calls as SwitchToUser does, and leaves the vCPU as the Sentry does while it
// serves a system call (see TestHostCalls), and reports how many of the calls
// the handler served. If declined, the most host calls run, and the handler
// declines each.
func benchmarkHostCalls(b *testing.B, declined bool) {
	f, _ := hostCallFile(b)
	fd := int(f.Fd())
	var (
		st     unix.Stat_t
		served uint64
	)
	bluepillTest(b, func(c *vCPU) {
		if declined {
			c.machine.hostCalls.Add(c.machine.maxHostCalls)
		}
		before := c.hostCallsServed.Load()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			c.lock()
			bluepill(c)
			c.newHostCallStint()
			c.unlock()
			unix.Fstat(fd, &st)
		}
		b.StopTimer()
		served = c.hostCallsServed.Load() - before
		if declined {
			c.machine.hostCalls.Add(-c.machine.maxHostCalls)
		}
		c.lock()
	})
	b.ReportMetric(float64(served)/float64(b.N), "served/op")
}

// BenchmarkHostCall measures a host call that the handler serves.
func BenchmarkHostCall(b *testing.B) {
	benchmarkHostCalls(b, false)
}

// BenchmarkHostCallDeclined measures a call made while the most host calls
// run, which the thread makes as it made every one before host calls: it
// leaves guest mode, makes the call, and enters guest mode again.
func BenchmarkHostCallDeclined(b *testing.B) {
	benchmarkHostCalls(b, true)
}

// BenchmarkHostCallHostMode measures the fstat made in host mode.
func BenchmarkHostCallHostMode(b *testing.B) {
	f, _ := hostCallFile(b)
	fd := int(f.Fd())
	var st unix.Stat_t
	for i := 0; i < b.N; i++ {
		unix.Fstat(fd, &st)
	}
}
