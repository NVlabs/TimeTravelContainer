// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

#include "textflag.h"

// func nativeCmpFlags(a, b uint64) uint64
TEXT ·nativeCmpFlags(SB),NOSPLIT,$0-24
	MOVQ a+0(FP), AX
	MOVQ b+8(FP), BX
	CMPQ AX, BX
	PUSHFQ
	POPQ AX
	MOVQ AX, ret+16(FP)
	RET
