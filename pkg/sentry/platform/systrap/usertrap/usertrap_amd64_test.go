// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64

package usertrap

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/usermem"
)

func TestIsPatchableSyscall(t *testing.T) {
	const sysno = uintptr(202)
	valid := []byte{0xb8, 0xca, 0x00, 0x00, 0x00, 0x0f, 0x05}
	tests := []struct {
		name string
		code []byte
		no   uintptr
		want bool
	}{
		{name: "exact", code: valid, no: sysno, want: true},
		{name: "short", code: valid[:6], no: sysno},
		{name: "unrelated mov opcode", code: []byte{0xb9, 0xca, 0, 0, 0, 0x0f, 0x05}, no: sysno},
		{name: "different immediate", code: []byte{0xb8, 0xcb, 0, 0, 0, 0x0f, 0x05}, no: sysno},
		{name: "not syscall", code: []byte{0xb8, 0xca, 0, 0, 0, 0x0f, 0x04}, no: sysno},
		{name: "high syscall number", code: valid, no: uintptr(1) << 32},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isPatchableSyscall(test.code, test.no); got != test.want {
				t.Fatalf("isPatchableSyscall(%#v, %d) = %t, want %t", test.code, test.no, got, test.want)
			}
		})
	}
}

func TestIsStackMov(t *testing.T) {
	tests := []struct {
		name string
		code []byte
		want bool
	}{
		// glibc 2.41+: __internal_syscall_cancel and __syscall_cancel_arch.
		{name: "load rax", code: []byte{0x48, 0x8b, 0x44, 0x24, 0x20}, want: true},
		{name: "store r11", code: []byte{0x4c, 0x89, 0x5c, 0x24, 0x08}, want: true},
		// syscall(3).
		{name: "load r9", code: []byte{0x4c, 0x8b, 0x4c, 0x24, 0x08}, want: true},
		{name: "load off r12", code: []byte{0x49, 0x8b, 0x44, 0x24, 0x10}, want: true},
		{name: "store rsp", code: []byte{0x48, 0x89, 0x64, 0x24, 0x08}, want: true},
		{name: "load r12", code: []byte{0x4c, 0x8b, 0x64, 0x24, 0x08}, want: true},
		{name: "load rsp", code: []byte{0x48, 0x8b, 0x64, 0x24, 0x08}},
		{name: "32-bit", code: []byte{0x44, 0x8b, 0x44, 0x24, 0x08}},
		{name: "index", code: []byte{0x4a, 0x8b, 0x44, 0x24, 0x08}},
		{name: "lea", code: []byte{0x48, 0x8d, 0x44, 0x24, 0x08}},
		{name: "no displacement", code: []byte{0x48, 0x8b, 0x04, 0x24, 0x90}},
		{name: "32-bit displacement", code: []byte{0x48, 0x8b, 0x84, 0x24, 0x08}},
		{name: "rbp", code: []byte{0x48, 0x8b, 0x45, 0xf8, 0x90}},
		{name: "scaled index", code: []byte{0x48, 0x8b, 0x44, 0x64, 0x08}},
		{name: "mov sysno", code: []byte{0xb8, 0xca, 0x00, 0x00, 0x00}},
		{name: "short", code: []byte{0x48, 0x8b, 0x44, 0x24}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isStackMov(test.code); got != test.want {
				t.Fatalf("isStackMov(%#v) = %t, want %t", test.code, got, test.want)
			}
			code := append(append([]byte(nil), test.code...), 0x0f, 0x05)
			if got := isStackMovSyscall(code); got != test.want {
				t.Fatalf("isStackMovSyscall(%#v) = %t, want %t", code, got, test.want)
			}
		})
	}
	if isStackMovSyscall([]byte{0x48, 0x8b, 0x44, 0x24, 0x20, 0x0f, 0x04}) {
		t.Errorf("isStackMovSyscall accepted sysenter")
	}
}

// TestTrapCode checks the two trap layouts against each other, the trap
// syshandler expects (the sysmsg fields they write must be the same), and
// parseTrap against both.
func TestTrapCode(t *testing.T) {
	const (
		trapAddr = uint64(0x60000 + 3*trapSize)
		retAddr  = uint64(0x7f1234567890)
		sysno    = uint32(202)
	)
	mov := []byte{0x4c, 0x89, 0x5c, 0x24, 0x08}
	sysnoTrap := sysnoTrapCode(trapAddr, retAddr, sysno)
	movTrap := stackMovTrapCode(trapAddr, retAddr, mov)
	for _, trap := range [][]byte{sysnoTrap, movTrap} {
		if len(trap) > trapSize {
			t.Fatalf("trap of %d bytes, more than %d", len(trap), trapSize)
		}
		if got := binary.LittleEndian.Uint64(trap[:8]); got != trapAddr+8 {
			t.Errorf("self pointer %#x, want %#x", got, trapAddr+8)
		}
	}
	// Instruction by instruction: [start, end) in each, the same bytes
	// (opcode and %gs offset or immediate) but in the trap's own fields.
	same := []struct {
		name               string
		sysnoAt, movAt, at int
	}{
		{name: "mov $prep, %gs:state", sysnoAt: 8, movAt: 13, at: 12},
		{name: "mov %rsp, %gs:app_stack", sysnoAt: 20, movAt: 25, at: 9},
		{name: "mov %gs:syshandler_stack, %rsp", sysnoAt: 29, movAt: 34, at: 9},
		{name: "jmp *%gs:syshandler", sysnoAt: 62, movAt: 62, at: 8},
	}
	for _, s := range same {
		if a, b := sysnoTrap[s.sysnoAt:s.sysnoAt+s.at], movTrap[s.movAt:s.movAt+s.at]; !bytes.Equal(a, b) {
			t.Errorf("%s: %x in the stack-mov trap, %x in the sysno trap", s.name, b, a)
		}
	}
	if got := movTrap[8:stackMovTrapResume]; !bytes.Equal(got, mov) {
		t.Errorf("copy of the mov %x, want %x", got, mov)
	}
	// movabs $ret_addr, %rcx; mov %rcx, %gs:ret_addr, with the sysno
	// trap's %rax ones' %gs offset.
	if got, want := movTrap[stackMovTrapRetAddr-2:stackMovTrapRetAddr], []byte{0x48, 0xb9}; !bytes.Equal(got, want) {
		t.Errorf("movabs opcode %x, want %x", got, want)
	}
	if got := binary.LittleEndian.Uint64(movTrap[stackMovTrapRetAddr:]); got != retAddr {
		t.Errorf("return address %#x, want %#x", got, retAddr)
	}
	if got, want := movTrap[53:58], []byte{0x65, 0x48, 0x89, 0x0c, 0x25}; !bytes.Equal(got, want) {
		t.Errorf("store of %%rcx %x, want %x", got, want)
	}
	if a, b := sysnoTrap[53:57], movTrap[58:62]; !bytes.Equal(a, b) {
		t.Errorf("ret_addr offset %x, want the sysno trap's %x", b, a)
	}

	// The trapXorCmp trap is the sysno trap up to its mov of the syscall
	// number, a 7-byte mov of XorCmpSysno, and the same jmp.
	xorCmpTrap := xorCmpTrapCode(trapAddr, retAddr)
	if len(xorCmpTrap) > trapSize {
		t.Fatalf("trapXorCmp trap of %d bytes, more than %d", len(xorCmpTrap), trapSize)
	}
	if !bytes.Equal(xorCmpTrap[:57], sysnoTrap[:57]) {
		t.Errorf("trapXorCmp trap %x, want the sysno trap's %x up to its mov", xorCmpTrap[:57], sysnoTrap[:57])
	}
	if got, want := xorCmpTrap[57:60], []byte{0x48, 0xc7, 0xc0}; !bytes.Equal(got, want) {
		t.Errorf("trapXorCmp mov opcode %x, want %x", got, want)
	}
	if got := uint64(int64(int32(binary.LittleEndian.Uint32(xorCmpTrap[60:64])))); got != XorCmpSysno {
		t.Errorf("trapXorCmp sysno %#x, want %#x", got, XorCmpSysno)
	}
	if !bytes.Equal(xorCmpTrap[64:72], sysnoTrap[62:70]) {
		t.Errorf("trapXorCmp jmp %x, want the sysno trap's %x", xorCmpTrap[64:72], sysnoTrap[62:70])
	}
	// Builds before took a trap for a sysno trap by the opcode of its mov,
	// and for a stack mov trap by its first instruction.
	if xorCmpTrap[57] == 0xb8 || isStackMov(xorCmpTrap[8:stackMovTrapResume]) {
		t.Errorf("trapXorCmp trap %x looks like another kind's", xorCmpTrap)
	}

	// The trapGoSyscall trap runs its copy of the mov, then the sysno
	// trap's instructions, but with the return address stored as an
	// immediate and without a mov of the syscall number, and then the code
	// that its syscall returns to.
	const goSite = uint64(0x4a1b2c)
	goTrap, ok := goSyscallTrapCode(trapAddr, goSite)
	if !ok || len(goTrap) != trapSize {
		t.Fatalf("goSyscallTrapCode = %d bytes, %t; want %d, true", len(goTrap), ok, trapSize)
	}
	if got := binary.LittleEndian.Uint64(goTrap[:8]); got != trapAddr+8 {
		t.Errorf("trapGoSyscall self pointer %#x, want %#x", got, trapAddr+8)
	}
	if got, want := goTrap[8:goSyscallTrapResume], goSyscallCode[:goSyscallMovLen]; !bytes.Equal(got, want) {
		t.Errorf("trapGoSyscall copy of the mov %x, want %x", got, want)
	}
	for _, s := range []struct {
		name          string
		sysnoAt, goAt int
		at            int
	}{
		{name: "mov $prep, %gs:state", sysnoAt: 8, goAt: goSyscallTrapResume, at: 12},
		{name: "mov %rsp, %gs:app_stack", sysnoAt: 20, goAt: 23, at: 9},
		{name: "mov %gs:syshandler_stack, %rsp", sysnoAt: 29, goAt: 32, at: 9},
		{name: "jmp *%gs:syshandler", sysnoAt: 62, goAt: 54, at: 8},
	} {
		if a, b := sysnoTrap[s.sysnoAt:s.sysnoAt+s.at], goTrap[s.goAt:s.goAt+s.at]; !bytes.Equal(a, b) {
			t.Errorf("%s: %x in the trapGoSyscall trap, %x in the sysno trap", s.name, b, a)
		}
	}
	// movq $ret_addr, %gs:ret_addr, with the sysno trap's %gs offset.
	if got, want := goTrap[41:46], []byte{0x65, 0x48, 0xc7, 0x04, 0x25}; !bytes.Equal(got, want) {
		t.Errorf("trapGoSyscall store of the return address %x, want %x", got, want)
	}
	if a, b := sysnoTrap[53:57], goTrap[46:50]; !bytes.Equal(a, b) {
		t.Errorf("trapGoSyscall ret_addr offset %x, want the sysno trap's %x", b, a)
	}
	if got := uint64(int64(int32(binary.LittleEndian.Uint32(goTrap[50:54])))); got != trapAddr+goSyscallTrapRet {
		t.Errorf("trapGoSyscall return address %#x, want %#x", got, trapAddr+goSyscallTrapRet)
	}
	// The Sentry restarts a syscall arch.SyscallWidth before its return
	// address.
	if goSyscallTrapRet-goSyscallTrapRestart != arch.SyscallWidth {
		t.Errorf("trapGoSyscall restarts %d bytes before its return address, want %d", goSyscallTrapRet-goSyscallTrapRestart, arch.SyscallWidth)
	}
	if got, want := goTrap[goSyscallTrapRet:goSyscallTrapBack], goSyscallCode[goSyscallRetOffset:]; !bytes.Equal(got, want) {
		t.Errorf("trapGoSyscall copy of the cmp %x, want %x", got, want)
	}
	for _, j := range []struct {
		name string
		at   int
		want uint64
	}{
		{name: "restart", at: goSyscallTrapRestart, want: trapAddr + goSyscallTrapToSyscall},
		{name: "back", at: goSyscallTrapBack, want: goSite + uint64(len(goSyscallCode))},
		{name: "to the syscall", at: goSyscallTrapToSyscall, want: goSite + goSyscallMovLen},
	} {
		var target uint64
		switch c := goTrap[j.at:]; c[0] {
		case 0xeb:
			target = trapAddr + uint64(j.at) + 2 + uint64(int64(int8(c[1])))
		case 0xe9:
			target = trapAddr + uint64(j.at) + 5 + uint64(int64(int32(binary.LittleEndian.Uint32(c[1:5]))))
		default:
			t.Errorf("trapGoSyscall %s jmp: %x, not a jmp", j.name, c)
			continue
		}
		if target != j.want {
			t.Errorf("trapGoSyscall %s jmp to %#x, want %#x", j.name, target, j.want)
		}
	}
	if goTrap[57] == 0xb8 || isStackMov(goTrap[8:stackMovTrapResume]) {
		t.Errorf("trapGoSyscall trap %x looks like another kind's", goTrap)
	}
	// The jmps back reach any site below 2 GiB, and none far above.
	for _, site := range []uint64{0, 0x400000, math.MaxInt32 - uint64(len(goSyscallCode))} {
		if !goSyscallReachable(site) {
			t.Errorf("goSyscallReachable(%#x) = false", site)
		}
		for _, addr := range []uint64{uint64(trapTableAddrRange.Start), uint64(trapTableAddrRange.End) - trapSize} {
			if _, ok := goSyscallTrapCode(addr, site); !ok {
				t.Errorf("goSyscallTrapCode(%#x, %#x) does not reach", addr, site)
			}
		}
	}
	for _, site := range []uint64{math.MaxInt32 - uint64(len(goSyscallCode)) + 1, 0x7f0000001000} {
		if goSyscallReachable(site) {
			t.Errorf("goSyscallReachable(%#x) = true", site)
		}
	}
	if _, ok := goSyscallTrapCode(trapAddr, 0x7f0000001000); ok {
		t.Errorf("goSyscallTrapCode(%#x, 0x7f0000001000) reaches", trapAddr)
	}

	pad := func(trap []byte) []byte {
		return append(append([]byte(nil), trap...), make([]byte, trapSize-len(trap))...)
	}
	for _, test := range []struct {
		name string
		trap []byte
		want trapInfo
	}{
		{name: "sysno", trap: sysnoTrap, want: trapInfo{kind: trapSysno, patchAddr: retAddr - 7, retAddr: retAddr, original: []byte{0xb8, 0xca, 0, 0, 0, 0x0f, 0x05}}},
		{name: "stack mov", trap: movTrap, want: trapInfo{kind: trapStackMov, patchAddr: retAddr - 7, retAddr: retAddr, original: append(append([]byte(nil), mov...), 0x0f, 0x05)}},
		{name: "xor cmp", trap: xorCmpTrap, want: trapInfo{kind: trapXorCmp, patchAddr: retAddr - 4, retAddr: retAddr, original: xorCmpCode[:]}},
		{name: "go syscall", trap: goTrap, want: trapInfo{kind: trapGoSyscall, patchAddr: goSite, retAddr: trapAddr + goSyscallTrapRet, original: goSyscallCode[:]}},
	} {
		t.Run(test.name, func(t *testing.T) {
			info := parseTrap(hostarch.Addr(trapAddr), pad(test.trap))
			if info.kind != test.want.kind || info.patchAddr != test.want.patchAddr || info.retAddr != test.want.retAddr || !bytes.Equal(info.original, test.want.original) {
				t.Fatalf("parseTrap = %+v, want %+v", info, test.want)
			}
			if info := parseTrap(hostarch.Addr(trapAddr+trapSize), pad(test.trap)); info.kind != trapNone {
				t.Errorf("parseTrap at another address = %d, want trapNone", info.kind)
			}
			if info := parseTrap(hostarch.Addr(0x70000), pad(test.trap)); info.kind != trapNone {
				t.Errorf("parseTrap outside the table = %d, want trapNone", info.kind)
			}
		})
	}
	if info := parseTrap(hostarch.Addr(trapAddr), make([]byte, trapSize)); info.kind != trapNone {
		t.Errorf("parseTrap of zeroes = %d, want trapNone", info.kind)
	}
	broken := pad(movTrap)
	broken[8] = 0x48 // mov 0x8(%rsp),%rsp
	broken[9] = 0x8b
	broken[10] = 0x64
	if info := parseTrap(hostarch.Addr(trapAddr), broken); info.kind != trapNone {
		t.Errorf("parseTrap of a trap loading %%rsp = %d, want trapNone", info.kind)
	}
	broken = pad(xorCmpTrap)
	broken[63] = 0x7f // Another sysno.
	if info := parseTrap(hostarch.Addr(trapAddr), broken); info.kind != trapNone {
		t.Errorf("parseTrap of a trapXorCmp trap with another sysno = %d, want trapNone", info.kind)
	}
	// A return address below the patch's length.
	if info := parseTrap(hostarch.Addr(trapAddr), pad(xorCmpTrapCode(trapAddr, 3))); info.kind != trapNone {
		t.Errorf("parseTrap of a trapXorCmp trap returning to 3 = %d, want trapNone", info.kind)
	}
	if info := parseTrap(hostarch.Addr(trapAddr), pad(sysnoTrapCode(trapAddr, 6, 202))); info.kind != trapNone {
		t.Errorf("parseTrap of a sysno trap returning to 6 = %d, want trapNone", info.kind)
	}
	// A trapGoSyscall trap is checked whole: its jmps to the site must
	// agree, and its other bytes be the trap's.
	for _, at := range []int{goSyscallTrapResume - 1, 20, goSyscallTrapRestart + 1, goSyscallTrapBack - 1, goSyscallTrapToSyscall + 1} {
		broken = append([]byte(nil), goTrap...)
		broken[at]++
		if info := parseTrap(hostarch.Addr(trapAddr), broken); info.kind != trapNone {
			t.Errorf("parseTrap of a trapGoSyscall trap with byte %d changed = %d, want trapNone", at, info.kind)
		}
	}
	// One whose site would be below 0.
	broken, _ = goSyscallTrapCode(trapAddr, 0)
	back := int32(-int64(trapAddr) - goSyscallTrapToSyscall)
	binary.LittleEndian.PutUint32(broken[goSyscallTrapBack+1:], uint32(back))
	if info := parseTrap(hostarch.Addr(trapAddr), broken); info.kind != trapNone {
		t.Errorf("parseTrap of a trapGoSyscall trap of a site below 0 = %d, want trapNone", info.kind)
	}
}

func TestJmpTarget(t *testing.T) {
	code := []byte{0xff, 0x24, 0x25, 0xf0, 0x00, 0x06, 0x00}
	if addr, ok := jmpTarget(code); !ok || addr != 0x600f0 {
		t.Errorf("jmpTarget(%x) = %#x, %t; want 0x600f0, true", code, addr, ok)
	}
	if _, ok := jmpTarget([]byte{0xff, 0x25, 0x25, 0xf0, 0x00, 0x06, 0x00}); ok {
		t.Errorf("jmpTarget accepted a different jmp")
	}
}

// retireMM is the memory of a process at addresses 0 to len(Bytes), with a
// usertrap table at tableAddr, or none if tableAddr is 0.
type retireMM struct {
	usermem.BytesIO
	tableAddr hostarch.Addr
}

func (*retireMM) MMap(context.Context, memmap.MMapOpts) (hostarch.Addr, error) {
	return 0, fmt.Errorf("no mmap")
}

func (m *retireMM) FindVMAByName(_ hostarch.AddrRange, name string) (hostarch.Addr, uint64, error) {
	if m.tableAddr == 0 || name != tableVMAName {
		return 0, 0, fmt.Errorf("no %q", name)
	}
	return m.tableAddr, 0, nil
}

func TestPatchAtTrap(t *testing.T) {
	if patchAtTrap < 3 {
		t.Fatalf("patchAtTrap = %d: the test interleaves two sites' first %d traps", patchAtTrap, patchAtTrap-1)
	}
	var s State
	s.mu.Lock()
	defer s.mu.Unlock()
	const a, b = hostarch.Addr(0x1000), hostarch.Addr(0x2000)
	// Each site counts its own traps: b traps patchAtTrap-2 times among a's.
	for trap := 1; trap < patchAtTrap; trap++ {
		if s.dueForPatchLocked(a) {
			t.Errorf("trap %d at %#x: due for a patch", trap, a)
		}
		if trap < patchAtTrap-1 && s.dueForPatchLocked(b) {
			t.Errorf("trap %d at %#x: due for a patch", trap, b)
		}
	}
	if !s.dueForPatchLocked(a) {
		t.Errorf("trap %d at %#x: not due for a patch", patchAtTrap, a)
	}
	// A site whose patch did not take counts its traps again.
	for trap := 1; trap < patchAtTrap; trap++ {
		if s.dueForPatchLocked(a) {
			t.Errorf("trap %d at %#x after it was due: due for a patch", trap, a)
		}
	}
	if !s.dueForPatchLocked(a) {
		t.Errorf("trap %d at %#x after it was due: not due for a patch", patchAtTrap, a)
	}
	// With maxCountedSites sites counted, a site that is not counted is due
	// at its first trap, and one that is counted is due as before.
	for i := 0; len(s.traps) < maxCountedSites; i++ {
		s.dueForPatchLocked(hostarch.Addr(0x100000 + 8*i))
	}
	const c = hostarch.Addr(0x3000)
	if !s.dueForPatchLocked(c) {
		t.Errorf("first trap at %#x with %d sites counted: not due for a patch", c, maxCountedSites)
	}
	if s.dueForPatchLocked(b) {
		t.Errorf("trap %d at %#x with %d sites counted: due for a patch", patchAtTrap-1, b, maxCountedSites)
	}
	if !s.dueForPatchLocked(b) {
		t.Errorf("trap %d at %#x with %d sites counted: not due for a patch", patchAtTrap, b, maxCountedSites)
	}
	if len(s.traps) != maxCountedSites-1 {
		t.Errorf("%d sites counted, want %d", len(s.traps), maxCountedSites-1)
	}
}

func TestRetireForeign(t *testing.T) {
	const tableAddr = hostarch.Addr(0x60000)
	trapAt := func(trap uint32) hostarch.Addr {
		return tableAddr + hostarch.Addr(trap*trapSize)
	}
	jmpTo := func(trap uint32) []byte {
		code := jmpInst
		binary.LittleEndian.PutUint32(code[jmpInstOpcodeLen:], uint32(trapAt(trap)))
		return code[:]
	}
	mov := []byte{0x4c, 0x89, 0x5c, 0x24, 0x08}
	goTrap := func(trap uint32, site hostarch.Addr) []byte {
		code, ok := goSyscallTrapCode(uint64(trapAt(trap)), uint64(site))
		if !ok {
			t.Fatalf("goSyscallTrapCode(%#x, %#x) does not reach", trapAt(trap), site)
		}
		return code
	}
	sites := []struct {
		name string
		addr hostarch.Addr
		trap []byte
		// code is the site's code before RetireForeign; want, after.
		code, want []byte
	}{
		{
			name: "mov $sysno",
			addr: 0x80010,
			trap: sysnoTrapCode(uint64(trapAt(1)), 0x80010+7, 202),
			code: jmpTo(1),
			want: []byte{0xb8, 0xca, 0, 0, 0, 0x0f, 0x05},
		},
		{
			name: "stack mov",
			addr: 0x80100,
			trap: stackMovTrapCode(uint64(trapAt(2)), 0x80100+7, mov),
			code: jmpTo(2),
			want: append(append([]byte(nil), mov...), 0x0f, 0x05),
		},
		{
			// The application wrote code of its own over the patch.
			name: "changed",
			addr: 0x80200,
			trap: sysnoTrapCode(uint64(trapAt(3)), 0x80200+7, 39),
			code: []byte{0xe8, 1, 2, 3, 4, 0x0f, 0x05},
			want: []byte{0xe8, 1, 2, 3, 4, 0x0f, 0x05},
		},
		{
			name: "xor cmp",
			addr: 0x80400,
			trap: xorCmpTrapCode(uint64(trapAt(4)), 0x80400+4),
			code: xorCmpPatch(trapAt(4)),
			want: xorCmpCode[:],
		},
		{
			// The application changed the guard after the jmp.
			name: "xor cmp changed",
			addr: 0x80500,
			trap: xorCmpTrapCode(uint64(trapAt(5)), 0x80500+4),
			code: append(xorCmpPatch(trapAt(5))[:9], 0x90),
			want: append(xorCmpPatch(trapAt(5))[:9], 0x90),
		},
		{
			name: "go syscall",
			addr: 0x80600,
			trap: goTrap(6, 0x80600),
			code: goSyscallPatch(trapAt(6)),
			want: goSyscallCode[:],
		},
	}
	newMM := func(flags uint32) *retireMM {
		m := &retireMM{BytesIO: usermem.BytesIO{Bytes: make([]byte, 0x81000)}, tableAddr: tableAddr}
		hdr := header{nextTrap: uint32(len(sites)) + 1, flags: flags}
		hdr.MarshalBytes(m.Bytes[tableAddr:])
		for i, s := range sites {
			copy(m.Bytes[trapAt(uint32(i)+1):], s.trap)
			copy(m.Bytes[s.addr:], s.code)
		}
		return m
	}
	// Threads stopped at a trap's first instruction resume at the restored
	// code, one past a stack-mov or trapGoSyscall trap's copy of the mov at
	// its syscall, and one in the code that a trapGoSyscall trap's syscall
	// returns to at the syscall (to redo it), the cmp or past it; threads
	// elsewhere stay.
	threads := []struct {
		ip, want hostarch.Addr
	}{
		{ip: trapAt(1) + 8, want: sites[0].addr},
		{ip: trapAt(2) + 8, want: sites[1].addr},
		{ip: trapAt(2) + stackMovTrapResume, want: sites[1].addr + stackMovLen},
		{ip: trapAt(4) + 8, want: sites[3].addr},
		{ip: trapAt(6) + 8, want: sites[5].addr},
		{ip: trapAt(6) + goSyscallTrapResume, want: sites[5].addr + goSyscallMovLen},
		{ip: trapAt(6) + goSyscallTrapRestart, want: sites[5].addr + goSyscallMovLen},
		{ip: trapAt(6) + goSyscallTrapToSyscall, want: sites[5].addr + goSyscallMovLen},
		{ip: trapAt(6) + goSyscallTrapRet, want: sites[5].addr + goSyscallRetOffset},
		{ip: trapAt(6) + goSyscallTrapBack, want: sites[5].addr + hostarch.Addr(len(goSyscallCode))},
		{ip: trapAt(6) + goSyscallTrapRet + 2, want: trapAt(6) + goSyscallTrapRet + 2},
		{ip: trapAt(1) + 20, want: trapAt(1) + 20},
		{ip: sites[0].addr + 7, want: sites[0].addr + 7},
		{ip: sites[3].addr + 4, want: sites[3].addr + 4},
		{ip: 0x401000, want: 0x401000},
	}
	contexts := func() []*arch.Context64 {
		acs := make([]*arch.Context64, len(threads))
		for i, th := range threads {
			acs[i] = &arch.Context64{}
			acs[i].SetIP(uintptr(th.ip))
		}
		return acs
	}
	ctx := context.Background()

	m := newMM(0)
	table := append([]byte(nil), m.Bytes[tableAddr:trapAt(uint32(len(sites))+1)]...)
	for round := 0; round < 2; round++ {
		acs := contexts()
		if err := RetireForeign(ctx, m, acs); err != nil {
			t.Fatalf("RetireForeign, round %d: %v", round, err)
		}
		for _, s := range sites {
			if got := m.Bytes[s.addr : s.addr+hostarch.Addr(len(s.want))]; !bytes.Equal(got, s.want) {
				t.Errorf("round %d, %s: code %x, want %x", round, s.name, got, s.want)
			}
		}
		for i, th := range threads {
			if got := hostarch.Addr(acs[i].IP()); got != th.want {
				t.Errorf("round %d: a thread at %#x moved to %#x, want %#x", round, th.ip, got, th.want)
			}
		}
		// The table keeps its traps, for copies of a patch elsewhere.
		if got := m.Bytes[tableAddr:trapAt(uint32(len(sites))+1)]; !bytes.Equal(got, table) {
			t.Errorf("round %d: the table changed", round)
		}
	}

	// A table retired when the process set GS has nothing patched.
	m = newMM(headerFlagDisabled)
	if err := RetireForeign(ctx, m, nil); err != nil {
		t.Fatalf("RetireForeign of a disabled table: %v", err)
	}
	if got := m.Bytes[sites[0].addr : sites[0].addr+hostarch.Addr(len(jmpInst))]; !bytes.Equal(got, sites[0].code) {
		t.Errorf("RetireForeign of a disabled table changed %x to %x", sites[0].code, got)
	}

	// Without a table, systrap patched nothing.
	acs := contexts()
	if err := RetireForeign(ctx, &retireMM{BytesIO: usermem.BytesIO{Bytes: make([]byte, 0x1000)}}, acs); err != nil {
		t.Errorf("RetireForeign without a table: %v", err)
	}
	for i, th := range threads {
		if got := hostarch.Addr(acs[i].IP()); got != th.ip {
			t.Errorf("without a table, a thread at %#x moved to %#x", th.ip, got)
		}
	}

	// Builds before the trap at the table's last bytes counted as their
	// last trap one past the table's end. It was written, and is retired,
	// where something was mapped there.
	m = newMM(0)
	hdr := header{nextTrap: trapNR + 1}
	hdr.MarshalBytes(m.Bytes[tableAddr:])
	const pastSite = hostarch.Addr(0x80300)
	copy(m.Bytes[trapAt(trapNR):], sysnoTrapCode(uint64(trapAt(trapNR)), uint64(pastSite)+7, 60))
	copy(m.Bytes[pastSite:], jmpTo(trapNR))
	if err := RetireForeign(ctx, m, nil); err != nil {
		t.Fatalf("RetireForeign of a table of %d traps: %v", trapNR+1, err)
	}
	want := []byte{0xb8, 0x3c, 0, 0, 0, 0x0f, 0x05}
	if got := m.Bytes[pastSite : pastSite+hostarch.Addr(len(jmpInst))]; !bytes.Equal(got, want) {
		t.Errorf("the site of the trap past the table's end: code %x, want %x", got, want)
	}
	m = &retireMM{BytesIO: usermem.BytesIO{Bytes: make([]byte, trapAt(trapNR))}, tableAddr: tableAddr}
	hdr.MarshalBytes(m.Bytes[tableAddr:])
	if err := RetireForeign(ctx, m, nil); err != nil {
		t.Errorf("RetireForeign of a table of %d traps, nothing mapped past it: %v", trapNR+1, err)
	}

	m = newMM(0)
	hdr = header{nextTrap: trapNR + 2}
	hdr.MarshalBytes(m.Bytes[tableAddr:])
	if err := RetireForeign(ctx, m, nil); err == nil {
		t.Errorf("RetireForeign of a table of %d traps succeeded", trapNR+2)
	}
}

func TestRetireForStep(t *testing.T) {
	const tableAddr = hostarch.Addr(0x60000)
	trapAt := func(trap uint32) hostarch.Addr {
		return tableAddr + hostarch.Addr(trap*trapSize)
	}
	jmpTo := func(trap uint32) []byte {
		code := jmpInst
		binary.LittleEndian.PutUint32(code[jmpInstOpcodeLen:], uint32(trapAt(trap)))
		return code[:]
	}
	mov := []byte{0x4c, 0x89, 0x5c, 0x24, 0x08}
	// The trapGoSyscall trap is one whose address guards its patch
	// (guardsGoSyscall), as systrap allocates them.
	const goTrapNum = 14
	if !guardsGoSyscall(trapAt(goTrapNum)) {
		t.Fatalf("trap %d at %#x does not guard a trapGoSyscall patch", goTrapNum, trapAt(goTrapNum))
	}
	goTrap, ok := goSyscallTrapCode(uint64(trapAt(goTrapNum)), 0x80600)
	if !ok {
		t.Fatalf("goSyscallTrapCode(%#x, %#x) does not reach", trapAt(goTrapNum), 0x80600)
	}
	// So is the trapXorCmp trap's (guardsXorCmp), the last one.
	const xorCmpTrapNum = 20
	if !guardsXorCmp(trapAt(xorCmpTrapNum)) {
		t.Fatalf("trap %d at %#x does not guard a trapXorCmp patch", xorCmpTrapNum, trapAt(xorCmpTrapNum))
	}
	sites := []struct {
		addr                  hostarch.Addr
		trap                  uint32
		code, patch, original []byte
	}{
		{addr: 0x80010, trap: 1, code: sysnoTrapCode(uint64(trapAt(1)), 0x80010+7, 202), patch: jmpTo(1), original: []byte{0xb8, 0xca, 0, 0, 0, 0x0f, 0x05}},
		{addr: 0x80100, trap: 2, code: stackMovTrapCode(uint64(trapAt(2)), 0x80100+7, mov), patch: jmpTo(2), original: append(append([]byte(nil), mov...), 0x0f, 0x05)},
		{addr: 0x80400, trap: xorCmpTrapNum, code: xorCmpTrapCode(uint64(trapAt(xorCmpTrapNum)), 0x80400+4), patch: xorCmpPatch(trapAt(xorCmpTrapNum)), original: xorCmpCode[:]},
		{addr: 0x80600, trap: goTrapNum, code: goTrap, patch: goSyscallPatch(trapAt(goTrapNum)), original: goSyscallCode[:]},
	}
	breakpoint := append([]byte{0xcc}, sites[0].patch[1:]...)
	// copyAddr holds a copy of the first site's patch, as GDB steps one.
	const copyAddr = hostarch.Addr(0x80800)
	const none = -1
	for _, tc := range []struct {
		name string
		ip   hostarch.Addr
		// first, if not nil, is the first site's code before the step.
		first []byte
		// restored is the site whose code is restored, wantIP where the
		// context steps from.
		restored int
		wantIP   hostarch.Addr
	}{
		{name: "mov $sysno patch", ip: sites[0].addr, restored: 0, wantIP: sites[0].addr},
		{name: "stack mov patch", ip: sites[1].addr, restored: 1, wantIP: sites[1].addr},
		{name: "xor cmp patch", ip: sites[2].addr, restored: 2, wantIP: sites[2].addr},
		{name: "go syscall patch", ip: sites[3].addr, restored: 3, wantIP: sites[3].addr},
		{name: "mov $sysno trap", ip: trapAt(1) + 8, restored: 0, wantIP: sites[0].addr},
		{name: "stack mov trap", ip: trapAt(2) + 8, restored: 1, wantIP: sites[1].addr},
		{name: "stack mov trap past the mov", ip: trapAt(2) + stackMovTrapResume, restored: 1, wantIP: sites[1].addr + stackMovLen},
		{name: "xor cmp trap", ip: trapAt(xorCmpTrapNum) + 8, restored: 2, wantIP: sites[2].addr},
		{name: "go syscall trap past the mov", ip: trapAt(goTrapNum) + goSyscallTrapResume, restored: 3, wantIP: sites[3].addr + goSyscallMovLen},
		{name: "go syscall trap redoing the syscall", ip: trapAt(goTrapNum) + goSyscallTrapRestart, restored: 3, wantIP: sites[3].addr + goSyscallMovLen},
		{name: "go syscall trap at the cmp", ip: trapAt(goTrapNum) + goSyscallTrapRet, restored: 3, wantIP: sites[3].addr + goSyscallRetOffset},
		{name: "go syscall trap at the jmp back", ip: trapAt(goTrapNum) + goSyscallTrapBack, restored: 3, wantIP: sites[3].addr + hostarch.Addr(len(goSyscallCode))},
		// Where systrap reports a syscall from a trapGoSyscall trap
		// (GoSyscallReturn), and one that it restarts.
		{name: "go syscall patch at the cmp", ip: sites[3].addr + goSyscallRetOffset, restored: 3, wantIP: sites[3].addr + goSyscallRetOffset},
		{name: "go syscall patch at the syscall", ip: sites[3].addr + goSyscallMovLen, restored: 3, wantIP: sites[3].addr + goSyscallMovLen},
		// Where a syscall from a trapXorCmp trap returns, and where one
		// that the Sentry restarts resumes.
		{name: "xor cmp patch at the cmp", ip: sites[2].addr + xorCmpRetOffset, restored: 2, wantIP: sites[2].addr + xorCmpRetOffset},
		{name: "xor cmp patch at the syscall", ip: sites[2].addr + xorCmpSyscallOffset, restored: 2, wantIP: sites[2].addr + xorCmpSyscallOffset},
		{name: "in the jmp of an xor cmp patch", ip: sites[2].addr + hostarch.Addr(jmpInstOpcodeLen), restored: none, wantIP: sites[2].addr + hostarch.Addr(jmpInstOpcodeLen)},
		{name: "in the jmp of a go syscall patch", ip: sites[3].addr + hostarch.Addr(jmpInstOpcodeLen+1), restored: none, wantIP: sites[3].addr + hostarch.Addr(jmpInstOpcodeLen+1)},
		{name: "after an xor cmp patch", ip: sites[2].addr + hostarch.Addr(len(xorCmpCode)), restored: none, wantIP: sites[2].addr + hostarch.Addr(len(xorCmpCode))},
		{name: "guard of another patch", ip: sites[2].addr + 7, restored: none, wantIP: sites[2].addr + 7},
		// The trap of a patch with a breakpoint in it, which its tracer
		// puts back when it removes the breakpoint, stays as it is.
		{name: "trap of a patch with a breakpoint", ip: trapAt(1) + 8, first: breakpoint, restored: none, wantIP: trapAt(1) + 8},
		{name: "trap of a restored patch", ip: trapAt(1) + 8, first: sites[0].original, restored: none, wantIP: sites[0].addr},
		{name: "copy of a patch", ip: copyAddr, restored: none, wantIP: copyAddr},
		{name: "deeper in a trap", ip: trapAt(1) + 20, restored: none, wantIP: trapAt(1) + 20},
		{name: "after a patch", ip: sites[0].addr + 7, restored: none, wantIP: sites[0].addr + 7},
		{name: "unmapped", ip: 0x401000, restored: none, wantIP: 0x401000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &retireMM{BytesIO: usermem.BytesIO{Bytes: make([]byte, 0x81000)}, tableAddr: tableAddr}
			hdr := header{nextTrap: xorCmpTrapNum + 1}
			hdr.MarshalBytes(m.Bytes[tableAddr:])
			for _, s := range sites {
				copy(m.Bytes[trapAt(s.trap):], s.code)
				copy(m.Bytes[s.addr:], s.patch)
			}
			copy(m.Bytes[copyAddr:], sites[0].patch)
			if tc.first != nil {
				copy(m.Bytes[sites[0].addr:], tc.first)
			}
			table := append([]byte(nil), m.Bytes[tableAddr:trapAt(xorCmpTrapNum+1)]...)
			ac := &arch.Context64{}
			ac.SetIP(uintptr(tc.ip))
			cc := &usermem.IOCopyContext{Ctx: context.Background(), IO: m, Opts: usermem.IOOpts{IgnorePermissions: true}}
			if err := retireForStep(cc, ac); err != nil {
				t.Fatalf("retireForStep: %v", err)
			}
			if got := hostarch.Addr(ac.IP()); got != tc.wantIP {
				t.Errorf("the context at %#x steps from %#x, want %#x", tc.ip, got, tc.wantIP)
			}
			for i, s := range sites {
				want := s.patch
				if i == 0 && tc.first != nil {
					want = tc.first
				}
				if i == tc.restored {
					want = s.original
				}
				if got := m.Bytes[s.addr : s.addr+hostarch.Addr(len(want))]; !bytes.Equal(got, want) {
					t.Errorf("site %d: code %x, want %x", i, got, want)
				}
			}
			if got := m.Bytes[copyAddr : copyAddr+hostarch.Addr(len(jmpInst))]; !bytes.Equal(got, sites[0].patch) {
				t.Errorf("the copy of a patch changed to %x", got)
			}
			// The table keeps its traps, for the patches left and copies.
			if got := m.Bytes[tableAddr:trapAt(xorCmpTrapNum+1)]; !bytes.Equal(got, table) {
				t.Errorf("the table changed")
			}
		})
	}
}

func TestUnwindTrapToRedo(t *testing.T) {
	const tableAddr = hostarch.Addr(0x60000)
	trapAt := func(trap uint32) hostarch.Addr {
		return tableAddr + hostarch.Addr(trap*trapSize)
	}
	jmpTo := func(trap uint32) []byte {
		code := jmpInst
		binary.LittleEndian.PutUint32(code[jmpInstOpcodeLen:], uint32(trapAt(trap)))
		return code[:]
	}
	mov := []byte{0x4c, 0x89, 0x5c, 0x24, 0x08}
	const sysnoSite, stackMovSite = hostarch.Addr(0x80010), hostarch.Addr(0x80100)
	sysnoOriginal := []byte{0xb8, 0xca, 0, 0, 0, 0x0f, 0x05}
	stackMovOriginal := append(append([]byte(nil), mov...), 0x0f, 0x05)
	breakpoint := func(code []byte) []byte {
		return append([]byte{0xcc}, code[1:]...)
	}
	for _, tc := range []struct {
		name string
		ip   hostarch.Addr
		// sysno and stackMov are the sites' code.
		sysno, stackMov []byte
		wantIP          hostarch.Addr
	}{
		{name: "patch", ip: trapAt(1) + 8, sysno: jmpTo(1), stackMov: jmpTo(2), wantIP: sysnoSite},
		{name: "original", ip: trapAt(1) + 8, sysno: sysnoOriginal, stackMov: jmpTo(2), wantIP: sysnoSite},
		{name: "breakpoint in the patch", ip: trapAt(1) + 8, sysno: breakpoint(jmpTo(1)), stackMov: jmpTo(2), wantIP: trapAt(1) + 8},
		{name: "changed", ip: trapAt(1) + 8, sysno: []byte{0xe8, 1, 2, 3, 4, 0x0f, 0x05}, stackMov: jmpTo(2), wantIP: trapAt(1) + 8},
		{name: "stack mov patch, past the mov", ip: trapAt(2) + stackMovTrapResume, sysno: jmpTo(1), stackMov: jmpTo(2), wantIP: stackMovSite + stackMovLen},
		{name: "stack mov original, past the mov", ip: trapAt(2) + stackMovTrapResume, sysno: jmpTo(1), stackMov: stackMovOriginal, wantIP: stackMovSite + stackMovLen},
		{name: "breakpoint in the stack mov patch, past the mov", ip: trapAt(2) + stackMovTrapResume, sysno: jmpTo(1), stackMov: breakpoint(jmpTo(2)), wantIP: trapAt(2) + stackMovTrapResume},
		{name: "deeper in a trap", ip: trapAt(1) + 20, sysno: breakpoint(jmpTo(1)), stackMov: jmpTo(2), wantIP: trapAt(1) + 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &retireMM{BytesIO: usermem.BytesIO{Bytes: make([]byte, 0x81000)}, tableAddr: tableAddr}
			hdr := header{nextTrap: 3}
			hdr.MarshalBytes(m.Bytes[tableAddr:])
			copy(m.Bytes[trapAt(1):], sysnoTrapCode(uint64(trapAt(1)), uint64(sysnoSite)+7, 202))
			copy(m.Bytes[trapAt(2):], stackMovTrapCode(uint64(trapAt(2)), uint64(stackMovSite)+7, mov))
			copy(m.Bytes[sysnoSite:], tc.sysno)
			copy(m.Bytes[stackMovSite:], tc.stackMov)
			ac := &arch.Context64{}
			ac.SetIP(uintptr(tc.ip))
			cc := &usermem.IOCopyContext{Ctx: context.Background(), IO: m, Opts: usermem.IOOpts{IgnorePermissions: true}}
			unwindTrapToRedo(cc, ac)
			if got := hostarch.Addr(ac.IP()); got != tc.wantIP {
				t.Errorf("the context at %#x moved to %#x, want %#x", tc.ip, got, tc.wantIP)
			}
		})
	}
}

func TestGoSyscallReturn(t *testing.T) {
	const tableAddr = hostarch.Addr(0x60000)
	trapAt := func(trap uint32) hostarch.Addr {
		return tableAddr + hostarch.Addr(trap*trapSize)
	}
	const sysnoSite = hostarch.Addr(0x80010)
	goSite := func(i uint32) hostarch.Addr {
		return 0x80600 + hostarch.Addr(i)*0x10
	}
	// Trap 1 is a trapSysno trap; traps 2 on, trapGoSyscall traps.
	const goTraps = maxGoSites + 1
	m := &retireMM{BytesIO: usermem.BytesIO{Bytes: make([]byte, 0x81000)}, tableAddr: tableAddr}
	hdr := header{nextTrap: goTraps + 2}
	hdr.MarshalBytes(m.Bytes[tableAddr:])
	copy(m.Bytes[trapAt(1):], sysnoTrapCode(uint64(trapAt(1)), uint64(sysnoSite)+7, 202))
	for i := uint32(0); i < goTraps; i++ {
		code, ok := goSyscallTrapCode(uint64(trapAt(i+2)), uint64(goSite(i)))
		if !ok {
			t.Fatalf("goSyscallTrapCode(%#x, %#x) does not reach", trapAt(i+2), goSite(i))
		}
		copy(m.Bytes[trapAt(i+2):], code)
	}
	cc := &usermem.IOCopyContext{Ctx: context.Background(), IO: m, Opts: usermem.IOOpts{IgnorePermissions: true}}
	// Without a task, GoSyscallReturn reads no trap: it answers from the
	// traps it holds.
	ctx := context.Background()
	s := New()
	ret := uintptr(trapAt(2)) + goSyscallTrapRet
	want := uintptr(goSite(0)) + goSyscallRetOffset
	if got, ok := s.GoSyscallReturn(ctx, ret); ok {
		t.Errorf("GoSyscallReturn(%#x) of a trap not read = %#x, true", ret, got)
	}
	if got, ok := s.addGoSite(cc, uint64(trapAt(2))); !ok || got != want {
		t.Fatalf("addGoSite(%#x) = %#x, %t; want %#x, true", trapAt(2), got, ok, want)
	}
	if got, ok := s.GoSyscallReturn(ctx, ret); !ok || got != want {
		t.Errorf("GoSyscallReturn(%#x) = %#x, %t; want %#x, true", ret, got, ok, want)
	}
	// The syscall of a trap of another kind returns to the code that its
	// patch replaced.
	if got, ok := s.addGoSite(cc, uint64(trapAt(1))); ok {
		t.Errorf("addGoSite(%#x) of a trapSysno trap = %#x, true", trapAt(1), got)
	}
	for _, ip := range []uintptr{uintptr(trapAt(2)) + goSyscallTrapRestart, uintptr(trapAt(2)) + goSyscallTrapResume, want, 0x401000} {
		if got, ok := s.GoSyscallReturn(ctx, ip); ok {
			t.Errorf("GoSyscallReturn(%#x) = %#x, true", ip, got)
		}
	}
	// It holds up to maxGoSites traps, then starts over.
	for i := uint32(1); i < goTraps; i++ {
		if got, ok := s.addGoSite(cc, uint64(trapAt(i+2))); !ok || got != uintptr(goSite(i))+goSyscallRetOffset {
			t.Fatalf("addGoSite(%#x) = %#x, %t; want %#x, true", trapAt(i+2), got, ok, uintptr(goSite(i))+goSyscallRetOffset)
		}
		if got, want := len(*s.goSites.Load()), int(i%maxGoSites)+1; got != want {
			t.Errorf("after %d traps, %d held, want %d", i+1, got, want)
		}
	}
	last := uintptr(trapAt(goTraps+1)) + goSyscallTrapRet
	if got, ok := s.GoSyscallReturn(ctx, last); !ok || got != uintptr(goSite(goTraps-1))+goSyscallRetOffset {
		t.Errorf("GoSyscallReturn(%#x) of the last trap = %#x, %t", last, got, ok)
	}
}

// TestUnwindGoSyscallTrapToRedo checks that unwindTrapToRedo moves a context in
// the code that a trapGoSyscall trap's syscall returns to only to the patch
// or the code that it replaced.
func TestUnwindGoSyscallTrapToRedo(t *testing.T) {
	const tableAddr = hostarch.Addr(0x60000)
	const site = hostarch.Addr(0x80600)
	trapAddr := tableAddr + 2*trapSize
	trap, ok := goSyscallTrapCode(uint64(trapAddr), uint64(site))
	if !ok {
		t.Fatalf("goSyscallTrapCode(%#x, %#x) does not reach", trapAddr, site)
	}
	patch := goSyscallPatch(trapAddr)
	changed := append([]byte{0xe8, 1, 2, 3, 4}, goSyscallCode[5:]...)
	for _, tc := range []struct {
		name   string
		ip     hostarch.Addr
		code   []byte
		wantIP hostarch.Addr
	}{
		{name: "cmp, patch", ip: trapAddr + goSyscallTrapRet, code: patch, wantIP: site + goSyscallRetOffset},
		{name: "cmp, original", ip: trapAddr + goSyscallTrapRet, code: goSyscallCode[:], wantIP: site + goSyscallRetOffset},
		{name: "cmp, changed", ip: trapAddr + goSyscallTrapRet, code: changed, wantIP: trapAddr + goSyscallTrapRet},
		{name: "jmp back", ip: trapAddr + goSyscallTrapBack, code: patch, wantIP: site + hostarch.Addr(len(goSyscallCode))},
		{name: "restart", ip: trapAddr + goSyscallTrapRestart, code: patch, wantIP: site + goSyscallMovLen},
		{name: "to the syscall", ip: trapAddr + goSyscallTrapToSyscall, code: goSyscallCode[:], wantIP: site + goSyscallMovLen},
		{name: "in syshandler's entry", ip: trapAddr + 30, code: patch, wantIP: trapAddr + 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &retireMM{BytesIO: usermem.BytesIO{Bytes: make([]byte, 0x81000)}, tableAddr: tableAddr}
			hdr := header{nextTrap: 3}
			hdr.MarshalBytes(m.Bytes[tableAddr:])
			copy(m.Bytes[trapAddr:], trap)
			copy(m.Bytes[site:], tc.code)
			ac := &arch.Context64{}
			ac.SetIP(uintptr(tc.ip))
			cc := &usermem.IOCopyContext{Ctx: context.Background(), IO: m, Opts: usermem.IOOpts{IgnorePermissions: true}}
			unwindTrapToRedo(cc, ac)
			if got := hostarch.Addr(ac.IP()); got != tc.wantIP {
				t.Errorf("the context at %#x moved to %#x, want %#x", tc.ip, got, tc.wantIP)
			}
		})
	}
}

func TestTrapAllocation(t *testing.T) {
	tableEnd := trapTableAddrRange.Start + trapTableSize
	s := State{tableAddr: trapTableAddrRange.Start, nextTrap: 1}
	traps := 0
	for {
		trap, ok := s.freeTrapLocked(guardNone)
		if !ok {
			break
		}
		start := s.trapAddr(trap)
		end := start + trapSize
		if trap < s.nextTrap || end > tableEnd {
			t.Fatalf("trap %d at [%#x, %#x) after %d, in a table ending at %#x", trap, start, end, s.nextTrap, tableEnd)
		}
		if start/hostarch.PageSize != (end-1)/hostarch.PageSize {
			t.Errorf("trap %d at [%#x, %#x) straddles two pages", trap, start, end)
		}
		s.nextTrap = trap + 1
		traps++
	}
	// All of the table but its header and the 4 traps straddling its pages,
	// up to the last trap, at the table's last bytes.
	if want := trapNR - 1 - 4; traps != want || s.nextTrap != trapNR {
		t.Errorf("handed out %d traps up to %d, want %d up to %d", traps, s.nextTrap, want, trapNR)
	}
	// A table full by the count of builds before is full.
	s.nextTrap = trapNR + 1
	if trap, ok := s.freeTrapLocked(guardNone); ok {
		t.Errorf("handed out trap %d in a full table", trap)
	}
}

func TestValidNextTrap(t *testing.T) {
	for _, tc := range []struct {
		nextTrap uint32
		want     bool
	}{
		{0, false},
		{1, true},
		{trapNR, true},
		{trapNR + 1, true},
		{trapNR + 2, false},
		{1 << 31, false},
	} {
		if got := validNextTrap(tc.nextTrap); got != tc.want {
			t.Errorf("validNextTrap(%d) = %t, want %t", tc.nextTrap, got, tc.want)
		}
	}
}

// TestGuardsXorCmp checks that new tables have traps for trapXorCmp patches,
// and that the patch of each puts invalid code at the cmp.
func TestGuardsXorCmp(t *testing.T) {
	for page := 0; page < tablePlacementPages; page++ {
		s := State{tableAddr: trapTableAddrRange.Start + hostarch.Addr(page)*hostarch.PageSize, nextTrap: 1}
		guarded := 0
		for {
			trap, ok := s.freeTrapLocked(guardXorCmp)
			if !ok {
				break
			}
			addr := s.trapAddr(trap)
			if !trapFits(addr) {
				t.Errorf("table at %#x: trap %d at %#x straddles two pages", s.tableAddr, trap, addr)
			}
			if patch := xorCmpPatch(addr); patch[xorCmpRetOffset+1] != faultInst[0] {
				t.Errorf("table at %#x: the patch for trap %d, %x, does not put faultInst after the cmp's first byte", s.tableAddr, trap, patch)
			}
			s.nextTrap = trap + 1
			guarded++
		}
		if guarded < 71 {
			t.Errorf("table at %#x: %d traps for trapXorCmp patches, want at least 71", s.tableAddr, guarded)
		}
	}
	for _, b := range []byte{0x31, 0x48 - 0x10, 0x0f, 0x62, 0xc4, 0xc5, 0xd6, 0xe8, 0xff, 0x00} {
		if guardsXorCmp(hostarch.Addr(0x60000) | hostarch.Addr(b)<<8) {
			t.Errorf("guardsXorCmp(%#x): true, want false", b)
		}
	}
}

func TestGuardedTrapAllocation(t *testing.T) {
	for _, test := range []struct {
		name   string
		guard  trapGuard
		guards func(hostarch.Addr) bool
		// none returns whether s has no trap left for the guard.
		none func(s *State) bool
	}{
		{name: "xor cmp", guard: guardXorCmp, guards: guardsXorCmp, none: func(s *State) bool { return s.noXorCmpTrap }},
		{name: "go syscall", guard: guardGoSyscall, guards: guardsGoSyscall, none: func(s *State) bool { return s.noGoSyscallTrap }},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := State{tableAddr: trapTableAddrRange.Start, nextTrap: 1}
			trap, ok := s.allocTrapLocked(test.guard)
			if !ok || !test.guards(s.trapAddr(trap)) {
				t.Fatalf("allocTrapLocked(%d) = %d, %t", test.guard, trap, ok)
			}
			if s.nextTrap != trap+1 || len(s.spare) != int(trap)-1 {
				t.Fatalf("after trap %d, next trap %d and %d spare traps, want %d and %d", trap, s.nextTrap, len(s.spare), trap+1, trap-1)
			}
			// Other traps take the spare ones, and then the table's next
			// ones.
			handedOut := map[uint32]bool{trap: true}
			guarded := 1
			for {
				guard := guardNone
				if guarded%4 == 0 {
					guard = test.guard
				}
				trap, ok := s.allocTrapLocked(guard)
				if !ok {
					if guard != guardNone {
						if !test.none(&s) {
							t.Errorf("no trap for guard %d, but the State does not say so", guard)
						}
						guarded++
						continue
					}
					break
				}
				if handedOut[trap] {
					t.Fatalf("trap %d handed out twice", trap)
				}
				handedOut[trap] = true
				if !trapFits(s.trapAddr(trap)) {
					t.Errorf("trap %d straddles two pages", trap)
				}
				if guard != guardNone && !test.guards(s.trapAddr(trap)) {
					t.Errorf("trap %d for guard %d does not guard its patch", trap, guard)
				}
				guarded++
			}
			// The whole table, without a trap lost: as TestTrapAllocation.
			if want := trapNR - 1 - 4; len(handedOut) != want || len(s.spare) != 0 {
				t.Errorf("handed out %d traps with %d spare, want %d with none", len(handedOut), len(s.spare), want)
			}
		})
	}
}

// testInvalidOpcodes returns the opcodes that are invalid in 64-bit mode
// whatever follows them.
func testInvalidOpcodes() map[byte]bool {
	invalid := map[byte]bool{}
	for _, b := range []byte{0x06, 0x07, 0x0e, 0x16, 0x17, 0x1e, 0x1f, 0x27, 0x2f, 0x37, 0x3f, 0x60, 0x61, 0x82, 0x9a, 0xce, 0xd4, 0xd5, 0xea} {
		invalid[b] = true
	}
	return invalid
}

// xorCmpRun returns what a thread runs from offset start of code, the code of
// the site of a trapXorCmp patch while it is written or retired: the
// instructions up to one it faults on or jumps with, or up to past the site,
// and the offset of the one it faults on, or -1.
func xorCmpRun(t *testing.T, code []byte, start int) (ops []string, fault int) {
	invalid := testInvalidOpcodes()
	prefix := map[byte]bool{}
	for _, b := range []byte{0x26, 0x2e, 0x36, 0x3e, 0x64, 0x65, 0x66, 0x67, 0xf0, 0xf2, 0xf3} {
		prefix[b] = true
	}
	for b := 0x40; b < 0x50; b++ {
		prefix[byte(b)] = true
	}
	off := start
	for off < len(code) {
		c := code[off:]
		switch {
		case len(c) >= 2 && c[0] == 0x31 && c[1] == 0xc0:
			ops = append(ops, "xor")
			off += 2
		case len(c) >= 2 && c[0] == 0x0f && c[1] == 0x05:
			ops = append(ops, "syscall")
			off += 2
		case len(c) >= 6 && bytes.Equal(c[:6], xorCmpCode[xorCmpRetOffset:]):
			ops = append(ops, "cmp")
			off += 6
		case len(c) >= 7 && bytes.Equal(c[:jmpInstOpcodeLen], jmpInst[:jmpInstOpcodeLen]):
			return append(ops, "jmp"), -1
		case len(c) >= 5 && c[0] == 0x25:
			// and $imm32, %eax
			ops = append(ops, "and")
			off += 5
		case invalid[c[0]], len(c) >= 2 && prefix[c[0]] && invalid[c[1]]:
			return ops, off
		default:
			t.Fatalf("code %x: from %d, at %d, undecoded %x", code, start, off, c)
		}
	}
	return ops, -1
}

// TestXorCmpSteps checks that each step of a trapXorCmp patch, and of its
// retirement, leaves code that a thread at each instruction of the code it
// replaced runs with the same effect, given HandleFault for the instruction
// it faults on.
func TestXorCmpSteps(t *testing.T) {
	// What a thread at each instruction of xorCmpCode has left to do, with
	// %eax zero after the xor.
	left := map[int][]string{0: {"syscall", "cmp"}, xorCmpSyscallOffset: {"syscall", "cmp"}, xorCmpRetOffset: {"cmp"}}
	check := func(t *testing.T, code []byte) {
		for start, want := range left {
			ops, fault := xorCmpRun(t, code, start)
			var did []string
			for _, op := range ops {
				switch op {
				case "syscall", "cmp":
					did = append(did, op)
				case "jmp":
					// The trap makes the syscall, which returns to the
					// cmp, which the Sentry runs.
					did = append(did, "syscall", "cmp")
				case "xor", "and":
					// %eax zero, as left before the syscall.
				}
			}
			switch fault {
			case -1:
			case xorCmpRetOffset:
				did = append(did, "cmp")
			case 0, xorCmpSyscallOffset, xorCmpGuardOffset:
				// HandleFault resumes the thread at the patch's jmp, or
				// at the code it replaced, from the xor or the syscall.
				did = append(did, "syscall", "cmp")
			default:
				t.Errorf("code %x: from %d, faults at %d, not one of %v", code, start, fault, xorCmpFaultOffsets)
				continue
			}
			if fmt.Sprint(did) != fmt.Sprint(want) {
				t.Errorf("code %x: from %d, runs %v and faults at %d, doing %v; want %v", code, start, ops, fault, did, want)
			}
		}
	}
	for b := 0; b < 0x100; b++ {
		trapAddr := hostarch.Addr(0x60010 | b<<8)
		if !guardsXorCmp(trapAddr) {
			continue
		}
		patch := xorCmpPatch(trapAddr)
		t.Run(fmt.Sprintf("trap %#x", trapAddr), func(t *testing.T) {
			for _, test := range []struct {
				from, to []byte
				steps    []codeStep
			}{
				{from: xorCmpCode[:], to: patch, steps: xorCmpPatchSteps(patch)},
				{from: patch, to: xorCmpCode[:], steps: xorCmpRetireSteps()},
			} {
				code := append([]byte(nil), test.from...)
				check(t, code)
				for _, step := range test.steps {
					copy(code[step.off:], step.b)
					check(t, code)
				}
				if !bytes.Equal(code, test.to) {
					t.Errorf("the steps from %x leave %x, want %x", test.from, code, test.to)
				}
			}
		})
	}
}

func TestHandleXorCmpFault(t *testing.T) {
	const (
		tableAddr = hostarch.Addr(0x60000)
		trap      = 20 // At 0x60640: the second byte, 0x06, guards.
		site      = hostarch.Addr(0x80010)
		other     = hostarch.Addr(0x80100) // A copy of site's patch.
	)
	trapAddr := tableAddr + trap*trapSize
	newMM := func(code []byte) *retireMM {
		m := &retireMM{BytesIO: usermem.BytesIO{Bytes: make([]byte, 0x81000)}, tableAddr: tableAddr}
		hdr := header{nextTrap: trap + 2}
		hdr.MarshalBytes(m.Bytes[tableAddr:])
		copy(m.Bytes[trapAddr:], xorCmpTrapCode(uint64(trapAddr), uint64(site)+xorCmpRetOffset))
		copy(m.Bytes[trapAddr+trapSize:], sysnoTrapCode(uint64(trapAddr+trapSize), uint64(other)+7, 0))
		copy(m.Bytes[site:], code)
		copy(m.Bytes[other:], xorCmpPatch(trapAddr))
		return m
	}
	ctx := context.Background()
	const rax, eflags = uint64(17), uint64(0x246)
	for _, test := range []struct {
		name    string
		code    []byte
		retired bool
		// ip is where the thread faulted, want where it resumes, ok
		// whether it resumes there.
		ip, want hostarch.Addr
		ok       bool
	}{
		{name: "patch xor", code: xorCmpPatch(trapAddr), ip: site, want: site, ok: true},
		{name: "patch syscall", code: xorCmpPatch(trapAddr), ip: site + 2, want: site, ok: true},
		{name: "patch cmp", code: xorCmpPatch(trapAddr), ip: site + 4, want: site + 10, ok: true},
		{name: "patch guard", code: xorCmpPatch(trapAddr), ip: site + 7, want: site, ok: true},
		{name: "patch elsewhere", code: xorCmpPatch(trapAddr), ip: site + 1},
		{name: "patch past", code: xorCmpPatch(trapAddr), ip: site + 10},
		{name: "patch to another trap", code: xorCmpPatch(trapAddr + trapSize), ip: site + 4},
		{name: "patch of another site", code: xorCmpPatch(trapAddr), ip: other + 4},
		{name: "retired xor", code: xorCmpCode[:], retired: true, ip: site, want: site, ok: true},
		{name: "retired syscall", code: xorCmpCode[:], retired: true, ip: site + 2, want: site + 2, ok: true},
		{name: "retired cmp", code: xorCmpCode[:], retired: true, ip: site + 4, want: site + 4, ok: true},
		{name: "retired guard", code: xorCmpCode[:], retired: true, ip: site + 7, want: site, ok: true},
		{name: "retired elsewhere", code: xorCmpCode[:], retired: true, ip: site + 3},
		{name: "retired patch", code: xorCmpPatch(trapAddr), retired: true, ip: site + 4},
		{name: "unpatched", code: xorCmpCode[:], ip: site + 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newMM(test.code)
			cc := &usermem.IOCopyContext{Ctx: ctx, IO: m, Opts: usermem.IOOpts{IgnorePermissions: true}}
			ac := &arch.Context64{}
			ac.SetIP(uintptr(test.ip))
			regs := &ac.StateData().Regs
			regs.Rax, regs.Eflags = rax, eflags
			if got := handleXorCmpFault(cc, ac, test.retired); got != test.ok {
				t.Fatalf("handleXorCmpFault = %t, want %t", got, test.ok)
			}
			want := test.want
			if !test.ok {
				want = test.ip
			}
			if got := hostarch.Addr(ac.IP()); got != want {
				t.Errorf("resumes at %#x, want %#x", got, want)
			}
			wantFlags := eflags
			if test.ok && !test.retired && test.ip == site+4 {
				wantFlags = cmpFlags(eflags, rax, xorCmpImm)
			}
			if regs.Eflags != wantFlags || regs.Rax != rax {
				t.Errorf("flags %#x and %%rax %#x, want %#x and %#x", regs.Eflags, regs.Rax, wantFlags, rax)
			}
		})
	}
}

// TestGuardsGoSyscall checks that tables have traps for trapGoSyscall patches,
// and that the patch of each puts invalid code at the syscall and the cmp.
func TestGuardsGoSyscall(t *testing.T) {
	invalid := testInvalidOpcodes()
	for page := 0; page < tablePlacementPages; page++ {
		s := State{tableAddr: trapTableAddrRange.Start + hostarch.Addr(page)*hostarch.PageSize, nextTrap: 1}
		guarded := 0
		for {
			trap, ok := s.freeTrapLocked(guardGoSyscall)
			if !ok {
				break
			}
			addr := s.trapAddr(trap)
			if !trapFits(addr) {
				t.Errorf("table at %#x: trap %d at %#x straddles two pages", s.tableAddr, trap, addr)
			}
			if patch := goSyscallPatch(addr); !invalid[patch[goSyscallMovLen]] || !invalid[patch[goSyscallRetOffset]] {
				t.Errorf("table at %#x: the patch for trap %d, %x, does not put invalid code at the syscall and the cmp", s.tableAddr, trap, patch)
			}
			s.nextTrap = trap + 1
			guarded++
		}
		// One trap in 16, whose first byte is 0x60, past the header.
		if guarded != 16 {
			t.Errorf("table at %#x: %d traps for trapGoSyscall patches, want 16", s.tableAddr, guarded)
		}
	}
	for b := 0; b < 0x100; b++ {
		if got, want := guardsGoSyscall(hostarch.Addr(0x60400|b)), testInvalidOpcodes()[byte(b)]; got != want {
			t.Errorf("guardsGoSyscall(%#x) = %t, want %t", 0x60400|b, got, want)
		}
	}
}

// goSyscallRun returns what a thread runs from offset start of code, the code
// of the site of a trapGoSyscall patch while it is written or retired, as
// xorCmpRun.
func goSyscallRun(t *testing.T, code []byte, start int) (ops []string, fault int) {
	invalid := testInvalidOpcodes()
	off := start
	for off < len(code) {
		c := code[off:]
		switch {
		case len(c) >= goSyscallMovLen && bytes.Equal(c[:goSyscallMovLen], goSyscallCode[:goSyscallMovLen]):
			ops = append(ops, "mov")
			off += goSyscallMovLen
		case len(c) >= 2 && c[0] == 0x0f && c[1] == 0x05:
			ops = append(ops, "syscall")
			off += 2
		case len(c) >= 6 && bytes.Equal(c[:6], goSyscallCode[goSyscallRetOffset:]):
			ops = append(ops, "cmp")
			off += 6
		case len(c) >= len(jmpInst) && bytes.Equal(c[:jmpInstOpcodeLen], jmpInst[:jmpInstOpcodeLen]):
			return append(ops, "jmp"), -1
		case invalid[c[0]]:
			return ops, off
		default:
			t.Fatalf("code %x: from %d, at %d, undecoded %x", code, start, off, c)
		}
	}
	return ops, -1
}

// TestGoSyscallSteps checks that each step of a trapGoSyscall patch, and of
// its retirement, leaves code that a thread at each instruction of the code it
// replaced runs with the same effect, given HandleFault for the instruction
// it faults on.
func TestGoSyscallSteps(t *testing.T) {
	// What a thread at each instruction of goSyscallCode has left to do.
	left := map[int][]string{
		0:                  {"mov", "syscall", "cmp"},
		goSyscallMovLen:    {"syscall", "cmp"},
		goSyscallRetOffset: {"cmp"},
	}
	check := func(t *testing.T, code []byte) {
		for start, want := range left {
			ops, fault := goSyscallRun(t, code, start)
			var did []string
			for _, op := range ops {
				if op == "jmp" {
					// The trap runs its copy of the mov, makes the
					// syscall, runs its copy of the cmp, and jumps back
					// past the code.
					did = append(did, "mov", "syscall", "cmp")
					continue
				}
				did = append(did, op)
			}
			switch fault {
			case -1:
			case 0, goSyscallMovLen, goSyscallRetOffset:
				// HandleFault resumes the thread at the patch's jmp, or
				// in the trap past its copy of the mov or at its copy of
				// the cmp; or, retired, where it faulted, in the code
				// restored. Either does what was left there.
				did = append(did, left[fault]...)
			default:
				t.Errorf("code %x: from %d, faults at %d, not one of %v", code, start, fault, goSyscallFaultOffsets)
				continue
			}
			if fmt.Sprint(did) != fmt.Sprint(want) {
				t.Errorf("code %x: from %d, runs %v and faults at %d, doing %v; want %v", code, start, ops, fault, did, want)
			}
		}
	}
	for b := 0; b < 0x100; b++ {
		trapAddr := hostarch.Addr(0x60400 | b)
		if !guardsGoSyscall(trapAddr) {
			continue
		}
		patch := goSyscallPatch(trapAddr)
		t.Run(fmt.Sprintf("trap %#x", trapAddr), func(t *testing.T) {
			for _, test := range []struct {
				from, to []byte
				steps    []codeStep
			}{
				{from: goSyscallCode[:], to: patch, steps: goSyscallPatchSteps(patch)},
				{from: patch, to: goSyscallCode[:], steps: goSyscallRetireSteps()},
			} {
				code := append([]byte(nil), test.from...)
				check(t, code)
				for _, step := range test.steps {
					copy(code[step.off:], step.b)
					check(t, code)
				}
				if !bytes.Equal(code, test.to) {
					t.Errorf("the steps from %x leave %x, want %x", test.from, code, test.to)
				}
			}
		})
	}
}

func TestHandleGoSyscallFault(t *testing.T) {
	const (
		tableAddr = hostarch.Addr(0x60000)
		trap      = 14 // At 0x60460: the first byte, 0x60, guards.
		site      = hostarch.Addr(0x80010)
		other     = hostarch.Addr(0x80100) // A copy of site's patch.
	)
	trapAddr := tableAddr + trap*trapSize
	if !guardsGoSyscall(trapAddr) {
		t.Fatalf("trap %d at %#x does not guard a trapGoSyscall patch", trap, trapAddr)
	}
	goTrap, ok := goSyscallTrapCode(uint64(trapAddr), uint64(site))
	if !ok {
		t.Fatalf("goSyscallTrapCode(%#x, %#x) does not reach", trapAddr, site)
	}
	newMM := func(code []byte) *retireMM {
		m := &retireMM{BytesIO: usermem.BytesIO{Bytes: make([]byte, 0x81000)}, tableAddr: tableAddr}
		hdr := header{nextTrap: trap + 2}
		hdr.MarshalBytes(m.Bytes[tableAddr:])
		copy(m.Bytes[trapAddr:], goTrap)
		copy(m.Bytes[trapAddr+trapSize:], sysnoTrapCode(uint64(trapAddr+trapSize), uint64(other)+7, 0))
		copy(m.Bytes[site:], code)
		copy(m.Bytes[other:], goSyscallPatch(trapAddr))
		return m
	}
	ctx := context.Background()
	const rax, rdi, eflags = uint64(17), uint64(3), uint64(0x246)
	patch := goSyscallPatch(trapAddr)
	for _, test := range []struct {
		name    string
		code    []byte
		retired bool
		// ip is where the thread faulted, want where it resumes, ok
		// whether it resumes there.
		ip, want hostarch.Addr
		ok       bool
	}{
		{name: "patch mov", code: patch, ip: site, want: site, ok: true},
		{name: "patch syscall", code: patch, ip: site + goSyscallMovLen, want: trapAddr + goSyscallTrapResume, ok: true},
		{name: "patch cmp", code: patch, ip: site + goSyscallRetOffset, want: trapAddr + goSyscallTrapRet, ok: true},
		{name: "patch elsewhere", code: patch, ip: site + 1},
		{name: "patch past", code: patch, ip: site + hostarch.Addr(len(goSyscallCode))},
		{name: "patch to another trap", code: goSyscallPatch(trapAddr + trapSize), ip: site + goSyscallMovLen},
		{name: "patch of another site", code: patch, ip: other + goSyscallMovLen},
		{name: "retired mov", code: goSyscallCode[:], retired: true, ip: site, want: site, ok: true},
		{name: "retired syscall", code: goSyscallCode[:], retired: true, ip: site + goSyscallMovLen, want: site + goSyscallMovLen, ok: true},
		{name: "retired cmp", code: goSyscallCode[:], retired: true, ip: site + goSyscallRetOffset, want: site + goSyscallRetOffset, ok: true},
		{name: "retired elsewhere", code: goSyscallCode[:], retired: true, ip: site + 1},
		{name: "retired patch", code: patch, retired: true, ip: site + goSyscallMovLen},
		{name: "unpatched", code: goSyscallCode[:], ip: site + goSyscallMovLen},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newMM(test.code)
			cc := &usermem.IOCopyContext{Ctx: ctx, IO: m, Opts: usermem.IOOpts{IgnorePermissions: true}}
			ac := &arch.Context64{}
			ac.SetIP(uintptr(test.ip))
			regs := &ac.StateData().Regs
			regs.Rax, regs.Rdi, regs.Eflags = rax, rdi, eflags
			// HandleFault tries the trapXorCmp patches first, whose jmp
			// and guards are a trapGoSyscall patch's for the same trap.
			if handleXorCmpFault(cc, ac, test.retired) {
				t.Fatalf("handleXorCmpFault took the fault at %#x", test.ip)
			}
			if got := handleGoSyscallFault(cc, ac, test.retired); got != test.ok {
				t.Fatalf("handleGoSyscallFault = %t, want %t", got, test.ok)
			}
			want := test.want
			if !test.ok {
				want = test.ip
			}
			if got := hostarch.Addr(ac.IP()); got != want {
				t.Errorf("resumes at %#x, want %#x", got, want)
			}
			if regs.Rax != rax || regs.Rdi != rdi || regs.Eflags != eflags {
				t.Errorf("%%rax %#x, %%rdi %#x and flags %#x, want %#x, %#x and %#x", regs.Rax, regs.Rdi, regs.Eflags, rax, rdi, eflags)
			}
		})
	}
}

// TestUnwindGoSyscallTrap checks where unwindTrap moves contexts stopped in a
// trapGoSyscall trap: those before its deferral of interrupts, and those in
// the code that its syscall returns to, to the code the patch replaced; those
// in the entry to syshandler not at all.
func TestUnwindGoSyscallTrap(t *testing.T) {
	const (
		tableAddr = hostarch.Addr(0x60000)
		trap      = 14
		site      = hostarch.Addr(0x80010)
	)
	trapAddr := tableAddr + trap*trapSize
	goTrap, ok := goSyscallTrapCode(uint64(trapAddr), uint64(site))
	if !ok {
		t.Fatalf("goSyscallTrapCode(%#x, %#x) does not reach", trapAddr, site)
	}
	m := &retireMM{BytesIO: usermem.BytesIO{Bytes: make([]byte, 0x81000)}, tableAddr: tableAddr}
	copy(m.Bytes[trapAddr:], goTrap)
	copy(m.Bytes[site:], goSyscallPatch(trapAddr))
	cc := &usermem.IOCopyContext{Ctx: context.Background(), IO: m, Opts: usermem.IOOpts{IgnorePermissions: true}}
	for _, test := range []struct {
		off  hostarch.Addr
		want hostarch.Addr
	}{
		{off: 8, want: site},
		{off: goSyscallTrapResume, want: site + goSyscallMovLen},
		{off: 23, want: trapAddr + 23},
		{off: 54, want: trapAddr + 54},
		{off: goSyscallTrapRestart, want: site + goSyscallMovLen},
		{off: goSyscallTrapRet, want: site + goSyscallRetOffset},
		{off: goSyscallTrapBack, want: site + hostarch.Addr(len(goSyscallCode))},
		{off: goSyscallTrapToSyscall, want: site + goSyscallMovLen},
	} {
		ac := &arch.Context64{}
		ac.SetIP(uintptr(trapAddr + test.off))
		unwindTrap(cc, ac)
		if got := hostarch.Addr(ac.IP()); got != test.want {
			t.Errorf("a context at trap+%d moved to %#x, want %#x", test.off, got, test.want)
		}
	}
}

// nativeCmpFlags returns RFLAGS after "cmp b, a", a 64-bit compare of a with
// b.
func nativeCmpFlags(a, b uint64) uint64

func TestCmpFlags(t *testing.T) {
	const arith = flagCF | flagPF | flagAF | flagZF | flagSF | flagOF
	values := []uint64{0, 1, 2, 0x0f, 0x10, 0x7f, 0x80, 0xff, 4095, 4096, 4097,
		1<<31 - 1, 1 << 31, 1<<32 - 1, 1 << 32, 1<<63 - 1, 1 << 63, 1<<63 + 1,
		xorCmpImm - 1, xorCmpImm, xorCmpImm + 1, ^uint64(0) - 1, ^uint64(0)}
	for _, a := range values {
		for _, b := range values {
			want := nativeCmpFlags(a, b) & arith
			// Other flags are left as they were.
			for _, before := range []uint64{0x2, 0x2 | arith, 0x246, 0x202 | flagCF | flagOF} {
				if got := cmpFlags(before, a, b); got != want|before&^arith {
					t.Errorf("cmpFlags(%#x, %#x, %#x) = %#x, want %#x", before, a, b, got, want|before&^arith)
				}
			}
		}
	}
	// The operands' order: 1 - 2 borrows and is negative.
	if got := nativeCmpFlags(1, 2) & arith; got != flagCF|flagSF|flagAF|flagPF {
		t.Errorf("nativeCmpFlags(1, 2) = %#x, want %#x", got, flagCF|flagSF|flagAF|flagPF)
	}
	rng := uint64(0x9e3779b97f4a7c15)
	for i := 0; i < 100000; i++ {
		rng ^= rng << 13
		rng ^= rng >> 7
		rng ^= rng << 17
		a := rng
		rng ^= rng << 13
		rng ^= rng >> 7
		rng ^= rng << 17
		b := rng
		if i%2 == 0 {
			// A syscall's results: around the immediate.
			b = xorCmpImm
			a = xorCmpImm + uint64(int64(int16(a)))
		}
		if got, want := cmpFlags(0x202, a, b), nativeCmpFlags(a, b)&arith|0x202; got != want {
			t.Fatalf("cmpFlags(0x202, %#x, %#x) = %#x, want %#x", a, b, got, want)
		}
	}
}

// remoteMM is a retireMM that is a platform.MemoryManager.
type remoteMM struct {
	*retireMM
}

func (remoteMM) AddressSpace() platform.AddressSpace {
	return nil
}

func TestRemoteCodeIO(t *testing.T) {
	const tableAddr = hostarch.Addr(0x60000)
	trapAt := func(trap uint32) hostarch.Addr {
		return tableAddr + hostarch.Addr(trap*trapSize)
	}
	jmpTo := func(trap uint32) []byte {
		code := jmpInst
		binary.LittleEndian.PutUint32(code[jmpInstOpcodeLen:], uint32(trapAt(trap)))
		return code[:]
	}
	mov := []byte{0x4c, 0x89, 0x5c, 0x24, 0x08}
	goTrap, ok := goSyscallTrapCode(uint64(trapAt(6)), 0x80600)
	if !ok {
		t.Fatalf("goSyscallTrapCode(%#x, %#x) does not reach", trapAt(6), 0x80600)
	}
	sites := []struct {
		name string
		addr hostarch.Addr
		trap []byte
		// code is the site's code; original, as a remote read sees it.
		code, original []byte
	}{
		{
			name:     "mov $sysno",
			addr:     0x80010,
			trap:     sysnoTrapCode(uint64(trapAt(1)), 0x80010+7, 110),
			code:     jmpTo(1),
			original: []byte{0xb8, 0x6e, 0, 0, 0, 0x0f, 0x05},
		},
		{
			name:     "stack mov",
			addr:     0x80100,
			trap:     stackMovTrapCode(uint64(trapAt(2)), 0x80100+7, mov),
			code:     jmpTo(2),
			original: append(append([]byte(nil), mov...), 0x0f, 0x05),
		},
		{
			// The application wrote code of its own over the patch.
			name:     "changed",
			addr:     0x80200,
			trap:     sysnoTrapCode(uint64(trapAt(3)), 0x80200+7, 39),
			code:     []byte{0xe8, 1, 2, 3, 4, 0x0f, 0x05},
			original: []byte{0xe8, 1, 2, 3, 4, 0x0f, 0x05},
		},
		{
			name:     "xor cmp",
			addr:     0x80400,
			trap:     xorCmpTrapCode(uint64(trapAt(4)), 0x80400+4),
			code:     xorCmpPatch(trapAt(4)),
			original: xorCmpCode[:],
		},
		{
			// Retired: the code the patch replaced is back.
			name:     "retired",
			addr:     0x80500,
			trap:     sysnoTrapCode(uint64(trapAt(5)), 0x80500+7, 60),
			code:     []byte{0xb8, 0x3c, 0, 0, 0, 0x0f, 0x05},
			original: []byte{0xb8, 0x3c, 0, 0, 0, 0x0f, 0x05},
		},
		{
			name:     "go syscall",
			addr:     0x80600,
			trap:     goTrap,
			code:     goSyscallPatch(trapAt(6)),
			original: goSyscallCode[:],
		},
	}
	// The sites lie in code of 0x90s, one page of it.
	const codeStart, codeEnd = hostarch.Addr(0x80000), hostarch.Addr(0x81000)
	newMM := func(flags uint32) remoteMM {
		m := &retireMM{BytesIO: usermem.BytesIO{Bytes: make([]byte, codeEnd)}, tableAddr: tableAddr}
		for a := codeStart; a < codeEnd; a++ {
			m.Bytes[a] = 0x90
		}
		hdr := header{nextTrap: uint32(len(sites)) + 1, flags: flags}
		hdr.MarshalBytes(m.Bytes[tableAddr:])
		for i, s := range sites {
			copy(m.Bytes[trapAt(uint32(i)+1):], s.trap)
			copy(m.Bytes[s.addr:], s.code)
		}
		return remoteMM{m}
	}
	// want returns the code at ar as the application has it, with each
	// site's original code.
	want := func(ar hostarch.AddrRange) []byte {
		code := make([]byte, codeEnd)
		for a := codeStart; a < codeEnd; a++ {
			code[a] = 0x90
		}
		for _, s := range sites {
			copy(code[s.addr:], s.original)
		}
		return code[ar.Start:ar.End]
	}
	ctx := context.Background()
	rio := remoteCodeIO{}
	read := func(m remoteMM, ar hostarch.AddrRange) ([]byte, int, error) {
		b := make([]byte, ar.Length())
		n, err := rio.CopyIn(ctx, m, ar.Start, b, func() (int, error) {
			return m.CopyIn(ctx, ar.Start, b, usermem.IOOpts{})
		})
		return b, n, err
	}

	// Reads of all the code, of each site, and of windows that start or end
	// in a patch's bytes, or hold a few of them only.
	m := newMM(0)
	reads := []hostarch.AddrRange{{Start: codeStart, End: codeEnd}}
	for _, s := range sites {
		end := s.addr + hostarch.Addr(len(s.code))
		reads = append(reads,
			hostarch.AddrRange{Start: s.addr, End: end},
			hostarch.AddrRange{Start: s.addr - 3, End: s.addr + 2},
			hostarch.AddrRange{Start: s.addr + 5, End: end + 4},
			hostarch.AddrRange{Start: s.addr + 1, End: s.addr + 3},
			hostarch.AddrRange{Start: s.addr + 5, End: s.addr + 13})
	}
	for _, ar := range reads {
		b, n, err := read(m, ar)
		if err != nil || n != len(b) {
			t.Fatalf("read of [%#x, %#x): %d bytes, %v", ar.Start, ar.End, n, err)
		}
		if w := want(ar); !bytes.Equal(b, w) {
			t.Errorf("read of [%#x, %#x): %x, want %x", ar.Start, ar.End, b, w)
		}
	}
	// The reads changed no code.
	for _, s := range sites {
		if got := m.Bytes[s.addr : s.addr+hostarch.Addr(len(s.code))]; !bytes.Equal(got, s.code) {
			t.Errorf("%s: the reads changed the code %x to %x", s.name, s.code, got)
		}
	}

	// A read that is cut short has the code of what it read only.
	ar := hostarch.AddrRange{Start: sites[0].addr, End: sites[0].addr + 7}
	b := make([]byte, ar.Length())
	if n, err := rio.CopyIn(ctx, m, ar.Start, b, func() (int, error) {
		return m.CopyIn(ctx, ar.Start, b[:3], usermem.IOOpts{})
	}); n != 3 || err != nil {
		t.Fatalf("short read: %d bytes, %v", n, err)
	}
	if w := append(append([]byte(nil), sites[0].original[:3]...), 0, 0, 0, 0); !bytes.Equal(b, w) {
		t.Errorf("short read: %x, want %x", b, w)
	}

	// A read that saw a patch half retired, which is back to the code it
	// replaced by the time codeMu is locked, has that code.
	retired := sites[4]
	b = append([]byte{faultInst[0]}, retired.original[1:]...)
	codeMu.Lock()
	originalCode(ctx, m, retired.addr, b)
	codeMu.Unlock()
	if !bytes.Equal(b, retired.original) {
		t.Errorf("read of a patch half retired: %x, want %x", b, retired.original)
	}

	// Without a table, or with one retired when the process set GS, there
	// is nothing to replace.
	for _, flags := range []uint32{0, headerFlagDisabled} {
		m := newMM(flags)
		if flags == 0 {
			m.tableAddr = 0
		}
		ar := hostarch.AddrRange{Start: sites[0].addr, End: sites[0].addr + 7}
		if b, _, _ := read(m, ar); !bytes.Equal(b, sites[0].code) {
			t.Errorf("flags %#x, table %#x: read %x, want %x", flags, m.tableAddr, b, sites[0].code)
		}
	}

	// A write restores the code of the patches it overlaps, then lands; the
	// other patches stay.
	write := func(m remoteMM, addr hostarch.Addr, b []byte) {
		t.Helper()
		n, err := rio.CopyOut(ctx, m, addr, b, func() (int, error) {
			return m.CopyOut(ctx, addr, b, usermem.IOOpts{})
		})
		if n != len(b) || err != nil {
			t.Fatalf("write of %d bytes at %#x: %d, %v", len(b), addr, n, err)
		}
	}
	m = newMM(0)
	// A breakpoint on the syscall of the mov $sysno site.
	write(m, sites[0].addr+5, []byte{0xcc})
	if got, w := m.Bytes[sites[0].addr:sites[0].addr+7], []byte{0xb8, 0x6e, 0, 0, 0, 0xcc, 0x05}; !bytes.Equal(got, w) {
		t.Errorf("breakpoint in a patch: code %x, want %x", got, w)
	}
	// A word, as PTRACE_POKETEXT writes, over the end of the stack mov
	// site's patch and the start of nothing.
	word := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	write(m, sites[1].addr+3, word)
	w := append(append(append([]byte(nil), sites[1].original[:3]...), word...), 0x90)
	if got := m.Bytes[sites[1].addr : sites[1].addr+12]; !bytes.Equal(got, w) {
		t.Errorf("word over a patch's end: code %x, want %x", got, w)
	}
	// Over the application's own code, and the retired code, the write
	// lands as it is.
	write(m, sites[2].addr, []byte{0xcc})
	if got, w := m.Bytes[sites[2].addr:sites[2].addr+7], append([]byte{0xcc}, sites[2].code[1:]...); !bytes.Equal(got, w) {
		t.Errorf("breakpoint in changed code: code %x, want %x", got, w)
	}
	// One write over the xor cmp and go syscall sites' patches, and all
	// between them.
	big := make([]byte, sites[5].addr+3-(sites[3].addr+2))
	for i := range big {
		big[i] = 0xcc
	}
	write(m, sites[3].addr+2, big)
	if got, w := m.Bytes[sites[3].addr:sites[3].addr+2], sites[3].original[:2]; !bytes.Equal(got, w) {
		t.Errorf("write over the xor cmp site: code %x, want %x", got, w)
	}
	if got, w := m.Bytes[sites[5].addr+3:sites[5].addr+hostarch.Addr(len(goSyscallCode))], goSyscallCode[3:]; !bytes.Equal(got, w) {
		t.Errorf("write over the go syscall site: code %x, want %x", got, w)
	}
	// Writes elsewhere leave the patches alone.
	m = newMM(0)
	write(m, codeStart+0x900, []byte{0xcc, 0xcc})
	for _, s := range sites {
		if got := m.Bytes[s.addr : s.addr+hostarch.Addr(len(s.code))]; !bytes.Equal(got, s.code) {
			t.Errorf("%s: a write elsewhere changed the code %x to %x", s.name, s.code, got)
		}
	}
}

// Remote reads of code see the traps of the table as it is, not as tableCache
// holds it: after a patch more, after a trap of the table changed in place,
// and in another address space with the same table's bytes at another
// address.
func TestRemoteCodeIOTableChanges(t *testing.T) {
	const codeStart, codeEnd = hostarch.Addr(0x80000), hostarch.Addr(0x81000)
	type site struct {
		addr  hostarch.Addr
		sysno uint32
	}
	mov := func(sysno uint32) []byte {
		code := []byte{0xb8, 0, 0, 0, 0, 0x0f, 0x05}
		binary.LittleEndian.PutUint32(code[1:5], sysno)
		return code
	}
	// newMM returns the memory of a process whose table, at tableAddr,
	// has a trap for each of sites, and whose code holds their patches.
	newMM := func(tableAddr hostarch.Addr, sites []site) remoteMM {
		m := &retireMM{BytesIO: usermem.BytesIO{Bytes: make([]byte, codeEnd)}, tableAddr: tableAddr}
		for a := codeStart; a < codeEnd; a++ {
			m.Bytes[a] = 0x90
		}
		hdr := header{nextTrap: uint32(len(sites)) + 1}
		hdr.MarshalBytes(m.Bytes[tableAddr:])
		for i, s := range sites {
			trapAddr := tableAddr + hostarch.Addr((i+1)*trapSize)
			copy(m.Bytes[trapAddr:], sysnoTrapCode(uint64(trapAddr), uint64(s.addr)+7, s.sysno))
			code := jmpInst
			binary.LittleEndian.PutUint32(code[jmpInstOpcodeLen:], uint32(trapAddr))
			copy(m.Bytes[s.addr:], code[:])
		}
		return remoteMM{m}
	}
	ctx := context.Background()
	read := func(m remoteMM, addr hostarch.Addr) []byte {
		b := make([]byte, 7)
		if n, err := (remoteCodeIO{}).CopyIn(ctx, m, addr, b, func() (int, error) {
			return m.CopyIn(ctx, addr, b, usermem.IOOpts{})
		}); n != len(b) || err != nil {
			t.Fatalf("read at %#x: %d bytes, %v", addr, n, err)
		}
		return b
	}

	const tableAddr = hostarch.Addr(0x60000)
	sites := []site{{0x80010, 110}, {0x80100, 39}}
	m := newMM(tableAddr, sites)
	for _, s := range sites {
		if got := read(m, s.addr); !bytes.Equal(got, mov(s.sysno)) {
			t.Errorf("read at %#x: %x, want %x", s.addr, got, mov(s.sysno))
		}
	}

	// A patch more.
	more := newMM(tableAddr, append(sites, site{0x80300, 60}))
	if got := read(more, 0x80300); !bytes.Equal(got, mov(60)) {
		t.Errorf("read of the patch more: %x, want %x", got, mov(60))
	}

	// Trap 2 changed in place, to stand in for another site's code: the
	// first site's patch to it is no patch of the table's.
	changed := newMM(tableAddr, []site{sites[0], {0x80400, 231}})
	copy(changed.Bytes[0x80100:], m.Bytes[0x80100:0x80107])
	read(m, sites[1].addr)
	if got := read(changed, 0x80400); !bytes.Equal(got, mov(231)) {
		t.Errorf("read of the changed trap's site: %x, want %x", got, mov(231))
	}
	if got, w := read(changed, 0x80100), m.Bytes[0x80100:0x80107]; !bytes.Equal(got, w) {
		t.Errorf("read of the changed trap's former site: %x, want %x", got, w)
	}

	// The same table's bytes at another address: its traps are not the
	// table's, and the code that jumps to them is the application's.
	moved := newMM(tableAddr, sites)
	moved.tableAddr = tableAddr + 0x1000
	copy(moved.Bytes[moved.tableAddr:], m.Bytes[tableAddr:tableAddr+3*trapSize])
	read(m, sites[0].addr)
	if got, w := read(moved, sites[0].addr), m.Bytes[sites[0].addr:sites[0].addr+7]; !bytes.Equal(got, w) {
		t.Errorf("read with the table moved: %x, want %x", got, w)
	}
}
