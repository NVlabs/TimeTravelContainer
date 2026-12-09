// Copyright 2020 The gVisor Authors.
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

package inet

import (
	goContext "context"
	"sync"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/nsfs"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
)

// Namespace represents a network namespace. See network_namespaces(7).
//
// +stateify savable
type Namespace struct {
	inode *nsfs.Inode

	// stack is the network stack implementation of this network namespace.
	// afterLoad inspects the decoded stack before deciding whether ordinary
	// checkpoint configuration should replace it. Wait for the complete stack
	// object, not merely its interface wrapper.
	stack Stack `state:"wait"`

	// creator allows kernel to create new network stack for network namespaces.
	// If nil, no networking will function if network is namespaced.
	//
	// At afterLoad(), creator will be used to create network stack. Stateify
	// needs to wait for this field to be loaded before calling afterLoad().
	creator NetworkStackCreator `state:"wait"`

	// isRoot indicates whether this is the root network namespace.
	isRoot bool

	// registry weakly tracks every network namespace descended from the same
	// root. It does not own references: namespace destruction unregisters the
	// namespace. TTC uses this to quiesce the complete Sentry-owned network
	// graph, including namespaces retained only by an nsfs descriptor.
	registry *namespaceRegistry `state:"wait"`

	userNS *auth.UserNamespace

	// abstractSockets tracks abstract sockets that are in use.
	abstractSockets AbstractSocketNamespace

	// netlinkMcastTable manages multicast group membership for netlink sockets.
	netlinkMcastTable *McastTable
}

// +stateify savable
type namespaceRegistry struct {
	mu sync.Mutex `state:"nosave"`

	namespaces map[*Namespace]struct{} `state:"nosave"`
}

func (r *namespaceRegistry) afterLoad(goContext.Context) {
	r.namespaces = make(map[*Namespace]struct{})
}

func (r *namespaceRegistry) register(n *Namespace) {
	r.mu.Lock()
	if r.namespaces == nil {
		r.namespaces = make(map[*Namespace]struct{})
	}
	r.namespaces[n] = struct{}{}
	r.mu.Unlock()
}

func (r *namespaceRegistry) unregister(n *Namespace) {
	r.mu.Lock()
	delete(r.namespaces, n)
	r.mu.Unlock()
}

// NewRootNamespace creates the root network namespace, with creator
// allowing new network namespaces to be created. If creator is nil, no
// networking will function if the network is namespaced.
func NewRootNamespace(stack Stack, creator NetworkStackCreator, userNS *auth.UserNamespace) *Namespace {
	registry := &namespaceRegistry{namespaces: make(map[*Namespace]struct{})}
	n := &Namespace{
		stack:             stack,
		creator:           creator,
		isRoot:            true,
		userNS:            userNS,
		netlinkMcastTable: NewNetlinkMcastTable(),
		registry:          registry,
	}
	registry.register(n)
	if eventPublishingStack, ok := stack.(InterfaceEventPublisher); ok {
		eventPublishingStack.AddInterfaceEventSubscriber(n.netlinkMcastTable)
	}
	n.abstractSockets.init()
	return n
}

// UserNamespace returns the user namespace associated with this namespace.
func (n *Namespace) UserNamespace() *auth.UserNamespace {
	return n.userNS
}

// SetInode sets the nsfs `inode` to the namespace.
func (n *Namespace) SetInode(inode *nsfs.Inode) {
	n.inode = inode
}

// GetInode returns the nsfs inode associated with this namespace.
func (n *Namespace) GetInode() *nsfs.Inode {
	return n.inode
}

// NewNamespace creates a new network namespace from the root.
func NewNamespace(root *Namespace, userNS *auth.UserNamespace) *Namespace {
	n := &Namespace{
		creator:           root.creator,
		userNS:            userNS,
		netlinkMcastTable: NewNetlinkMcastTable(),
		registry:          root.registry,
	}
	n.registry.register(n)
	n.init()
	n.abstractSockets.init()
	return n
}

// Destroy implements nsfs.Namespace.Destroy.
func (n *Namespace) Destroy(ctx context.Context) {
	if n.registry != nil {
		n.registry.unregister(n)
	}
	if s := n.Stack(); s != nil {
		s.Destroy()
	}
}

// Type implements nsfs.Namespace.Type.
func (n *Namespace) Type() string {
	return "net"
}

// IncRef increments the Namespace's refcount.
func (n *Namespace) IncRef() {
	n.inode.IncRef()
}

// DecRef decrements the Namespace's refcount.
func (n *Namespace) DecRef(ctx context.Context) {
	n.inode.DecRef(ctx)
}

// Stack returns the network stack of n. Stack may return nil if no network
// stack is configured.
func (n *Namespace) Stack() Stack {
	return n.stack
}

// IsRoot returns whether n is the root network namespace.
func (n *Namespace) IsRoot() bool {
	return n.isRoot
}

// RelatedNamespaces returns all live network namespaces descended from the
// same root as n. The returned slice is a weak snapshot; callers must prevent
// guest namespace creation and destruction while using it.
func (n *Namespace) RelatedNamespaces() []*Namespace {
	if n.registry == nil {
		return []*Namespace{n}
	}
	n.registry.mu.Lock()
	defer n.registry.mu.Unlock()
	result := make([]*Namespace, 0, len(n.registry.namespaces))
	for related := range n.registry.namespaces {
		result = append(result, related)
	}
	return result
}

// RestoreRootStack restores the root network namespace with stack. This should
// only be called when restoring kernel.
func (n *Namespace) RestoreRootStack(stack Stack) {
	if !n.isRoot {
		panic("RestoreRootStack can only be called on root network namespace")
	}
	if n.stack != nil {
		panic("RestoreRootStack called after a stack has already been set")
	}
	n.stack = stack
}

// ResetStack resets the stack in the network namespace to nil. This should
// only be called when restoring kernel.
func (n *Namespace) ResetStack() {
	n.stack = nil
}

// init gives a namespace other than the root its stack.
func (n *Namespace) init() {
	// Root network namespace will have stack assigned later.
	if n.isRoot {
		return
	}
	if restored, ok := n.stack.(LiveForkStackConfigRestorer); ok && restored.HasLiveForkRestoredConfig() {
		// TTC serialized this Sentry-owned namespace's complete configuration.
		// Retain the decoded stack instead of replacing it with the ordinary
		// checkpoint restore template.
		return
	}
	if n.creator != nil {
		var err error
		n.stack, err = n.creator.CreateStack()
		if err != nil {
			panic(err)
		}
		if eventPublishingStack, ok := n.stack.(InterfaceEventPublisher); ok {
			eventPublishingStack.AddInterfaceEventSubscriber(n.netlinkMcastTable)
		}
	}
}

// afterLoad is invoked by stateify.
func (n *Namespace) afterLoad(goContext.Context) {
	if n.registry == nil {
		// Backward compatibility with checkpoints created before the registry
		// was introduced.
		n.registry = &namespaceRegistry{namespaces: make(map[*Namespace]struct{})}
	}
	n.registry.register(n)
	n.init()
	// The abstract socket names were saved with the sockets bound to them,
	// which are restored still bound: keep them, as the root namespace does,
	// so that the names still reach the sockets and a socket that closes finds
	// its name to remove.
	if n.abstractSockets.endpoints == nil {
		n.abstractSockets.init()
	}
}

// AbstractSockets returns AbstractSocketNamespace.
func (n *Namespace) AbstractSockets() *AbstractSocketNamespace {
	return &n.abstractSockets
}

// NetlinkMcastTable returns the netlink multicast group table.
func (n *Namespace) NetlinkMcastTable() *McastTable {
	return n.netlinkMcastTable
}

// HasCapability checks if ctx has the given capability with respect to the network namespace n.
func (n *Namespace) HasCapability(ctx context.Context, cp linux.Capability) bool {
	creds := auth.CredentialsFromContext(ctx)
	return creds.HasCapabilityIn(cp, n.userNS)
}

// NetworkStackCreator allows new instances of a network stack to be created. It
// is used by the kernel to create new network namespaces when requested.
type NetworkStackCreator interface {
	// CreateStack creates a new network stack for a network namespace.
	CreateStack() (Stack, error)
}
