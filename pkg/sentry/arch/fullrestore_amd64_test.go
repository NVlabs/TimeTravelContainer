// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64

package arch

import "testing"

// TestFullRestore checks when a platform that switches with SYSRET may return
// to the application with it.
func TestFullRestore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(s *State)
		want   bool
	}{
		{name: "after a system call", modify: func(*State) {}, want: false},
		// SYSRET would trap before the instruction at the return address
		// runs, so that a step would stop there again each time.
		{name: "trap flag", modify: func(s *State) {
			s.Regs.Eflags |= eflagsTF
			s.Regs.R11 = s.Regs.Eflags
		}, want: true},
		{name: "resume flag", modify: func(s *State) {
			s.Regs.Eflags |= eflagsRF
			s.Regs.R11 = s.Regs.Eflags
		}, want: true},
		{name: "instruction pointer moved", modify: func(s *State) { s.Regs.Rip += 2 }, want: true},
		{name: "flags changed", modify: func(s *State) { s.Regs.Eflags |= eflagsCF }, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The registers as a system call leaves them: %rcx holds the
			// return address and %r11 the flags.
			s := &State{}
			s.Regs.Rip = 0x401005
			s.Regs.Rcx = s.Regs.Rip
			s.Regs.Eflags = eflagsIF | 0x2
			s.Regs.R11 = s.Regs.Eflags
			s.Regs.Cs = userCS
			s.Regs.Ss = userDS
			tc.modify(s)
			if got := s.FullRestore(); got != tc.want {
				t.Errorf("FullRestore() = %t, want %t", got, tc.want)
			}
		})
	}
}
