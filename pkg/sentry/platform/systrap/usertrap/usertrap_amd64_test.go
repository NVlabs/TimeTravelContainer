// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64

package usertrap

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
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

func TestPatchAtSecondTrap(t *testing.T) {
	var s State
	s.mu.Lock()
	defer s.mu.Unlock()
	const a, b = hostarch.Addr(0x1000), hostarch.Addr(0x2000)
	if s.trappedBeforeLocked(a) {
		t.Errorf("first trap at %#x: patched", a)
	}
	if s.trappedBeforeLocked(b) {
		t.Errorf("first trap at %#x: patched", b)
	}
	if !s.trappedBeforeLocked(a) {
		t.Errorf("second trap at %#x: not patched", a)
	}
	// A site whose patch did not take traps once more before the next try.
	if s.trappedBeforeLocked(a) {
		t.Errorf("third trap at %#x: patched", a)
	}
	// With maxTrappedOnce sites pending, a site is patched at its first trap.
	for i := 0; len(s.trappedOnce) < maxTrappedOnce; i++ {
		s.trappedBeforeLocked(hostarch.Addr(0x100000 + 8*i))
	}
	const c = hostarch.Addr(0x3000)
	if !s.trappedBeforeLocked(c) {
		t.Errorf("first trap at %#x with %d sites pending: not patched", c, maxTrappedOnce)
	}
	if !s.trappedBeforeLocked(b) {
		t.Errorf("second trap at %#x with %d sites pending: not patched", b, maxTrappedOnce)
	}
	if len(s.trappedOnce) != maxTrappedOnce-1 {
		t.Errorf("%d sites pending, want %d", len(s.trappedOnce), maxTrappedOnce-1)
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
	// code, one past a stack-mov trap's copy of the mov at its syscall;
	// threads elsewhere stay.
	threads := []struct {
		ip, want hostarch.Addr
	}{
		{ip: trapAt(1) + 8, want: sites[0].addr},
		{ip: trapAt(2) + 8, want: sites[1].addr},
		{ip: trapAt(2) + stackMovTrapResume, want: sites[1].addr + stackMovLen},
		{ip: trapAt(4) + 8, want: sites[3].addr},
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

func TestTrapAllocation(t *testing.T) {
	tableEnd := trapTableAddrRange.Start + trapTableSize
	s := State{tableAddr: trapTableAddrRange.Start, nextTrap: 1}
	traps := 0
	for {
		trap, ok := s.freeTrapLocked(false /* guarded */)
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
	if trap, ok := s.freeTrapLocked(false /* guarded */); ok {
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
			trap, ok := s.freeTrapLocked(true /* guarded */)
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

func TestXorCmpTrapAllocation(t *testing.T) {
	s := State{tableAddr: trapTableAddrRange.Start, nextTrap: 1}
	trap, ok := s.allocTrapLocked(true /* guarded */)
	if !ok || !guardsXorCmp(s.trapAddr(trap)) {
		t.Fatalf("allocTrapLocked(guarded) = %d, %t", trap, ok)
	}
	if s.nextTrap != trap+1 || len(s.spare) != int(trap)-1 {
		t.Fatalf("after trap %d, next trap %d and %d spare traps, want %d and %d", trap, s.nextTrap, len(s.spare), trap+1, trap-1)
	}
	// Other traps take the spare ones, and then the table's next ones.
	handedOut := map[uint32]bool{trap: true}
	guarded := 1
	for {
		trap, ok := s.allocTrapLocked(guarded%4 == 0)
		if !ok {
			if guarded%4 == 0 {
				if !s.noXorCmpTrap {
					t.Errorf("no trap for a trapXorCmp patch, but noXorCmpTrap is not set")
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
		if guarded%4 == 0 && !guardsXorCmp(s.trapAddr(trap)) {
			t.Errorf("trap %d for a trapXorCmp patch does not guard it", trap)
		}
		guarded++
	}
	// The whole table, without a trap lost: as TestTrapAllocation.
	if want := trapNR - 1 - 4; len(handedOut) != want || len(s.spare) != 0 {
		t.Errorf("handed out %d traps with %d spare, want %d with none", len(handedOut), len(s.spare), want)
	}
}

// xorCmpRun returns what a thread runs from offset start of code, the code of
// the site of a trapXorCmp patch while it is written or retired: the
// instructions up to one it faults on or jumps with, or up to past the site,
// and the offset of the one it faults on, or -1.
func xorCmpRun(t *testing.T, code []byte, start int) (ops []string, fault int) {
	invalid := map[byte]bool{}
	for _, b := range []byte{0x06, 0x07, 0x0e, 0x16, 0x17, 0x1e, 0x1f, 0x27, 0x2f, 0x37, 0x3f, 0x60, 0x61, 0x82, 0x9a, 0xce, 0xd4, 0xd5, 0xea} {
		invalid[b] = true
	}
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
