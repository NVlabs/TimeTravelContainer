// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64

package cpuid

import "testing"

// stubTestIns are the leaves of the test feature sets and around them, with
// subleaves, and garbage in ECX.
func stubTestIns() []In {
	var ins []In
	for _, eax := range []uint32{0, 1, 2, 4, 7, 0xb, 0xd, 0x1f, 0x20, 0x40000000, 0x80000000, 0x80000001, 0x80000007, 0x80000008, 0x8000001e} {
		for _, ecx := range []uint32{0, 1, 2, 3, 0x5ca1c858} {
			ins = append(ins, In{Eax: eax, Ecx: ecx})
		}
	}
	return ins
}

// TestStubShareableAnswers checks that what StubShareable allows a platform's
// threads to answer is what the Sentry answers every task with, whatever CPU
// it runs on, and whatever ECX holds where it says ECX does not matter.
func TestStubShareableAnswers(t *testing.T) {
	for _, vendor := range []string{"GenuineIntel", "AuthenticAMD"} {
		fs := topologyTestFeatureSet(vendor, 0x1f)
		for _, host := range []bool{false, true} {
			views := []CPUTopologyView{
				{Host: host, CPU: 0, NumCPUs: 12, APICID: 0},
				{Host: host, CPU: 7, NumCPUs: 12, APICID: 7, Core: 3, Node: 1},
			}
			for _, in := range stubTestIns() {
				shareable, anyEcx := fs.StubShareable(in)
				if !shareable {
					continue
				}
				if host && (in.Eax == uint32(intelX2APICInfo) || in.Eax == v2ExtendedTopology || in.Eax == amdExtendedAPICID) {
					t.Fatalf("%s: %+v shareable, but Fix queries the host's CPU for it", vendor, in)
				}
				want := views[0].Fix(fs, in, fs.Query(in))
				for _, v := range views[1:] {
					if got := v.Fix(fs, in, fs.Query(in)); got != want {
						t.Errorf("%s host %v: %+v shareable, but CPU %d gets %+v where CPU 0 gets %+v", vendor, host, in, v.CPU, got, want)
					}
				}
				if anyEcx {
					other := In{Eax: in.Eax, Ecx: in.Ecx ^ 0x1234567}
					if got := views[0].Fix(fs, other, fs.Query(other)); got != want {
						t.Errorf("%s host %v: %+v answered whatever ECX is, but ECX %#x gets %+v, not %+v", vendor, host, in, other.Ecx, got, want)
					}
				}
			}
		}
	}
}

func TestStubShareableLeaves(t *testing.T) {
	fs := topologyTestFeatureSet("GenuineIntel", 0x1f)
	for _, tc := range []struct {
		in                In
		shareable, anyEcx bool
	}{
		{In{Eax: 0, Ecx: 0x5ca1df6e}, true, true},
		{In{Eax: 1}, false, false},
		{In{Eax: 4, Ecx: 2}, true, false},
		{In{Eax: 7, Ecx: 1}, true, false},
		{In{Eax: 0xb, Ecx: 1}, false, false},
		{In{Eax: 0x1f}, false, false},
		// Beyond the highest basic and extended leaves.
		{In{Eax: 0x20}, false, false},
		{In{Eax: 0x40000000}, false, false},
		{In{Eax: 0x8000001e}, false, false},
		{In{Eax: 0x80000008, Ecx: 9}, true, true},
	} {
		shareable, anyEcx := fs.StubShareable(tc.in)
		if shareable != tc.shareable || anyEcx != tc.anyEcx {
			t.Errorf("StubShareable(%+v) = %v, %v; want %v, %v", tc.in, shareable, anyEcx, tc.shareable, tc.anyEcx)
		}
	}
	native := FeatureSet{Function: &Native{}}
	if shareable, _ := native.StubShareable(In{Eax: 0}); shareable {
		t.Errorf("a native feature set's leaf 0 is shareable")
	}
}

func TestStubTag(t *testing.T) {
	fs := topologyTestFeatureSet("GenuineIntel", 0x1f)
	tag := fs.StubTag(false, 12)
	if tag == 0 {
		t.Fatalf("StubTag of a Static feature set is 0")
	}
	if got := topologyTestFeatureSet("GenuineIntel", 0x1f).StubTag(false, 12); got != tag {
		t.Errorf("StubTag of an equal feature set = %#x, want %#x", got, tag)
	}
	if fs.StubTag(true, 12) == tag || fs.StubTag(false, 13) == tag {
		t.Errorf("StubTag is the same for another topology view")
	}
	other := topologyTestFeatureSet("GenuineIntel", 0x1f)
	other.Function.(Static)[In{Eax: 4, Ecx: 1}] = Out{Eax: 1}
	if other.StubTag(false, 12) == tag {
		t.Errorf("StubTag is the same for a feature set with another answer")
	}
	if got := (FeatureSet{Function: &Native{}}).StubTag(false, 12); got != 0 {
		t.Errorf("StubTag of a native feature set = %#x, want 0", got)
	}
}
