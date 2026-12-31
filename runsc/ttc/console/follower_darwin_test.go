// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package console

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A socket at a long path is reached through a link in a directory that each
// SocketAddress makes for it alone, and removes once the socket is bound or
// connected: not in one that the temporary directory had already, as one that
// another user made in a /tmp that they share.
func TestSocketAddressLinksInADirectoryOfItsOwn(t *testing.T) {
	// A temporary directory of a short path, as /tmp is: the test's own makes
	// a link's path too long for a socket address.
	tmp, err := os.MkdirTemp("/tmp", "ttc-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	t.Setenv("TMPDIR", tmp)
	// The directory that TTC made for every user's links once, as another
	// user's: this one may not make links in it.
	if err := os.Mkdir(filepath.Join(tmp, "ttc-socket-links"), 0); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, strings.Repeat("d", 100))
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, FollowerSocketName)

	linksOf := func(address string) string {
		t.Helper()
		links := filepath.Dir(filepath.Dir(address))
		if filepath.Dir(links) != tmp {
			t.Fatalf("address %s is not through a directory in %s", address, tmp)
		}
		info, err := os.Lstat(links)
		if err != nil {
			t.Fatal(err)
		}
		if owner := info.Sys().(*syscall.Stat_t).Uid; !info.IsDir() || info.Mode().Perm() != 0700 || int(owner) != os.Geteuid() {
			t.Errorf("links directory %s: mode %v, owner %d; want a directory of mode 0700 of %d", links, info.Mode(), owner, os.Geteuid())
		}
		return links
	}
	removed := func(links string) {
		t.Helper()
		if _, err := os.Lstat(links); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("links directory %s is left: %v", links, err)
		}
	}

	listenAddress, listened, err := SocketAddress(path)
	if err != nil {
		t.Fatal(err)
	}
	listenLinks := linksOf(listenAddress)
	dialAddress, dialed, err := SocketAddress(path)
	if err != nil {
		t.Fatal(err)
	}
	dialLinks := linksOf(dialAddress)
	if dialLinks == listenLinks {
		t.Errorf("two addresses share links directory %s", dialLinks)
	}

	listener, err := net.ListenUnix(FollowerNetwork, &net.UnixAddr{Name: listenAddress, Net: FollowerNetwork})
	listened()
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	removed(listenLinks)
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket %s: %v, %v", path, info, err)
	}
	client, err := net.DialUnix(FollowerNetwork, nil, &net.UnixAddr{Name: dialAddress, Net: FollowerNetwork})
	dialed()
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	removed(dialLinks)
	server, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
}
