// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build arm64

package systrap

import (
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// emulateCPUID returns what platform.TryCPUIDEmulate does: ARM64 has no
// CPUID, nor answers to it for stub threads to give.
func (s *subprocess) emulateCPUID(ctx context.Context, c *platformContext, mm platform.MemoryManager, ac *arch.Context64, tag uint64) bool {
	return platform.TryCPUIDEmulate(ctx, mm, ac)
}
