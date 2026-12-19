// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package bufcharge

import "testing"

// counter is an Accounter that counts what it holds.
type counter struct {
	held int64
}

func (c *counter) HoldKernelBytes(n int64)    { c.held += n }
func (c *counter) ReleaseKernelBytes(n int64) { c.held -= n }

func check(t *testing.T, when string, a *counter, c *Charge, want int64) {
	t.Helper()
	if a.held != want || c.Held() != want {
		t.Errorf("%s: the accounter holds %d and the charge %d, want %d", when, a.held, c.Held(), want)
	}
}

// A buffer counts what it holds beyond a batch, and stops counting it as it
// drains, what it held last first.
func TestChargeCountsBeyondABatch(t *testing.T) {
	a := &counter{}
	var c Charge
	c.Add(a, Batch-1)
	check(t, "less than a batch held", a, &c, 0)
	c.Sub(Batch - 1)
	check(t, "less than a batch drained", a, &c, 0)
	c.Add(a, Batch-1)
	c.Add(a, 1)
	check(t, "a batch held", a, &c, Batch)
	c.Add(a, 100)
	check(t, "a batch and 100 bytes held", a, &c, Batch)
	c.Sub(50)
	check(t, "50 bytes drained", a, &c, Batch)
	c.Sub(Batch)
	check(t, "a batch more drained", a, &c, 50)
	c.Add(a, 3*Batch)
	check(t, "3 batches more held", a, &c, 3*Batch+50)
	c.Clear()
	check(t, "cleared", a, &c, 0)
}

// A restored buffer, whose Charge counted nothing of what it holds, stops
// counting no more than it counted since.
func TestRestoredChargeReleasesNoMoreThanItCounted(t *testing.T) {
	a := &counter{}
	var c Charge
	c.Sub(10 * Batch)
	check(t, "restored bytes drained", a, &c, 0)
	c.Add(a, 2*Batch)
	c.Sub(3 * Batch)
	check(t, "more drained than held since", a, &c, 0)
	c.Add(a, 2*Batch)
	c.Clear()
	check(t, "cleared", a, &c, 0)
}

// A buffer counts with the Accounter that it counts with until it counts
// nothing.
func TestChargeKeepsItsAccounter(t *testing.T) {
	first, second := &counter{}, &counter{}
	var c, d Charge
	c.Add(first, 2*Batch)
	d.Add(second, Batch)
	c.Add(second, Batch)
	if first.held != 3*Batch || second.held != Batch {
		t.Errorf("held: the accounters hold %d and %d, want %d and %d", first.held, second.held, 3*Batch, Batch)
	}
	c.Clear()
	d.Clear()
	if first.held != 0 || second.held != 0 {
		t.Errorf("all cleared: the accounters hold %d and %d, want none", first.held, second.held)
	}
	c.Add(second, Batch)
	check(t, "held again", second, &c, Batch)
	c.Clear()
}

// A buffer that counts at once counts every byte it holds.
func TestChargeAddNow(t *testing.T) {
	a := &counter{}
	var c Charge
	c.Add(a, 100)
	c.AddNow(a, 48)
	check(t, "148 bytes held, 48 at once", a, &c, 148)
	c.Sub(48)
	check(t, "48 drained", a, &c, 100)
	c.AddNow(a, 0)
	check(t, "nothing more at once", a, &c, 100)
	c.Clear()
	check(t, "cleared", a, &c, 0)
}

// Without an Accounter, a buffer counts nothing, until it has one.
func TestChargeWithoutAnAccounter(t *testing.T) {
	var c Charge
	c.Add(nil, 2*Batch)
	c.AddNow(nil, 100)
	if got := c.Held(); got != 0 {
		t.Errorf("held without an accounter: Held() = %d, want 0", got)
	}
	c.Sub(Batch)
	c.Clear()
	a := &counter{}
	c.Add(a, Batch)
	check(t, "a batch held with an accounter", a, &c, Batch)
	c.Add(nil, Batch)
	check(t, "a batch more held without one", a, &c, 2*Batch)
	c.Clear()
	check(t, "cleared", a, &c, 0)
}
