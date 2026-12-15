// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package boot

import (
	"reflect"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
)

// writtenCgroup2 records the interface files written to it.
type writtenCgroup2 struct {
	kernel.Cgroup2
	files map[string]string
}

// WriteControl implements kernel.Cgroup2.WriteControl.
func (c *writtenCgroup2) WriteControl(_ context.Context, name, value string) error {
	c.files[name] = value
	return nil
}

func TestContainerCgroup2Limits(t *testing.T) {
	int64p := func(v int64) *int64 { return &v }
	uint64p := func(v uint64) *uint64 { return &v }
	for _, tc := range []struct {
		name      string
		resources *specs.LinuxResources
		want      map[string]string
	}{
		{name: "none", want: map[string]string{}},
		{
			// ttc run -m 1g --cpus 2 --cpu-shares 512 --pids-limit 100,
			// as runc writes them for Docker.
			name: "docker",
			resources: &specs.LinuxResources{
				Memory: &specs.LinuxMemory{Limit: int64p(1 << 30), Swap: int64p(2 << 30)},
				CPU:    &specs.LinuxCPU{Shares: uint64p(512), Quota: int64p(200000), Period: uint64p(100000)},
				Pids:   &specs.LinuxPids{Limit: 100},
			},
			want: map[string]string{"memory.max": "1073741824", "cpu.max": "200000 100000", "cpu.weight": "59", "pids.max": "100"},
		},
		{
			name:      "quota alone",
			resources: &specs.LinuxResources{CPU: &specs.LinuxCPU{Quota: int64p(50000)}},
			want:      map[string]string{"cpu.max": "50000"},
		},
		{
			name:      "period alone",
			resources: &specs.LinuxResources{CPU: &specs.LinuxCPU{Period: uint64p(10000), Quota: int64p(-1)}},
			want:      map[string]string{"cpu.max": "max 10000"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cg := &writtenCgroup2{files: make(map[string]string)}
			spec := &specs.Spec{Linux: &specs.Linux{Resources: tc.resources}}
			if err := setContainerCgroup2Limits(context.Background(), cg, spec); err != nil {
				t.Fatalf("setContainerCgroup2Limits: %v", err)
			}
			if !reflect.DeepEqual(cg.files, tc.want) {
				t.Errorf("written %v, want %v", cg.files, tc.want)
			}
		})
	}
	for shares, want := range map[uint64]uint64{2: 1, 3: 2, 512: 59, 1024: 100, 2048: 174, 262144: 10000, 1 << 20: 10000} {
		if got := cgroup2CPUWeight(shares); got != want {
			t.Errorf("CPU weight of %d shares = %d, want %d", shares, got, want)
		}
	}
}
