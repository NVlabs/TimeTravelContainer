// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gvisor.dev/gvisor/runsc/boot"
	ttcconsole "gvisor.dev/gvisor/runsc/ttc/console"
)

// A family's follower asked to retire, as ttcd asks once the family's runtime
// is gone, replies, removes its socket and exits at once, rather than once it
// has idled for familyFollowerIdle.
func TestFamilyFollowerRetiresAtOnce(t *testing.T) {
	socket := filepath.Join(t.TempDir(), ttcconsole.FollowerSocketName)
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readyRead.Close()
	exited := make(chan error, 1)
	go func() { exited <- runFamilyConsoleFollower(nil, "family", socket, "", readyWrite) }()
	if _, err := readyRead.Read(make([]byte, 1)); err != nil {
		t.Fatalf("waiting for the follower to listen: %v", err)
	}
	address, closeDir, err := ttcconsole.SocketAddress(socket)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialUnix(ttcconsole.FollowerNetwork, nil, &net.UnixAddr{Name: address, Net: ttcconsole.FollowerNetwork})
	closeDir()
	if err != nil {
		t.Fatalf("connecting to the follower: %v", err)
	}
	defer conn.Close()
	started := time.Now()
	if err := ttcconsole.WriteFollowerMessage(conn, ttcconsole.FollowerMessage{ID: 1, Op: ttcconsole.FollowerRetire}); err != nil {
		t.Fatal(err)
	}
	reply, _, err := ttcconsole.ReadFollowerMessage(conn)
	if err != nil || reply.ID != 1 || reply.Error != "" {
		t.Fatalf("reply to retire: %+v, %v", reply, err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("the retired follower: %v", err)
		}
	case <-time.After(familyFollowerIdle / 2):
		t.Fatalf("the follower had not exited %v after it was asked to retire", time.Since(started))
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Errorf("the retired follower's socket: %v, want it gone", err)
	}
}

// A console's follow that a stop ends records no failure; one the Sentry
// ends without the console's wait status records why.
func TestStoppedConsoleFollowRecordsNoFailure(t *testing.T) {
	for _, stop := range []bool{true, false} {
		dir := t.TempDir()
		console := &followedConsole{
			follow: ttcconsole.Follow{Log: filepath.Join(dir, "log"), LogMaxFiles: 1, Error: filepath.Join(dir, "error")},
			done:   make(chan struct{}),
		}
		input, err := console.open()
		if err != nil {
			t.Fatal(err)
		}
		copied := make(chan struct{})
		go func() {
			copyFollowedConsole(console)
			close(copied)
		}()
		if stop {
			// As familyFollower.stop does.
			console.stopCopy()
		} else {
			// As the Sentry's end of the pipe goes with it.
			_ = input.Close()
		}
		<-copied
		_ = input.Close()
		console.close()
		recorded, err := os.ReadFile(console.follow.Error)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if stop && len(recorded) != 0 {
			t.Errorf("a stopped follow recorded %q", recorded)
		}
		if !stop && !strings.Contains(string(recorded), "stopped pushing") {
			t.Errorf("a follow the Sentry ended recorded %q, want why", recorded)
		}
	}
}

// refusingLog is a console's log that refuses writes while refuse is set, as
// a log on a full disk does.
type refusingLog struct {
	consoleLog
	refuse  atomic.Bool
	refused atomic.Int64
}

func (l *refusingLog) Write(data []byte) (int, error) {
	if l.refuse.Load() {
		l.refused.Add(1)
		return 0, syscall.ENOSPC
	}
	return l.consoleLog.Write(data)
}

// followTestConsole follows a console whose files are in dir and whose log
// refuses writes when asked, as familyFollower.follow does. It returns the
// console, the Sentry's end of its push, its log, and a channel closed once
// the copy ends.
func followTestConsole(t *testing.T, dir string) (*followedConsole, *os.File, *refusingLog, chan struct{}) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(dir, "status"), 0700); err != nil {
		t.Fatal(err)
	}
	console := &followedConsole{
		follow: ttcconsole.Follow{
			Log: filepath.Join(dir, "log"), LogMaxFiles: 1, Error: filepath.Join(dir, "error"),
			WaitStatus: filepath.Join(dir, "status", "wait"),
		},
		done: make(chan struct{}),
	}
	input, err := console.open()
	if err != nil {
		t.Fatal(err)
	}
	log := &refusingLog{consoleLog: console.log}
	console.log = log
	copied := make(chan struct{})
	go func() {
		copyFollowedConsole(console)
		close(copied)
	}()
	t.Cleanup(func() {
		console.stopCopy()
		select {
		case <-copied:
		case <-time.After(10 * time.Second):
			t.Errorf("the copy had not ended 10 s after it was stopped")
		}
		_ = input.Close()
		console.close()
	})
	return console, input, log, copied
}

// pushOutput pushes data to a followed console's stream, as the Sentry does;
// empty data ends the stream.
func pushOutput(t *testing.T, input *os.File, stream byte, data string) {
	t.Helper()
	if err := ttcconsole.WriteTimestampedFrame(input, stream, time.Now().UTC(), []byte(data)); err != nil {
		t.Fatal(err)
	}
}

// pushExit pushes the wait status of a followed console's process, as the
// Sentry does once the process has ended.
func pushExit(t *testing.T, input *os.File, status uint32) {
	t.Helper()
	frame := make([]byte, ttcconsole.HeaderSize+4)
	frame[0] = boot.ConsolePushExit
	binary.BigEndian.PutUint32(frame[4:ttcconsole.HeaderSize], 4)
	binary.BigEndian.PutUint32(frame[ttcconsole.HeaderSize:], status)
	if _, err := input.Write(frame); err != nil {
		t.Fatal(err)
	}
}

// loggedOutput is what a console's log holds, frame by frame: each frame's
// output, or the end of its stream.
func loggedOutput(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var output []string
	for len(data) != 0 {
		frame, consumed, complete, err := ttcconsole.DecodeFrame(data)
		if err != nil || !complete {
			t.Fatalf("decoding the log: complete %t, %v", complete, err)
		}
		if frame.EOF {
			output = append(output, fmt.Sprintf("end of %d", frame.Stream))
		} else {
			output = append(output, string(frame.Data))
		}
		data = data[consumed:]
	}
	return output
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 10 s for %s", what)
		}
	}
}

func copyEnded(copied chan struct{}) bool {
	select {
	case <-copied:
		return true
	default:
		return false
	}
}

// Output that a console's log refuses, as a full disk refuses writes, is
// held and written once the log takes writes again, even if the console is
// quiet by then; and the console's end waits for its log to take the ends of
// its streams and for its wait status to be written.
func TestConsoleFollowHoldsWhatItsLogRefuses(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes in a directory whose mode forbids it")
	}
	console, input, log, copied := followTestConsole(t, t.TempDir())
	path := console.follow.Log
	pushOutput(t, input, ttcconsole.StreamStdout, "one")
	waitFor(t, "the first output", func() bool { return len(loggedOutput(t, path)) == 1 })
	log.refuse.Store(true)
	pushOutput(t, input, ttcconsole.StreamStdout, "two")
	pushOutput(t, input, ttcconsole.StreamStderr, "three")
	waitFor(t, "the log to refuse output", func() bool { return log.refused.Load() >= 2 })
	if got, want := loggedOutput(t, path), []string{"one"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the refusing log holds %q, want %q", got, want)
	}
	log.refuse.Store(false)
	waitFor(t, "the held output", func() bool { return len(loggedOutput(t, path)) == 3 })
	if got, want := loggedOutput(t, path), []string{"one", "two", "three"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the log holds %q, want %q", got, want)
	}

	log.refuse.Store(true)
	statusDir := filepath.Dir(console.follow.WaitStatus)
	if err := os.Chmod(statusDir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(statusDir, 0700)
	pushOutput(t, input, ttcconsole.StreamStdout, "")
	pushOutput(t, input, ttcconsole.StreamStderr, "")
	pushExit(t, input, 7<<8)
	_ = input.Close()
	time.Sleep(3 * consoleLogRetry)
	if copyEnded(copied) {
		t.Fatal("the copy ended before the log took the ends of the console's streams")
	}
	log.refuse.Store(false)
	waitFor(t, "the ends of the streams", func() bool { return len(loggedOutput(t, path)) == 5 })
	time.Sleep(3 * consoleLogRetry)
	if copyEnded(copied) {
		t.Fatal("the copy ended before the console's wait status was written")
	}
	if err := os.Chmod(statusDir, 0700); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the copy to end", func() bool { return copyEnded(copied) })
	if status, found, err := ttcconsole.ReadWaitStatus(console.follow.WaitStatus); err != nil || !found || status != 7<<8 {
		t.Errorf("the wait status: %#x, %t, %v; want %#x", status, found, err, 7<<8)
	}
	if got, want := loggedOutput(t, path), []string{"one", "two", "three", "end of 1", "end of 2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the log holds %q, want %q", got, want)
	}
	if recorded, err := os.ReadFile(console.follow.Error); (err != nil && !os.IsNotExist(err)) || len(recorded) != 0 {
		t.Errorf("the console's diagnostics: %q, %v; want none", recorded, err)
	}
}

// Past consoleLogHeld, the oldest output that a refusing log was not given is
// dropped, and how much is recorded with the console's diagnostics once the
// log takes writes again; the ends of the console's streams are kept, even
// the oldest.
func TestConsoleFollowDropsTheOldestOutputPastItsBound(t *testing.T) {
	console, input, log, copied := followTestConsole(t, t.TempDir())
	log.refuse.Store(true)
	pushOutput(t, input, ttcconsole.StreamStdout, "")
	const chunk = 64 << 10
	chunks := consoleLogHeld/chunk + 4
	for i := 0; i < chunks; i++ {
		pushOutput(t, input, ttcconsole.StreamStderr, fmt.Sprintf("%02d", i)+strings.Repeat("x", chunk-2))
	}
	pushOutput(t, input, ttcconsole.StreamStderr, "")
	// Two refused retries of a quiet console: it has read all.
	refused := log.refused.Load()
	waitFor(t, "the follower to read all", func() bool { return log.refused.Load() >= refused+2 })
	log.refuse.Store(false)
	waitFor(t, "the held output", func() bool {
		output := loggedOutput(t, console.follow.Log)
		return len(output) != 0 && output[len(output)-1] == "end of 2"
	})
	output := loggedOutput(t, console.follow.Log)
	if len(output) < 2 || output[0] != "end of 1" {
		t.Fatalf("the log holds %d frames, the first %.8q; want the end of stdout first", len(output), output[0])
	}
	logged := output[1 : len(output)-1]
	if len(logged) < chunks/2 || len(logged)*chunk > consoleLogHeld {
		t.Fatalf("the log holds %d chunks of output, want at most %d bytes of them", len(logged), consoleLogHeld)
	}
	first := chunks - len(logged)
	for i, data := range logged {
		if !strings.HasPrefix(data, fmt.Sprintf("%02d", first+i)) || len(data) != chunk {
			t.Fatalf("logged chunk %d is %.8q (%d bytes), want chunk %d", i, data, len(data), first+i)
		}
	}
	recorded, err := os.ReadFile(console.follow.Error)
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("dropped %d bytes of output that its log refused: no space left on device", first*chunk); !strings.Contains(string(recorded), want) {
		t.Errorf("the console's diagnostics: %q, want %q", recorded, want)
	}
	pushExit(t, input, 0)
	waitFor(t, "the copy to end", func() bool { return copyEnded(copied) })
}

// A copy that waits for its log to take the console's end ends once the
// console is stopped, and records why.
func TestStoppedConsoleFollowGivesUpItsEnd(t *testing.T) {
	console, input, log, copied := followTestConsole(t, t.TempDir())
	log.refuse.Store(true)
	pushOutput(t, input, ttcconsole.StreamStdout, "lost")
	pushExit(t, input, 0)
	time.Sleep(3 * consoleLogRetry)
	if copyEnded(copied) {
		t.Fatal("the copy ended before the log took the console's output")
	}
	console.stopCopy()
	waitFor(t, "the stopped copy to end", func() bool { return copyEnded(copied) })
	recorded, err := os.ReadFile(console.follow.Error)
	if err != nil {
		t.Fatal(err)
	}
	if want := "stopped before the console's log took its end: no space left on device"; !strings.Contains(string(recorded), want) {
		t.Errorf("the console's diagnostics: %q, want %q", recorded, want)
	}
	if _, err := os.Stat(console.follow.WaitStatus); !os.IsNotExist(err) {
		t.Errorf("the wait status of a copy stopped before its output was logged: %v, want none", err)
	}
}

// Output held for a log that refused it is written when the push fails, if
// the log takes it by then.
func TestConsoleFollowWritesWhatItHeldAtAPushError(t *testing.T) {
	console, input, log, copied := followTestConsole(t, t.TempDir())
	log.refuse.Store(true)
	pushOutput(t, input, ttcconsole.StreamStdout, "held")
	waitFor(t, "the log to refuse output", func() bool { return log.refused.Load() >= 1 })
	log.refuse.Store(false)
	const message = "the push failed"
	frame := make([]byte, ttcconsole.HeaderSize, ttcconsole.HeaderSize+len(message))
	frame[0] = boot.ConsolePushError
	binary.BigEndian.PutUint32(frame[4:ttcconsole.HeaderSize], uint32(len(message)))
	if _, err := input.Write(append(frame, message...)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the copy to end", func() bool { return copyEnded(copied) })
	if got, want := loggedOutput(t, console.follow.Log), []string{"held"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the log holds %q, want %q", got, want)
	}
	if recorded, err := os.ReadFile(console.follow.Error); err != nil || !strings.Contains(string(recorded), message) {
		t.Errorf("the console's diagnostics: %q, %v; want %q", recorded, err, message)
	}
}

// A console whose Sentry is gone without ending its push has the ends of its
// streams logged after its output, once its log takes them.
func TestConsoleFollowEndsTheStreamsOfAGoneSentry(t *testing.T) {
	console, input, log, copied := followTestConsole(t, t.TempDir())
	log.refuse.Store(true)
	pushOutput(t, input, ttcconsole.StreamStdout, "last")
	_ = input.Close()
	time.Sleep(3 * consoleLogRetry)
	if copyEnded(copied) {
		t.Fatal("the copy ended before the log took the ends of the console's streams")
	}
	log.refuse.Store(false)
	waitFor(t, "the copy to end", func() bool { return copyEnded(copied) })
	if got, want := loggedOutput(t, console.follow.Log), []string{"last", "end of 1", "end of 2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the log holds %q, want %q", got, want)
	}
	if recorded, err := os.ReadFile(console.follow.Error); err != nil || !strings.Contains(string(recorded), "stopped pushing") {
		t.Errorf("the console's diagnostics: %q, %v; want why the copy ended", recorded, err)
	}
}
