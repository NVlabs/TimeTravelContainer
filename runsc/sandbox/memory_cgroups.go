// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"bufio"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/runsc/donation"
)

// unifiedCgroupRoot is where the host mounts its cgroup v2 hierarchy.
const unifiedCgroupRoot = "/sys/fs/cgroup"

// enclosingMemoryCgroup returns the directory of the cgroup v2, under the
// hierarchy mounted at root, with the tightest memory limit of those holding
// the cgroup own, a directory, or if own is empty, of those holding the
// process whose /proc/<pid>/cgroup is procCgroup, the cgroup it is in among
// them, and that limit, or false if none of them has one. A batch system's
// job cgroup holds a daemon that starts sandboxes so, as the cgroup of a
// systemd service with MemoryMax does, and the host kills what holds the most
// memory in it once the job fills it: a family's Sentry, every branch with it.
func enclosingMemoryCgroup(root, procCgroup, own string) (string, uint64, bool) {
	if _, err := os.Stat(filepath.Join(root, "cgroup.controllers")); err != nil {
		// No cgroup v2 hierarchy, or a hybrid one, which has its memory
		// controller in cgroup v1.
		return "", 0, false
	}
	var start string
	if own != "" {
		rel, err := filepath.Rel(root, own)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			return "", 0, false
		}
		start = filepath.Dir(own)
	} else {
		f, err := os.Open(procCgroup)
		if err != nil {
			return "", 0, false
		}
		defer f.Close()
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			if path, ok := strings.CutPrefix(scanner.Text(), "0::"); ok {
				start = filepath.Join(root, filepath.Clean("/"+path))
				break
			}
		}
		if start == "" {
			return "", 0, false
		}
		if _, err := os.Stat(start); err != nil {
			// Its cgroup is not under the hierarchy mounted here, as in a
			// cgroup namespace that does not show it.
			return "", 0, false
		}
	}
	var dir string
	tightest := uint64(math.MaxUint64)
	for d := start; ; d = filepath.Dir(d) {
		if limit, ok := readCgroupLimit(filepath.Join(d, "memory.max")); ok && limit < tightest {
			dir, tightest = d, limit
		}
		if d == root || len(d) <= len(root) {
			break
		}
	}
	return dir, tightest, dir != ""
}

// readCgroupLimit returns the limit in a cgroup file such as memory.max, or
// false if it has none: "max", or no such file.
func readCgroupLimit(path string) (uint64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	limit, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, false
	}
	return limit, true
}

// donateEnclosingMemoryCgroup donates the memory.current, memory.stat and, if
// swap is accounted, memory.swap.current files of the cgroup with the tightest
// memory limit holding the sandbox's cgroup own, or the sandbox if own is
// empty, and passes cmd its memory.max and memory.swap.max, so that the Sentry
// may keep within its limit too (see kernel.SetMemoryLimits).
func donateEnclosingMemoryCgroup(donations *donation.Agency, cmd *exec.Cmd, own string) {
	dir, limit, ok := enclosingMemoryCgroup(unifiedCgroupRoot, "/proc/self/cgroup", own)
	if !ok {
		return
	}
	current, err := os.Open(filepath.Join(dir, "memory.current"))
	if err != nil {
		log.Infof("The Sentry will not see the memory limit of cgroup %s: %v", dir, err)
		return
	}
	stat, err := os.Open(filepath.Join(dir, "memory.stat"))
	if err != nil {
		_ = current.Close()
		log.Infof("The Sentry will not see the memory limit of cgroup %s: %v", dir, err)
		return
	}
	donations.DonateAndClose("enclosing-memory-current-fd", current)
	donations.DonateAndClose("enclosing-memory-stat-fd", stat)
	swapLimit := int64(0)
	if data, err := os.ReadFile(filepath.Join(dir, "memory.swap.max")); err == nil {
		if swapCurrent, err := os.Open(filepath.Join(dir, "memory.swap.current")); err == nil {
			donations.DonateAndClose("enclosing-memory-swap-current-fd", swapCurrent)
			swapLimit = -1
			if v, ok := readCgroupLimit(filepath.Join(dir, "memory.swap.max")); ok {
				swapLimit = int64(min(v, math.MaxInt64))
			} else if strings.TrimSpace(string(data)) != "max" {
				swapLimit = 0
			}
		}
	}
	cmd.Args = append(cmd.Args, "--enclosing-memory-max", strconv.FormatUint(min(limit, math.MaxInt64), 10), "--enclosing-memory-swap-max", strconv.FormatInt(swapLimit, 10))
	log.Infof("The Sentry will keep the sandbox within the memory limit of cgroup %s, %d MiB, while it holds most of it", dir, limit>>20)
}

// donateHostMeminfo donates the host's /proc/meminfo, from which the Sentry
// learns how much memory and swap the host has available (see
// kernel.SetMemoryLimits).
func donateHostMeminfo(donations *donation.Agency) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		log.Infof("The Sentry will not see the host's memory: %v", err)
		return
	}
	donations.DonateAndClose("host-meminfo-fd", f)
}
