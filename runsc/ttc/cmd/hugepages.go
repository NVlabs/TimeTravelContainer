// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bufio"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"gvisor.dev/gvisor/runsc/container"
)

// applicationHugePages returns how much memory the applications of the
// sandbox of physical container id have mapped, and how much of it the host
// maps with huge pages: what the host's smaps say of the sandbox's stub
// processes, whose address spaces are the applications'. Each is a child of
// the Sentry, whose own children share its address space and are not counted
// again; the Sentry's own mapping of the sandbox's memory, which covers what
// it has touched, is left out. ok is false if the sandbox does not run on
// this host.
func (b *runtimeBackend) applicationHugePages(id string) (mapped, huge uint64, ok bool) {
	if !embeddedRuntime(b.runsc) {
		return 0, 0, false
	}
	full := container.FullID{SandboxID: id, ContainerID: id}
	if held, err := container.StateFileHeld(b.root, full); err != nil || held {
		return 0, 0, false
	}
	c, err := container.Load(b.root, full, container.LoadOpts{Exact: true, SkipCheck: true, ReadOnly: true})
	if err != nil || c.Status == container.Stopped || c.SandboxPid() <= 0 {
		return 0, 0, false
	}
	for _, stub := range processChildrenOf(c.SandboxPid()) {
		rss, pmd, err := smapsRollup(stub)
		if err != nil {
			continue
		}
		mapped += rss
		huge += pmd
		ok = true
	}
	return mapped, huge, ok
}

// readThreadChildren reads a thread's children file; a test has a thread exit
// as the threads are read.
var readThreadChildren = os.ReadFile

// processChildrenOf returns the children of process pid. Each of its threads
// lists the children it started, in /proc/PID/task/TID/children; only on a
// kernel without those files does a scan of every process's parent find them.
// The scan, which read the stat of each of the host's processes, 470 on a
// developer's machine, was a third of what a stats of a family of 300
// branches cost ttcd.
//
// A thread that exits hands its children to the first of the process's live
// threads in the order the process lists them: to the first thread, while it
// lives, as a Go program's does. The threads are read last to first, so that a
// child that moves as they are read moves to a thread yet to be read. Read
// first to last, a child whose thread exited after the first thread was read,
// and before its own was, was listed by neither, and left out.
func processChildrenOf(pid int) []int {
	if !threadChildrenListed() {
		return processChildren()[pid]
	}
	taskDir := filepath.Join("/proc", strconv.Itoa(pid), "task")
	dir, err := os.Open(taskDir)
	if err != nil {
		return nil
	}
	// In the order the process lists them, which os.ReadDir sorts by name.
	tasks, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return nil
	}
	var children []int
	for _, task := range slices.Backward(tasks) {
		// A thread that exited meanwhile has none: they are another's.
		listed, err := readThreadChildren(filepath.Join(taskDir, task, "children"))
		if err != nil {
			continue
		}
		for _, field := range strings.Fields(string(listed)) {
			if child, err := strconv.Atoi(field); err == nil {
				children = append(children, child)
			}
		}
	}
	// A child whose thread exited after it was read is listed again.
	slices.Sort(children)
	return slices.Compact(children)
}

// threadChildrenListed reports whether the kernel lists the children of each
// thread, as one built for checkpoint and restore does.
var threadChildrenListed = sync.OnceValue(func() bool {
	_, err := os.Stat("/proc/thread-self/children")
	return err == nil
})

// processChildren returns the host's processes by their parents.
func processChildren() map[int][]int {
	children := make(map[int][]int)
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return children
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		// The parent follows the state, after the command name.
		end := strings.LastIndexByte(string(stat), ')')
		if end < 0 {
			continue
		}
		fields := strings.Fields(string(stat[end+1:]))
		if len(fields) < 2 {
			continue
		}
		if ppid, err := strconv.Atoi(fields[1]); err == nil {
			children[ppid] = append(children[ppid], pid)
		}
	}
	return children
}

// smapsRollup returns the resident memory of process pid, and how much of it
// the host maps with huge pages, from /proc/PID/smaps_rollup.
func smapsRollup(pid int) (rss, huge uint64, err error) {
	file, err := os.Open(filepath.Join("/proc", strconv.Itoa(pid), "smaps_rollup"))
	if err != nil {
		return 0, 0, err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		key, value, found := strings.Cut(scanner.Text(), ":")
		if !found {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			continue
		}
		kb, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "Rss":
			rss = kb << 10
		case "AnonHugePages", "ShmemPmdMapped", "FilePmdMapped":
			huge += kb << 10
		}
	}
	return rss, huge, scanner.Err()
}
