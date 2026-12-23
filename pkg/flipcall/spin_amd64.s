// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

#include "textflag.h"

// See spin.go:spinPause.
TEXT ·spinPause(SB),NOSPLIT|NOFRAME,$0
	PAUSE
	RET
