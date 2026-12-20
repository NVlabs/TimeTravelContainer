// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kvm

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/ring0"
	"gvisor.dev/gvisor/pkg/ring0/pagetables"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/arch/fpu"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/platform/kvm/testutil"
	"gvisor.dev/gvisor/pkg/sentry/platform/platformdesc"
)

// TestTimeSlice runs more threads that spin in application code, never
// trapping, than the machine has vCPUs: the machine must give each of them a
// vCPU in turn. Without time slices, the threads that get no vCPU first wait
// for one for good.
func TestTimeSlice(t *testing.T) {
	desc, err := platformdesc.Lookup("kvm")
	if err != nil {
		t.Fatalf("error looking up platform: %v", err)
	}
	deviceFile, err := desc.OpenDevice("")
	if err != nil {
		t.Fatalf("error opening device file: %v", err)
	}
	k, err := New(deviceFile, Config{})
	if err != nil {
		t.Fatalf("error creating KVM instance: %v", err)
	}
	m := k.machine
	defer m.Destroy()

	as, err := k.NewAddressSpace()
	if err != nil {
		t.Fatalf("can't create new address space: %v", err)
	}
	localAS := as.(*addressSpace)
	pt := localAS.pageTables
	applyPhysicalRegions(func(pr physicalRegion) bool {
		pt.Map(hostarch.Addr(pr.virtual), pr.length, pagetables.MapOpts{
			AccessType: hostarch.AnyAccess,
			User:       true,
		}, pr.physical)
		return true // Keep iterating.
	})

	// Leave the threads below two vCPUs, or as many as are in use already.
	m.mu.Lock()
	m.maxVCPUs = max(2, m.usedVCPUs)
	vCPUs := m.maxVCPUs
	m.mu.Unlock()
	threads := vCPUs + 2

	const turns = 3
	var (
		stop atomic.Bool
		got  = make([]atomic.Int32, threads)
		wg   sync.WaitGroup
	)
	for i := 0; i < threads; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var regs arch.Registers
			testutil.SetTestTarget(&regs, testutil.AddrOfSpinLoop())
			fp := fpu.NewState()
			for !stop.Load() {
				// As platformContext.Switch does.
				c := m.Get()
				got[i].Add(1)
				c.active.set(localAS)
				var si linux.SignalInfo
				_, err := c.SwitchToUser(ring0.SwitchOpts{
					Registers:          &regs,
					FloatingPointState: &fp,
					PageTables:         pt,
					Flush:              localAS.Touch(c),
				}, &si)
				c.active.set(nil)
				c.userExits.Add(1)
				m.Put(c)
				if err != platform.ErrContextInterrupt {
					t.Errorf("thread %d: got %v, wanted %v", i, err, platform.ErrContextInterrupt)
					return
				}
			}
		}(i)
	}

	// Wait for every thread to get a vCPU a few times.
	deadline := time.Now().Add(30 * time.Second)
	for i := 0; i < threads; {
		if got[i].Load() >= turns {
			i++
			continue
		}
		if time.Now().After(deadline) {
			counts := make([]int32, threads)
			for j := range counts {
				counts[j] = got[j].Load()
			}
			t.Errorf("threads got vCPUs %v times in 30 s, wanted %d times each", counts, turns)
			break
		}
		time.Sleep(time.Millisecond)
	}

	// Stop the threads: those that run spin until they are bounced.
	stop.Store(true)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	for {
		select {
		case <-done:
			return
		case <-time.After(time.Millisecond):
		}
		m.mu.RLock()
		used := m.vCPUsByID[:m.usedVCPUs]
		m.mu.RUnlock()
		for _, c := range used {
			c.BounceToKernel()
		}
	}
}
