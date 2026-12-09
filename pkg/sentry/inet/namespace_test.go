// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package inet

import (
	"bytes"
	goContext "context"
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/socket/unix/transport"
	"gvisor.dev/gvisor/pkg/state"
	"gvisor.dev/gvisor/pkg/syserr"
)

// testSocket is a socket that can be bound to an abstract name: it is both the
// bound endpoint and the socket that owns it.
type testSocket struct {
	refs int64
}

func (s *testSocket) StateTypeName() string { return "pkg/sentry/inet.testSocket" }

func (s *testSocket) StateFields() []string { return []string{"refs"} }

func (s *testSocket) StateSave(m state.Sink) { m.Save(0, &s.refs) }

func (s *testSocket) StateLoad(_ goContext.Context, m state.Source) { m.Load(0, &s.refs) }

func init() {
	state.Register((*testSocket)(nil))
}

// IncRef implements refs.RefCounter.IncRef.
func (s *testSocket) IncRef() { s.refs++ }

// DecRef implements refs.RefCounter.DecRef.
func (s *testSocket) DecRef(context.Context) { s.refs-- }

// TryIncRef implements refs.TryRefCounter.TryIncRef.
func (s *testSocket) TryIncRef() bool {
	if s.refs == 0 {
		return false
	}
	s.refs++
	return true
}

// BidirectionalConnect implements transport.BoundEndpoint.BidirectionalConnect.
func (s *testSocket) BidirectionalConnect(context.Context, transport.ConnectingEndpoint, func(transport.Receiver, transport.Sender)) *syserr.Error {
	return syserr.ErrConnectionRefused
}

// UnidirectionalConnect implements transport.BoundEndpoint.UnidirectionalConnect.
func (s *testSocket) UnidirectionalConnect(context.Context) (transport.Sender, *syserr.Error) {
	return nil, syserr.ErrConnectionRefused
}

// Passcred implements transport.BoundEndpoint.Passcred.
func (s *testSocket) Passcred() bool { return false }

// Release implements transport.BoundEndpoint.Release.
func (s *testSocket) Release(context.Context) {}

// TestAbstractSocketsSurviveRestore checks that a socket bound to an abstract
// name in a namespace other than the root is still bound to it after the
// namespace is saved and restored: the name still reaches it, and the socket
// can remove it when it closes.
func TestAbstractSocketsSurviveRestore(t *testing.T) {
	ctx := context.Background()
	root := NewRootNamespace(nil, nil, auth.NewRootUserNamespace())
	n := NewNamespace(root, root.UserNamespace())
	sock := &testSocket{refs: 1}
	path, err := n.AbstractSockets().Bind(ctx, "", sock, sock)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	name := path[1:]

	var saved bytes.Buffer
	if _, err := state.Save(ctx, &saved, n); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	var restored Namespace
	if _, err := state.Load(ctx, &saved, &restored); err != nil {
		t.Fatalf("state.Load: %v", err)
	}

	ep := restored.AbstractSockets().BoundEndpoint(name)
	if ep == nil {
		t.Fatalf("BoundEndpoint(%q) after restore: got nil, want the restored socket", name)
	}
	restoredSock := ep.(*boundEndpoint).socket
	ep.Release(ctx)
	// This panicked when the restored namespace had forgotten name.
	restored.AbstractSockets().Remove(name, restoredSock)
	if ep := restored.AbstractSockets().BoundEndpoint(name); ep != nil {
		t.Errorf("BoundEndpoint(%q) after Remove: got %v, want nil", name, ep)
	}
}
