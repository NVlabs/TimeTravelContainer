// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package flipcall

import (
	"testing"
	"time"
)

// TestSpinFindsControlWithoutWake checks that an Endpoint that spins for
// control finds control that its peer returns without FUTEX_WAKE, which an
// Endpoint asleep in FUTEX_WAIT would never see, and that a spin that found
// control stays as it is.
func TestSpinFindsControlWithoutWake(t *testing.T) {
	c := newTestConnection(t)
	defer c.destroy()

	// A spin far longer than the test, so that only finding control ends it.
	const spinNS = int64(time.Hour)
	c.serverEP.spinNS = spinNS
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		done <- c.serverEP.futexWaitUntilActive()
	}()
	// Return control once the server waits for it, rather than before the
	// server looks.
	<-started
	time.Sleep(50 * time.Millisecond)
	if err := c.clientEP.futexSetPeerActive(); err != nil {
		t.Fatalf("clientEP.futexSetPeerActive() failed: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serverEP.futexWaitUntilActive() failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		// The server sleeps in FUTEX_WAIT; wake it so that the test ends.
		if err := c.clientEP.futexWakePeer(); err != nil {
			t.Errorf("clientEP.futexWakePeer() failed: %v", err)
		}
		<-done
		t.Fatalf("server did not find control returned without FUTEX_WAKE in 10s")
	}
	if got := c.serverEP.spinNS; got != spinNS {
		t.Errorf("spin after a spin found control: got %d, want %d", got, spinNS)
	}
}

// TestSpinShrinksAfterLongWait checks that an Endpoint whose peer returns
// control long after its spin ends spins less in its next wait.
func TestSpinShrinksAfterLongWait(t *testing.T) {
	// A try in which the server finds control without sleeping, as when the
	// host keeps its goroutine from running for as long as the client waits
	// before it returns control, says nothing about what a sleep teaches the
	// server; try again then.
	const tries = 5
	for try := 0; try < tries; try++ {
		got := shrinkTry(t)
		if got == spinMaxNS {
			t.Logf("try %d: the server did not sleep", try)
			continue
		}
		if want := int64(spinMaxNS / 2); got != want {
			t.Fatalf("spin after a wait of 100ms: got %d, want %d", got, want)
		}
		return
	}
	t.Fatalf("the spin stayed %d after %d waits of 100ms", int64(spinMaxNS), tries)
}

// shrinkTry returns the spin of a server Endpoint that spun spinMaxNS in a
// wait for control that the client returned 100ms after the wait began.
func shrinkTry(t *testing.T) int64 {
	c := newTestConnection(t)
	defer c.destroy()

	c.serverEP.spinNS = spinMaxNS
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		done <- c.serverEP.futexWaitUntilActive()
	}()
	<-started
	time.Sleep(100 * time.Millisecond)
	if err := c.clientEP.futexSetPeerActive(); err != nil {
		t.Fatalf("clientEP.futexSetPeerActive() failed: %v", err)
	}
	if err := c.clientEP.futexWakePeer(); err != nil {
		t.Fatalf("clientEP.futexWakePeer() failed: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("serverEP.futexWaitUntilActive() failed: %v", err)
	}
	return c.serverEP.spinNS
}
