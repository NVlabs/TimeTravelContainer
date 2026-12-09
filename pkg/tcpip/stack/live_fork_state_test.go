// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package stack

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"gvisor.dev/gvisor/pkg/tcpip"
)

// A live fork or a rehydration of a sandbox that holds a tun/tap device makes
// the device's NIC again from the saved configuration, which its preserved
// entry, saved with it, must not refuse as a duplicate.
func TestPrepareLiveForkRestoreRemakesTunNICs(t *testing.T) {
	s := New(Options{})
	eth := &fwdTestLinkEndpoint{C: make(chan *PacketBuffer, 1), mtu: 1500, linkAddr: "a"}
	if err := s.CreateNICWithOptions(1, eth, NICOptions{Name: "eth0"}); err != nil {
		t.Fatalf("CreateNICWithOptions(1): %v", err)
	}
	tun := &fwdTestLinkEndpoint{C: make(chan *PacketBuffer, 1), mtu: 1500}
	if err := s.CreateNICWithOptions(2, tun, NICOptions{Name: "tun2", Kind: "tun"}); err != nil {
		t.Fatalf("CreateNICWithOptions(2): %v", err)
	}

	s.SetLiveForkSaveConfig(true)
	config := s.saveSavedConfig()
	s.SetLiveForkSaveConfig(false)
	s.loadSavedConfig(context.Background(), config)
	if err := s.PrepareLiveForkRestore(); err != nil {
		t.Fatalf("PrepareLiveForkRestore: %v", err)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, id := range []tcpip.NICID{1, 2} {
		if _, ok := s.nics[id]; !ok {
			t.Errorf("NIC %d was not made again", id)
		}
	}
	if n, ok := s.preservedNICs[2]; !ok || n != s.nics[2] {
		t.Errorf("tun NIC 2 is not preserved as the NIC made again")
	}
	if _, ok := s.preservedNICs[1]; ok {
		t.Errorf("NIC 1 is preserved, though not a tun NIC")
	}
}

// A tun/tap device's routes are among the saved routes, which a live fork or
// a rehydration sets again, and preserved with the device too. Restored from
// both, they doubled at every restore, until one spent forever adding them.
func TestLiveForkRestoreMakesTunRoutesOnce(t *testing.T) {
	s := New(Options{})
	eth := &fwdTestLinkEndpoint{C: make(chan *PacketBuffer, 1), mtu: 1500, linkAddr: "a"}
	if err := s.CreateNICWithOptions(1, eth, NICOptions{Name: "eth0"}); err != nil {
		t.Fatalf("CreateNICWithOptions(1): %v", err)
	}
	tun := &fwdTestLinkEndpoint{C: make(chan *PacketBuffer, 1), mtu: 1500}
	if err := s.CreateNICWithOptions(2, tun, NICOptions{Name: "tun2", Kind: "tun"}); err != nil {
		t.Fatalf("CreateNICWithOptions(2): %v", err)
	}
	subnet := func(b byte) tcpip.Subnet {
		return tcpip.AddressWithPrefix{Address: tcpip.AddrFrom4([4]byte{10, b, 0, 0}), PrefixLen: 16}.Subnet()
	}
	s.SetRouteTable([]tcpip.Route{
		{Destination: subnet(1), NIC: 1},
		{Destination: subnet(2), NIC: 2},
		{Destination: subnet(3), NIC: 2},
	})
	routes := func() []string {
		var rs []string
		for _, r := range s.GetRouteTable() {
			rs = append(rs, fmt.Sprintf("%s via NIC %d", r.Destination, r.NIC))
		}
		slices.Sort(rs)
		return rs
	}
	want := routes()

	for cycle := 1; cycle <= 3; cycle++ {
		s.SetLiveForkSaveConfig(true)
		s.beforeSave()
		config := s.saveSavedConfig()
		s.SetLiveForkSaveConfig(false)
		s.loadSavedConfig(context.Background(), config)
		if err := s.PrepareLiveForkRestore(); err != nil {
			t.Fatalf("restore %d: PrepareLiveForkRestore: %v", cycle, err)
		}
		s.Restore()
		if got := routes(); !slices.Equal(got, want) {
			t.Fatalf("restore %d: routes %q, want %q", cycle, got, want)
		}
	}
}
