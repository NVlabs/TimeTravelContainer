// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tcpip

import (
	"math"
	"math/rand"
	"testing"
	"time"
)

// monotonicEdges are readings and durations at and around zero and the ends
// of int64.
var monotonicEdges = []int64{
	math.MinInt64, math.MinInt64 + 1, math.MinInt64 / 2, -1e18, -2, -1, 0, 1, 2,
	1e18, math.MaxInt64 / 2, math.MaxInt64 - 1, math.MaxInt64,
}

// TestMonotonicTimeArithmeticMatchesTime checks Add and Sub against the
// arithmetic of time.Time, which they once used: exact when the result fits
// in int64, the nearest end of int64 when it does not.
func TestMonotonicTimeArithmeticMatchesTime(t *testing.T) {
	values := append([]int64(nil), monotonicEdges...)
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 200; i++ {
		values = append(values, int64(rng.Uint64()))
	}
	for _, a := range values {
		for _, b := range values {
			mt := MonotonicTime{nanoseconds: a}
			want := time.Unix(0, a).Add(time.Duration(b)).Sub(time.Unix(0, 0)).Nanoseconds()
			if got := mt.Add(time.Duration(b)).nanoseconds; got != want {
				t.Fatalf("MonotonicTime(%d).Add(%d) = %d, want %d", a, b, got, want)
			}
			wantSub := time.Unix(0, a).Sub(time.Unix(0, b))
			if got := mt.Sub(MonotonicTime{nanoseconds: b}); got != wantSub {
				t.Fatalf("MonotonicTime(%d).Sub(%d) = %d, want %d", a, b, got, wantSub)
			}
		}
	}
}
