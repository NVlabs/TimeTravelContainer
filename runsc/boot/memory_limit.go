// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package boot

import (
	"math"
	"os"

	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
)

// limitSandboxMemory has the sandbox's Kernels keep their processes within
// the memory and swap limit of the sandbox's cgroup, if Config.SentryOOMKill
// asks for it and the cgroup has such a limit, within that of the cgroup with
// the tightest limit holding it, and within the host's memory and swap; see
// kernel.SetMemoryLimits.
func limitSandboxMemory(args *Args) {
	if !args.Conf.SentryOOMKill {
		return
	}
	// Donated descriptors are above stdio's; 0 is an Args that set none.
	files := map[string]int{
		"memory.current":                args.MemoryCurrentFD,
		"memory.stat":                   args.MemoryStatFD,
		"memory.swap.current":           args.MemorySwapCurrentFD,
		"meminfo":                       args.HostMeminfoFD,
		"enclosing/memory.current":      args.EnclosingMemoryCurrentFD,
		"enclosing/memory.stat":         args.EnclosingMemoryStatFD,
		"enclosing/memory.swap.current": args.EnclosingMemorySwapCurrentFD,
	}
	opened := make(map[string]*os.File)
	for name, fd := range files {
		if fd > 0 {
			opened[name] = os.NewFile(uintptr(fd), name)
		}
	}
	var limits []kernel.MemoryLimit
	if limit, ok := sandboxMemoryLimit(args, opened); ok {
		limits = append(limits, limit)
	}
	if limit, ok := enclosingMemoryLimit(args, opened); ok {
		limits = append(limits, limit)
	}
	if meminfo := opened["meminfo"]; meminfo != nil {
		limits = append(limits, kernel.MemoryLimit{Name: "the host's memory and swap", HostMeminfo: meminfo, Host: true, Shared: true})
	}
	used := make(map[*os.File]bool)
	for _, limit := range limits {
		for _, f := range []*os.File{limit.Current, limit.Stat, limit.SwapCurrent, limit.HostMeminfo} {
			used[f] = true
		}
	}
	for _, f := range opened {
		if !used[f] {
			_ = f.Close()
		}
	}
	if len(limits) == 0 {
		return
	}
	kernel.SetMemoryLimits(limits...)
	for _, limit := range limits {
		switch {
		case limit.Host:
			log.Infof("Keeping the sandbox's processes within %s while they hold most of what is in use", limit.Name)
		case limit.SwapCurrent == nil:
			log.Infof("Keeping the sandbox's processes within %s, %d MiB of memory", limit.Name, limit.Memory>>20)
		case limit.Total == math.MaxUint64:
			log.Infof("Keeping the sandbox's processes within %s, %d MiB of memory, and the host's swap", limit.Name, limit.Memory>>20)
		default:
			log.Infof("Keeping the sandbox's processes within %s, %d MiB of memory and swap, %d MiB of it memory, as far as the host has swap", limit.Name, limit.Total>>20, limit.Memory>>20)
		}
	}
}

// enclosingMemoryLimit returns the limit of the cgroup with the tightest
// memory limit of those holding the sandbox's cgroup, or the sandbox if it has
// none of its own, which files have read through, or false if there is none,
// or the Sentry cannot read what it holds, or, if it may swap without limit,
// the host's free swap. Other processes, as the daemon's and other sandboxes',
// count against the limit too.
func enclosingMemoryLimit(args *Args, files map[string]*os.File) (kernel.MemoryLimit, bool) {
	if args.EnclosingMemoryMax <= 0 {
		return kernel.MemoryLimit{}, false
	}
	limit := kernel.MemoryLimit{
		Name:    "the memory limit of the cgroup holding it",
		Total:   uint64(args.EnclosingMemoryMax),
		Memory:  uint64(args.EnclosingMemoryMax),
		Current: files["enclosing/memory.current"],
		Stat:    files["enclosing/memory.stat"],
		Shared:  true,
	}
	if limit.Current == nil || limit.Stat == nil {
		return kernel.MemoryLimit{}, false
	}
	// With no memory.swap.current, its kernel does not account swap.
	if swap := files["enclosing/memory.swap.current"]; swap != nil && args.EnclosingMemorySwapMax != 0 {
		limit.SwapCurrent = swap
		if args.EnclosingMemorySwapMax < 0 {
			limit.HostMeminfo = files["meminfo"]
			if limit.HostMeminfo == nil {
				return kernel.MemoryLimit{}, false
			}
			limit.Total = math.MaxUint64
		} else {
			limit.Total += uint64(args.EnclosingMemorySwapMax)
		}
	}
	return limit, true
}

// sandboxMemoryLimit returns the limit of the sandbox's cgroup, which the
// spec gives, read through files, or false if the Sentry has none to keep:
// the cgroup's memory is unlimited, or the Sentry cannot read what the
// cgroup holds, or, if it may swap, the swap it holds or, for unlimited
// swap, the host's free swap.
func sandboxMemoryLimit(args *Args, files map[string]*os.File) (kernel.MemoryLimit, bool) {
	if args.Spec == nil || args.Spec.Linux == nil || args.Spec.Linux.Resources == nil || args.Spec.Linux.Resources.Memory == nil {
		return kernel.MemoryLimit{}, false
	}
	memory := args.Spec.Linux.Resources.Memory
	if memory.Limit == nil || *memory.Limit <= 0 {
		return kernel.MemoryLimit{}, false
	}
	limit := kernel.MemoryLimit{
		Name:    "its cgroup's memory limit",
		Total:   uint64(*memory.Limit),
		Memory:  uint64(*memory.Limit),
		Current: files["memory.current"],
		Stat:    files["memory.stat"],
	}
	if limit.Current == nil || limit.Stat == nil {
		return kernel.MemoryLimit{}, false
	}
	// A cgroup's swap is unlimited unless the spec limits it, and with no
	// memory.swap.current its kernel does not account it.
	unlimitedSwap := memory.Swap == nil || *memory.Swap < 0
	if unlimitedSwap || *memory.Swap > *memory.Limit {
		limit.SwapCurrent = files["memory.swap.current"]
		limit.HostMeminfo = files["meminfo"]
		if limit.SwapCurrent == nil {
			return kernel.MemoryLimit{}, false
		}
		if unlimitedSwap {
			// The cgroup holds as much as the host has swap for.
			if limit.HostMeminfo == nil {
				return kernel.MemoryLimit{}, false
			}
			limit.Total = math.MaxUint64
		} else {
			limit.Total = uint64(*memory.Swap)
		}
	}
	return limit, true
}
