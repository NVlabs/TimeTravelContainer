// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ktime

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/state"
)

// manualClock is a SampledClock whose time the test sets. A timer of it
// checks for expirations every millisecond while it waits.
type manualClock struct {
	NoClockEvents
	mu  sync.Mutex
	now Time
}

func (c *manualClock) Now() Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) set(ns int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = FromNanoseconds(ns)
}

func (c *manualClock) NewTimer(l Listener) Timer {
	return NewSampledTimer(c, l)
}

func (*manualClock) WallTimeUntil(t, now Time) time.Duration {
	return time.Millisecond
}

// countingListener is a LazyListener whose expirations the test consumes.
type countingListener struct {
	mu      sync.Mutex
	notices int
	pending uint64
}

func (l *countingListener) NotifyTimer(exp uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.notices++
	l.pending += exp
}

func (l *countingListener) TimerExpirationsPending() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pending != 0
}

func (l *countingListener) get() (notices int, pending uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.notices, l.pending
}

// waitForNotices waits up to a few seconds for l to have had want notices.
func waitForNotices(t *testing.T, l *countingListener, want int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if notices, _ := l.get(); notices >= want {
			return
		}
	}
	notices, _ := l.get()
	t.Fatalf("got %d notices, want %d", notices, want)
}

// TestLazyListenerTimerSleepsUntilConsumed: a periodic timer whose
// LazyListener holds expirations does not wake for later ones, which the
// consumer's Consume counts; then it wakes for the next.
func TestLazyListenerTimerSleepsUntilConsumed(t *testing.T) {
	clock := &manualClock{}
	l := &countingListener{}
	timer := clock.NewTimer(l).(*SampledTimer)
	defer timer.Destroy()
	timer.Set(Setting{Enabled: true, Next: FromNanoseconds(10), Period: 10}, nil)

	clock.set(25)
	waitForNotices(t, l, 1)
	if notices, pending := l.get(); notices != 1 || pending != 2 {
		t.Fatalf("after the first expirations: got %d notices of %d, want 1 of 2", notices, pending)
	}

	// Unconsumed, later expirations do not wake the timer.
	clock.set(1000)
	time.Sleep(50 * time.Millisecond)
	if notices, pending := l.get(); notices != 1 || pending != 2 {
		t.Fatalf("while expirations are pending: got %d notices of %d, want 1 of 2", notices, pending)
	}

	// Consume counts them: 10, 20, ..., 1000.
	var consumed uint64
	timer.Consume(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		consumed, l.pending = l.pending, 0
	})
	if consumed != 100 {
		t.Fatalf("consumed %d expirations, want 100", consumed)
	}

	// The timer wakes for the next.
	clock.set(1010)
	waitForNotices(t, l, 3)
	if _, pending := l.get(); pending != 1 {
		t.Fatalf("after the next expiration: got %d pending, want 1", pending)
	}
}

// TestNonLazyListenerTimerKeepsWaking: a Listener that is not lazy is
// notified of expirations whether or not it consumed the earlier ones.
func TestNonLazyListenerTimerKeepsWaking(t *testing.T) {
	clock := &manualClock{}
	l := &countingListener{}
	timer := clock.NewTimer(struct{ Listener }{l}).(*SampledTimer)
	defer timer.Destroy()
	timer.Set(Setting{Enabled: true, Next: FromNanoseconds(10), Period: 10}, nil)
	clock.set(25)
	waitForNotices(t, l, 1)
	clock.set(1000)
	waitForNotices(t, l, 2)
	if _, pending := l.get(); pending != 100 {
		t.Fatalf("got %d expirations, want 100", pending)
	}
}

func TestDestroyRestoredTimerBeforeResume(t *testing.T) {
	timer := &SampledTimer{pauseState: timerPaused}
	timer.Destroy()
	if got, want := timer.pauseState, timerDestroyed; got != want {
		t.Fatalf("pauseState after Destroy: got %v, want %v", got, want)
	}
}

func TestSampledTimerStateSaveConcurrentMutation(t *testing.T) {
	timer := &SampledTimer{}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := int64(0); ; i++ {
			select {
			case <-done:
				return
			default:
			}
			timer.mu.Lock()
			timer.setting = Setting{Enabled: i&1 != 0, Next: FromNanoseconds(i), Period: 2}
			timer.pauseState = timerPauseState(i % int64(timerDestroyed+1))
			timer.mu.Unlock()
		}
	}()
	for i := 0; i < 100; i++ {
		var buf bytes.Buffer
		if _, err := state.Save(context.Background(), &buf, timer); err != nil {
			close(done)
			wg.Wait()
			t.Fatalf("state.Save: %v", err)
		}
	}
	close(done)
	wg.Wait()
}
