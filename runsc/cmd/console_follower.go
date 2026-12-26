// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/urpc"
	"gvisor.dev/gvisor/runsc/boot"
	"gvisor.dev/gvisor/runsc/sandbox"
	ttcconsole "gvisor.dev/gvisor/runsc/ttc/console"
)

// familyFollowerIdle is how long a family's console follower outlives the
// last console it followed.
const familyFollowerIdle = 10 * time.Second

// familyFollower keeps the logs of a family's followed consoles: see
// ttcconsole.FollowerSocketName. The Sentry pushes each console's output
// through a pipe, which the Go runtime polls, so a quiet console costs the
// follower no thread.
type familyFollower struct {
	sandbox  *sandbox.Sandbox
	cid      string
	socket   string
	listener *net.UnixListener

	mu       sync.Mutex
	consoles map[string]*followedConsole
	conns    map[*net.UnixConn]struct{}
	idle     *time.Timer
	exiting  bool
	exited   chan struct{}
}

// consoleLogHeld bounds the output a console's follower holds while the
// console's log refuses it, as a full disk refuses writes: past it, the oldest
// output is dropped, as Docker's logging drops what its driver cannot write.
const consoleLogHeld = 1 << 20

// consoleLogRetry is how often a follower writes again what a console's log
// refused while the console is quiet, and the console's end at its exit.
const consoleLogRetry = 250 * time.Millisecond

// consoleLog is a followed console's log.
type consoleLog interface {
	io.Writer
	Close() error
}

// followedConsole is one console being followed, keyed by its lock's path.
type followedConsole struct {
	follow ttcconsole.Follow
	lock   *os.File
	output *os.File
	log    consoleLog
	done   chan struct{}
	// stopped is set by stopCopy, for a copy that waits for the log to take
	// the console's end rather than reads the pipe.
	stopped atomic.Bool
}

// stopCopy ends the copy of the console: the pipe's close ends a read of it.
func (console *followedConsole) stopCopy() {
	console.stopped.Store(true)
	_ = console.output.Close()
}

// runFamilyConsoleFollower serves the consoles of the family whose Sentry is
// s on socket, holding lockPath, until none has been followed for
// familyFollowerIdle. It writes ready once it listens. A lockPath of "" is
// the lock beside socket.
func runFamilyConsoleFollower(s *sandbox.Sandbox, cid, socket, lockPath string, ready *os.File) error {
	// The lock keeps one follower to a family. A follower exiting for want
	// of consoles removes its socket, then releases the lock: ttcd starts a
	// new one only when it cannot connect, and it waits for the old one.
	if lockPath == "" {
		lockPath = filepath.Join(filepath.Dir(socket), ttcconsole.FollowerLockName)
	}
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("opening console follower lock: %w", err)
	}
	defer lock.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			return fmt.Errorf("locking console follower: %w", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing stale console follower socket: %w", err)
	}
	address, closeDir, err := ttcconsole.SocketAddress(socket)
	if err != nil {
		return err
	}
	listener, err := net.ListenUnix(ttcconsole.FollowerNetwork, &net.UnixAddr{Name: address, Net: ttcconsole.FollowerNetwork})
	closeDir()
	if err != nil {
		return fmt.Errorf("listening for ttcd: %w", err)
	}
	// The address goes through a descriptor closed since: exitIfIdle
	// removes the socket by its path.
	listener.SetUnlinkOnClose(false)
	f := &familyFollower{
		sandbox:  s,
		cid:      cid,
		socket:   socket,
		listener: listener,
		consoles: make(map[string]*followedConsole),
		conns:    make(map[*net.UnixConn]struct{}),
		exited:   make(chan struct{}),
	}
	f.idle = time.AfterFunc(familyFollowerIdle, f.exitIfIdle)
	if ready != nil {
		_, err := ready.Write([]byte{1})
		_ = ready.Close()
		if err != nil {
			return fmt.Errorf("signaling console follower readiness: %w", err)
		}
	}
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			f.mu.Lock()
			exiting := f.exiting
			f.mu.Unlock()
			if exiting {
				<-f.exited
				return nil
			}
			return fmt.Errorf("accepting ttcd: %w", err)
		}
		f.mu.Lock()
		if f.exiting {
			f.mu.Unlock()
			_ = conn.Close()
			continue
		}
		f.conns[conn] = struct{}{}
		f.mu.Unlock()
		go f.serve(conn)
	}
}

// exitIfIdle stops the follower if it follows no console: it stops taking
// requests, then lets the process exit, which releases the lock.
func (f *familyFollower) exitIfIdle() {
	f.mu.Lock()
	if f.exiting || len(f.consoles) != 0 {
		f.mu.Unlock()
		return
	}
	f.exiting = true
	_ = os.Remove(f.socket)
	_ = f.listener.Close()
	for conn := range f.conns {
		_ = conn.Close()
	}
	f.mu.Unlock()
	close(f.exited)
}

func (f *familyFollower) serve(conn *net.UnixConn) {
	defer func() {
		f.mu.Lock()
		delete(f.conns, conn)
		f.mu.Unlock()
		_ = conn.Close()
	}()
	for {
		message, files, err := ttcconsole.ReadFollowerMessage(conn)
		if err != nil {
			return
		}
		var result error
		retire := false
		switch message.Op {
		case ttcconsole.FollowerFollow:
			result = f.follow(message.Follow, files)
			files = nil
		case ttcconsole.FollowerStop:
			f.stop(message.Lock)
		case ttcconsole.FollowerRetire:
			f.stop("")
			retire = true
		case ttcconsole.FollowerObserve:
			f.mu.Lock()
			_, followed := f.consoles[message.Lock]
			f.mu.Unlock()
			if !followed {
				_ = ttcconsole.WriteFollowerMessage(conn, ttcconsole.FollowerMessage{Done: message.Lock})
			}
		default:
			result = fmt.Errorf("unknown console follower operation %q", message.Op)
		}
		for _, file := range files {
			_ = file.Close()
		}
		reply := ttcconsole.FollowerMessage{ID: message.ID}
		if result != nil {
			reply.Error = result.Error()
		}
		if err := ttcconsole.WriteFollowerMessage(conn, reply); err != nil {
			return
		}
		if retire {
			// A follower idling out lived 10 s more for each family removed.
			f.exitIfIdle()
			return
		}
	}
}

// follow has the Sentry push the console request describes, and copies it to
// its log in the background. It holds the console's lock, files[0], until it
// stops following it.
func (f *familyFollower) follow(request *ttcconsole.Follow, files []*os.File) error {
	if request == nil || request.Lock == "" || len(files) != 1 {
		for _, file := range files {
			_ = file.Close()
		}
		return errors.New("a console follow request needs a console and its lock")
	}
	console := &followedConsole{follow: *request, lock: files[0], done: make(chan struct{})}
	input, err := console.open()
	if err != nil {
		console.close()
		return err
	}
	f.mu.Lock()
	if f.exiting {
		err = errors.New("the console follower is exiting")
	} else if _, followed := f.consoles[request.Lock]; followed {
		err = fmt.Errorf("console %q is followed already", request.Lock)
	}
	if err != nil {
		f.mu.Unlock()
		_ = input.Close()
		console.close()
		return err
	}
	f.consoles[request.Lock] = console
	f.idle.Stop()
	f.mu.Unlock()
	err = f.sandbox.PushConsole(&boot.ConsolePushArgs{
		FilePayload: urpc.FilePayload{Files: []*os.File{input}},
		BranchID:    request.Branch,
		CID:         f.cid,
		ExecID:      request.ExecID,
		ConsoleID:   request.ConsoleID,
	})
	_ = input.Close()
	if err != nil {
		f.release(console, false)
		return err
	}
	go func() {
		copyFollowedConsole(console)
		f.release(console, true)
	}()
	return nil
}

// copyFollowedConsole copies what the Sentry pushes of console to its log
// until the push ends, and records why in its error file if it failed. A stop
// closes the pipe, which ends the copy and is no failure: recorded, the stop a
// rename makes left a line in the console's diagnostics that each later
// failure reported, and each removal waited for the follower to write it.
func copyFollowedConsole(console *followedConsole) {
	if err := copyPushedConsole(console); err != nil && !errors.Is(err, os.ErrClosed) {
		recordFollowError(console.follow.Error, err)
	}
}

// open opens the console's log, and the pipe the Sentry pushes it through,
// whose end for the Sentry it returns.
func (console *followedConsole) open() (*os.File, error) {
	request := &console.follow
	log, err := ttcconsole.NewRotatingWriterWithStats(request.Log, request.LogMaxBytes, request.LogMaxFiles, request.RetentionStats)
	if err != nil {
		return nil, err
	}
	console.log = log
	// pipe(2) and close-on-exec under ForkLock, as os.Pipe does where there
	// is no pipe2(2): a concurrent exec must not inherit either end.
	var fds [2]int
	syscall.ForkLock.RLock()
	err = unix.Pipe(fds[:])
	if err == nil {
		unix.CloseOnExec(fds[0])
		unix.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, fmt.Errorf("creating console push pipe: %w", err)
	}
	// The read end is nonblocking, so that the Go runtime polls it; the
	// Sentry's end blocks.
	if err := unix.SetNonblock(fds[0], true); err != nil {
		_ = unix.Close(fds[0])
		_ = unix.Close(fds[1])
		return nil, fmt.Errorf("creating console push pipe: %w", err)
	}
	console.output = os.NewFile(uintptr(fds[0]), "console-push")
	return os.NewFile(uintptr(fds[1]), "console-push-sentry"), nil
}

// close closes the console's files. Releasing its lock is what ends
// following it, for anyone who waits on the lock: its log and status are
// complete by then.
func (console *followedConsole) close() {
	if console.output != nil {
		_ = console.output.Close()
	}
	if console.log != nil {
		_ = console.log.Close()
	}
	_ = console.lock.Close()
}

// copyPushedConsole copies a pushed console's frames to its log and records
// its wait status, until the Sentry ends the push or it is stopped. A log that
// refuses frames, as one does on a full disk, does not end the copy: they are
// held, up to consoleLogHeld, and written once it takes them again, and the
// console's end waits for them, so that its readers see all its output and
// its exit, as Docker's attached clients do.
func copyPushedConsole(console *followedConsole) error {
	queue := &consoleLogQueue{
		log:       console.log,
		errorPath: console.follow.Error,
		output:    console.output,
		reader:    bufio.NewReaderSize(console.output, 64<<10),
	}
	eof := map[byte]bool{}
	oomKilled := false
	for {
		header := make([]byte, ttcconsole.HeaderSize)
		if err := queue.read(header); err != nil {
			if errors.Is(err, io.EOF) {
				// The Sentry is gone without having ended the push: end the
				// log's streams, as the process has.
				for _, stream := range []byte{ttcconsole.StreamStdout, ttcconsole.StreamStderr} {
					if !eof[stream] {
						var frame bytes.Buffer
						if err := ttcconsole.WriteFrame(&frame, stream, nil); err != nil {
							return err
						}
						queue.write(frame.Bytes(), 0, true)
					}
				}
				if err := console.finish(queue, nil); err != nil {
					return err
				}
				return errors.New("the Sentry stopped pushing the console before its process ended")
			}
			return err
		}
		size := int(binary.BigEndian.Uint32(header[4:ttcconsole.HeaderSize]))
		if size > ttcconsole.MaxPayload+8 {
			return fmt.Errorf("pushed console frame of %d bytes", size)
		}
		frame := make([]byte, ttcconsole.HeaderSize+size)
		copy(frame, header)
		if err := queue.read(frame[ttcconsole.HeaderSize:]); err != nil {
			return fmt.Errorf("reading pushed console frame: %w", err)
		}
		switch stream := header[0]; stream {
		case boot.ConsolePushOOMKilled:
			oomKilled = true
		case boot.ConsolePushExit:
			if size != 4 {
				return fmt.Errorf("pushed wait status of %d bytes", size)
			}
			status := binary.BigEndian.Uint32(frame[ttcconsole.HeaderSize:])
			if oomKilled {
				status |= ttcconsole.OOMKilledStatus
			}
			return console.finish(queue, func() error {
				return ttcconsole.WriteWaitStatus(console.follow.WaitStatus, status)
			})
		case boot.ConsolePushError:
			queue.flush()
			return errors.New(string(frame[ttcconsole.HeaderSize:]))
		default:
			decoded, _, complete, err := ttcconsole.DecodeFrame(frame)
			if err != nil {
				return fmt.Errorf("decoding pushed console frame: %w", err)
			}
			if !complete {
				return errors.New("incomplete pushed console frame")
			}
			queue.write(frame, len(decoded.Data), decoded.EOF)
			if decoded.EOF {
				eof[stream] = true
			}
		}
	}
}

// finish writes the frames queue holds and then, unless last is nil, calls
// last, trying again every consoleLogRetry while either fails, until the copy
// is stopped: the console's readers wait for its end, and ttcd for its wait
// status, which tells a branch's exit from its loss.
func (console *followedConsole) finish(queue *consoleLogQueue, last func() error) error {
	for {
		err := queue.refused
		if queue.flush() {
			if last == nil {
				return nil
			}
			if err = last(); err == nil {
				return nil
			}
		}
		if console.stopped.Load() {
			if err == nil {
				err = queue.refused
			}
			return fmt.Errorf("stopped before the console's log took its end: %v", err)
		}
		time.Sleep(consoleLogRetry)
	}
}

// consoleLogQueue writes a console's frames to its log, in order, holding
// those the log refuses until it takes them.
type consoleLogQueue struct {
	log       io.Writer
	errorPath string
	output    *os.File
	reader    *bufio.Reader
	held      []heldConsoleFrame
	heldBytes int
	// refused is why the log first refused a frame since it last took all,
	// and dropped how much output was dropped since then.
	refused error
	dropped int
	// deadline is whether a read of output has a deadline.
	deadline bool
}

// heldConsoleFrame is a frame a console's log refused: of output bytes of
// output, or the end of its stream.
type heldConsoleFrame struct {
	frame  []byte
	output int
	eof    bool
}

// write writes frame, whose output is output bytes long or which ends its
// stream, after the frames held, or holds it.
func (q *consoleLogQueue) write(frame []byte, output int, eof bool) {
	if q.flush() {
		_, err := q.log.Write(frame)
		if err == nil {
			return
		}
		q.refused = err
	}
	q.held = append(q.held, heldConsoleFrame{frame: frame, output: output, eof: eof})
	q.heldBytes += len(frame)
	if q.heldBytes <= consoleLogHeld {
		return
	}
	// The oldest output goes first. The newest frame stays, and so do ends
	// of streams: one dropped would never end for the stream's readers.
	kept := q.held[:0]
	for i, held := range q.held {
		if q.heldBytes > consoleLogHeld && !held.eof && i != len(q.held)-1 {
			q.heldBytes -= len(held.frame)
			q.dropped += held.output
			continue
		}
		kept = append(kept, held)
	}
	for i := len(kept); i < len(q.held); i++ {
		q.held[i] = heldConsoleFrame{}
	}
	q.held = kept
}

// flush writes the frames held, in order, until the log refuses one, and
// reports whether it took them all. Output dropped while it refused them is
// recorded with the console's diagnostics once it takes them.
func (q *consoleLogQueue) flush() bool {
	for len(q.held) != 0 {
		if _, err := q.log.Write(q.held[0].frame); err != nil {
			if q.refused == nil {
				q.refused = err
			}
			return false
		}
		q.heldBytes -= len(q.held[0].frame)
		q.held[0] = heldConsoleFrame{}
		q.held = q.held[1:]
	}
	if q.refused != nil && q.dropped != 0 {
		recordFollowError(q.errorPath, fmt.Errorf("dropped %d bytes of output that its log refused: %w", q.dropped, q.refused))
	}
	q.refused, q.dropped = nil, 0
	return true
}

// read fills buf from the pushed console. While frames are held, it writes
// them again whenever the push has been quiet for consoleLogRetry.
func (q *consoleLogQueue) read(buf []byte) error {
	for n := 0; n < len(buf); {
		if len(q.held) != 0 {
			q.deadline = q.output.SetReadDeadline(time.Now().Add(consoleLogRetry)) == nil
		} else if q.deadline {
			q.deadline = q.output.SetReadDeadline(time.Time{}) != nil
		}
		m, err := q.reader.Read(buf[n:])
		n += m
		switch {
		case err == nil:
		case errors.Is(err, os.ErrDeadlineExceeded):
			q.flush()
		case errors.Is(err, io.EOF) && n != 0:
			return io.ErrUnexpectedEOF
		default:
			return err
		}
	}
	return nil
}

// recordFollowError appends why following a console failed to its error file.
func recordFollowError(path string, cause error) {
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(file, "following console: %v\n", cause)
	_ = file.Close()
}

// stop stops following the console whose lock is key, or all consoles if key
// is empty, and waits until each is released.
func (f *familyFollower) stop(key string) {
	f.mu.Lock()
	var consoles []*followedConsole
	for lock, console := range f.consoles {
		if key == "" || lock == key {
			consoles = append(consoles, console)
		}
	}
	f.mu.Unlock()
	for _, console := range consoles {
		// Closing the pipe ends the copy, and the Sentry's next write.
		console.stopCopy()
		<-console.done
	}
}

// release releases a console and, if it was being copied, tells every
// connection that it is no longer followed. The console leaves the follower
// first: a daemon that takes the lock once it is released may follow it anew.
func (f *familyFollower) release(console *followedConsole, notify bool) {
	f.mu.Lock()
	if f.consoles[console.follow.Lock] == console {
		delete(f.consoles, console.follow.Lock)
	}
	if len(f.consoles) == 0 && !f.exiting {
		f.idle.Reset(familyFollowerIdle)
	}
	conns := make([]*net.UnixConn, 0, len(f.conns))
	for conn := range f.conns {
		conns = append(conns, conn)
	}
	f.mu.Unlock()
	console.close()
	close(console.done)
	if notify {
		for _, conn := range conns {
			_ = ttcconsole.WriteFollowerMessage(conn, ttcconsole.FollowerMessage{Done: console.follow.Lock})
		}
	}
}
