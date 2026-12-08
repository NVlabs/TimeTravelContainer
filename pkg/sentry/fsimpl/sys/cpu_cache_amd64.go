// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64

package sys

import (
	"gvisor.dev/gvisor/pkg/cpuid"
)

// cpuCaches returns the caches that fs, the sandbox's CPUID, describes, in the
// order Linux numbers them (arch/x86/kernel/cpu/cacheinfo.c): Intel's
// deterministic cache parameters (leaf 4), or AMD's L1, L2 and L3 information
// (leaves 0x80000005 and 0x80000006), the cache leaves that the sandbox's
// CPUID passes on.
func cpuCaches(fs cpuid.FeatureSet) []cacheLevel {
	switch {
	case fs.Intel():
		return intelCaches(fs)
	case fs.AMD():
		return amdCaches(fs)
	}
	return nil
}

func intelCaches(fs cpuid.FeatureSet) []cacheLevel {
	if fs.Query(cpuid.In{Eax: 0}).Eax < 4 {
		return nil
	}
	var caches []cacheLevel
	for i := uint32(0); i < 16; i++ {
		out := fs.Query(cpuid.In{Eax: 4, Ecx: i})
		c := cacheLevel{
			level:      (out.Eax >> 5) & 0x7,
			lineSize:   out.Ebx&0xfff + 1,
			partitions: (out.Ebx>>12)&0x3ff + 1,
			ways:       (out.Ebx>>22)&0x3ff + 1,
			sets:       out.Ecx + 1,
		}
		switch out.Eax & 0x1f {
		case 0:
			return caches
		case 1:
			c.typ = "Data"
		case 2:
			c.typ = "Instruction"
		case 3:
			c.typ = "Unified"
		default:
			continue
		}
		c.size = uint64(c.lineSize) * uint64(c.partitions) * uint64(c.ways) * uint64(c.sets)
		caches = append(caches, c)
	}
	return caches
}

// amdWays decodes the associativity of AMD's L2 and L3 information, 0 for
// unknown and 0xffff for fully associative (AMD64 Architecture Programmer's
// Manual, CPUID Fn8000_0006).
var amdWays = [16]uint32{1: 1, 2: 2, 3: 3, 4: 4, 5: 6, 6: 8, 8: 16, 0xa: 32, 0xb: 48, 0xc: 64, 0xd: 96, 0xe: 128, 0xf: 0xffff}

func amdCaches(fs cpuid.FeatureSet) []cacheLevel {
	if fs.Query(cpuid.In{Eax: 0x80000000}).Eax < 0x80000006 {
		return nil
	}
	l1 := fs.Query(cpuid.In{Eax: 0x80000005})
	l23 := fs.Query(cpuid.In{Eax: 0x80000006})
	var caches []cacheLevel
	add := func(level uint32, typ string, sizeKB, lineSize, linesPerTag, ways uint32) {
		if sizeKB == 0 || lineSize == 0 {
			return
		}
		c := cacheLevel{
			level:      level,
			typ:        typ,
			lineSize:   lineSize,
			partitions: max(linesPerTag, 1),
			size:       uint64(sizeKB) << 10,
		}
		lines := uint32(c.size / uint64(lineSize))
		switch ways {
		case 0xff, 0xffff:
			// Fully associative: one set of every line.
			c.ways, c.sets = lines, 1
		case 0:
			// Unknown, as when the leaf defers to 0x8000001d, which the
			// sandbox's CPUID does not pass on.
			c.ways = 16
			c.sets = max(lines/c.ways, 1)
		default:
			c.ways = ways
			c.sets = max(lines/c.ways, 1)
		}
		caches = append(caches, c)
	}
	// L1: ECX data, EDX instruction: size in KiB [31:24], associativity
	// [23:16] (0xff fully), lines per tag [15:8], line size [7:0].
	add(1, "Data", l1.Ecx>>24, l1.Ecx&0xff, (l1.Ecx>>8)&0xff, (l1.Ecx>>16)&0xff)
	add(1, "Instruction", l1.Edx>>24, l1.Edx&0xff, (l1.Edx>>8)&0xff, (l1.Edx>>16)&0xff)
	// L2: ECX: size in KiB [31:16], associativity [15:12], lines per tag
	// [11:8], line size [7:0].
	add(2, "Unified", l23.Ecx>>16, l23.Ecx&0xff, (l23.Ecx>>8)&0xf, amdWays[(l23.Ecx>>12)&0xf])
	// L3: EDX: size in 512 KiB [31:18], the rest as L2's.
	add(3, "Unified", (l23.Edx>>18)*512, l23.Edx&0xff, (l23.Edx>>8)&0xf, amdWays[(l23.Edx>>12)&0xf])
	return caches
}
