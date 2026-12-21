// Copyright 2021 The gVisor Authors.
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

package boot

import (
	"slices"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/runsc/boot/sentryapi"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/specutils"
)

func TestParseMountOptions(t *testing.T) {
	restricted := ParseMountOptions([]string{"ro", "noatime", "noexec", "nosuid", "nodev"})
	if !restricted.ReadOnly || !restricted.Flags.NoATime || !restricted.Flags.NoExec || !restricted.Flags.NoSUID || !restricted.Flags.NoDev {
		t.Fatalf("restricted mount options: %+v", restricted)
	}
	permissive := ParseMountOptions([]string{"ro", "noatime", "noexec", "nosuid", "nodev", "rw", "strictatime", "exec", "suid", "dev"})
	if permissive.ReadOnly || permissive.Flags.NoATime || permissive.Flags.NoExec || permissive.Flags.NoSUID || permissive.Flags.NoDev {
		t.Fatalf("last-option-wins mount options: %+v", permissive)
	}
}

func TestGetMountAccessType(t *testing.T) {
	const source = "foo"
	for _, tst := range []struct {
		name        string
		annotations map[string]string
		want        config.FileAccessType
	}{
		{
			name: "container=exclusive",
			annotations: map[string]string{
				sentryapi.MountPrefix + "mount1.source": source,
				sentryapi.MountPrefix + "mount1.type":   "bind",
				sentryapi.MountPrefix + "mount1.share":  "container",
			},
			want: config.FileAccessExclusive,
		},
		{
			name: "pod=shared",
			annotations: map[string]string{
				sentryapi.MountPrefix + "mount1.source": source,
				sentryapi.MountPrefix + "mount1.type":   "bind",
				sentryapi.MountPrefix + "mount1.share":  "pod",
			},
			want: config.FileAccessShared,
		},
		{
			name: "share=shared",
			annotations: map[string]string{
				sentryapi.MountPrefix + "mount1.source": source,
				sentryapi.MountPrefix + "mount1.type":   "bind",
				sentryapi.MountPrefix + "mount1.share":  "shared",
			},
			want: config.FileAccessShared,
		},
		{
			name: "default=shared",
			annotations: map[string]string{
				sentryapi.MountPrefix + "mount1.source": source + "mismatch",
				sentryapi.MountPrefix + "mount1.type":   "bind",
				sentryapi.MountPrefix + "mount1.share":  "container",
			},
			want: config.FileAccessShared,
		},
		{
			name: "tmpfs+container=exclusive",
			annotations: map[string]string{
				sentryapi.MountPrefix + "mount1.source": source,
				sentryapi.MountPrefix + "mount1.type":   "tmpfs",
				sentryapi.MountPrefix + "mount1.share":  "container",
			},
			want: config.FileAccessExclusive,
		},
		{
			name: "tmpfs+pod=exclusive",
			annotations: map[string]string{
				sentryapi.MountPrefix + "mount1.source": source,
				sentryapi.MountPrefix + "mount1.type":   "tmpfs",
				sentryapi.MountPrefix + "mount1.share":  "pod",
			},
			want: config.FileAccessExclusive,
		},
	} {
		t.Run(tst.name, func(t *testing.T) {
			spec := &specs.Spec{Annotations: tst.annotations}
			podHints, err := sentryapi.NewPodMountHints(spec)
			if err != nil {
				t.Fatalf("newPodMountHints failed: %v", err)
			}
			conf := &config.Config{FileAccessMounts: config.FileAccessShared}
			if got := getMountAccessType(conf, podHints.FindMount(source)); got != tst.want {
				t.Errorf("getMountAccessType(), got: %v, want: %v", got, tst.want)
			}
		})
	}
}

// TestTTCInternalMountAccessType checks that TTC's own read-only mounts (its
// /etc/hosts and /etc/resolv.conf) are cached exclusively, and that nothing
// else changes.
func TestTTCInternalMountAccessType(t *testing.T) {
	const source = "/ttc/network/hosts"
	spec := &specs.Spec{Annotations: map[string]string{
		specutils.AnnotationTTCInternalMounts: `["/etc/hosts","/etc/resolv.conf/"]`,
	}}
	internal, err := specutils.TTCInternalMounts(spec)
	if err != nil {
		t.Fatalf("TTCInternalMounts: %v", err)
	}
	hinted, err := sentryapi.NewPodMountHints(&specs.Spec{Annotations: map[string]string{
		sentryapi.MountPrefix + "mount1.source": source,
		sentryapi.MountPrefix + "mount1.type":   "bind",
		sentryapi.MountPrefix + "mount1.share":  "shared",
	}})
	if err != nil {
		t.Fatalf("NewPodMountHints: %v", err)
	}
	for _, tc := range []struct {
		name        string
		destination string
		options     []string
		hint        *sentryapi.MountHint
		want        config.FileAccessType
	}{
		{name: "internal read-only", destination: "/etc/hosts", options: []string{"rbind", "ro"}, want: config.FileAccessExclusive},
		{name: "internal listed with a slash", destination: "/etc/resolv.conf", options: []string{"ro"}, want: config.FileAccessExclusive},
		{name: "internal writable", destination: "/etc/hosts", options: []string{"rbind", "rw"}, want: config.FileAccessShared},
		{name: "user read-only", destination: "/data", options: []string{"rbind", "ro"}, want: config.FileAccessShared},
		{name: "internal with a hint", destination: "/etc/hosts", options: []string{"ro"}, hint: hinted.FindMount(source), want: config.FileAccessShared},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := mountInfo{
				mount:       &specs.Mount{Destination: tc.destination, Source: source, Type: "bind", Options: tc.options},
				hint:        tc.hint,
				ttcInternal: internal[tc.destination],
			}
			conf := &config.Config{FileAccessMounts: config.FileAccessShared}
			if got := m.fileAccessType(conf); got != tc.want {
				t.Errorf("fileAccessType() = %v, want %v", got, tc.want)
			}
		})
	}
	if _, err := specutils.TTCInternalMounts(&specs.Spec{Annotations: map[string]string{specutils.AnnotationTTCInternalMounts: "{"}}); err == nil {
		t.Errorf("TTCInternalMounts accepted invalid JSON")
	}
	if got, err := specutils.TTCInternalMounts(&specs.Spec{}); err != nil || got != nil {
		t.Errorf("TTCInternalMounts(no annotation) = %v, %v; want nil, nil", got, err)
	}
}

func TestGoferMountDataDirectFS(t *testing.T) {
	for _, tc := range []struct {
		name             string
		directFS         bool
		suppressDirectFS bool
		wantEnabled      bool
	}{
		{
			name:        "global on, not suppressed",
			directFS:    true,
			wantEnabled: true,
		},
		{
			name:             "global on, suppressed",
			directFS:         true,
			suppressDirectFS: true,
			wantEnabled:      false,
		},
		{
			name:             "global off, suppressed",
			directFS:         false,
			suppressDirectFS: true,
			wantEnabled:      false,
		},
		{
			name:        "global off, not suppressed",
			directFS:    false,
			wantEnabled: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := &config.Config{DirectFS: tc.directFS, HostFifo: config.HostFifoOpen}
			opts := goferMountData(7, config.FileAccessExclusive, conf, tc.suppressDirectFS)
			gotEnabled := slices.Contains(opts, "directfs")
			if gotEnabled != tc.wantEnabled {
				t.Errorf("directfs option present = %t, want %t (opts=%v)", gotEnabled, tc.wantEnabled, opts)
			}
		})
	}
}

func TestCgroupfsCPUDefaults(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rawQuota   int64
		rawPeriod  int64
		wantQuota  int64
		wantPeriod int64
	}{
		{
			name:       "finite quota",
			rawQuota:   150000,
			rawPeriod:  100000,
			wantQuota:  150000,
			wantPeriod: 100000,
		},
		{
			name:       "unlimited quota keeps linux default",
			rawQuota:   -1,
			rawPeriod:  100000,
			wantQuota:  -1,
			wantPeriod: 100000,
		},
		{
			name:       "unset period falls back to linux default period",
			rawQuota:   -1,
			rawPeriod:  0,
			wantQuota:  -1,
			wantPeriod: 100000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defaults := cgroupfsCPUDefaults(tc.rawQuota, tc.rawPeriod)
			if got := defaults["cpu.cfs_quota_us"]; got != tc.wantQuota {
				t.Errorf("quota = %d, want %d", got, tc.wantQuota)
			}
			if got := defaults["cpu.cfs_period_us"]; got != tc.wantPeriod {
				t.Errorf("period = %d, want %d", got, tc.wantPeriod)
			}
		})
	}
}

func TestGoferSubmountReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		info mountInfo
		want bool
	}{
		{name: "writable", info: mountInfo{mount: &specs.Mount{Options: []string{"rw"}}}},
		{name: "OCI read-only", info: mountInfo{mount: &specs.Mount{Options: []string{"ro"}}}, want: true},
		{name: "memory overlay lower", info: mountInfo{mount: &specs.Mount{Options: []string{"rw"}}, goferMountConf: specutils.GoferMountConf{Lower: specutils.Lisafs, Upper: specutils.MemoryOverlay}}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := goferSubmountReadOnly(&tc.info); got != tc.want {
				t.Errorf("goferSubmountReadOnly(%+v)=%t, want %t", tc.info, got, tc.want)
			}
		})
	}
}

func TestFindByResourceID(t *testing.T) {
	type testItem struct {
		id checkpoint.ResourceID
	}
	getID := func(item testItem) checkpoint.ResourceID {
		return item.id
	}

	m := map[checkpoint.ResourceID]testItem{
		{ContainerName: "c1", Path: "/data"}: {id: checkpoint.ResourceID{ContainerName: "c1", Path: "/data"}},
		{ContainerName: "", Path: "/shared"}: {id: checkpoint.ResourceID{ContainerName: "", Path: "/shared"}},
	}

	// Exact match.
	if got, ok, err := findByResourceID(m, checkpoint.ResourceID{ContainerName: "c1", Path: "/data"}, getID, "Test"); err != nil || !ok || got.id.Path != "/data" {
		t.Errorf("findByResourceID exact match got (%v, %v, %v), want ({c1, /data}, true, nil)", got, ok, err)
	}

	// Fallback match: query has empty container name, matches c1:/data unambiguously.
	if got, ok, err := findByResourceID(m, checkpoint.ResourceID{ContainerName: "", Path: "/data"}, getID, "Test"); err != nil || !ok || got.id.Path != "/data" {
		t.Errorf("findByResourceID fallback match got (%v, %v, %v), want ({c1, /data}, true, nil)", got, ok, err)
	}

	// Fallback match: query has container name c2, matches :/shared unambiguously.
	if got, ok, err := findByResourceID(m, checkpoint.ResourceID{ContainerName: "c2", Path: "/shared"}, getID, "Test"); err != nil || !ok || got.id.Path != "/shared" {
		t.Errorf("findByResourceID fallback match got (%v, %v, %v), want ({, /shared}, true, nil)", got, ok, err)
	}

	// Conflicting container names: query has c2 for /data, map only has c1. Should not match.
	if got, ok, err := findByResourceID(m, checkpoint.ResourceID{ContainerName: "c2", Path: "/data"}, getID, "Test"); err != nil || ok {
		t.Errorf("findByResourceID conflicting container got (%v, %v, %v), want zero, false, nil", got, ok, err)
	}

	// Ambiguous match: two containers have /multi, query has empty container name. Should error.
	ambiguousMap := map[checkpoint.ResourceID]testItem{
		{ContainerName: "c1", Path: "/multi"}: {id: checkpoint.ResourceID{ContainerName: "c1", Path: "/multi"}},
		{ContainerName: "c2", Path: "/multi"}: {id: checkpoint.ResourceID{ContainerName: "c2", Path: "/multi"}},
	}
	if got, ok, err := findByResourceID(ambiguousMap, checkpoint.ResourceID{ContainerName: "", Path: "/multi"}, getID, "Test"); err == nil || ok {
		t.Errorf("findByResourceID ambiguous match got (%v, %v, %v), want zero, false, error", got, ok, err)
	}
}
