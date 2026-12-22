// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64

package cpuid

import (
	"cmp"
	"encoding/binary"
	"hash/fnv"
	"slices"
)

// StubTag returns a tag of the answers to CPUID that fs, and Fix for a
// CPUTopologyView with Host host and NumCPUs numCPUs, give: two feature sets
// that give different answers to an In that StubShareable allows have
// different tags with the same host and numCPUs. A platform whose threads
// can answer CPUID themselves gives them the answers of the tag of their
// task's feature set. StubTag returns 0 if fs's answers are not fixed, as
// Native's are not: it executes CPUID on the CPU it runs on.
func (fs FeatureSet) StubTag(host bool, numCPUs uint32) uint64 {
	s, ok := fs.Function.(Static)
	if !ok {
		return 0
	}
	ins := make([]In, 0, len(s))
	for in := range s {
		ins = append(ins, in)
	}
	slices.SortFunc(ins, func(a, b In) int {
		return cmp.Or(cmp.Compare(a.Eax, b.Eax), cmp.Compare(a.Ecx, b.Ecx))
	})
	h := fnv.New64a()
	var b [6 * 4]byte
	put := func(words ...uint32) {
		for i, w := range words {
			binary.LittleEndian.PutUint32(b[4*i:], w)
		}
		h.Write(b[:4*len(words)])
	}
	hostWord := uint32(0)
	if host {
		hostWord = 1
	}
	put(hostWord, numCPUs)
	for _, in := range ins {
		out := s[in]
		put(in.Eax, in.Ecx, out.Eax, out.Ebx, out.Ecx, out.Edx)
	}
	return max(h.Sum64(), 1)
}

// StubShareable returns whether every task whose feature set is fs gets the
// same answer to CPUID with in from fs and Fix, whatever CPU it runs on, if
// the Host and NumCPUs of their CPUTopologyViews are the same (see StubTag);
// and, if so, whether it gets that answer whatever in.Ecx is, which Query
// ignores for in.Eax. The leaves that report the task's CPU are not, nor are
// those beyond fs's highest basic and extended leaves, which programs do not
// look for answers in.
func (fs FeatureSet) StubShareable(in In) (shareable, anyEcx bool) {
	if _, ok := fs.Function.(Static); !ok {
		return false, false
	}
	maxBasic, _, _, _ := fs.query(vendorID)
	maxExtended, _, _, _ := fs.query(extendedFunctionInfo)
	if in.Eax < uint32(extendedStart) && in.Eax > maxBasic || in.Eax >= uint32(extendedStart) && in.Eax > maxExtended {
		return false, false
	}
	switch cpuidFunction(in.Eax) {
	case featureInfo, intelX2APICInfo, v2ExtendedTopology, amdExtendedAPICID:
		// The CPU's (x2)APIC ID, core and node: see Fix.
		return false, false
	}
	probe := In{Eax: in.Eax, Ecx: 1}
	probe.normalize()
	return true, probe.Ecx == 0
}
