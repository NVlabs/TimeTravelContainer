// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

#include "textflag.h"

// See hostcall_amd64.go.
TEXT ·hostCallExit(SB),NOSPLIT|NOFRAME,$0-0
	BYTE $0xe6; BYTE $0x9e // OUT $hostCallPort, AL
	RET
