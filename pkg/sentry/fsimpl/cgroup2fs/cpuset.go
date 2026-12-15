// Copyright 2026 The gVisor Authors.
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

package cgroup2fs

import (
	"bytes"
	"fmt"

	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/bitmap"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

// +stateify savable
type cpuset struct {
	c      *cgroup
	parent *cpuset

	// +checkatomic
	detached atomicbitops.Bool

	mu cpusetMutex `state:"nosave"`

	// +checklocks:mu
	cpus *bitmap.Bitmap

	// +checklocks:mu
	mems *bitmap.Bitmap
}

// canEnter implements controller.canEnter.
func (cs *cpuset) canEnter(ctx context.Context, t *kernel.Task) bool { return true }

// cancelEnter implements controller.cancelEnter.
func (cs *cpuset) cancelEnter(ctx context.Context, t *kernel.Task) {}

// enter implements controller.enter.
func (cs *cpuset) enter(ctx context.Context, t *kernel.Task) {}

// exit implements controller.exit.
func (cs *cpuset) exit(ctx context.Context, t *kernel.Task) {}

// canAttach implements controller.canAttach.
func (cs *cpuset) canAttach(ctx context.Context, actx *attachCtx) bool { return true }

// cancelAttach implements controller.cancelAttach.
func (cs *cpuset) cancelAttach(ctx context.Context, actx *attachCtx) {}

// attach implements controller.attach.
func (cs *cpuset) attach(ctx context.Context, actx *attachCtx) {}

// interfaceFiles implements controller.interfaceFiles.
func (cs *cpuset) interfaceFiles() []interfaceFile {
	return []interfaceFile{
		{name: "cpuset.cpus", source: &cpusetCpus{cs: cs}, perm: 0644},
		{name: "cpuset.mems", source: &cpusetMems{cs: cs}, perm: 0644},
		{name: "cpuset.cpus.effective", source: &cpusetEffective{cs: cs, cpus: true}, perm: 0444, showAtRoot: true},
		{name: "cpuset.mems.effective", source: &cpusetEffective{cs: cs}, perm: 0444, showAtRoot: true},
	}
}

// interfaceFileNames implements controller.interfaceFileNames.
func (cs *cpuset) interfaceFileNames() []string {
	return []string{"cpuset.cpus", "cpuset.mems", "cpuset.cpus.effective", "cpuset.mems.effective"}
}

// cpusetEffective backs cpuset.cpus.effective, or with cpus false
// cpuset.mems.effective: the CPUs (memory nodes) the cgroup's tasks may use.
//
// +stateify savable
type cpusetEffective struct {
	cs   *cpuset
	cpus bool
}

// Generate implements vfs.DynamicBytesSource.Generate.
func (ce *cpusetEffective) Generate(ctx context.Context, buf *bytes.Buffer) error {
	n := uint32(1) // The memory nodes; see cpusetMems.Write.
	if ce.cpus {
		k := kernel.KernelFromContext(ctx)
		if k == nil {
			return linuxerr.EINVAL
		}
		n = uint32(k.ApplicationCores())
	}
	eff := bitmap.New(n)
	for _, i := range ce.cs.effective(ce.cpus, n) {
		eff.Add(i)
	}
	fmt.Fprintf(buf, "%s\n", bitmap.FormatList(&eff))
	return nil
}

// effective returns the cgroup's effective CPUs, or with cpus false memory
// nodes, of the n the sandbox has, as in Linux: those of its cpuset.cpus
// (cpuset.mems) that its parent's effective set has, or the parent's whole
// set when that leaves none; the root's are all n.
func (cs *cpuset) effective(cpus bool, n uint32) []uint32 {
	var chain []*cpuset
	for c := cs; c != nil; c = c.parent {
		chain = append(chain, c)
	}
	eff := make([]uint32, n)
	for i := range eff {
		eff[i] = uint32(i)
	}
	for i := len(chain) - 1; i >= 0; i-- {
		if own := intersectSorted(chain[i].list(cpus), eff); len(own) != 0 {
			eff = own
		}
	}
	return eff
}

// list returns the cgroup's own cpuset.cpus, or with cpus false cpuset.mems,
// in ascending order.
//
// +checklocksexclude:cs.mu
func (cs *cpuset) list(cpus bool) []uint32 {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	b := cs.mems
	if cpus {
		b = cs.cpus
	}
	if b == nil {
		return nil
	}
	return b.ToSlice()
}

// intersectSorted returns the elements that the ascending a and b share.
func intersectSorted(a, b []uint32) []uint32 {
	var both []uint32
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			both = append(both, a[i])
			i++
			j++
		}
	}
	return both
}

// +stateify savable
type cpusetCpus struct {
	cs *cpuset
}

// Generate implements vfs.DynamicBytesSource.Generate.
//
// +checklocksexclude:cc.cs.mu
func (cc *cpusetCpus) Generate(ctx context.Context, buf *bytes.Buffer) error {
	cc.cs.mu.Lock()
	defer cc.cs.mu.Unlock()
	if cc.cs.cpus != nil {
		fmt.Fprintf(buf, "%s\n", bitmap.FormatList(cc.cs.cpus))
	} else {
		buf.WriteString("\n")
	}
	return nil
}

// Write implements vfs.WritableDynamicBytesSource.Write.
//
// +checklocksexclude:cc.cs.mu
func (cc *cpusetCpus) Write(ctx context.Context, _ *vfs.FileDescription, src usermem.IOSequence, offset int64) (int64, error) {
	if src.NumBytes() > int64(hostarch.PageSize) {
		return 0, linuxerr.EINVAL
	}

	k := kernel.KernelFromContext(ctx)
	if k == nil {
		return 0, linuxerr.EINVAL
	}
	maxCpus := uint32(k.ApplicationCores())

	buf := make([]byte, src.NumBytes())
	n, err := src.CopyIn(ctx, buf)
	if err != nil {
		return 0, err
	}
	buf = buf[:n]

	b, err := bitmap.ParseList(string(buf), maxCpus)
	if err != nil {
		return 0, linuxerr.EINVAL
	}
	cc.cs.mu.Lock()
	defer cc.cs.mu.Unlock()
	cc.cs.cpus = b
	return int64(n), nil
}

// +stateify savable
type cpusetMems struct {
	cs *cpuset
}

// Generate implements vfs.DynamicBytesSource.Generate.
//
// +checklocksexclude:cm.cs.mu
func (cm *cpusetMems) Generate(ctx context.Context, buf *bytes.Buffer) error {
	cm.cs.mu.Lock()
	defer cm.cs.mu.Unlock()
	if cm.cs.mems != nil {
		fmt.Fprintf(buf, "%s\n", bitmap.FormatList(cm.cs.mems))
	} else {
		buf.WriteString("\n")
	}
	return nil
}

// Write implements vfs.WritableDynamicBytesSource.Write.
//
// +checklocksexclude:cm.cs.mu
func (cm *cpusetMems) Write(ctx context.Context, _ *vfs.FileDescription, src usermem.IOSequence, offset int64) (int64, error) {
	if src.NumBytes() > int64(hostarch.PageSize) {
		return 0, linuxerr.EINVAL
	}

	maxMems := uint32(1)

	buf := make([]byte, src.NumBytes())
	n, err := src.CopyIn(ctx, buf)
	if err != nil {
		return 0, err
	}
	buf = buf[:n]

	b, err := bitmap.ParseList(string(buf), maxMems)
	if err != nil {
		return 0, linuxerr.EINVAL
	}
	cm.cs.mu.Lock()
	defer cm.cs.mu.Unlock()
	cm.cs.mems = b
	return int64(n), nil
}

// detach implements controller.detach.
func (cs *cpuset) detach() {
	cs.detached.Store(true)
}

// isActive implements controller.isActive.
func (cs *cpuset) isActive() bool {
	return !cs.detached.Load()
}
