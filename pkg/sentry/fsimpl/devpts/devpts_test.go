// Copyright 2018 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package devpts

import (
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/usermem"
	"gvisor.dev/gvisor/pkg/waiter"
)

func TestObservationNotificationsTrackPTYMutations(t *testing.T) {
	ld := newLineDiscipline(linux.DefaultReplicaTermios, nil)
	entry, changed := waiter.NewTransientChannelEntry(waiter.EventInternal)
	ld.observationEventRegister(&entry)
	defer ld.observationEventUnregister(&entry)
	wantChange := func(label string) {
		t.Helper()
		select {
		case <-changed:
		case <-time.After(time.Second):
			t.Fatalf("no observation notification after %s", label)
		}
	}
	wantNoChange := func(label string) {
		t.Helper()
		select {
		case <-changed:
			t.Fatalf("unexpected observation notification after %s", label)
		case <-time.After(20 * time.Millisecond):
		}
	}

	ctx := contexttest.Context(t)
	if _, err := ld.inputQueueWrite(ctx, usermem.BytesIOSequence([]byte("hello\n"))); err != nil {
		t.Fatalf("inputQueueWrite: %v", err)
	}
	wantChange("input write")
	if _, err := ld.inputQueueRead(ctx, usermem.BytesIOSequence(make([]byte, 16)), false /* nonblocking */); err != nil {
		t.Fatalf("inputQueueRead: %v", err)
	}
	wantChange("input consumption")
	ld.observeForeground(42)
	wantChange("foreground change")
	ld.observeForeground(42)
	wantNoChange("unchanged foreground observation")

	observation := ld.observation(43, true, 7)
	if observation.ForegroundPGID != 43 || observation.ForegroundPGIDGeneration != 2 || observation.SessionLeaderPID != 7 {
		t.Fatalf("observation after foreground upgrade: %+v", observation)
	}
	wantChange("foreground upgrade during snapshot")
}

func TestSimpleMasterToReplica(t *testing.T) {
	ld := newLineDiscipline(linux.DefaultReplicaTermios, nil)
	ctx := contexttest.Context(t)
	inBytes := []byte("hello, tty\n")
	src := usermem.BytesIOSequence(inBytes)
	outBytes := make([]byte, 32)
	dst := usermem.BytesIOSequence(outBytes)

	// Write to the input queue.
	nw, err := ld.inputQueueWrite(ctx, src)
	if err != nil {
		t.Fatalf("error writing to input queue: %v", err)
	}
	if nw != int64(len(inBytes)) {
		t.Fatalf("wrote wrong length: got %d, want %d", nw, len(inBytes))
	}

	// Read from the input queue.
	nr, err := ld.inputQueueRead(ctx, dst, false /* nonblocking */)
	if err != nil {
		t.Fatalf("error reading from input queue: %v", err)
	}
	if nr != int64(len(inBytes)) {
		t.Fatalf("read wrong length: got %d, want %d", nr, len(inBytes))
	}

	outStr := string(outBytes[:nr])
	inStr := string(inBytes)
	if outStr != inStr {
		t.Fatalf("written and read strings do not match: got %q, want %q", outStr, inStr)
	}
}

func TestEchoDeadlock(t *testing.T) {
	ctx := contexttest.Context(t)
	termios := linux.DefaultReplicaTermios
	termios.LocalFlags |= linux.ECHO
	ld := newLineDiscipline(termios, nil)
	outBytes := make([]byte, 32)
	dst := usermem.BytesIOSequence(outBytes)
	entry := waiter.NewFunctionEntry(waiter.ReadableEvents, func(waiter.EventMask) {
		// Read synchronously without notifying this waiter queue again.
		ld.termiosMu.RLock()
		defer ld.termiosMu.RUnlock()
		_, _, _, _ = ld.inQueue.read(ctx, dst, ld, false /* packet */, nil /* consumed */, 0 /* need */)
	})
	ld.masterWaiter.EventRegister(&entry)
	defer ld.masterWaiter.EventUnregister(&entry)
	inBytes := []byte("hello, tty\n")
	n, err := ld.inputQueueWrite(ctx, usermem.BytesIOSequence(inBytes))
	if err != nil {
		t.Fatalf("inputQueueWrite: %v", err)
	}
	if int(n) != len(inBytes) {
		t.Fatalf("read wrong length: got %d, want %d", n, len(inBytes))
	}
	outStr := string(outBytes[:n])
	inStr := string(inBytes)
	if outStr != inStr {
		t.Fatalf("written and read strings do not match: got %q, want %q", outStr, inStr)
	}
}

func TestEndOfFileHandling(t *testing.T) {
	ctx := contexttest.Context(t)
	termios := linux.DefaultReplicaTermios
	ld := newLineDiscipline(termios, nil)

	// EOF with non-empty read buffer.
	inBytes := []byte("hello, tty")
	inBytes = append(inBytes, termios.ControlCharacters[linux.VEOF])
	outBytes := make([]byte, 32)
	dst := usermem.BytesIOSequence(outBytes)
	// Write to the input queue.
	nw, err := ld.inputQueueWrite(ctx, usermem.BytesIOSequence(inBytes))
	if err != nil {
		t.Fatalf("error writing to input queue: %v", err)
	}
	if nw != int64(len(inBytes)) {
		t.Fatalf("wrote wrong length: got %d, want %d", nw, len(inBytes))
	}

	// Read from the input queue.
	nr, err := ld.inputQueueRead(ctx, dst, false /* nonblocking */)
	if err != nil {
		t.Fatalf("error reading from input queue: %v", err)
	}
	if nr != int64(len(inBytes)-1) {
		t.Fatalf("read wrong length: got %d, want %d", nr, len(inBytes)-1)
	}

	// EOF with empty read buffer.
	inBytes = []byte{termios.ControlCharacters[linux.VEOF]}
	outBytes = make([]byte, 32)
	dst = usermem.BytesIOSequence(outBytes)
	// Write to the input queue.
	nw, err = ld.inputQueueWrite(ctx, usermem.BytesIOSequence(inBytes))
	if err != nil {
		t.Fatalf("error writing to input queue: %v", err)
	}
	if nw != int64(len(inBytes)) {
		t.Fatalf("wrote wrong length: got %d, want %d", nw, len(inBytes))
	}

	// Read from the input queue.
	nr, err = ld.inputQueueRead(ctx, dst, false /* nonblocking */)
	if err != nil {
		t.Fatalf("error reading from input queue: %v", err)
	}
	if nr != 0 {
		t.Fatalf("read length should be zero: got %d", nr)
	}
}

// noncanonical returns a line discipline in noncanonical mode, without echo,
// with VMIN min and VTIME time, and its replica open.
func noncanonical(min, time uint8) *lineDiscipline {
	termios := linux.DefaultReplicaTermios
	termios.LocalFlags &^= linux.ICANON | linux.ECHO
	termios.ControlCharacters[linux.VMIN] = min
	termios.ControlCharacters[linux.VTIME] = time
	ld := newLineDiscipline(termios, nil)
	ld.replicaOpen()
	return ld
}

// A noncanonical read waits as termios(3) has VMIN and VTIME say.
func TestNoncanonicalRead(t *testing.T) {
	ctx := contexttest.Context(t)
	ld := noncanonical(3, 0)
	write := func(s string) {
		t.Helper()
		if n, err := ld.inputQueueWrite(ctx, usermem.BytesIOSequence([]byte(s))); err != nil || n != int64(len(s)) {
			t.Fatalf("inputQueueWrite(%q) = %d, %v", s, n, err)
		}
	}
	read := func(size int, nonblocking bool) (string, error) {
		buf := make([]byte, size)
		n, err := ld.inputQueueRead(ctx, usermem.BytesIOSequence(buf), nonblocking)
		return string(buf[:n]), err
	}
	readable := func() bool {
		return ld.replicaReadiness()&waiter.ReadableEvents != 0
	}

	// With VMIN n, a read waits for n bytes, and so does poll.
	write("ab")
	if got, err := read(16, false); !linuxerr.Equals(linuxerr.ErrWouldBlock, err) {
		t.Errorf("read of 2 bytes with VMIN 3 = %q, %v, want ErrWouldBlock", got, err)
	}
	if readable() {
		t.Errorf("readable with 2 bytes and VMIN 3")
	}
	// A read of fewer bytes than VMIN waits for no more.
	if got, err := read(2, false); got != "ab" || err != nil {
		t.Errorf("read(2) with VMIN 3 = %q, %v, want \"ab\"", got, err)
	}
	// A read that does not wait takes what there is.
	write("c")
	if got, err := read(16, true); got != "c" || err != nil {
		t.Errorf("nonblocking read with VMIN 3 = %q, %v, want \"c\"", got, err)
	}
	write("def")
	if !readable() {
		t.Errorf("not readable with 3 bytes and VMIN 3")
	}
	if got, err := read(16, false); got != "def" || err != nil {
		t.Errorf("read with VMIN 3 = %q, %v, want \"def\"", got, err)
	}
	// A read of nothing returns at once.
	if got, err := read(0, false); got != "" || err != nil {
		t.Errorf("read(0) = %q, %v, want \"\", nil", got, err)
	}

	// With VTIME > 0, one byte is enough for poll.
	ld = noncanonical(3, 1)
	write("g")
	if !readable() {
		t.Errorf("not readable with 1 byte, VMIN 3 and VTIME 1")
	}

	// With VMIN and VTIME 0, a read does not wait: it returns 0 if there is
	// nothing to read.
	ld = noncanonical(0, 0)
	if got, err := read(16, false); got != "" || err != nil {
		t.Errorf("read with VMIN and VTIME 0 = %q, %v, want \"\", nil", got, err)
	}
	write("h")
	if got, err := read(16, false); got != "h" || err != nil {
		t.Errorf("read with VMIN and VTIME 0 = %q, %v, want \"h\"", got, err)
	}

	// With VMIN 0 and VTIME > 0, a read waits for a byte, on its timer.
	ld = noncanonical(0, 1)
	if got, err := read(16, false); !linuxerr.Equals(linuxerr.ErrWouldBlock, err) {
		t.Errorf("read with VMIN 0 and VTIME 1 = %q, %v, want ErrWouldBlock", got, err)
	}
}

// The timer of a noncanonical read with VTIME runs, with VMIN 0, from the start
// of the read, and otherwise from each byte the read has.
func TestNoncanonicalReadTimer(t *testing.T) {
	ctx := contexttest.Context(t)
	write := func(ld *lineDiscipline, s string) {
		t.Helper()
		if n, err := ld.inputQueueWrite(ctx, usermem.BytesIOSequence([]byte(s))); err != nil || n != int64(len(s)) {
			t.Fatalf("inputQueueWrite(%q) = %d, %v", s, n, err)
		}
	}

	ld := noncanonical(0, 5)
	timeout, mark, ok := ld.inputReadTimer()
	if !ok || timeout != 500*time.Millisecond {
		t.Errorf("timer with VMIN 0 and VTIME 5 = %v, %v, want 500ms, true", timeout, ok)
	}
	write(ld, "a")
	if _, mark2, _ := ld.inputReadTimer(); mark2 != mark {
		t.Errorf("timer with VMIN 0 restarted with input: mark %d, then %d", mark, mark2)
	}

	ld = noncanonical(3, 2)
	if timeout, _, ok := ld.inputReadTimer(); ok {
		t.Errorf("timer with VMIN 3 and nothing read = %v, want none", timeout)
	}
	write(ld, "a")
	timeout, mark, ok = ld.inputReadTimer()
	if !ok || timeout != 200*time.Millisecond {
		t.Errorf("timer with VMIN 3, VTIME 2 and a byte = %v, %v, want 200ms, true", timeout, ok)
	}
	if _, mark2, _ := ld.inputReadTimer(); mark2 != mark {
		t.Errorf("timer restarted without input: mark %d, then %d", mark, mark2)
	}
	write(ld, "b")
	if _, mark2, _ := ld.inputReadTimer(); mark2 == mark {
		t.Errorf("timer did not restart with a byte: mark %d, then %d", mark, mark2)
	}

	for _, ld := range []*lineDiscipline{noncanonical(1, 0), newLineDiscipline(linux.DefaultReplicaTermios, nil)} {
		write(ld, "c")
		if timeout, _, ok := ld.inputReadTimer(); ok {
			t.Errorf("timer without VTIME or in canonical mode = %v, want none", timeout)
		}
	}
}

// The mode and gid mount options name the mode and group of replicas, not of
// the root directory, which keeps a fixed mode. See
// fs/devpts/inode.c:devpts_fill_super() and fs/devpts/inode.c:devpts_pty_new().
func TestReplicaModeAndOwner(t *testing.T) {
	ctx := contexttest.Context(t)
	creds := auth.CredentialsFromContext(ctx)

	for _, test := range []struct {
		name     string
		opts     fileSystemOpts
		wantMode linux.FileMode
		wantGID  auth.KGID
	}{
		{
			name:     "replica takes mode and gid from the mount options",
			opts:     fileSystemOpts{mode: 0620, gid: auth.KGID(5), setgid: true},
			wantMode: 0620,
			wantGID:  auth.KGID(5),
		},
		{
			name:     "replica falls back to the creating process without gid",
			opts:     fileSystemOpts{mode: 0620},
			wantMode: 0620,
			wantGID:  creds.EffectiveKGID,
		},
		{
			// The mode option names replicas, so its default is the one Linux
			// gives them rather than the one it gives the root directory.
			name:     "replica takes 0600 without the mode option",
			opts:     fileSystemOpts{mode: defaultReplicaMode},
			wantMode: 0600,
			wantGID:  creds.EffectiveKGID,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := &rootInode{
				opts:     test.opts,
				replicas: make(map[uint32]*replicaInode),
			}
			root.InodeAttrs.InitWithIDs(ctx, test.opts.uid, test.opts.gid, linux.UNNAMED_MAJOR, 0 /* devMinor */, 1, linux.ModeDirectory|rootMode)

			term, err := root.allocateTerminal(ctx, creds)
			if err != nil {
				t.Fatalf("allocateTerminal: %v", err)
			}
			replica, ok := root.replicas[term.n]
			if !ok {
				t.Fatalf("no replica for terminal %d", term.n)
			}

			if got := replica.InodeAttrs.Mode().Permissions(); got != test.wantMode {
				t.Errorf("replica mode: got %#o, want %#o", got, test.wantMode)
			}
			if got := replica.InodeAttrs.GID(); got != test.wantGID {
				t.Errorf("replica gid: got %d, want %d", got, test.wantGID)
			}
			if got := root.InodeAttrs.Mode().Permissions(); got != rootMode {
				t.Errorf("root mode: got %#o, want %#o", got, rootMode)
			}
		})
	}
}
