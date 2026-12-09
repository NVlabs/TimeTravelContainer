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

	pad := func(trap []byte) []byte {
		return append(append([]byte(nil), trap...), make([]byte, trapSize-len(trap))...)
	}
	for _, test := range []struct {
		name     string
		trap     []byte
		kind     trapKind
		original []byte
	}{
		{name: "sysno", trap: sysnoTrap, kind: trapSysno, original: []byte{0xb8, 0xca, 0, 0, 0, 0x0f, 0x05}},
		{name: "stack mov", trap: movTrap, kind: trapStackMov, original: append(append([]byte(nil), mov...), 0x0f, 0x05)},
	} {
		t.Run(test.name, func(t *testing.T) {
			kind, ret, original := parseTrap(hostarch.Addr(trapAddr), pad(test.trap))
			if kind != test.kind || ret != retAddr || !bytes.Equal(original[:], test.original) {
				t.Fatalf("parseTrap = %d, %#x, %x; want %d, %#x, %x", kind, ret, original, test.kind, retAddr, test.original)
			}
			if kind, _, _ := parseTrap(hostarch.Addr(trapAddr+trapSize), pad(test.trap)); kind != trapNone {
				t.Errorf("parseTrap at another address = %d, want trapNone", kind)
			}
			if kind, _, _ := parseTrap(hostarch.Addr(0x70000), pad(test.trap)); kind != trapNone {
				t.Errorf("parseTrap outside the table = %d, want trapNone", kind)
			}
		})
	}
	if kind, _, _ := parseTrap(hostarch.Addr(trapAddr), make([]byte, trapSize)); kind != trapNone {
		t.Errorf("parseTrap of zeroes = %d, want trapNone", kind)
	}
	broken := pad(movTrap)
	broken[8] = 0x48 // mov 0x8(%rsp),%rsp
	broken[9] = 0x8b
	broken[10] = 0x64
	if kind, _, _ := parseTrap(hostarch.Addr(trapAddr), broken); kind != trapNone {
		t.Errorf("parseTrap of a trap loading %%rsp = %d, want trapNone", kind)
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
		{ip: trapAt(1) + 20, want: trapAt(1) + 20},
		{ip: sites[0].addr + 7, want: sites[0].addr + 7},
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
			if got := m.Bytes[s.addr : s.addr+hostarch.Addr(len(jmpInst))]; !bytes.Equal(got, s.want) {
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
		trap, ok := s.freeTrapLocked()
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
	if trap, ok := s.freeTrapLocked(); ok {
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
