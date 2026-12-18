// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package systrap

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

// stubAppMappings returns the host mappings of sp's stub at application
// addresses, around the stub's own memory: their ranges, in order.
func stubAppMappings(t *testing.T, sp *subprocess) []hostarch.AddrRange {
	t.Helper()
	var ars []hostarch.AddrRange
	for _, ar := range stubMappings(t, sp) {
		if ar.Start < hostarch.Addr(maximumUserAddress) && !overlapsStub(ar) {
			ars = append(ars, ar)
		}
	}
	return ars
}

// stubMappings returns all of the host mappings of sp's stub, in order.
func stubMappings(t *testing.T, sp *subprocess) []hostarch.AddrRange {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", sp.syscallThread.thread.tid))
	if err != nil {
		t.Fatal(err)
	}
	var ars []hostarch.AddrRange
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var start, end uint64
		if _, err := fmt.Sscanf(line, "%x-%x", &start, &end); err != nil {
			t.Fatalf("parsing %q: %v", line, err)
		}
		ars = append(ars, hostarch.AddrRange{hostarch.Addr(start), hostarch.Addr(end)})
	}
	return ars
}

// newBudgetTest returns a platform and an address space whose stub keeps at
// most high host mappings, then low.
func newBudgetTest(t *testing.T, high, low int) (*Systrap, *subprocess) {
	t.Helper()
	s, err := New(platform.Options{DisableSyscallPatching: true, DisableFastPath: true})
	if err != nil {
		t.Fatalf("failed to create Systrap platform: %v", err)
	}
	oldHigh, oldLow := hostMappingHigh, hostMappingLow
	hostMappingHigh, hostMappingLow = high, low
	t.Cleanup(func() { hostMappingHigh, hostMappingLow = oldHigh, oldLow })
	as, err := s.NewAddressSpace()
	if err != nil {
		t.Fatalf("NewAddressSpace: %v", err)
	}
	t.Cleanup(as.Release)
	sp := as.(*subprocess)
	if n := len(stubAppMappings(t, sp)); n != 0 {
		t.Fatalf("a new stub has %d mappings of application addresses", n)
	}
	return s, sp
}

func allocate(t *testing.T, s *Systrap, pages uint64) memmap.FileRange {
	t.Helper()
	fr, err := s.memoryFile.Allocate(pages*hostarch.PageSize, pgalloc.AllocOpts{Kind: usage.System})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	t.Cleanup(func() { s.memoryFile.DecRef(fr) })
	return fr
}

func countOf(sp *subprocess) int {
	sp.hostMaps.mu.Lock()
	defer sp.hostMaps.mu.Unlock()
	return sp.hostMaps.count
}

// The set merges and splits mappings as the host does, so that it counts
// what the stub has.
func TestHostMappingsCountAsHost(t *testing.T) {
	s, sp := newBudgetTest(t, 1<<30, 1<<29)
	fr := allocate(t, s, 16)
	base := hostarch.Addr(0x10000000)
	check := func(what string, want int) {
		t.Helper()
		host := len(stubAppMappings(t, sp))
		if got := countOf(sp); got != host || host != want {
			t.Errorf("%s: the set counts %d mappings, the host has %d, want %d", what, got, host, want)
		}
	}
	// Pages of contiguous offsets merge, in any order.
	for _, i := range []uint64{0, 2, 1, 5, 4, 3} {
		addr := base + hostarch.Addr(i*hostarch.PageSize)
		page := memmap.FileRange{fr.Start + i*hostarch.PageSize, fr.Start + (i+1)*hostarch.PageSize}
		if err := sp.MapFile(addr, s.memoryFile, page, hostarch.ReadWrite, false); err != nil {
			t.Fatalf("MapFile: %v", err)
		}
	}
	check("contiguous pages", 1)
	// Another protection does not merge.
	page := memmap.FileRange{fr.Start + 6*hostarch.PageSize, fr.Start + 7*hostarch.PageSize}
	if err := sp.MapFile(base+6*hostarch.PageSize, s.memoryFile, page, hostarch.Read, false); err != nil {
		t.Fatalf("MapFile: %v", err)
	}
	check("another protection", 2)
	// Nor does a page of another offset.
	if err := sp.MapFile(base+7*hostarch.PageSize, s.memoryFile, page, hostarch.ReadWrite, false); err != nil {
		t.Fatalf("MapFile: %v", err)
	}
	check("another offset", 3)
	// Unmapping a page in the middle splits a mapping.
	sp.Unmap(base+2*hostarch.PageSize, hostarch.PageSize)
	check("a hole", 4)
	// Mapping it again merges it back.
	page = memmap.FileRange{fr.Start + 2*hostarch.PageSize, fr.Start + 3*hostarch.PageSize}
	if err := sp.MapFile(base+2*hostarch.PageSize, s.memoryFile, page, hostarch.ReadWrite, false); err != nil {
		t.Fatalf("MapFile: %v", err)
	}
	check("the hole filled", 3)
	// Replacing a mapping's middle with one of another offset splits it in
	// three.
	page = memmap.FileRange{fr.Start + 9*hostarch.PageSize, fr.Start + 10*hostarch.PageSize}
	if err := sp.MapFile(base+3*hostarch.PageSize, s.memoryFile, page, hostarch.ReadWrite, false); err != nil {
		t.Fatalf("MapFile: %v", err)
	}
	check("a middle replaced", 5)
	sp.Unmap(base, 16*hostarch.PageSize)
	check("all unmapped", 0)
}

// MappedRange tells what the stub maps, so that an Unmap of addresses that it
// maps none of may skip the munmap: the stub has no mapping that the set does
// not hold, even after a MapFile fails.
func TestHostMappingsMappedRange(t *testing.T) {
	s, sp := newBudgetTest(t, 1<<30, 1<<29)
	fr := allocate(t, s, 16)
	base := hostarch.Addr(0x10000000)
	pages := func(i, n uint64) hostarch.AddrRange {
		return hostarch.AddrRange{base + hostarch.Addr(i*hostarch.PageSize), base + hostarch.Addr((i+n)*hostarch.PageSize)}
	}
	mapPages := func(i, n uint64) {
		t.Helper()
		ar := pages(i, n)
		if err := sp.MapFile(ar.Start, s.memoryFile, memmap.FileRange{fr.Start + i*hostarch.PageSize, fr.Start + (i+n)*hostarch.PageSize}, hostarch.ReadWrite, false); err != nil {
			t.Fatalf("MapFile: %v", err)
		}
	}
	// check checks that MappedRange returns want for ar, and agrees with
	// the host.
	check := func(what string, ar, want hostarch.AddrRange) {
		t.Helper()
		var host hostarch.AddrRange
		for _, m := range stubAppMappings(t, sp) {
			if m = m.Intersect(ar); m.Length() == 0 {
				continue
			}
			if host.Length() == 0 {
				host = m
			} else {
				host = hostarch.AddrRange{min(host.Start, m.Start), max(host.End, m.End)}
			}
		}
		if got := sp.MappedRange(ar); got != want || host != want {
			t.Errorf("%s: MappedRange(%v) = %v, the host maps %v, want %v", what, ar, got, host, want)
		}
	}
	all := pages(0, 16)
	check("nothing mapped", all, hostarch.AddrRange{})
	mapPages(2, 2)
	mapPages(6, 1)
	check("all", all, pages(2, 5))
	check("below", pages(0, 2), hostarch.AddrRange{})
	check("between", pages(4, 2), hostarch.AddrRange{})
	check("across an end", pages(3, 2), pages(3, 1))
	check("within", pages(6, 1), pages(6, 1))
	count := countOf(sp)
	sp.Unmap(pages(8, 4).Start, uint64(pages(8, 4).Length()))
	check("after unmapping what it did not map", all, pages(2, 5))
	if got := countOf(sp); got != count {
		t.Errorf("unmapping what it did not map: the set counts %d mappings, want %d", got, count)
	}
	sp.Unmap(pages(3, 1).Start, hostarch.PageSize)
	check("after unmapping a page", pages(3, 3), hostarch.AddrRange{})
	check("after unmapping a page", all, pages(2, 5))
	// mmap refuses an offset that is not page-aligned, leaving what it was
	// to replace mapped; MapFile unmaps it.
	if err := sp.MapFile(pages(6, 1).Start, s.memoryFile, memmap.FileRange{fr.Start + 1, fr.Start + 1 + hostarch.PageSize}, hostarch.ReadWrite, false); err == nil {
		t.Fatalf("MapFile of an unaligned offset succeeded")
	}
	check("after a failed MapFile", all, pages(2, 1))
	sp.Unmap(all.Start, uint64(all.Length()))
	check("all unmapped", all, hostarch.AddrRange{})
}

// A stub maps none of the addresses of the address space that it served
// before, when it serves another from the pool.
func TestHostMappingsPooledStubMapsNothing(t *testing.T) {
	s, err := New(platform.Options{DisableSyscallPatching: true, DisableFastPath: true})
	if err != nil {
		t.Fatalf("failed to create Systrap platform: %v", err)
	}
	fr := allocate(t, s, 4)
	base := hostarch.Addr(0x10000000)
	all := hostarch.AddrRange{base, base + 4*hostarch.PageSize}
	for i := 0; i < 2; i++ {
		as, err := s.NewAddressSpace()
		if err != nil {
			t.Fatalf("NewAddressSpace: %v", err)
		}
		sp := as.(*subprocess)
		if n := len(stubAppMappings(t, sp)); n != 0 {
			t.Errorf("address space %d: its stub has %d mappings of application addresses", i, n)
		}
		if got := sp.MappedRange(all); got.Length() != 0 {
			t.Errorf("address space %d: MappedRange(%v) = %v, want nothing", i, all, got)
		}
		if err := sp.MapFile(base, s.memoryFile, memmap.FileRange{fr.Start, fr.Start + 4*hostarch.PageSize}, hostarch.ReadWrite, false); err != nil {
			t.Fatalf("MapFile: %v", err)
		}
		as.Release()
	}
}

// A stub that maps more than its budget of mappings that do not merge keeps
// within it, unmapping those that it mapped longest ago.
func TestHostMappingsStayWithinBudget(t *testing.T) {
	const high, low, mappings = 1000, 800, 3000
	s, sp := newBudgetTest(t, high, low)
	fr := allocate(t, s, 1)
	base := hostarch.Addr(0x10000000)
	addr := func(i int) hostarch.Addr {
		// Every other page, so that no two adjoin.
		return base + hostarch.Addr(2*i)*hostarch.PageSize
	}
	evictions := hostMappingEvictions.Load()
	most := 0
	for i := 0; i < mappings; i++ {
		if err := sp.MapFile(addr(i), s.memoryFile, fr, hostarch.Read, false); err != nil {
			t.Fatalf("MapFile %d: %v", i, err)
		}
		if i%97 == 0 {
			most = max(most, len(stubAppMappings(t, sp)))
		}
	}
	host := stubAppMappings(t, sp)
	if got := countOf(sp); got != len(host) {
		t.Errorf("the set counts %d mappings, the host has %d", got, len(host))
	}
	if most > high+1 || len(host) > high+1 {
		t.Errorf("the stub had up to %d mappings, and %d at the end, with a budget of %d", most, len(host), high)
	}
	if evicted := hostMappingEvictions.Load() - evictions; evicted < mappings-high {
		t.Errorf("unmapped %d mappings, want at least %d", evicted, mappings-high)
	}
	// The most recent mappings remain; the first went first.
	mapped := make(map[hostarch.Addr]bool)
	for _, ar := range host {
		mapped[ar.Start] = true
	}
	for i := mappings - low/2; i < mappings; i++ {
		if !mapped[addr(i)] {
			t.Fatalf("mapping %d of %d, among the most recent, is gone", i, mappings)
		}
	}
	if mapped[addr(0)] {
		t.Errorf("the first mapping remains")
	}
}

// Large mappings stay mapped longer than small ones made at the same time.
func TestHostMappingsEvictSmallFirst(t *testing.T) {
	const high, low = 100, 80
	s, sp := newBudgetTest(t, high, low)
	small := allocate(t, s, 1)
	large := allocate(t, s, 1024) // 4 MiB
	base := hostarch.Addr(0x10000000)
	largeAt := base + 0x10000000
	if err := sp.MapFile(largeAt, s.memoryFile, large, hostarch.Read, false); err != nil {
		t.Fatalf("MapFile: %v", err)
	}
	// The last of these finds the stub at its budget, and unmaps the oldest
	// fifth of them, small mappings made after the large one, which is 4
	// MiB: it would take a second fault to map again.
	for i := 0; i < high; i++ {
		if err := sp.MapFile(base+hostarch.Addr(2*i)*hostarch.PageSize, s.memoryFile, small, hostarch.Read, false); err != nil {
			t.Fatalf("MapFile %d: %v", i, err)
		}
	}
	found := false
	for _, ar := range stubAppMappings(t, sp) {
		if ar.Start == largeAt {
			found = true
		}
	}
	if !found {
		t.Errorf("the large mapping, made first, was unmapped before small ones made after it")
	}
}

// Other platforms give applications the addresses that systrap gives them at
// most (platform.MaxPortableUserAddress), so that the address spaces that
// they lay out move to systrap.
func TestMaxPortableUserAddress(t *testing.T) {
	if got, want := platform.MaxPortableUserAddress(), hostarch.Addr(maximumUserAddress-maxRandomOffsetOfStubAddress); got != want {
		t.Errorf("platform.MaxPortableUserAddress() = %#x, want systrap's %#x", got, want)
	}
}

// aroundTheStub returns application addresses of a page each around the
// stub's own memory, as an address space that KVM laid out has them: below
// the stub, in the gap between its ranges, and above it (the gap and the
// addresses above are missing if the stub's random placement left none).
func aroundTheStub() []hostarch.Addr {
	sr := stubRanges()
	addrs := []hostarch.Addr{sr[0].Start - hostarch.PageSize}
	if sr[0].End < sr[1].Start {
		addrs = append(addrs, sr[0].End)
	}
	if sr[1].End < hostarch.Addr(maximumUserAddress) {
		addrs = append(addrs, sr[1].End)
	}
	return addrs
}

// checkStubIntact checks that sp's stub still maps its own memory, all of
// what it mapped before (want), and still runs system calls.
func checkStubIntact(t *testing.T, sp *subprocess, what string, want []hostarch.AddrRange) {
	t.Helper()
	var got []hostarch.AddrRange
	for _, ar := range stubMappings(t, sp) {
		if overlapsStub(ar) {
			got = append(got, ar)
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s: the stub maps %v of its own memory, want %v", what, got, want)
	}
	if _, err := sp.syscall(unix.SYS_GETPID); err != nil {
		t.Fatalf("%s: the stub cannot run a system call: %v", what, err)
	}
}

// A stub maps the application's memory around its own, which an address
// space that KVM laid out has (KVM's addresses reach above the stub's), and
// refuses to map it over its own. An unmap of all of the address space
// unmaps all of the application's, and none of the stub's.
func TestHostMappingsAroundTheStub(t *testing.T) {
	s, sp := newBudgetTest(t, 1<<30, 1<<29)
	fr := allocate(t, s, 4)
	page := memmap.FileRange{fr.Start, fr.Start + hostarch.PageSize}
	own := []hostarch.AddrRange{}
	for _, ar := range stubMappings(t, sp) {
		if overlapsStub(ar) {
			own = append(own, ar)
		}
	}
	if len(own) < 2 {
		t.Fatalf("the stub maps %v of its own memory, want its code and its data", own)
	}
	sr := stubRanges()
	addrs := aroundTheStub()
	mapAround := func() {
		t.Helper()
		for _, addr := range addrs {
			if err := sp.MapFile(addr, s.memoryFile, page, hostarch.ReadWrite, false); err != nil {
				t.Fatalf("MapFile at %#x: %v", addr, err)
			}
		}
		if got := stubAppMappings(t, sp); len(got) != len(addrs) {
			t.Fatalf("mapped pages at %#x, the stub maps %v", addrs, got)
		}
	}
	mapAround()
	for _, addr := range []hostarch.Addr{sr[0].Start, sr[0].End - hostarch.PageSize, sr[1].Start, sr[1].End - hostarch.PageSize} {
		if err := sp.MapFile(addr, s.memoryFile, page, hostarch.ReadWrite, false); err != unix.EFAULT {
			t.Errorf("MapFile over the stub's memory at %#x: got %v, want EFAULT", addr, err)
		}
	}
	// A mapping from below the stub into it.
	if err := sp.MapFile(sr[0].Start-hostarch.PageSize, s.memoryFile, memmap.FileRange{fr.Start, fr.Start + 2*hostarch.PageSize}, hostarch.ReadWrite, false); err != unix.EFAULT {
		t.Errorf("MapFile into the stub's memory from below it: got %v, want EFAULT", err)
	}
	checkStubIntact(t, sp, "after mapping around the stub", own)
	sp.Unmap(0, uint64(maximumUserAddress))
	if got := stubAppMappings(t, sp); len(got) != 0 {
		t.Errorf("after unmapping all, the stub maps %v", got)
	}
	checkStubIntact(t, sp, "after unmapping all", own)
	mapAround()
	sp.hostMaps.mu.Lock()
	err := sp.unmapApplicationAddresses()
	sp.hostMaps.resetLocked()
	sp.hostMaps.mu.Unlock()
	if err != nil {
		t.Fatalf("unmapApplicationAddresses: %v", err)
	}
	if got := stubAppMappings(t, sp); len(got) != 0 {
		t.Errorf("after unmapping the application's addresses, the stub maps %v", got)
	}
	checkStubIntact(t, sp, "after unmapping the application's addresses", own)
}

// A stub that unmaps mappings to stay within its budget unmaps runs of them
// that never span its own memory.
func TestHostMappingsEvictAroundTheStub(t *testing.T) {
	s, sp := newBudgetTest(t, 3, 1)
	addrs := aroundTheStub()
	if len(addrs) < 3 {
		t.Skipf("the stub left no gap between its ranges, or no addresses above it")
	}
	fr := allocate(t, s, 4)
	own := []hostarch.AddrRange{}
	for _, ar := range stubMappings(t, sp) {
		if overlapsStub(ar) {
			own = append(own, ar)
		}
	}
	for i, addr := range addrs {
		page := memmap.FileRange{fr.Start + uint64(i)*hostarch.PageSize, fr.Start + uint64(i+1)*hostarch.PageSize}
		if err := sp.MapFile(addr, s.memoryFile, page, hostarch.ReadWrite, false); err != nil {
			t.Fatalf("MapFile at %#x: %v", addr, err)
		}
	}
	// One more mapping makes room: the stub unmaps those around its own
	// memory.
	last := memmap.FileRange{fr.Start + 3*hostarch.PageSize, fr.Start + 4*hostarch.PageSize}
	if err := sp.MapFile(addrs[0]-hostarch.PageSize, s.memoryFile, last, hostarch.ReadWrite, false); err != nil {
		t.Fatalf("MapFile: %v", err)
	}
	if got := countOf(sp); got > 2 {
		t.Errorf("the stub keeps %d mappings, want at most 2", got)
	}
	checkStubIntact(t, sp, "after evicting mappings around the stub", own)
}

// BenchmarkHostMappingsMapped measures what recording a mapping costs: pages
// that merge with what they adjoin, as a fault of private memory in homes
// maps, and pages that do not, as copies after a live fork map.
func BenchmarkHostMappingsMapped(b *testing.B) {
	for _, merge := range []bool{true, false} {
		b.Run(map[bool]string{true: "merging", false: "apart"}[merge], func(b *testing.B) {
			var h hostMappings
			h.mu.Lock()
			defer h.mu.Unlock()
			const pages = 1 << 18
			for i := 0; i < b.N; i++ {
				page := uint64(i % pages)
				if page == 0 {
					h.resetLocked()
				}
				addr := hostarch.Addr(0x10000000) + hostarch.Addr(2*page)*hostarch.PageSize
				off := uint64(0)
				if merge {
					addr = hostarch.Addr(0x10000000) + hostarch.Addr(page)*hostarch.PageSize
					off = page * hostarch.PageSize
				}
				h.mappedLocked(hostarch.AddrRange{addr, addr + hostarch.PageSize}, 3, off, hostarch.ReadWrite)
			}
		})
	}
}
