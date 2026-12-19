// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package bufcharge counts the bytes that kernel buffers hold, such as pipe
// and socket buffers, against a memory limit of the kernel that holds them.
//
// The Sentry counts them against its family's memory limit, as Linux charges
// them to the memory cgroup of the process that fills them. Buffers live in
// the Sentry's heap, outside the memory that the family's commit limit
// counts, and a family filling them filled its host cgroup faster than the
// Sentry checked it: 512 pipes of 1 MiB under systrap, or 128 TCP connections
// over loopback, each filled to 8 MiB, filled a family's 256 MiB cgroup
// between two of its checks, and the host killed the Sentry.
//
// One Sentry runs kernels of different families, each with its own limit, so
// a buffer counts with its own kernel's Accounter, which its users pass it.
package bufcharge

// Accounter counts bytes against a limit.
type Accounter interface {
	// HoldKernelBytes counts n more bytes.
	HoldKernelBytes(n int64)

	// ReleaseKernelBytes stops counting n bytes that HoldKernelBytes
	// counted.
	ReleaseKernelBytes(n int64)
}

// Batch is how many bytes a buffer holds before its Charge counts them. A
// Charge counts every byte of a buffer holding more, but a buffer that fills
// and drains by less touches no counter shared with other buffers: a server
// whose many connections each hold a request at a time counts none of them.
const Batch = 16 << 10

// Charge is what one buffer counts with an Accounter: the bytes it holds,
// less those it has come to hold since it last counted while they are fewer
// than Batch.
//
// A buffer counts nothing of what it holds when it is restored, since Charges
// are not saved, and as it drains it stops counting no more than it counted.
// The zero value counts nothing. Users serialize their calls.
type Charge struct {
	// pending is what the buffer holds that it has not counted.
	pending int64

	// held is what the buffer counts with heldBy.
	held   int64
	heldBy Accounter
}

// Add counts n more bytes that the buffer holds, with a, its kernel's
// Accounter, or none if a is nil. A buffer that counts some bytes already
// counts more with the Accounter that it counts them with.
func (c *Charge) Add(a Accounter, n int64) {
	c.pending += n
	if c.pending >= Batch {
		c.flush(a)
	}
}

// AddNow is Add, but counts the n bytes, with those the buffer holds that it
// has not counted, at once: for a buffer that holds little, of which there may
// be many, as each of a System V message queue's 32000 holds at most 16 KiB by
// default, and that fills by system calls that cost more than a counter shared
// with other buffers.
func (c *Charge) AddNow(a Accounter, n int64) {
	c.pending += n
	c.flush(a)
}

// flush counts what the buffer holds that it has not counted.
func (c *Charge) flush(a Accounter) {
	if c.pending <= 0 {
		return
	}
	if c.held == 0 {
		if a == nil {
			c.pending = 0
			return
		}
		c.heldBy = a
	}
	c.heldBy.HoldKernelBytes(c.pending)
	c.held += c.pending
	c.pending = 0
}

// Sub stops counting n bytes that the buffer no longer holds.
func (c *Charge) Sub(n int64) {
	p := min(n, c.pending)
	c.pending -= p
	if n = min(n-p, c.held); n > 0 {
		c.heldBy.ReleaseKernelBytes(n)
		c.held -= n
	}
}

// Clear stops counting what the buffer held, now that it holds nothing.
func (c *Charge) Clear() {
	c.Sub(c.pending + c.held)
}

// Held returns how many bytes the buffer counts with an Accounter.
func (c *Charge) Held() int64 {
	return c.held
}
