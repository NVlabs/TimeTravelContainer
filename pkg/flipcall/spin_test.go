// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package flipcall

import (
	"testing"
)

func TestNextSpin(t *testing.T) {
	for _, test := range []struct {
		name     string
		spinNS   int64
		waitedNS int64
		want     int64
	}{
		{name: "short wait starts a spin", spinNS: 0, waitedNS: 5_000, want: spinGrowStartNS},
		{name: "wait of spinMaxNS starts a spin", spinNS: 0, waitedNS: spinMaxNS, want: spinGrowStartNS},
		{name: "long wait leaves no spin", spinNS: 0, waitedNS: spinMaxNS + 1, want: 0},
		{name: "short wait doubles the spin", spinNS: 10_000, waitedNS: 20_000, want: 20_000},
		{name: "doubled again", spinNS: 20_000, waitedNS: 30_000, want: 40_000},
		{name: "growth stops at spinMaxNS", spinNS: 40_000, waitedNS: 45_000, want: spinMaxNS},
		{name: "spinMaxNS stays", spinNS: spinMaxNS, waitedNS: 1_000, want: spinMaxNS},
		{name: "long wait halves the spin", spinNS: spinMaxNS, waitedNS: spinMaxNS + 1, want: spinMaxNS / 2},
		{name: "halved again", spinNS: 25_000, waitedNS: 1_000_000, want: 12_500},
		{name: "spin below spinGrowStartNS stops", spinNS: 12_500, waitedNS: 1_000_000, want: 0},
		{name: "smallest spin stops", spinNS: spinGrowStartNS, waitedNS: 1_000_000_000, want: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := nextSpin(test.spinNS, test.waitedNS); got != test.want {
				t.Errorf("nextSpin(%d, %d) = %d, want %d", test.spinNS, test.waitedNS, got, test.want)
			}
		})
	}
}

// TestNextSpinConverges checks that a run of short waits brings the spin to
// spinMaxNS, and a run of long waits stops it, within a few waits each.
func TestNextSpinConverges(t *testing.T) {
	spin := int64(0)
	for i := 0; i < 4; i++ {
		spin = nextSpin(spin, spinMaxNS/5)
	}
	if spin != spinMaxNS {
		t.Errorf("spin after 4 short waits: got %d, want %d", spin, int64(spinMaxNS))
	}
	for i := 0; i < 3; i++ {
		spin = nextSpin(spin, 10*spinMaxNS)
	}
	if spin != 0 {
		t.Errorf("spin after 3 long waits: got %d, want 0", spin)
	}
}
