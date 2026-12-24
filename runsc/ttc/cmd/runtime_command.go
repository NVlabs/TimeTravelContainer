// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/urpc"
	"gvisor.dev/gvisor/runsc/boot"
	"gvisor.dev/gvisor/runsc/boot/sentryapi"
	runsccmd "gvisor.dev/gvisor/runsc/cmd"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/container"
	"gvisor.dev/gvisor/runsc/flag"
)

// runscCommand invokes TTC's OCI runtime. Production installations embed that
// entry point in ttcd; tests may provide a dedicated runtime fixture.
func runscCommand(path string, args ...string) *exec.Cmd {
	if embeddedRuntime(path) {
		args = append([]string{"runsc"}, args...)
	}
	return exec.Command(path, args...)
}

// loadEmbeddedContainer loads the container with id, the ID of its sandbox's
// own container, as TTC names its families', by that exact ID, and searches
// the runtime root for an abbreviated ID only if there is none: the search
// read every name in the root, and every command on a family paid for it.
// One loaded without the check that it runs, opts SkipCheck alone, is one of
// embeddedContainers, which its caller must only read.
func loadEmbeddedContainer(root, id string, opts container.LoadOpts) (*container.Container, error) {
	exactID := container.FullID{SandboxID: id, ContainerID: id}
	var c *container.Container
	var err error
	if opts == (container.LoadOpts{SkipCheck: true}) {
		c, err = embeddedContainers.load(root, exactID)
	} else {
		exact := opts
		exact.Exact = true
		c, err = container.Load(root, exactID, exact)
	}
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return c, err
	}
	return container.Load(root, container.FullID{ContainerID: id}, opts)
}

// embeddedContainers are the containers of the runtime's sandboxes, by
// runtime root and exact ID, that commands in ttcd's process loaded to call
// their sandboxes, or to list them, while their state is unchanged: the
// removal of a branch loaded its family's five times, 0.6 ms of each of 90
// removed in one command on KVM. Each is shared, and must only be read.
var embeddedContainers = embeddedContainerCache{max: 256}

// embeddedContainerCache is a bounded cache of containers, each of which
// holds its state file open.
type embeddedContainerCache struct {
	// max is the most containers it keeps.
	max int

	mu      sync.Mutex
	entries map[embeddedContainerKey]*embeddedContainer
}

type embeddedContainerKey struct {
	root string
	id   container.FullID
}

type embeddedContainer struct {
	c *container.Container
	// state is the state file c was decoded from, which c holds open. A
	// save replaces the state file with a new one, which cannot take the
	// inode number of one held open: c is current while the state file is
	// this one.
	state os.FileInfo
}

// load is container.Load of the container that id names exactly, without
// the check that it runs, for a caller that only reads it.
func (cache *embeddedContainerCache) load(root string, id container.FullID) (*container.Container, error) {
	key := embeddedContainerKey{root: root, id: id}
	cache.mu.Lock()
	cached := cache.entries[key]
	cache.mu.Unlock()
	if cached != nil {
		current, err := (&container.StateFile{RootDir: root, ID: id}).Stat()
		if err == nil && os.SameFile(current, cached.state) {
			return cached.c, nil
		}
	}
	c, err := container.Load(root, id, container.LoadOpts{Exact: true, SkipCheck: true})
	if err != nil {
		cache.mu.Lock()
		if cached != nil && cache.entries[key] == cached {
			delete(cache.entries, key)
		}
		cache.mu.Unlock()
		return nil, err
	}
	state, err := c.Saver.LoadedStat()
	if err != nil {
		return c, nil
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.entries == nil {
		cache.entries = make(map[embeddedContainerKey]*embeddedContainer)
	}
	if _, ok := cache.entries[key]; !ok && len(cache.entries) >= cache.max {
		// Any other goes: one of a family removed is never asked for again.
		for other := range cache.entries {
			delete(cache.entries, other)
			break
		}
	}
	cache.entries[key] = &embeddedContainer{c: c, state: state}
	return c, nil
}

// runtimeListConcurrency bounds the sandboxes a listing asks at once.
const runtimeListConcurrency = 8

// embeddedRuntimeFamilies is listRuntimeFamiliesOf with the runtime embedded:
// it reads each sandbox's state once, by its exact ID, and asks the sandboxes
// for their branches at once. Through runsc's commands a listing read each
// state twice, the second time searching the runtime root for it, and asked
// one sandbox after another: `ps -a` took 37 ms with 40 families. With
// withoutMetrics, it leaves out what forks of the branches measured.
func embeddedRuntimeFamilies(root string, ids []string, withoutMetrics bool) ([]Family, error) {
	var sandboxes []container.FullID
	if len(ids) == 0 {
		var err error
		if sandboxes, err = container.ListSandboxes(root); err != nil {
			return nil, err
		}
	} else {
		for _, id := range ids {
			sandboxes = append(sandboxes, container.FullID{SandboxID: id, ContainerID: id})
		}
	}
	families := make([]Family, len(sandboxes))
	forEachConcurrently(len(sandboxes), runtimeListConcurrency, func(i int) {
		// Like runsc list, pass over a sandbox that cannot be loaded, as one
		// being deleted.
		c, err := embeddedContainers.load(root, sandboxes[i])
		if err != nil {
			return
		}
		state := c.State()
		if state.ID == "" {
			return
		}
		// As Load checks it, without changing the container, which is
		// shared.
		if c.Status == container.Created || c.Status == container.Running {
			stopped, err := c.IsStopped()
			if err != nil {
				return
			}
			if stopped {
				// As State of the container that Load left stopped.
				state.Status, state.Pid = container.Stopped, -1
			}
		}
		listBranches := c.Sandbox.ListBranches
		if withoutMetrics {
			listBranches = c.Sandbox.ListBranchesWithoutMetrics
		}
		listed, err := listBranches()
		var branches []runscBranchInfo
		if err != nil {
			err = fmt.Errorf("timetravel branches failed: %v", err)
		} else {
			branches = make([]runscBranchInfo, len(listed))
			for j, branch := range listed {
				branches[j] = runscBranchInfoOf(branch)
			}
		}
		families[i] = runtimeFamilyOf(runtimeSandboxState{ID: state.ID, PID: state.Pid, Status: string(state.Status)}, branches, err)
	})
	listed := families[:0]
	for _, family := range families {
		if family.ID != "" {
			listed = append(listed, family)
		}
	}
	sort.Slice(listed, func(i, j int) bool { return listed[i].ID < listed[j].ID })
	return listed, nil
}

// embeddedRuntimeBranches is runtimeBranches with the runtime embedded: of a
// family of 300 branches, encoding and decoding the listing took 3 ms of what
// each command that lists them spends.
func embeddedRuntimeBranches(root, id string) ([]runscBranchInfo, error) {
	c, err := loadEmbeddedContainer(root, id, container.LoadOpts{SkipCheck: true})
	if err != nil {
		return nil, fmt.Errorf("loading container: %v", err)
	}
	listed, err := c.Sandbox.ListBranches()
	if err != nil {
		return nil, fmt.Errorf("timetravel branches failed: %v", err)
	}
	branches := make([]runscBranchInfo, len(listed))
	for i, branch := range listed {
		branches[i] = runscBranchInfoOf(branch)
	}
	return branches, nil
}

// runscBranchInfoOf returns branch as runsc's branch listing does, without
// encoding and decoding it: of a family of 300 branches, which most commands
// on the family list, a listing spent 3 ms on that.
func runscBranchInfoOf(branch boot.BranchInfo) runscBranchInfo {
	info := runscBranchInfo{
		ID:               branch.ID,
		ParentID:         branch.ParentID,
		FilesystemBranch: branch.FilesystemBranch,
		State:            string(branch.State),
		CreatedAt:        branch.CreatedAt,
		InitPID:          int32(branch.InitPID),
		InitState:        branch.InitState,
		SharesMemory:     branch.SharesMemory,
		Quarantined:      branch.Quarantined,
	}
	metrics := &info.ForkMetrics
	metrics.SourceDowntime = branch.ForkMetrics.SourceDowntime
	metrics.Total = branch.ForkMetrics.Total
	forked := branch.ForkMetrics.Kernel
	metrics.Kernel.Validation = forked.Validation
	metrics.Kernel.SharedMemoryPreparation = forked.SharedMemoryPreparation
	metrics.Kernel.MappingInvalidation = forked.MappingInvalidation
	metrics.Kernel.VFSPreparation = forked.VFSPreparation
	metrics.Kernel.DevicePreparation = forked.DevicePreparation
	metrics.Kernel.FilesystemMetadataFlush = forked.FilesystemMetadataFlush
	metrics.Kernel.FilesystemRuntimeInvalidation = forked.FilesystemRuntimeInvalidation
	metrics.Kernel.FilesystemBranchSeal = forked.FilesystemBranchSeal
	metrics.Kernel.FilesystemNamespacePrune = forked.FilesystemNamespacePrune
	metrics.Kernel.MemoryPreparation = forked.MemoryPreparation
	metrics.Kernel.MetadataStream = forked.MetadataStream
	metrics.Kernel.MetadataBytes = forked.MetadataBytes
	metrics.Kernel.MetadataRecord = forked.MetadataRecord
	metrics.Kernel.MetadataObjects = forked.MetadataObjects
	metrics.Kernel.ChildRestore = forked.ChildRestore
	metrics.Kernel.Total = forked.Total
	return info
}

// forEachConcurrently calls do with each index below n, on at most limit
// goroutines at once, and returns once every call has.
func forEachConcurrently(n, limit int, do func(int)) {
	if limit = min(limit, n); limit <= 1 {
		for i := range n {
			do(i)
		}
		return
	}
	indexes := make(chan int)
	var wg sync.WaitGroup
	for range limit {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range indexes {
				do(i)
			}
		}()
	}
	for i := range n {
		indexes <- i
	}
	close(indexes)
	wg.Wait()
}

// embeddedRuntime reports whether path is the OCI runtime embedded in ttcd,
// whose code ttcd shares.
func embeddedRuntime(path string) bool {
	return filepath.Base(path) == "ttcd"
}

// embeddedBranchActions are the runtime's timetravel actions on one branch
// that take no flags or files: each is one call to the family's Sentry, and
// returns what the action prints, if anything.
var embeddedBranchActions = map[string]func(c *container.Container, branch string) (any, error){
	"ps": func(c *container.Container, branch string) (any, error) {
		return c.Sandbox.BranchProcesses(branch, c.ID)
	},
	// A stop waited for its branch's init in a process of ttcd's binary of
	// its own, which took 7 ms to start.
	"wait": func(c *container.Container, branch string) (any, error) {
		status, err := c.Sandbox.WaitBranch(&boot.BranchWaitArgs{BranchID: branch, CID: c.ID})
		if err != nil {
			return nil, err
		}
		return map[string]uint32{"wait_status": status}, nil
	},
	"exec-list": func(c *container.Container, branch string) (any, error) {
		return c.Sandbox.ExecSessions(&boot.ExecSessionsArgs{BranchID: branch, CID: c.ID})
	},
	"dehydrate": func(c *container.Container, branch string) (any, error) {
		return c.Sandbox.DehydrateBranch(branch, nil)
	},
	"pause": func(c *container.Container, branch string) (any, error) {
		return nil, c.Sandbox.PauseBranch(branch)
	},
	"resume": func(c *container.Container, branch string) (any, error) {
		return nil, c.Sandbox.ResumeBranch(branch)
	},
	"quarantine": func(c *container.Container, branch string) (any, error) {
		return nil, c.Sandbox.SetBranchQuarantine(branch, true)
	},
	"unquarantine": func(c *container.Container, branch string) (any, error) {
		return nil, c.Sandbox.SetBranchQuarantine(branch, false)
	},
	"rehydrate": func(c *container.Container, branch string) (any, error) {
		return nil, c.Sandbox.RehydrateBranch(branch)
	},
	"destroy": func(c *container.Container, branch string) (any, error) {
		return nil, c.Sandbox.DestroyBranch(branch)
	},
	"destroy-reclaim": func(c *container.Container, branch string) (any, error) {
		return nil, c.Sandbox.DestroyBranchAndReclaim(branch)
	},
	"destroy-release": func(c *container.Container, branch string) (any, error) {
		return nil, c.Sandbox.DestroyBranchAndRelease(branch)
	},
	"prepare-stop": func(c *container.Container, branch string) (any, error) {
		return nil, c.Sandbox.PrepareStopBranch(branch)
	},
	"reclaim-image-chunks": func(c *container.Container, branch string) (any, error) {
		return c.Sandbox.ReclaimImageChunks(branch)
	},
	// Each fork from a dehydrated branch asked for its page loads in a
	// process of ttcd's binary of its own: 14 ms of the 92 a fork of a 6 GiB
	// branch took on KVM.
	"page-load-status": func(c *container.Container, branch string) (any, error) {
		return c.Sandbox.PageLoadStatus(branch)
	},
	// The statuses ttcd polls while a remote fork moves a branch's memory and
	// files, each poll a process otherwise.
	"distributed-dependency": func(c *container.Container, branch string) (any, error) {
		return c.Sandbox.DistributedForkDependencyStatus(branch)
	},
	"distributed-filesystem-drain-status": func(c *container.Container, branch string) (any, error) {
		return c.Sandbox.DistributedForkFilesystemDrainStatus(branch)
	},
	"distributed-status": func(c *container.Container, transaction string) (any, error) {
		return c.Sandbox.DistributedForkSessionStatus(transaction)
	},
	// The ends of a remote fork's session and the drains that make its
	// target independent, a process each otherwise.
	"distributed-complete": func(c *container.Container, transaction string) (any, error) {
		return nil, c.Sandbox.CompleteDistributedForkSession(transaction)
	},
	"distributed-cancel": func(c *container.Container, transaction string) (any, error) {
		return nil, c.Sandbox.CancelDistributedForkSession(transaction)
	},
	"distributed-drain": func(c *container.Container, branch string) (any, error) {
		return nil, c.Sandbox.DrainDistributedForkMemory(branch)
	},
	"distributed-filesystem-drain": func(c *container.Container, branch string) (any, error) {
		return nil, c.Sandbox.DrainDistributedForkFilesystems(branch)
	},
	"filesystem-reclaim": func(c *container.Container, branch string) (any, error) {
		return nil, c.Sandbox.ReclaimStoppedBranchFilesystem(branch)
	},
	// `ps --size` sized each branch, and `stats` read each family's
	// resident memory, in a process of its own.
	"size": func(c *container.Container, branch string) (any, error) {
		return c.Sandbox.BranchRootfsSize(branch, c.ID)
	},
	"stats": func(c *container.Container, _ string) (any, error) {
		return c.Sandbox.FamilyResidentMemory(false)
	},
}

// embeddedRuntimeCommand runs, in ttcd's own process, the runtime commands
// ttcd runs most, each a read of runsc's state and at most one call to a
// Sentry: listing the sandboxes in root, a sandbox's state, a family's
// branches, a signal to a branch, the branch actions above, a fork, and the
// calls on a branch's internal console that its attached clients make.
// Starting a copy of ttcd to run one costs more than the call. It returns
// what the command would print, and false for any other command, which must
// be run as a command. Errors are flattened to their text, as a command's are.
func embeddedRuntimeCommand(root string, args []string) ([]byte, bool, error) {
	var output any
	switch {
	case len(args) >= 6 && args[0] == "timetravel" && args[1] == "--console":
		// timetravel --console ID [--data-base64 DATA] [--wait-stdin]
		// [--wait-timeout=DURATION] CONTAINER ACTION BRANCH
		consoleID, rest := args[2], args[3:]
		var data []byte
		waitStdin, waitTimeout := false, time.Second
		for len(rest) != 0 && strings.HasPrefix(rest[0], "--") {
			switch {
			case rest[0] == "--data-base64" && len(rest) > 1:
				decoded, err := base64.StdEncoding.DecodeString(rest[1])
				if err != nil {
					return nil, true, fmt.Errorf("decoding --data-base64: %v", err)
				}
				data, rest = decoded, rest[2:]
			case rest[0] == "--wait-stdin":
				waitStdin, rest = true, rest[1:]
			case strings.HasPrefix(rest[0], "--wait-timeout="):
				timeout, err := time.ParseDuration(strings.TrimPrefix(rest[0], "--wait-timeout="))
				if err != nil {
					return nil, false, nil
				}
				waitTimeout, rest = timeout, rest[1:]
			default:
				return nil, false, nil
			}
		}
		if len(rest) != 3 {
			return nil, false, nil
		}
		action, branch := rest[1], rest[2]
		var call func(*container.Container) (any, error)
		switch action {
		case "console-write":
			call = func(c *container.Container) (any, error) {
				return c.Sandbox.WriteConsole(&boot.ConsoleWriteArgs{BranchID: branch, ConsoleID: consoleID, Data: data})
			}
		case "console-wait":
			call = func(c *container.Container) (any, error) {
				return c.Sandbox.WaitConsole(&boot.ConsoleWaitArgs{
					BranchID: branch, ConsoleID: consoleID,
					Want: kernel.InternalConsoleReadiness{Stdin: waitStdin}, Timeout: waitTimeout,
				})
			}
		case "console-close-stdin":
			call = func(c *container.Container) (any, error) {
				return nil, c.Sandbox.CloseConsoleStdin(&boot.ConsoleCloseStdinArgs{BranchID: branch, ConsoleID: consoleID})
			}
		case "console-stat":
			call = func(c *container.Container) (any, error) {
				return c.Sandbox.ObserveConsole(&boot.ConsoleObservationArgs{BranchID: branch, ConsoleID: consoleID})
			}
		default:
			return nil, false, nil
		}
		c, err := loadEmbeddedContainer(root, rest[0], container.LoadOpts{SkipCheck: true})
		if err != nil {
			return nil, true, fmt.Errorf("loading container: %v", err)
		}
		if output, err = call(c); err != nil {
			return nil, true, fmt.Errorf("timetravel %s failed: %v", action, err)
		}
	case len(args) >= 5 && args[0] == "timetravel" && args[1] == "--source":
		// timetravel --source BRANCH [--paused] [--quarantine]
		// [--wipe-on-fork] ID fork DESTINATION...
		source, rest := args[2], args[3:]
		var paused, quarantine, wipeOnFork bool
		for len(rest) != 0 && (rest[0] == "--paused" || rest[0] == "--quarantine" || rest[0] == "--wipe-on-fork") {
			paused = paused || rest[0] == "--paused"
			quarantine = quarantine || rest[0] == "--quarantine"
			wipeOnFork = wipeOnFork || rest[0] == "--wipe-on-fork"
			rest = rest[1:]
		}
		if len(rest) < 3 || rest[1] != "fork" {
			return nil, false, nil
		}
		c, err := loadEmbeddedContainer(root, rest[0], container.LoadOpts{SkipCheck: true})
		if err != nil {
			return nil, true, fmt.Errorf("loading container: %v", err)
		}
		destinations := rest[2:]
		if len(destinations) == 1 {
			output, err = c.Sandbox.ForkBranch(&boot.ForkBranchArgs{Source: source, ID: destinations[0], Paused: paused, Quarantine: quarantine, WipeOnFork: wipeOnFork})
		} else {
			output, err = c.Sandbox.ForkBranches(&boot.ForkBranchesArgs{Source: source, IDs: destinations, Paused: paused, Quarantine: quarantine, WipeOnFork: wipeOnFork})
		}
		if err != nil {
			return nil, true, fmt.Errorf("timetravel fork failed: %v", err)
		}
	case len(args) == 3 && args[0] == "list" && args[1] == "--format=json" && args[2] == "--sandbox":
		ids, err := container.ListSandboxes(root)
		if err != nil {
			return nil, true, fmt.Errorf("%v", err)
		}
		var states []specs.State
		for _, id := range ids {
			// Like runsc list, skip a sandbox that is being deleted.
			if c, err := container.Load(root, id, container.LoadOpts{Exact: true}); err == nil {
				states = append(states, c.State())
			}
		}
		output = states
	case len(args) == 2 && args[0] == "state":
		c, err := loadEmbeddedContainer(root, args[1], container.LoadOpts{})
		if err != nil {
			return nil, true, fmt.Errorf("loading container: %v", err)
		}
		output = c.State()
	case len(args) >= 4 && args[0] == "timetravel" && args[2] == "filesystem-publish":
		// timetravel ID filesystem-publish BRANCH...: what `ttc stats` asks of
		// each of a family's live branches, a process each, 8 ms a branch.
		c, err := loadEmbeddedContainer(root, args[1], container.LoadOpts{SkipCheck: true})
		if err != nil {
			return nil, true, fmt.Errorf("loading container: %v", err)
		}
		if err := c.Sandbox.PublishBranchesFilesystemMetadata(args[3:]); err != nil {
			return nil, true, fmt.Errorf("timetravel filesystem-publish failed: %v", err)
		}
	case len(args) >= 3 && args[0] == "timetravel":
		// timetravel ID ACTION [BRANCH], or timetravel --signal N [--all] ID
		// signal BRANCH.
		rest := args[1:]
		signal, all := -1, false
		if rest[0] == "--signal" && len(rest) >= 2 {
			n, err := strconv.Atoi(rest[1])
			if err != nil {
				return nil, false, nil
			}
			signal, rest = n, rest[2:]
			if len(rest) != 0 && rest[0] == "--all" {
				all, rest = true, rest[1:]
			}
		}
		var action func(*container.Container, string) (any, error)
		switch {
		case signal < 0 && len(rest) == 2 && rest[1] == "branches":
			action = func(c *container.Container, _ string) (any, error) { return c.Sandbox.ListBranches() }
		case signal < 0 && len(rest) == 2 && rest[1] == "filesystem-gc":
			action = func(c *container.Container, _ string) (any, error) { return nil, c.Sandbox.CollectFilesystemGarbage() }
		case signal < 0 && len(rest) == 2 && rest[1] == "filesystem-collect":
			action = func(c *container.Container, _ string) (any, error) {
				return nil, c.Sandbox.CollectReleasedFilesystemGarbage()
			}
		case signal < 0 && len(rest) == 3 && embeddedBranchActions[rest[1]] != nil:
			action = embeddedBranchActions[rest[1]]
		case signal >= 0 && len(rest) == 3 && rest[1] == "signal":
			mode := sentryapi.DeliverToProcess
			if all {
				mode = sentryapi.DeliverToAllProcesses
			}
			action = func(c *container.Container, branch string) (any, error) {
				return nil, c.Sandbox.SignalBranch(&boot.BranchSignalArgs{BranchID: branch, CID: c.ID, Signo: int32(signal), Mode: mode})
			}
		default:
			return nil, false, nil
		}
		c, err := loadEmbeddedContainer(root, rest[0], container.LoadOpts{SkipCheck: true})
		if err != nil {
			return nil, true, fmt.Errorf("loading container: %v", err)
		}
		branch := ""
		if len(rest) == 3 {
			branch = rest[2]
		}
		if output, err = action(c, branch); err != nil {
			return nil, true, fmt.Errorf("timetravel %s failed: %v", rest[1], err)
		}
	default:
		return nil, false, nil
	}
	if output == nil {
		return nil, true, nil
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		return nil, true, fmt.Errorf("encoding %v: %v", args, err)
	}
	return encoded, true, nil
}

// embeddedFileFlags are the flags of the runtime's timetravel actions that
// embeddedRuntimeCommandWithFiles answers, each naming a descriptor of the
// files the command inherits, or a count of them.
var embeddedFileFlags = map[string]bool{
	"dehydration-fd":                   true,
	"dehydration-config-fd":            true,
	"dehydration-graph-stream-fd":      true,
	"dehydration-graph-manifest-fd":    true,
	"dehydration-graph-objects-fd":     true,
	"dehydration-memory-remote-fd":     true,
	"dehydration-targets-start-fd":     true,
	"dehydration-targets-count":        true,
	"dehydration-filesystems-start-fd": true,
	"dehydration-filesystems-count":    true,
}

// embeddedRuntimeCommandWithFiles is embeddedRuntimeCommand for the runtime's
// timetravel actions that hand a Sentry files, which the command inherits
// from descriptor 3 on: a branch's dehydration into a metadata file, the
// export of its memory into a graph stream, and the restore of a dehydrated
// branch, each one call to the family's Sentry. A copy of ttcd took 7 ms to
// start for each, and a start beside a family's branches made three. The
// caller keeps files.
func embeddedRuntimeCommandWithFiles(root string, files []*os.File, args []string) ([]byte, bool, error) {
	// timetravel [FLAG...] ID ACTION BRANCH.
	if len(args) < 4 || args[0] != "timetravel" {
		return nil, false, nil
	}
	fds := make(map[string]int)
	filtered := false
	rest := args[1:]
	for len(rest) != 0 && strings.HasPrefix(rest[0], "--") {
		name, value, hasValue := strings.Cut(strings.TrimPrefix(rest[0], "--"), "=")
		switch {
		case name == "dehydration-graph-stream-filtered" && !hasValue:
			filtered = true
		case hasValue && embeddedFileFlags[name]:
			n, err := strconv.Atoi(value)
			if err != nil {
				return nil, false, nil
			}
			fds[name] = n
		default:
			return nil, false, nil
		}
		rest = rest[1:]
	}
	if len(rest) != 3 {
		return nil, false, nil
	}
	id, action, branch := rest[0], rest[1], rest[2]
	flag := func(name string, unset int) int {
		if n, ok := fds[name]; ok {
			return n
		}
		return unset
	}
	// only reports whether the command's flags are among names, which are
	// those of its action: another is left to the runtime.
	only := func(names ...string) bool {
		known := 0
		for _, name := range names {
			if _, ok := fds[name]; ok {
				known++
			}
		}
		return known == len(fds)
	}
	inherited := func(fd int, what string) (*os.File, error) {
		if fd < 3 || fd-3 >= len(files) || files[fd-3] == nil {
			return nil, fmt.Errorf("invalid inherited %s FD %d", what, fd)
		}
		return files[fd-3], nil
	}
	var call func(*container.Container) (any, error)
	switch action {
	case "dehydrate":
		if filtered || !only("dehydration-fd") {
			return nil, false, nil
		}
		var metadata *os.File
		if fd := flag("dehydration-fd", -1); fd >= 0 {
			var err error
			if metadata, err = inherited(fd, "dehydration metadata"); err != nil {
				return nil, true, err
			}
		}
		call = func(c *container.Container) (any, error) { return c.Sandbox.DehydrateBranch(branch, metadata) }
	case "dehydrate-export":
		if !only("dehydration-fd", "dehydration-graph-stream-fd") {
			return nil, false, nil
		}
		stream, err := inherited(flag("dehydration-graph-stream-fd", -1), "dehydration graph stream")
		if err != nil {
			return nil, true, err
		}
		exportFiles := []*os.File{stream}
		// A capture taken without a metadata file gets one when it is made
		// durable.
		if fd := flag("dehydration-fd", -1); fd >= 0 {
			metadata, err := inherited(fd, "dehydration metadata")
			if err != nil {
				return nil, true, err
			}
			exportFiles = append(exportFiles, metadata)
		}
		call = func(c *container.Container) (any, error) {
			return c.Sandbox.ExportDehydratedBranch(&boot.BranchDehydrationExportArgs{
				FilePayload: urpc.FilePayload{Files: exportFiles}, ID: branch, FilteredGraphStream: filtered,
			})
		}
	case "dehydrate-restore":
		if filtered || !only("dehydration-fd", "dehydration-config-fd", "dehydration-graph-manifest-fd", "dehydration-graph-objects-fd",
			"dehydration-memory-remote-fd", "dehydration-targets-start-fd", "dehydration-targets-count",
			"dehydration-filesystems-start-fd", "dehydration-filesystems-count") {
			return nil, false, nil
		}
		restoreArgs, err := embeddedRestoreArgs(files, branch, flag, inherited)
		if err != nil {
			return nil, true, err
		}
		call = func(c *container.Container) (any, error) { return c.Sandbox.RestoreDurableDehydration(restoreArgs) }
	default:
		return nil, false, nil
	}
	c, err := loadEmbeddedContainer(root, id, container.LoadOpts{SkipCheck: true})
	if err != nil {
		return nil, true, fmt.Errorf("loading container: %v", err)
	}
	output, err := call(c)
	if err != nil {
		return nil, true, fmt.Errorf("timetravel %s failed: %v", action, err)
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		return nil, true, fmt.Errorf("encoding %v: %v", args, err)
	}
	return encoded, true, nil
}

// embeddedRestoreArgs reads the arguments of a restore of the dehydrated
// branch from the configuration the command inherits, and gives them the
// files it inherits, as the runtime's dehydrate-restore does.
func embeddedRestoreArgs(files []*os.File, branch string, flag func(string, int) int, inherited func(int, string) (*os.File, error)) (*boot.DurableDehydrationRestoreArgs, error) {
	targets, filesystems := flag("dehydration-targets-count", 0), flag("dehydration-filesystems-count", 0)
	if flag("dehydration-config-fd", -1) < 0 || flag("dehydration-fd", -1) < 0 || flag("dehydration-graph-manifest-fd", -1) < 0 || flag("dehydration-graph-objects-fd", -1) < 0 ||
		targets < 0 || (targets != 0 && flag("dehydration-targets-start-fd", -1) < 0) || filesystems < 0 || (filesystems != 0 && flag("dehydration-filesystems-start-fd", -1) < 0) {
		return nil, errors.New("dehydration restore requires config, metadata, graph manifest, graph objects, and valid target ranges")
	}
	config, err := inherited(flag("dehydration-config-fd", -1), "dehydration restore config")
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(io.LimitReader(config, 1<<20))
	decoder.DisallowUnknownFields()
	var args boot.DurableDehydrationRestoreArgs
	if err := decoder.Decode(&args); err != nil {
		return nil, fmt.Errorf("decoding dehydration restore config: %v", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("dehydration restore config contains trailing data")
	}
	if args.ID != branch {
		return nil, errors.New("dehydration restore branch identity mismatch")
	}
	add := func(fd int, what string) error {
		file, err := inherited(fd, what)
		if err != nil {
			return err
		}
		args.FilePayload.Files = append(args.FilePayload.Files, file)
		return nil
	}
	if err := add(flag("dehydration-fd", -1), "dehydration metadata"); err != nil {
		return nil, err
	}
	if err := add(flag("dehydration-graph-manifest-fd", -1), "dehydration graph manifest"); err != nil {
		return nil, err
	}
	if err := add(flag("dehydration-graph-objects-fd", -1), "dehydration graph objects"); err != nil {
		return nil, err
	}
	if args.GraphRemote {
		fd := flag("dehydration-memory-remote-fd", -1)
		if fd < 0 {
			return nil, errors.New("remote dehydration restore requires a cold memory stream")
		}
		if err := add(fd, "cold memory"); err != nil {
			return nil, err
		}
	}
	for i := 0; i < targets; i++ {
		if err := add(flag("dehydration-targets-start-fd", -1)+i, "dehydration target"); err != nil {
			return nil, err
		}
	}
	if args.FilesystemConnections != filesystems {
		return nil, fmt.Errorf("dehydration restore configuration has %d filesystem streams, command inherited %d", args.FilesystemConnections, filesystems)
	}
	for i := 0; i < filesystems; i++ {
		if err := add(flag("dehydration-filesystems-start-fd", -1)+i, "dehydration filesystem stream"); err != nil {
			return nil, err
		}
	}
	return &args, nil
}

// embeddedFork forks the branch source of the family whose sandbox's own
// container is id as destinations, in ttcd's process, with the filesystem
// snapshot origins the authority assigned the new branches, and returns what
// runsc's fork prints. A copy of ttcd, which read them from a pipe, took
// longer to start than the fork of a small branch takes its Sentry.
func embeddedFork(root, id, source string, destinations []string, paused, quarantine, wipeOnFork bool, origins []boot.FilesystemOriginAssignment) ([]byte, error) {
	c, err := loadEmbeddedContainer(root, id, container.LoadOpts{SkipCheck: true})
	if err != nil {
		return nil, fmt.Errorf("loading container: %v", err)
	}
	var output any
	if len(destinations) == 1 {
		output, err = c.Sandbox.ForkBranch(&boot.ForkBranchArgs{Source: source, ID: destinations[0], Paused: paused, Quarantine: quarantine, WipeOnFork: wipeOnFork, FilesystemOrigins: origins})
	} else {
		output, err = c.Sandbox.ForkBranches(&boot.ForkBranchesArgs{Source: source, IDs: destinations, Paused: paused, Quarantine: quarantine, WipeOnFork: wipeOnFork, FilesystemOrigins: origins})
	}
	if err != nil {
		return nil, fmt.Errorf("timetravel fork failed: %v", err)
	}
	return json.Marshal(output)
}

// embeddedExec runs, in ttcd's process, the runsc exec that runtimeArgs, the
// runtime's flags, and execArgs, the exec's, describe: one whose input, if
// stdin is not nil, is read from stdin, and whose output is written to stdout
// and stderr, or discarded if they are nil, whether through its internal
// console or as its own stdio; a detached exec takes none. execFile is the
// executable execArgs' --exec-fd names, if any. Starting a copy of ttcd to
// run it costs more than the rest of the exec. It returns the status runsc
// exec would exit with, having written to stderr what it would.
func embeddedExec(runtimeArgs, execArgs []string, detach bool, stdin io.Reader, stdout, stderr io.Writer, execFile *os.File) int {
	status, err := embeddedExecFailure(runtimeArgs, execArgs, detach, stdin, stdout, stderr, execFile)
	if err != nil && stderr != nil {
		fmt.Fprintln(stderr, err)
	}
	return status
}

// embeddedExecFailure is embeddedExec, which returns the exec's failure, if it
// failed, for its caller to report, rather than writing it to stderr. A test
// has an exec fail.
var embeddedExecFailure = func(runtimeArgs, execArgs []string, detach bool, stdin io.Reader, stdout, stderr io.Writer, execFile *os.File) (int, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	status, err := runEmbeddedExec(runtimeArgs, execArgs, detach, stdin, stdout, stderr, execFile)
	if err != nil {
		return execFailureStatus(err), err
	}
	if status.Signaled() {
		return 128 + int(status.Signal()), nil
	}
	return status.ExitStatus(), nil
}

// execFailureStatus returns the status of an exec that failed with err, as
// Docker's exec gives it: 1 when the sandbox refused the exec's user or
// groups, which Docker's daemon refuses before it runs one; when the sandbox
// did not start its process, 126 if it may not run its executable or use its
// working directory and 127 if it found neither; and otherwise 128, what
// runsc exec exits with when a command fails.
func execFailureStatus(err error) int {
	var remote urpc.RemoteError
	if !errors.As(err, &remote) {
		// The sandbox gave no answer of its own: it may have gone, which
		// 128 lets the exec's caller find out.
		return 128
	}
	var userErr *runsccmd.ExecUserError
	if errors.As(err, &userErr) {
		return 1
	}
	var startErr *runsccmd.ExecStartError
	if !errors.As(err, &startErr) {
		return 128
	}
	// Docker's daemon looks at the runtime's message, as here at the
	// Sentry's.
	message := strings.ToLower(remote.Message)
	switch {
	case strings.Contains(message, "permission denied"), strings.Contains(message, "not a directory"):
		return 126
	case strings.Contains(message, "executable file not found"), strings.Contains(message, "no such file or directory"):
		return 127
	}
	return 128
}

func runEmbeddedExec(runtimeArgs, execArgs []string, detach bool, stdin io.Reader, stdout, stderr io.Writer, execFile *os.File) (unix.WaitStatus, error) {
	// The flags are the whole configuration: no spec TTC makes carries
	// annotations that change it.
	flags := flag.NewFlagSet("runsc", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	config.RegisterFlags(flags)
	if err := flags.Parse(runtimeArgs); err != nil {
		return 0, err
	}
	conf, err := config.NewFromFlags(flags)
	if err != nil {
		return 0, err
	}
	if detach {
		return runsccmd.ExecInProcess(conf, execArgs, nil, nil, nil, execFile)
	}
	// The input and output go through pipes, as they did through runsc
	// exec's own, which the Sentry copies from and to the console or gives
	// the process; ttcd copies them from and to the client.
	var input *os.File
	if stdin != nil {
		reader, writer, err := os.Pipe()
		if err != nil {
			return 0, err
		}
		// Closing the writer once the exec ends also ends the copy.
		defer reader.Close()
		defer writer.Close()
		go func() {
			_, _ = io.Copy(writer, stdin)
			_ = writer.Close()
		}()
		input = reader
	}
	var outputs []*os.File
	copied := make(chan struct{}, 2)
	defer func() {
		for _, output := range outputs {
			_ = output.Close()
		}
		for range outputs {
			<-copied
		}
	}()
	for _, w := range []io.Writer{stdout, stderr} {
		reader, writer, err := os.Pipe()
		if err != nil {
			return 0, err
		}
		outputs = append(outputs, writer)
		go func() {
			// A read takes what the pipe holds, 64 KiB; the wrapper keeps
			// io.CopyBuffer from reading 32 KiB at a time through
			// File.WriteTo.
			_, _ = io.CopyBuffer(w, struct{ io.Reader }{reader}, make([]byte, 64<<10))
			_ = reader.Close()
			copied <- struct{}{}
		}()
	}
	return runsccmd.ExecInProcess(conf, execArgs, input, outputs[0], outputs[1], execFile)
}
