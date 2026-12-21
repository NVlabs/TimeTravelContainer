// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64
// +build amd64

package systrap

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

// TestMeasureTSCFreq checks that measureTSCFreq finds the rate at which the
// TSC ticks, from the reading the package took as it was initialized and from
// a reading tscFreqWindow before, against the ticks it counts over a hundred
// times as long.
func TestMeasureTSCFreq(t *testing.T) {
	for _, tc := range []struct {
		name    string
		measure func() uint64
	}{
		{"SinceInit", measureTSCFreq},
		{"OverWindow", func() uint64 { return tscFreqSince(tscAt(tscBase)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var misses []string
			// The test's thread may be descheduled as it reads the clock and
			// the TSC, on a busy host: one try of three within 2% is enough.
			for try := 0; try < 3; try++ {
				freq := tc.measure()
				t0, c0 := tscAt(tscBase)
				for time.Since(tscBase) < time.Duration(t0)+100*tscFreqWindow {
				}
				t1, c1 := tscAt(tscBase)
				want := float64(c1-c0) * float64(time.Second) / float64(t1-t0)
				if math.Abs(float64(freq)-want) <= 0.02*want {
					return
				}
				misses = append(misses, fmt.Sprintf("%d Hz against %.0f Hz over %v", freq, want, time.Duration(t1-t0)))
			}
			t.Errorf("found %s; want within 2%%", strings.Join(misses, ", "))
		})
	}
}

// TestTSCFreqSinceWaits checks that tscFreqSince counts the TSC's ticks over
// tscFreqWindow at least. Where the monotonic clock is the TSC's, as here, a
// shorter count finds the same rate; a host with a coarser clock needs it.
func TestTSCFreqSinceWaits(t *testing.T) {
	start := time.Now()
	tscFreqSince(tscAt(tscBase))
	if d := time.Since(start); d < tscFreqWindow {
		t.Errorf("tscFreqSince took %v; want %v at least", d, time.Duration(tscFreqWindow))
	}
}
