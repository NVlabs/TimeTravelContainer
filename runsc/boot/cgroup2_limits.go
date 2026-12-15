// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package boot

import (
	"fmt"
	"math"
	"strconv"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
)

// setContainerCgroup2Limits shows the container's resource limits in its
// cgroup's interface files, as runc writes them on a cgroup v2 host:
// memory.max, cpu.max, cpu.weight and pids.max. The Sentry enforces pids.max,
// as the PID limit already (ttcMaxTasks); the host enforces the memory limit
// (kernel.SetMemoryLimit) and the CPU limits, through the sandbox's cgroup.
func setContainerCgroup2Limits(ctx context.Context, cg kernel.Cgroup2, spec *specs.Spec) error {
	if spec.Linux == nil || spec.Linux.Resources == nil {
		return nil
	}
	resources := spec.Linux.Resources
	var files [][2]string
	if memory := resources.Memory; memory != nil && memory.Limit != nil && *memory.Limit != 0 {
		files = append(files, [2]string{"memory.max", cgroup2Limit(*memory.Limit)})
	}
	if cpu := resources.CPU; cpu != nil {
		var quota int64
		if cpu.Quota != nil {
			quota = *cpu.Quota
		}
		var period uint64
		if cpu.Period != nil {
			period = *cpu.Period
		}
		if quota != 0 || period != 0 {
			value := cgroup2Limit(quota)
			if period != 0 {
				value += " " + strconv.FormatUint(period, 10)
			}
			files = append(files, [2]string{"cpu.max", value})
		}
		if cpu.Shares != nil && *cpu.Shares != 0 {
			files = append(files, [2]string{"cpu.weight", strconv.FormatUint(cgroup2CPUWeight(*cpu.Shares), 10)})
		}
	}
	if pids := resources.Pids; pids != nil && pids.Limit != 0 {
		files = append(files, [2]string{"pids.max", cgroup2Limit(pids.Limit)})
	}
	for _, file := range files {
		if err := cg.WriteControl(ctx, file[0], file[1]); err != nil {
			return fmt.Errorf("writing %q to the container's %s: %w", file[1], file[0], err)
		}
	}
	return nil
}

// cgroup2Limit returns a limit as cgroup v2 writes it: "max" for none.
func cgroup2Limit(limit int64) string {
	if limit <= 0 {
		return "max"
	}
	return strconv.FormatInt(limit, 10)
}

// cgroup2CPUWeight converts CPU shares, of cgroup v1 and the OCI spec, to a
// cgroup v2 CPU weight as runc does (ConvertCPUSharesToCgroupV2Value): the
// default of 1024 shares is a weight of 100, and the ends of the ranges,
// 2 and 262144 shares, are 1 and 10000.
func cgroup2CPUWeight(shares uint64) uint64 {
	if shares <= 2 {
		return 1
	}
	if shares >= 262144 {
		return 10000
	}
	l := math.Log2(float64(shares))
	exponent := (l*l+125*l)/612.0 - 7.0/34.0
	return uint64(math.Ceil(math.Pow(10, exponent)))
}
