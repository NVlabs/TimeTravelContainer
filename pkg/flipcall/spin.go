// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package flipcall

// An Endpoint that waits for control spins for it before it sleeps in
// FUTEX_WAIT, and adapts how long it spins to how soon its peer returned
// control in its last waits, as KVM adapts how long a vCPU polls before it
// halts (Linux virt/kvm/kvm_main.c:kvm_vcpu_halt()). A peer that returns
// control to a sleeping Endpoint must wake it, which costs both sides system
// calls and costs the call the time the woken thread takes to run again,
// often more than a gofer takes to serve the call.
const (
	// spinGrowStartNS is how long, in nanoseconds, an Endpoint that did not
	// spin spins once it finds that a spin would have found control. A spin
	// that would shrink below it stops.
	spinGrowStartNS = 10_000

	// spinMaxNS is the longest an Endpoint spins, in nanoseconds. A wait
	// longer than spinMaxNS halves the spin.
	spinMaxNS = 50_000
)

// nextSpin returns how long, in nanoseconds, an Endpoint spins in its next
// wait for control, given how long it spun in its last wait, spinNS, which
// ended with the Endpoint asleep in FUTEX_WAIT, and how long that wait took,
// waitedNS. (A spin that found control stays as it is.)
//
// A wait that took no longer than spinMaxNS, which a longer spin would have
// found, doubles the spin, from spinGrowStartNS and up to spinMaxNS; a longer
// wait halves it.
func nextSpin(spinNS, waitedNS int64) int64 {
	switch {
	case waitedNS <= spinMaxNS:
		spinNS *= 2
		if spinNS < spinGrowStartNS {
			spinNS = spinGrowStartNS
		}
		if spinNS > spinMaxNS {
			spinNS = spinMaxNS
		}
		return spinNS
	default:
		spinNS /= 2
		if spinNS < spinGrowStartNS {
			spinNS = 0
		}
		return spinNS
	}
}

// spinPause tells the CPU that its thread spins (PAUSE on amd64, YIELD on
// arm64), which leaves more of a core to its other hardware thread and
// speeds the thread's exit from the spin. It is implemented in assembly.
func spinPause()
