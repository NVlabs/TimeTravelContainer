// Copyright 2023 The gVisor Authors.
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

package cmd

import (
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/google/subcommands"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/urpc"
	"gvisor.dev/gvisor/runsc/boot"
	"gvisor.dev/gvisor/runsc/boot/sentryapi"
	"gvisor.dev/gvisor/runsc/cmd/util"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/container"
	"gvisor.dev/gvisor/runsc/flag"
	"gvisor.dev/gvisor/runsc/sandbox"
)

// PortForward implements subcommands.Command for the "portforward" command.
type PortForward struct {
	containerLoader
	portNum             int
	stream              string
	branch              string
	readyFD             int
	allowStoppedSandbox bool
}

// portForwardSocketBufferSize keeps the donated UDS above the relay's 16 KiB
// copy size. Darwin otherwise defaults AF_UNIX streams to an 8 KiB send queue,
// forcing every guest-to-host chunk through a readiness round trip.
const portForwardSocketBufferSize = 1 << 20

// Name implements subcommands.Command.Name.
func (*PortForward) Name() string {
	return "port-forward"
}

// Synopsis implements subcommands.Command.Synopsis.
func (*PortForward) Synopsis() string {
	return "port forward to a secure container"
}

// Usage implements subcommands.Command.Usage.
func (*PortForward) Usage() string {
	return `port-forward CONTAINER_ID [LOCAL_PORT:]REMOTE_PORT - port forward to gvisor container.

Port forwarding has two modes. Local mode opens a local port and forwards
connections to another port inside the specified container. Stream mode
forwards a single connection on a UDS to the specified port in the container.

EXAMPLES:

The following will forward connections on local port 8080 to port 80 in the
container named 'nginx':

	# runsc port-forward nginx 8080:80

The following will forward a single new connection on the unix domain socket at
/tmp/pipe to port 80 in the container named 'nginx':

	# runsc port-forward --stream /tmp/pipe nginx 80

OPTIONS:
`
}

// SetFlags implements subcommands.Command.SetFlags.
func (p *PortForward) SetFlags(f *flag.FlagSet) {
	f.StringVar(&p.stream, "stream", "", "Stream mode - a Unix domain socket")
	f.StringVar(&p.branch, "branch", boot.DefaultBranchID, "TimeTravel branch to receive forwarded connections")
	f.IntVar(&p.readyFD, "ready-fd", -1, "write one byte after the local listener is ready")
	f.BoolVar(&p.allowStoppedSandbox, "ttc-allow-stopped-sandbox", false, "TTC-internal: connect to a rehydrated family after its original OCI init exited")
}

// FetchSpec implements util.SubCommand.FetchSpec.
func (p *PortForward) FetchSpec(conf *config.Config, f *flag.FlagSet) (string, *specs.Spec, error) {
	c, err := p.loadContainer(conf, f, container.LoadOpts{ReadOnly: true, SkipCheck: p.allowStoppedSandbox})
	if err != nil {
		return "", nil, fmt.Errorf("loading container: %w", err)
	}
	return c.ID, c.Spec, nil
}

// Execute implements subcommands.Command.Execute.
func (p *PortForward) Execute(ctx context.Context, f *flag.FlagSet, args ...any) subcommands.ExitStatus {
	conf := args[0].(*config.Config)
	// Requires at least the container id and port.
	if f.NArg() != 2 {
		f.Usage()
		return subcommands.ExitUsageError
	}

	portStr := f.Arg(1)

	c, err := p.loadContainer(conf, f, container.LoadOpts{ReadOnly: true, SkipCheck: p.allowStoppedSandbox})
	if err != nil {
		util.Fatalf("loading container: %v", err)
	}

	if p.stream != "" {
		if err := p.doStream(ctx, portStr, c); err != nil {
			util.Fatalf("doStream: %v", err)
		}
		return subcommands.ExitSuccess
	}

	// Allow forwarding to a local port.
	ports := strings.Split(portStr, ":")
	if len(ports) != 2 && len(ports) != 3 {
		util.Fatalf("invalid port string %q", portStr)
	}
	localAddress := ""
	if len(ports) == 3 {
		localAddress = ports[0]
		ports = ports[1:]
	}

	localPort, err := strconv.Atoi(ports[0])
	if err != nil {
		util.Fatalf("invalid port string %q: %v", portStr, err)
	}
	portNum, err := strconv.Atoi(ports[1])
	if err != nil {
		util.Fatalf("invalid port string %q: %v", portStr, err)
	}
	if portNum <= 0 || portNum > math.MaxUint16 {
		util.Fatalf("invalid port %d: %v", portNum, err)
	}

	// Start port forwarding with the local port.
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(ctx)
	wg.Add(1)
	go func(localPort, portNum int) {
		defer cancel()
		defer wg.Done()
		// Print message to local user.
		fmt.Printf("Forwarding local port %d to %d...\n", localPort, portNum)
		if err := localForward(ctx, c, p.branch, p.allowStoppedSandbox, localAddress, localPort, uint16(portNum), p.readyFD); err != nil {
			log.Warningf("port forwarding: %v", err)
		}
	}(localPort, portNum)

	// Exit port forwarding if the container exits.
	go func() {
		// Cancel port forwarding after Wait returns regardless of return
		// value as err may indicate sandbox has terminated already.
		_, _ = c.Wait()
		fmt.Printf("Container %q stopped. Exiting...\n", c.ID)
		cancel()
	}()

	// Wait for ^C from the user.
	go func() {
		sig := waitSignal()
		fmt.Printf("Got %v, Exiting...\n", sig)
		cancel()
	}()

	// Wait on a WaitGroup for port forwarding to clean up before exiting.
	wg.Wait()

	return subcommands.ExitSuccess
}

// localForward starts port forwarding from the given local port.
func localForward(ctx context.Context, c *container.Container, branch string, allowStoppedSandbox bool, localAddress string, localPort int, containerPort uint16, readyFD int) error {
	address := net.JoinHostPort(localAddress, strconv.Itoa(localPort))
	l, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer l.Close()
	if readyFD >= 0 {
		ready := os.NewFile(uintptr(readyFD), "port-forward-ready")
		if ready == nil {
			return fmt.Errorf("invalid ready fd %d", readyFD)
		}
		if _, err := ready.Write([]byte{1}); err != nil {
			ready.Close()
			return fmt.Errorf("notifying port-forward readiness: %w", err)
		}
		if err := ready.Close(); err != nil {
			return fmt.Errorf("closing port-forward readiness fd: %w", err)
		}
	}

	localConnChan := make(chan net.Conn, 1)
	errChan := make(chan error, 1)
	go func() {
		for {
			if ctx.Err() != nil {
				return
			}
			localConn, err := l.Accept()
			if err != nil {
				errChan <- err
				continue
			}
			localConnChan <- localConn
		}
	}()

	for {
		// Exit if the context is done.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errChan:
			if err != nil {
				log.Warningf("accepting local connection: %v", err)
			}
		case localConn := <-localConnChan:
			// Dispatch a new goroutine to handle the new connection.
			go func() {
				defer localConn.Close()
				// A published port's listener, which readyFD marks, prints to
				// a log that lasts as long as it runs: a line or two for each
				// connection grew it without bound.
				interactive := readyFD < 0
				if interactive {
					fmt.Println("Forwarding new connection...")
				}
				forwarded, err := forwardConnection(c, branch, allowStoppedSandbox, localConn, containerPort)
				if err == nil && !forwarded {
					err = portCopy(ctx, c, branch, allowStoppedSandbox, localConn, containerPort)
				}
				if err != nil {
					log.Warningf("port forwarding: %v", err)
				}
				if interactive && !forwarded {
					fmt.Println("Finished forwarding connection...")
				}
			}()
		}
	}
}

// doStream does the stream version of the port-forward command.
func (p *PortForward) doStream(ctx context.Context, port string, c *container.Container) error {
	var err error
	p.portNum, err = strconv.Atoi(port)
	if err != nil {
		return fmt.Errorf("invalid port string %q: %v", port, err)
	}

	if p.portNum < 0 || p.portNum > math.MaxUint16 {
		return fmt.Errorf("invalid port %d: %v", p.portNum, err)
	}

	f, err := openStream(p.stream)
	if err != nil {
		return fmt.Errorf("opening uds stream: %v", err)
	}
	defer f.Close()

	if err := c.PortForward(&sentryapi.PortForwardOpts{
		Port:                  uint16(p.portNum),
		ContainerID:           c.ID,
		BranchID:              p.branch,
		AllowStoppedContainer: p.allowStoppedSandbox,
		FilePayload:           urpc.FilePayload{Files: []*os.File{f}},
	}); err != nil {
		return fmt.Errorf("PortForward: %v", err)
	}

	return nil
}

// portForwardConnectionRefused is set once the Sentry has not taken a
// connection itself, as one of an earlier build does not.
var portForwardConnectionRefused atomic.Bool

// portForwardLifeline is a socket pair this process holds while it runs:
// the Sentry gets a copy of one end with each connection it is given, and
// ends the connection when the other end closes, as it does when this
// process exits. A connection then lasts no longer than this process, as
// one whose bytes it copied did: stopping a published port, to unpublish or
// quarantine its branch, still ends the port's connections.
var portForwardLifeline struct {
	once sync.Once
	// donated is the end of which the Sentry gets copies.
	donated *os.File
	// held is the end only this process holds, and never writes.
	held *os.File
	err  error
}

// lifeline returns the end of portForwardLifeline the Sentry gets copies of.
func lifeline() (*os.File, error) {
	l := &portForwardLifeline
	l.once.Do(func() {
		// Close-on-exec from the start: this process starts none, but the
		// pair must not outlive it in another.
		syscall.ForkLock.RLock()
		fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err == nil {
			syscall.CloseOnExec(fds[0])
			syscall.CloseOnExec(fds[1])
		}
		syscall.ForkLock.RUnlock()
		if err != nil {
			l.err = fmt.Errorf("creating port-forward lifeline: %w", err)
			return
		}
		l.donated = os.NewFile(uintptr(fds[0]), "port-forward-lifeline")
		l.held = os.NewFile(uintptr(fds[1]), "port-forward-lifeline-held")
	})
	return l.donated, l.err
}

// forwardConnection gives the Sentry localConn itself, which it then reads
// and writes, with nothing here between them. It returns false if the
// Sentry does not take connections so.
func forwardConnection(c *container.Container, branch string, allowStoppedSandbox bool, localConn net.Conn, port uint16) (bool, error) {
	if portForwardConnectionRefused.Load() {
		return false, nil
	}
	tcpConn, ok := localConn.(*net.TCPConn)
	if !ok {
		return false, nil
	}
	donated, err := lifeline()
	if err != nil {
		return false, err
	}
	file, err := tcpConn.File()
	if err != nil {
		return false, err
	}
	defer file.Close()
	forwarded, err := c.PortForwardConnection(&sentryapi.PortForwardOpts{
		Port:                  port,
		BranchID:              branch,
		AllowStoppedContainer: allowStoppedSandbox,
		FilePayload:           urpc.FilePayload{Files: []*os.File{file, donated}},
	})
	if err == nil && !forwarded {
		portForwardConnectionRefused.Store(true)
	}
	return forwarded, err
}

// portCopy creates a UDS and begins copying data to and from the local
// connection.
func portCopy(ctx context.Context, c *container.Container, branch string, allowStoppedSandbox bool, localConn net.Conn, port uint16) error {
	// Create a new path address for the UDS.
	addr, err := tmpUDSAddr()
	if err != nil {
		return err
	}

	// Create the UDS and Listen on it.
	l, err := net.Listen("unix", addr)
	if err != nil {
		return err
	}
	defer l.Close()

	// Open the UDS as a File so it can be donated to the sentry.
	streamFile, err := openStream(addr)
	if err != nil {
		return fmt.Errorf("opening uds stream: %v", err)
	}
	defer streamFile.Close()

	// Request port forwarding from the sentry. This request will return
	// immediately after port forwarding is started and connection state is
	// handled via the UDS from then on.
	if err := c.PortForward(&sentryapi.PortForwardOpts{
		Port:                  port,
		BranchID:              branch,
		AllowStoppedContainer: allowStoppedSandbox,
		FilePayload:           urpc.FilePayload{Files: []*os.File{streamFile}},
	}); err != nil {
		return fmt.Errorf("PortForward: %v", err)
	}

	// We have already opened a single connection on the UDS and passed the
	// client end to the sentry. We accept the connection now in order to get
	// the other half of the connection.
	conn, err := l.Accept()
	if err != nil {
		return err
	}

	toErrCh := make(chan error)
	fromErrCh := make(chan error)
	// Copy data from the local port to the UDS.
	go func() {
		defer conn.Close()
		defer localConn.Close()
		log.Debugf("Start copying from %q to %q", localConn.LocalAddr().String(), conn.LocalAddr().String())
		_, err := io.Copy(localConn, conn)
		log.Debugf("Stopped copying from %q to %q", localConn.LocalAddr().String(), conn.LocalAddr().String())
		toErrCh <- err
		close(toErrCh)
	}()

	// Copy data from the UDS to the local port.
	go func() {
		defer conn.Close()
		defer localConn.Close()
		log.Debugf("Start copying from %q to %q", conn.LocalAddr().String(), localConn.LocalAddr().String())
		_, err := io.Copy(conn, localConn)
		log.Debugf("Stopped copying from %q to %q", conn.LocalAddr().String(), localConn.LocalAddr().String())
		fromErrCh <- err
		close(fromErrCh)
	}()

	errMap := map[string]error{}
	for {
		if len(errMap) == 2 {
			return nil
		}
		select {
		case e := <-toErrCh:
			errMap["toChannel"] = e
		case e := <-fromErrCh:
			errMap["fromChannel"] = e
		case <-ctx.Done():
			log.Debugf("Port forwarding connection canceled for %q: %v", localConn.LocalAddr().String(), ctx.Err())
			return ctx.Err()
		}
	}
}

// tmpUDS generates a temporary UDS addr.
func tmpUDSAddr() (string, error) {
	// ttcd keeps the sockets of its sandboxes in its run directory, where
	// only a short name fits.
	dir, pattern := sandbox.TTCRunDir(), "p"
	if dir == "" {
		pattern = "runsc-port-forward"
	}
	tmpFile, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	path := tmpFile.Name()
	// Remove the tempfile and just use its name.
	os.Remove(path)

	return path, nil
}

// openStream opens a UDS as a socket and returns the file descriptor in an
// os.File object.
func openStream(name string) (*os.File, error) {
	// The net package will abstract the fd, so we use raw syscalls.
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, err
	}
	if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_SNDBUF, portForwardSocketBufferSize); err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("setting UDS send buffer: %w", err)
	}

	// We are acting as a client so we will connect to the socket.
	if err = syscall.Connect(fd, &syscall.SockaddrUnix{Name: name}); err != nil {
		syscall.Close(fd)
		return nil, err
	}

	// Return a File so that we can pass it to the Sentry.
	return os.NewFile(uintptr(fd), name), nil
}

// waitSignal waits for SIGINT, SIGQUIT, or SIGTERM from the user.
func waitSignal() os.Signal {
	ch := make(chan os.Signal, 2)
	signal.Notify(
		ch,
		syscall.SIGINT,
		syscall.SIGQUIT,
		syscall.SIGTERM,
	)
	return <-ch
}
