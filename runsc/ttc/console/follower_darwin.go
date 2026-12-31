// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package console

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

// FollowerNetwork is the socket type of a follower's socket. Darwin has no
// AF_UNIX SOCK_SEQPACKET, so each message is a length-prefixed frame on a
// stream, with its files attached to the frame's first segment.
const FollowerNetwork = "unix"

// darwinUnixPathMax is the size of sockaddr_un.sun_path, terminator included.
const darwinUnixPathMax = 104

// SocketAddress returns a name for the socket at path that fits in a socket
// address however long path is, and a function to call once the socket is
// bound or connected. Darwin has no /proc/self/fd, so a long path is reached
// through a symbolic link to its directory, in a directory that the call makes
// for it alone in the temporary directory. That is /tmp for every user that
// has no TMPDIR, as processes that launchd or sudo starts: a directory that
// another user made there first may refuse this one's links, or let its maker
// swap one for a link to a socket of their own.
func SocketAddress(path string) (string, func(), error) {
	if len(path) < darwinUnixPathMax {
		return path, func() {}, nil
	}
	links, err := os.MkdirTemp("", "ttc-socket-")
	if err != nil {
		return "", nil, err
	}
	link := filepath.Join(links, "d")
	address := filepath.Join(link, filepath.Base(path))
	if len(address) >= darwinUnixPathMax {
		_ = os.Remove(links)
		return "", nil, fmt.Errorf("socket path %q is too long for macOS even through %q", path, link)
	}
	if err := os.Symlink(filepath.Dir(path), link); err != nil {
		_ = os.Remove(links)
		return "", nil, err
	}
	return address, func() {
		_ = os.Remove(link)
		_ = os.Remove(links)
	}, nil
}

// followerWriteLocks serializes frames written to one stream. Writers are
// concurrent (requests and Done notices), and a frame larger than the socket
// buffer is written in several calls. Striping avoids per-connection state.
var followerWriteLocks [64]sync.Mutex

func followerWriteLock(conn *net.UnixConn) *sync.Mutex {
	return &followerWriteLocks[(uintptr(unsafe.Pointer(conn))>>4)%uintptr(len(followerWriteLocks))]
}

func sendFollowerPacket(conn *net.UnixConn, data, rights []byte) error {
	frame := make([]byte, 4+len(data))
	binary.BigEndian.PutUint32(frame, uint32(len(data)))
	copy(frame[4:], data)
	mu := followerWriteLock(conn)
	mu.Lock()
	defer mu.Unlock()
	n, rightsn, err := conn.WriteMsgUnix(frame, rights, nil)
	if err != nil {
		return err
	}
	if rightsn != len(rights) {
		return io.ErrShortWrite
	}
	for n < len(frame) {
		m, err := conn.Write(frame[n:])
		if err != nil {
			return err
		}
		n += m
	}
	return nil
}

// recvFollowerPacket reads one frame into a buffer of its length. Files may
// arrive with any segment of the frame; they are collected into rights.
func recvFollowerPacket(conn *net.UnixConn, rights []byte) (data []byte, n, rightsn, flags int, err error) {
	var header [4]byte
	readFull := func(buf []byte, atStart bool) error {
		for read := 0; read < len(buf); {
			m, oobn, recvFlags, _, err := conn.ReadMsgUnix(buf[read:], rights[rightsn:])
			rightsn += oobn
			flags |= recvFlags
			read += m
			if err != nil {
				if errors.Is(err, io.EOF) && (read != 0 || !atStart) {
					return io.ErrUnexpectedEOF
				}
				return err
			}
			if m == 0 {
				if read != 0 || !atStart {
					return io.ErrUnexpectedEOF
				}
				return io.EOF
			}
		}
		return nil
	}
	if err := readFull(header[:], true); err != nil {
		return nil, 0, rightsn, flags, err
	}
	// The frame's length, read, sizes its buffer: a connection waiting for a
	// frame holds none.
	length := int(binary.BigEndian.Uint32(header[:]))
	if length > maxFollowerMessage {
		return nil, 0, rightsn, flags | unix.MSG_TRUNC, nil
	}
	data = make([]byte, length)
	if err := readFull(data, false); err != nil {
		return nil, 0, rightsn, flags, err
	}
	return data, length, rightsn, flags, nil
}
