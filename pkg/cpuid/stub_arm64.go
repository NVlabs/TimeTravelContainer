// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build arm64

package cpuid

// StubTag returns 0: ARM64 has no CPUID instruction for a platform's threads
// to answer.
func (fs FeatureSet) StubTag(host bool, numCPUs uint32) uint64 {
	return 0
}
