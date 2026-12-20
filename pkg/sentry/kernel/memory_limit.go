// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strconv"
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/bufcharge"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/inet"
	"gvisor.dev/gvisor/pkg/sentry/mm"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// MemoryLimit is a limit on the memory of the Sentry and its application
// processes: that of the host cgroup that holds them, or of the host itself;
// see SetMemoryLimits.
type MemoryLimit struct {
	// Name says whose limit it is, as in "the host's limit".
	Name string

	// Total is the most memory and swap the cgroup may hold, or
	// math.MaxUint64 if its swap is unlimited.
	Total uint64

	// Memory is the most memory the cgroup may hold, swap aside.
	Memory uint64

	// Current, Stat and SwapCurrent are the cgroup's memory.current,
	// memory.stat and memory.swap.current files. SwapCurrent is nil if Total
	// limits memory alone.
	Current, Stat, SwapCurrent *os.File

	// HostMeminfo is the host's /proc/meminfo, or nil. With it, a cgroup that
	// may swap holds no more than the swap free on the host lets it; see
	// memoryLimiter.total.
	HostMeminfo *os.File

	// Host is true if the limit is the host's memory and swap, which
	// HostMeminfo tells, rather than a cgroup's: Total, Memory, Current, Stat
	// and SwapCurrent are unused.
	Host bool

	// Shared is true if processes other than the sandbox's count against the
	// limit, as they do against the host's, or a cgroup's that holds the
	// daemon and other sandboxes. Out of memory, the host kills the process
	// holding the most, which is the Sentry if the sandbox holds at least
	// half of what counts, and otherwise likely another, so the sandbox kills
	// one of its processes only then; see memoryLimiter.checkUsed.
	Shared bool
}

const (
	// memoryCheckInterval is how often a family over no more than its limit
	// checks what its cgroup holds, which may grow without its application
	// memory, as the Sentry's own does.
	memoryCheckInterval = 100 * time.Millisecond

	// memoryKillPollInterval is how often a family over its limit checks
	// whether it is within it again.
	memoryKillPollInterval = 2 * time.Millisecond

	// memoryKillGrace is how long a family over its limit waits for what it
	// holds to shrink, once nothing frees memory any more, before it kills
	// another process: the processes it killed for it have exited, and the
	// MemoryFile has released what they freed.
	memoryKillGrace = 250 * time.Millisecond

	// memoryKillPatience is how long a family over its limit waits for what
	// it holds to shrink while memory is being freed, before it kills another
	// process anyway: the processes it killed for it exit, or the MemoryFile
	// releases what was freed. The Sentry frees memory slowly when the host
	// has swapped its own out, as a cgroup that is full does: a process it
	// killed took 0.2 s to exit.
	memoryKillPatience = 2 * time.Second

	// memoryProgress is how much what a family holds must shrink to show
	// that its memory is being freed.
	memoryProgress = 1 << 20

	// oomScoreAdjMin is the oom_score_adj of a process its out-of-memory
	// killer never kills, OOM_SCORE_ADJ_MIN.
	oomScoreAdjMin = -1000
)

// freeSentryHeap returns the Sentry's free heap memory to the host, with what
// a collection finds dead: debug.FreeOSMemory, replaced in tests.
var freeSentryHeap = debug.FreeOSMemory

// sentryHeapFrees spaces the limiters' calls of freeSentryHeap; see
// memoryReclaim.freeHeap.
var sentryHeapFrees struct {
	mu sync.Mutex

	// last is when the last call returned.
	//
	// +checklocks:mu
	last time.Time
}

// goMemory keeps the Go runtime's soft memory limit (see
// debug.SetMemoryLimit) where the family nearest its limit would hold half
// the slack between the limit's threshold and the limit: what the runtime held
// as the family's limiter last checked, and what the family may still hold
// before it holds that much. What the runtime holds counts against the
// family's limits, so what it gains between two checks the family's room
// loses, and the next check leaves the soft limit where it was: the runtime
// collects its garbage as it allocates before it takes the family past that
// point. Left alone, the runtime collects its garbage only once its heap has
// grown by as much as was live after the last collection, and a family's
// limit sees the Sentry's heap only as its checks do, every 100 ms: under
// KVM, as 1,860 processes sharing the mappings of one program exited at once,
// each mapping that one of them removed copied the sets of the others' that
// the program's file kept (see memmap.MappingSet), and the Sentry's heap grew
// by 57 MiB within half a second, in a family limited to 256 MiB, with a slack
// of 32 MiB; the host could kill the Sentry, every branch with it. Far from
// its limits, a family's runtime collects as it would without one.
var goMemory struct {
	mu sync.Mutex

	// limits holds, for each family whose limiter checked it last within or
	// over a limit, the most that the family lets the runtime hold.
	//
	// +checklocks:mu
	limits map[*memoryLimiter]uint64

	// set is the soft memory limit last set, or zero if none was.
	//
	// +checklocks:mu
	set uint64

	// samples reads what the runtime holds; see goRuntimeMemory.
	//
	// +checklocks:mu
	samples [2]metrics.Sample
}

// setGoMemoryLimit sets the Go runtime's soft memory limit; it is
// debug.SetMemoryLimit, replaced in tests.
var setGoMemoryLimit = debug.SetMemoryLimit

// goRuntimeMemory returns the bytes of the host's memory that the Go runtime
// holds, as its soft memory limit counts them; it is replaced in tests.
//
// Preconditions: goMemory.mu is locked.
var goRuntimeMemory = func() uint64 {
	s := goMemory.samples[:] // +checklocksignore
	s[0].Name = "/memory/classes/total:bytes"
	s[1].Name = "/memory/classes/heap/released:bytes"
	metrics.Read(s)
	total, released := s[0].Value.Uint64(), s[1].Value.Uint64()
	return total - min(released, total)
}

// limitGoMemory records that the family lets the Go runtime hold room beyond
// what it holds now, or nothing that limits it if room is math.MaxUint64; it
// then sets the runtime's soft memory limit to the least that any family lets
// it hold (see goMemory). The family's checks, serialized by l.checkMu, call
// it.
//
// +checklocks:l.checkMu
func (l *memoryLimiter) limitGoMemory(room uint64) {
	goMemory.mu.Lock()
	defer goMemory.mu.Unlock()
	if room != math.MaxUint64 {
		if goMemory.limits == nil {
			goMemory.limits = make(map[*memoryLimiter]uint64)
		}
		held := min(goRuntimeMemory(), math.MaxInt64)
		goMemory.limits[l] = held + min(room, math.MaxInt64-held)
	} else {
		delete(goMemory.limits, l)
	}
	limit := uint64(math.MaxInt64)
	for _, n := range goMemory.limits {
		limit = min(limit, n)
	}
	// The limiter checks every 2 ms while a family is over its limit: a
	// change of less than 1 MiB waits.
	if set := goMemory.set; max(limit, set)-min(limit, set) >= 1<<20 {
		setGoMemoryLimit(int64(limit))
		goMemory.set = limit
	}
}

var memoryLimits struct {
	mu sync.Mutex

	// limits are what SetMemoryLimits set.
	//
	// +checklocks:mu
	limits []*MemoryLimit

	// limiters are the memoryLimiters of the application MemoryFiles of the
	// started Kernels.
	//
	// +checklocks:mu
	limiters map[*pgalloc.MemoryFile]*memoryLimiter
}

// SetMemoryLimits has each Kernel that starts afterwards keep its processes,
// with those of the other Kernels sharing its application MemoryFile, within
// limits, as Linux keeps a cgroup's processes within the cgroup's memory
// limit: when they would hold more than a limit allows, it kills the process
// holding the most memory, and they run no application code until they hold
// less.
//
// The host enforces the limits, and its out-of-memory killer would kill a
// process too, the stub of the one holding the most memory resident under
// systrap. But killing a stub frees nothing: the process's pages are in the
// MemoryFile until the Sentry releases them, and meanwhile the cgroup stays
// full, so that the host went on killing processes, a family's init among
// them, before the Sentry could free the first's. Under KVM, which has no
// stubs, it kills the Sentry, and every process of the sandbox with it, as it
// did under systrap too once the Sentry had mapped the most memory: a family
// with no limit of its own whose branches filled the host lost them all. The
// Sentry allocates each page an application may use before the application
// uses it, so it can kill first, and the processes it kills free their memory
// at once.
func SetMemoryLimits(limits ...MemoryLimit) {
	memoryLimits.mu.Lock()
	defer memoryLimits.mu.Unlock()
	memoryLimits.limits = nil
	for i := range limits {
		memoryLimits.limits = append(memoryLimits.limits, &limits[i])
	}
	if memoryLimits.limiters == nil {
		memoryLimits.limiters = make(map[*pgalloc.MemoryFile]*memoryLimiter)
	}
}

// limitMemory has k keep its processes within the limit SetMemoryLimit set,
// if any, with the other Kernels sharing its MemoryFile.
//
// Preconditions: k is starting.
func (k *Kernel) limitMemory() {
	memoryLimits.mu.Lock()
	if len(memoryLimits.limits) == 0 || k.memoryLimiter != nil {
		memoryLimits.mu.Unlock()
		return
	}
	l := memoryLimits.limiters[k.mf]
	if l == nil {
		l = &memoryLimiter{
			mf:      k.mf,
			kernels: make(map[*Kernel]struct{}),
		}
		for _, limit := range memoryLimits.limits {
			l.domains = append(l.domains, &memoryDomain{
				limit: limit,
				slack: memorySlack(limit.Total, k.applicationCores),
				cores: k.applicationCores,
			})
		}
		memoryLimits.limiters[k.mf] = l
	}
	l.add(k)
	k.memoryLimiter = l
	memoryLimits.mu.Unlock()
	// The family may allocate what its cgroup may still hold from now on,
	// rather than from the first periodic check.
	if !l.check() {
		l.outOfMemory()
	}
}

// bufferAccountingStack is a network stack whose endpoints count the bytes
// that their buffers hold against a memory limit; see package bufcharge.
type bufferAccountingStack interface {
	SetBufferAccounter(a bufcharge.Accounter)
}

// accountNetworkBuffers has the buffers of the stacks of k's network
// namespaces count against the commit limit of k's MemoryFile, as its pipes
// and unix sockets count through the contexts of the tasks that fill them;
// see package bufcharge. Each Kernel in a Sentry counts with its own
// MemoryFile, which live forks, distributed forks and dehydration give child
// Kernels of their own.
//
// Preconditions: k is starting.
func (k *Kernel) accountNetworkBuffers() {
	if k.rootNetworkNamespace == nil {
		return
	}
	for _, ns := range k.rootNetworkNamespace.RelatedNamespaces() {
		k.accountNetworkNamespaceBuffers(ns)
	}
}

// accountNetworkNamespaceBuffers has the buffers of ns's stack count against
// the commit limit of k's MemoryFile.
func (k *Kernel) accountNetworkNamespaceBuffers(ns *inet.Namespace) {
	if s, ok := ns.Stack().(bufferAccountingStack); ok && k.mf != nil {
		s.SetBufferAccounter(k.mf)
	}
}

// timeWaitEnder is a transport endpoint that can end its TIME-WAIT state
// early; see tcp.Endpoint.EndTimeWait.
type timeWaitEnder interface {
	EndTimeWait() bool
}

// endTimeWaits ends the TIME-WAIT state of the TCP connections in the stacks
// of k's network namespaces, as their timers do once they expire, and returns
// how many it ended.
func (k *Kernel) endTimeWaits() int {
	if k.rootNetworkNamespace == nil {
		return 0
	}
	ended := 0
	for _, ns := range k.rootNetworkNamespace.RelatedNamespaces() {
		// A namespace that the last of its users left destroys its stack,
		// which ends its connections.
		inode := ns.GetInode()
		if inode == nil || !inode.TryIncRef() {
			continue
		}
		if s := ns.Stack(); s != nil {
			for _, ep := range s.RegisteredEndpoints() {
				if tw, ok := ep.(timeWaitEnder); ok && tw.EndTimeWait() {
					ended++
				}
			}
		}
		inode.DecRef(k.SupervisorContext())
	}
	return ended
}

// unlimitMemory undoes limitMemory.
func (k *Kernel) unlimitMemory() {
	l := k.memoryLimiter
	if l == nil {
		return
	}
	k.memoryLimiter = nil
	memoryLimits.mu.Lock()
	defer memoryLimits.mu.Unlock()
	if l.remove(k) {
		delete(memoryLimits.limiters, l.mf)
	}
}

// memorySlack is what a family may commit beyond what a check of its cgroup
// saw before the next check: a fault's allocation, at most 2 MiB, for each
// application thread that may be running at once, and the Sentry's own
// growth. It is at most an eighth of the limit.
func memorySlack(total uint64, cores uint) uint64 {
	return min(16<<20+2<<20*uint64(cores), total/8)
}

// faultAllocMax is the most that a fault allocates, and the least room that a
// family within a limit has under it: a fault whose allocation would take the
// family past it allocates nothing, and faults again once the family is within
// its limits (see pgalloc.AllocOpts.Limited), which, with less room, it would
// be again and again.
const faultAllocMax = 2 << 20

// hostMemoryReserve is what a family leaves the host of its memory and swap,
// besides the slack: its other processes allocate too, which the family does
// not see until it checks again, and the host kills once it has none left.
func hostMemoryReserve(total uint64) uint64 {
	return min(total/64, 1<<30)
}

// memoryDomain is one of the limits a memoryLimiter keeps its family within.
type memoryDomain struct {
	limit *MemoryLimit

	// slack is memorySlack's for the limit's Total, and cores the family's
	// application cores, for the host's, whose total the limiter learns as
	// it checks.
	slack uint64
	cores uint

	// failed is true once reading the limit's files failed, when the limiter
	// leaves it to the host.
	failed bool

	// leftToHost is true while the family is over the limit, shared, holding
	// less than half of what counts against it, which the limiter leaves to
	// the host.
	leftToHost bool

	// buf holds what a check reads of the limit's files; the limiter's
	// checkMu serializes the checks. Allocating it for each check, every 2 ms
	// while the family is over its limit, made 8 MB of garbage a second.
	buf []byte
}

// scratch returns d's buffer for reading its limit's files.
func (d *memoryDomain) scratch() []byte {
	if d.buf == nil {
		d.buf = make([]byte, 16<<10)
	}
	return d.buf
}

// slackFor returns the slack of the domain, with total the most it can hold.
func (d *memoryDomain) slackFor(total uint64) uint64 {
	if d.limit.Host {
		return memorySlack(total, d.cores) + hostMemoryReserve(total)
	}
	return d.slack
}

// memoryLimiter keeps the processes of the Kernels sharing an application
// MemoryFile within the memory limits of their cgroup, the cgroups that hold
// it and the host; see SetMemoryLimits.
type memoryLimiter struct {
	mf *pgalloc.MemoryFile

	// domains are the limits. Only checks, serialized by checkMu, use their
	// mutable fields.
	domains []*memoryDomain

	// checkMu serializes checks, which read the limits' files.
	checkMu sync.Mutex

	// removed is true once the limiter has no Kernel left, when its checks
	// no longer limit the Go runtime's memory (see goMemory).
	//
	// +checklocks:checkMu
	removed bool

	mu sync.Mutex

	// kernels are the started Kernels sharing mf.
	//
	// +checklocks:mu
	kernels map[*Kernel]struct{}

	// stop, closed, stops the goroutine that checks the cgroup every
	// memoryCheckInterval.
	//
	// +checklocks:mu
	stop chan struct{}

	// oom, while the family is over its limit, is closed once it is within
	// it again.
	//
	// +checklocks:mu
	oom chan struct{}

	// ioWake, while the family is over its limit, is closed once it is
	// within it again, or once reclaim lets the tasks whose I/O waits for
	// memory allocate past it (see releaseIOWaiters), when another replaces
	// it; ioWaiters is how many tasks wait on it (see Task.WaitForMemory).
	//
	// +checklocks:mu
	ioWake chan struct{}
	// +checklocks:mu
	ioWaiters int

	// failed is true once reading what the MemoryFile has committed failed,
	// when the limiter leaves every limit to the host.
	//
	// +checklocks:mu
	failed bool

	// gaveUp is true while the family is over its limit with no process
	// left to kill, when the limiter leaves the limit to the host until the
	// family is within it again.
	//
	// +checklocks:mu
	gaveUp bool

	// victims are the processes the limiter killed last, and reclaimed is
	// what it knew of the memory being freed when it last stopped killing;
	// see startReclaim.
	//
	// +checklocks:mu
	victims []*ThreadGroup
	// +checklocks:mu
	reclaimed memoryReclaim
}

func (l *memoryLimiter) add(k *Kernel) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kernels[k] = struct{}{}
	if l.stop == nil {
		l.stop = make(chan struct{})
		go l.watch(l.stop) // S/R-SAFE: not saved; see Kernel.memoryLimiter.
	}
}

// remove removes k, and returns true if no Kernel is left.
func (l *memoryLimiter) remove(k *Kernel) bool {
	l.mu.Lock()
	delete(l.kernels, k)
	if len(l.kernels) != 0 {
		l.mu.Unlock()
		return false
	}
	if l.stop != nil {
		close(l.stop)
		l.stop = nil
	}
	l.mu.Unlock()
	// A check under way finishes first, and those that reclaim makes later
	// find the limiter removed: another limiter may limit mf by then.
	l.checkMu.Lock()
	defer l.checkMu.Unlock()
	l.removed = true
	l.mf.SetCommitLimit(0)
	l.limitGoMemory(math.MaxUint64)
	return true
}

// watch checks the cgroup every memoryCheckInterval until stop is closed.
func (l *memoryLimiter) watch(stop chan struct{}) {
	ticker := time.NewTicker(memoryCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if !l.check() {
				l.mu.Lock()
				gaveUp := l.gaveUp
				l.mu.Unlock()
				if !gaveUp {
					l.outOfMemory()
				}
			}
		}
	}
}

// waitForMemory blocks t, about to run application code, while its family is
// over its memory limit, after killing a process to bring it back within it.
func (k *Kernel) waitForMemory(t *Task) {
	l := k.memoryLimiter
	if l == nil {
		return
	}
	l.mu.Lock()
	oom, gaveUp := l.oom, l.gaveUp
	l.mu.Unlock()
	if oom == nil {
		if l.check() || gaveUp {
			return
		}
		oom = l.outOfMemory()
	}
	// Interrupted, as when it is killed, t goes back to the run loop.
	_ = t.Block(oom)
}

// WaitForMemory implements pgalloc.MemoryWaiter.WaitForMemory, for I/O
// whose allocation t's family's limit refused, as runApp waits for a fault's.
// It returns false, and the I/O allocates past the limit, if t was
// interrupted, if the family's reclaim let the I/O do so (see
// releaseIOWaiters), or if the family is within its limit (see
// waitForIOMemory).
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) WaitForMemory() bool {
	l := t.k.memoryLimiter
	if l == nil {
		return false
	}
	return l.waitForIOMemory(t.Block, t.interrupted)
}

// waitForIOMemory is Task.WaitForMemory for a task that block blocks until
// the channel it is passed is closed, or returns an error once the task is
// interrupted, which interrupted returns true after.
//
// A family that a check finds within its limit has room under it for a
// fault's allocation at least (see faultAllocMax), but the I/O's pages may be
// more, as two 2 MiB pages, and pages freed or reserved since the last check
// may have taken the room the limit had counted: such I/O, refused again and
// again in a family within its limit, allocates past it at once.
func (l *memoryLimiter) waitForIOMemory(block func(<-chan struct{}) error, interrupted func() bool) bool {
	wake, oom := l.waitForIO()
	if wake == nil {
		return false
	}
	err := block(wake)
	l.ioWaitDone()
	if err != nil {
		return false
	}
	select {
	case <-oom:
		return true
	default:
		// Released.
		return false
	}
}

// waitForIO returns the channel that a task whose I/O's pages the family's
// limit refused waits on, counting it as one of ioWaiters until it calls
// ioWaitDone, and the channel closed once the family is within its limit
// again, after starting to bring it back within it; or nil if the family is
// within its limit, or has left it to the host, when the I/O tries again.
func (l *memoryLimiter) waitForIO() (wake, oom chan struct{}) {
	l.mu.Lock()
	oom, gaveUp := l.oom, l.gaveUp
	l.mu.Unlock()
	if oom == nil {
		if l.check() || gaveUp {
			return nil, nil
		}
		oom = l.outOfMemory()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.oom != oom {
		// The family is within its limit again.
		return nil, nil
	}
	l.ioWaiters++
	return l.ioWake, oom
}

// ioWaitDone counts a task that waitForIO returned a channel to as waiting no
// more.
func (l *memoryLimiter) ioWaitDone() {
	l.mu.Lock()
	l.ioWaiters--
	l.mu.Unlock()
}

// releaseIOWaiters lets the tasks whose I/O waits for memory allocate past the
// family's limit, if there are some and no more than max, and returns true if
// it did.
func (l *memoryLimiter) releaseIOWaiters(max int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ioWake == nil || l.ioWaiters == 0 || l.ioWaiters > max {
		return false
	}
	close(l.ioWake)
	l.ioWake = make(chan struct{})
	return true
}

// ioReleaseMax returns how many tasks whose I/O waits for memory reclaim may
// let allocate past the limit c found the family over: half the room left
// under it, each allocating at most two 2 MiB pages.
func ioReleaseMax(c memoryCheck) int {
	if c.used >= c.total {
		return 0
	}
	return int((c.total - c.used) / 2 / (2 * faultAllocMax))
}

// OverMemoryLimit returns true if t's family may be over its memory limit,
// which runApp keeps it within before t runs application code again. A
// system call that allocates memory piece by piece, as copy_file_range(2)
// and sendfile(2) do when they copy into a file in memory, stops after the
// piece that takes the family past the limit, and returns what it has done,
// so that one call allocates at most a piece past it.
func (t *Task) OverMemoryLimit() bool {
	return t.k.mf.OverCommitLimit()
}

// CountKernelObjects counts n bytes that kernel objects t made hold, such as
// sockets, against its family's memory limit; see
// pgalloc.MemoryFile.CountKernelObjects.
func (t *Task) CountKernelObjects(n int64) {
	t.k.mf.CountKernelObjects(n)
}

const (
	// taskBirthBytes is what a task counts against its family's memory
	// limit as clone(2) makes it (see Task.CountKernelObjects): more than
	// the 19 KiB by which the cgroup holding the Sentry grew for each of a
	// thousand threads that a process made, under systrap and KVM.
	taskBirthBytes = 32 << 10

	// addressSpaceBirthBytes is what a new address space counts against its
	// family's memory limit beside its task's, as fork(2) makes it, or as a
	// process that vfork(2) made execs into it, with what the platform's
	// AddressSpace holds of the host's memory (see
	// platform.AddressSpaceHostMemory): more than the 66 KiB by which the
	// Sentry's memory grew for each of a thousand processes that a process
	// made, beside their tasks'.
	//
	// The Sentry's memory for tasks, and the host's for their address
	// spaces, counted against a family's limit only as its checks of the
	// cgroup saw it, every 100 ms: under KVM, a process making processes as
	// fast as it could, 3,600 a second, each holding 85 KiB, took a family
	// past its cgroup's limit of 256 MiB, and the host killed the Sentry.
	addressSpaceBirthBytes = 128 << 10
)

// countBirth counts a task that clone(2) made against t's family's memory
// limit, with a new address space unless it shares t's (see
// taskBirthBytes).
func (t *Task) countBirth(shareAddressSpace bool) {
	n := int64(taskBirthBytes)
	if !shareAddressSpace {
		n += t.k.addressSpaceBirth()
	}
	t.CountKernelObjects(n)
}

// addressSpaceBirth returns what a new address space counts against its
// family's memory limit; see addressSpaceBirthBytes.
func (k *Kernel) addressSpaceBirth() int64 {
	n := int64(addressSpaceBirthBytes)
	if h, ok := k.Platform.(platform.AddressSpaceHostMemory); ok {
		n += int64(h.AddressSpaceHostBytes())
	}
	return n
}

// used returns what the cgroup of d's limit holds that counts against it: its
// memory and swap, but the file cache and slab its memory reclaim may take. It
// also returns the swap.
func (d *memoryDomain) used() (uint64, uint64, error) {
	limit := d.limit
	current, err := readCgroupUint(limit.Current)
	if err != nil {
		return 0, 0, fmt.Errorf("reading memory.current: %w", err)
	}
	stat := d.scratch()
	n, err := limit.Stat.ReadAt(stat, 0)
	if err != nil && n == 0 {
		return 0, 0, fmt.Errorf("reading memory.stat: %w", err)
	}
	var reclaimable uint64
	for rest := stat[:n]; len(rest) != 0; {
		var line []byte
		line, rest = nextLine(rest)
		key, value, ok := bytes.Cut(line, []byte{' '})
		if !ok {
			continue
		}
		switch string(key) {
		case "active_file", "inactive_file", "slab_reclaimable":
			v, err := strconv.ParseUint(string(value), 10, 64)
			if err != nil {
				return 0, 0, fmt.Errorf("parsing memory.stat %s: %w", key, err)
			}
			reclaimable += v
		}
	}
	used := current - min(reclaimable, current)
	var swap uint64
	if limit.SwapCurrent != nil {
		swap, err = readCgroupUint(limit.SwapCurrent)
		if err != nil {
			return 0, 0, fmt.Errorf("reading memory.swap.current: %w", err)
		}
		used += swap
	}
	return used, swap, nil
}

// total returns the most memory and swap the cgroup of d's limit can hold,
// holding swap already: its limit, or, if the host has less swap free than
// the cgroup may yet use, its memory limit, the swap it holds and the host's
// free swap but the slack. Docker's default swap limit is as much again as
// the memory limit, which a host with little swap cannot give: a family
// limited to 8 GiB on a host with 3 GiB of swap free filled its cgroup at 11
// GiB, long before the 16 GiB the Sentry kept it within, and the host's
// out-of-memory killer killed the Sentry, every branch with it. The swap held
// back is for what the cgroup's kernel memory grows by while the family is
// over its limit, besides the slack it has for that: four processes at once
// filling a cgroup that way left the host 10 MiB of swap with a slack of 24
// MiB, and the host kills once it has none.
func (d *memoryDomain) total(swap uint64) (uint64, error) {
	limit := d.limit
	if limit.HostMeminfo == nil || limit.SwapCurrent == nil {
		return limit.Total, nil
	}
	free, err := readMeminfo(limit.HostMeminfo, d.scratch(), "SwapFree")
	if err != nil {
		return 0, fmt.Errorf("reading the host's free swap: %w", err)
	}
	free -= min(free, d.slack)
	if limit.Memory+swap+free < limit.Total {
		return limit.Memory + swap + free, nil
	}
	return limit.Total, nil
}

// hostUsed returns what counts against the host's memory and swap, which its
// /proc/meminfo f tells, read into buf (see readMeminfoFields): what the host
// does not have available, as the file cache and slab its memory reclaim may
// take are. It also returns the most they hold.
func hostUsed(f *os.File, buf []byte) (uint64, uint64, error) {
	var v [4]uint64
	if err := readMeminfoFields(f, buf, v[:], "MemTotal", "MemAvailable", "SwapTotal", "SwapFree"); err != nil {
		return 0, 0, fmt.Errorf("reading the host's memory: %w", err)
	}
	total := v[0] + v[2]
	return total - min(v[1], v[0]) - min(v[3], v[2]), total, nil
}

// use returns what counts against d's limit, as used or hostUsed returns, and
// the most it can hold.
func (d *memoryDomain) use() (uint64, uint64, error) {
	if d.limit.Host {
		return hostUsed(d.limit.HostMeminfo, d.scratch())
	}
	used, swap, err := d.used()
	if err != nil {
		return 0, 0, err
	}
	total, err := d.total(swap)
	if err != nil {
		return 0, 0, err
	}
	return used, total, nil
}

// domainUse is what counts against one of a family's limits, and the most it
// can hold, or why the family could not read them; see memoryLimiter.held.
type domainUse struct {
	used, total uint64
	err         error
}

// held returns what counts against each of the family's limits, with the most
// each can hold: what the cgroup, or the host, holds that counts, as use
// returns, and, against a limit of the family's own, what the family's
// MemoryFile has allocated but not committed, which the cgroup holds once the
// family's processes touch it, and against a shared limit the part of it that
// populations allocated. It also returns the bytes the MemoryFile accounted
// from which a commit limit counts, all of which count against the limits,
// and the bytes the family holds of what counts against a shared limit: those
// the MemoryFile has committed, and those that populations allocated. A limit
// the limiter has left to the host for good counts nothing.
//
// The MemoryFile accounts a page from its allocation, and the cgroup from its
// commit, which may come much later: the application commits the pages that a
// mmap(MAP_POPULATE) of more than 1 GiB, or mlockall, allocated as it touches
// them, with no fault the Sentry sees, as it does under KVM all those that a
// fault mapped, and a restore accounts all the memory restored, which the
// application loads as it touches it. A family that had allocated an 865 MiB
// populated mapping within its limit of 1 GiB, which its cgroup showed none
// of, was let allocate as much again by the next check, and the host killed
// the Sentry. A shared limit, which the family has not set, counts of what
// the family has allocated but not committed only what populations allocated
// that the host does not hold yet (see
// pgalloc.MemoryFile.PopulatedUncommitted), which Linux would have committed
// before the system call returned: the processes of stress-ng's mmapfork,
// each populating a mapping of nearly 1 GiB in a family whose enclosing
// cgroup held 6 GiB, had allocated 1.7 GiB that the cgroup did not show yet
// when the limiter checked, which let the family allocate as much again, and
// the host killed the Sentry. A family restored onto a host with less memory
// available than it restored would otherwise lose a process at once, though
// it may never load most of it, and a process would lose its memory for pages
// that madvise discarded, or that a fault allocated around the page it
// touched, which it may never touch.
func (l *memoryLimiter) held() (uses []domainUse, accounted, family uint64, err error) {
	// What populations allocated that the host does not hold yet, and what
	// the MemoryFile has committed, are read before what the limits' files
	// show, which a commit grows first, so that a commit meanwhile makes the
	// family seem to hold more, not less. A commit limit counts from the
	// fewer of the bytes the MemoryFile accounted as the populations' pages
	// were looked up and once all of them are read, so that it counts from
	// no page allocated meanwhile, which nothing here counts: a check of
	// mmapfork's families in a cgroup of 6 GiB, during which two populations
	// allocated 1 GiB, counted from the bytes accounted last, which held the
	// 1 GiB that nothing counted, and set a commit limit of 7.4 GiB; the
	// host then killed the Sentry. The pages it releases meanwhile, and
	// until the next check, count against that limit too (see
	// pgalloc.MemoryFile.SetCommitLimitFrom). A limit of the family's own
	// counts what is uncommitted of the more.
	populated, before := l.mf.PopulatedUncommitted()
	committed, err := l.mf.TotalUsage()
	if err != nil {
		return nil, 0, 0, fmt.Errorf("reading the memory committed: %w", err)
	}
	uses = make([]domainUse, len(l.domains))
	for i, d := range l.domains {
		if !d.failed {
			uses[i].used, uses[i].total, uses[i].err = d.use()
		}
	}
	after := l.mf.AccountedBytes()
	uncommitted := after - min(committed, after)
	populated = min(uncommitted, populated)
	for i, d := range l.domains {
		if d.limit.Shared {
			uses[i].used += populated
		} else {
			uses[i].used += uncommitted
		}
	}
	// What populations allocated is the family's, as what it has committed
	// is: a family that had committed little yet of the mappings of nearly
	// 4 GB that mmapfork populated on a host with 470 GB free, in a cgroup of
	// 6 GiB, seemed to hold less than half of what counted against its
	// limit, left the limit to the host (see checkUsed), and lost its Sentry.
	return uses, min(before, after), committed + populated, nil
}

// readMeminfo returns the field of a /proc/meminfo, in bytes, read into buf
// (see readMeminfoFields).
func readMeminfo(f *os.File, buf []byte, field string) (uint64, error) {
	var v [1]uint64
	if err := readMeminfoFields(f, buf, v[:], field); err != nil {
		return 0, err
	}
	return v[0], nil
}

// readMeminfoFields reads the fields of a /proc/meminfo into values, in bytes,
// in the order given, reading the file into buf, or into a buffer of its own
// if buf is nil.
func readMeminfoFields(f *os.File, buf []byte, values []uint64, fields ...string) error {
	if buf == nil {
		buf = make([]byte, 16<<10)
	}
	n, err := f.ReadAt(buf, 0)
	if err != nil && n == 0 {
		return err
	}
	// found has bit i set once fields[i] is read.
	var found uint64
	for rest := buf[:n]; len(rest) != 0; {
		var line []byte
		line, rest = nextLine(rest)
		key, value, ok := bytes.Cut(line, []byte{':'})
		if !ok {
			continue
		}
		i := slices.Index(fields, string(key))
		if i < 0 {
			continue
		}
		// As in "SwapFree:        3036312 kB".
		number, unit, ok := bytes.Cut(bytes.TrimSpace(value), []byte{' '})
		if !ok || string(bytes.TrimSpace(unit)) != "kB" {
			return fmt.Errorf("parsing %s %q", fields[i], value)
		}
		kib, err := strconv.ParseUint(string(number), 10, 64)
		if err != nil {
			return fmt.Errorf("parsing %s: %w", fields[i], err)
		}
		values[i] = kib << 10
		found |= 1 << i
	}
	for i, field := range fields {
		if found&(1<<i) == 0 {
			return fmt.Errorf("no %s", field)
		}
	}
	return nil
}

// nextLine returns the first line of b, and what follows it.
func nextLine(b []byte) (line, rest []byte) {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return b[:i], b[i+1:]
	}
	return b, nil
}

func readCgroupUint(f *os.File) (uint64, error) {
	var buf [32]byte
	n, err := f.ReadAt(buf[:], 0)
	if err != nil && n == 0 {
		return 0, err
	}
	return strconv.ParseUint(string(bytes.TrimSpace(buf[:n])), 10, 64)
}

// check returns false if the family is over one of its limits. Otherwise it
// lets the family allocate as much as it may still hold within all of them
// before it checks again.
func (l *memoryLimiter) check() bool {
	return l.checkUsed().within
}

// memoryCheck is what a check found of the limit the family is over, or, if
// it is within all of them, of the one it is nearest: what counts against the
// limit, the most it can hold, whose it is, and whether other processes share
// it. within is false in the first case; the limit is unknown if the family is
// within no limit.
type memoryCheck struct {
	used, total uint64
	name        string
	shared      bool
	within      bool
}

// checkUsed is check, and also returns what it found of the limit the family
// is over or nearest; see held. A family is over a limit once it is within
// faultAllocMax of the limit less its slack.
//
// A family over a shared limit holding less than half of what counts against
// it is within it, which it leaves to the host until it is within it again:
// the host would kill one of its other processes, holding more than the
// Sentry, or the family would kill one process after another, all of them
// holding less than what fills the limit.
func (l *memoryLimiter) checkUsed() memoryCheck {
	l.checkMu.Lock()
	defer l.checkMu.Unlock()
	if l.removed {
		return memoryCheck{within: true}
	}
	l.mu.Lock()
	failed := l.failed
	l.mu.Unlock()
	if failed {
		l.limitGoMemory(math.MaxUint64)
		return memoryCheck{within: true}
	}
	uses, accounted, family, err := l.held()
	if err != nil {
		log.Warningf("Leaving the family's memory limits to the host: %v", err)
		l.mu.Lock()
		l.failed = true
		l.mu.Unlock()
		l.mf.SetCommitLimit(0)
		l.limitGoMemory(math.MaxUint64)
		return memoryCheck{within: true}
	}
	nearest := memoryCheck{within: true}
	room := uint64(math.MaxUint64)
	// goRoom is the least that a limit lets the Go runtime gain; see goMemory.
	goRoom := uint64(math.MaxUint64)
	for i, d := range l.domains {
		if d.failed {
			continue
		}
		u := uses[i]
		if u.err != nil {
			log.Warningf("Leaving %s to the host: %v", d.limit.Name, u.err)
			d.failed = true
			continue
		}
		threshold := u.total - min(d.slackFor(u.total), u.total/8)
		// mid is halfway from the threshold to the limit.
		mid := threshold + (u.total-threshold)/2
		if u.used+faultAllocMax > threshold {
			if !d.limit.Shared || family >= u.used-min(family, u.used) {
				d.leftToHost = false
				l.limitGoMemory(mid - min(u.used, mid))
				return memoryCheck{used: u.used, total: u.total, name: d.limit.Name, shared: d.limit.Shared}
			}
			if !d.leftToHost {
				log.Warningf("Out of memory, %d MiB counting against %s of %d MiB, %d MiB of them the family's: leaving it to the host", u.used>>20, d.limit.Name, u.total>>20, family>>20)
				d.leftToHost = true
			}
			continue
		}
		d.leftToHost = false
		goRoom = min(goRoom, mid-u.used)
		if threshold-u.used < room {
			room = threshold - u.used
			nearest = memoryCheck{used: u.used, total: u.total, name: d.limit.Name, within: true}
		}
	}
	if room == math.MaxUint64 {
		l.mf.SetCommitLimit(0)
		l.limitGoMemory(math.MaxUint64)
	} else {
		l.mf.SetCommitLimitFrom(accounted, room)
		l.limitGoMemory(goRoom)
	}
	l.mu.Lock()
	l.gaveUp = false
	l.mu.Unlock()
	return nearest
}

// outOfMemory starts bringing the family back within its limit, unless it is
// doing so already, and returns a channel closed once it is.
func (l *memoryLimiter) outOfMemory() chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.oom == nil {
		l.oom = make(chan struct{})
		l.ioWake = make(chan struct{})
		// Every task about to run application code waits.
		l.mf.SetCommitLimit(1)
		go l.reclaim(l.oom) // S/R-SAFE: not saved; see Kernel.memoryLimiter.
	}
	return l.oom
}

// reclaim kills processes until the family is within its limit, then closes
// done. It kills one only once nothing frees memory any more, as Linux's
// out-of-memory killer waits for its victim's memory to be freed; once the
// family's MemoryFile keeps no restored memory that no branch uses, which it
// frees first, as Linux frees its page cache before it kills; over a limit of
// the family's own, once its processes keep no pages that they discarded and
// that nothing holds, which such a limit counts and Linux does not (see
// mm.MemoryManager.ReleaseDiscarded); once the platform keeps nothing for
// reuse, such as systrap's stub processes (see releasePlatformCaches); and
// once the Sentry has returned its free heap memory to the host since
// reclaim last killed, having first ended the TIME-WAIT state of the family's
// TCP connections, which Linux keeps in far less memory (see
// memoryReclaim.freeHeap).
//
// A rehydration restores a branch's memory in units that the family keeps
// for its later restores of the same image, and a write copies its page out
// of its unit. A unit every page of which was copied or freed stays until
// ttcd frees it, which only a standalone daemon does, every 30 s: a process
// that rewrote the 700 MiB it held after a rehydrate, within its family's
// limit of 1 GiB, was killed, its copies and the units they replaced holding
// twice that.
func (l *memoryLimiter) reclaim(done chan struct{}) {
	victims, r := l.startReclaim(time.Now())
	defer func() {
		l.mu.Lock()
		l.oom = nil
		wake := l.ioWake
		l.ioWake = nil
		l.victims, l.reclaimed = victims, r
		l.mu.Unlock()
		// The tasks whose I/O waits see the family within its limit as they
		// wake.
		close(done)
		close(wake)
	}()
	// waitingSince, unless zero, is when reclaim found the only processes to
	// kill in paused branches.
	var waitingSince time.Time
	for {
		c := l.checkUsed()
		if c.within {
			return
		}
		now := time.Now()
		// What the units free is released as waste, which stalled waits
		// for.
		if r.stalled(now, c.used, allExited(victims), l.mf.HasWaste()) && l.mf.ReclaimUnusedSparseChunks() == 0 && (c.shared || l.releaseDiscarded() == 0) && !r.releaseCaches(now, l.releasePlatformCaches) && !r.freeHeap(now, l.endTimeWaits) {
			// The processes killed last may wait to exit for a lock that a
			// task whose I/O waits for memory holds, taken by its system
			// call before the I/O; Linux would not wait for another
			// process there. Before killing another, reclaim lets the few
			// tasks that wait allocate past the limit, once, and waits
			// for the victims again.
			if !r.ioReleased && !allExited(victims) && l.releaseIOWaiters(ioReleaseMax(c)) {
				r.ioReleased = true
				r.progressAt = now
				time.Sleep(memoryKillPollInterval)
				continue
			}
			killed, paused := l.kill(c)
			if len(killed) == 0 && paused {
				// The processes to kill are in paused branches, as a branch
				// is while it forks or checkpoints. None of them runs its
				// code meanwhile, nor does any other process, as each waits
				// for memory: kill once they resume. Leaving the limit to
				// the host would let every process run as they resumed: a
				// family running stress-ng's mmapfork in a cgroup of 6 GiB,
				// over its limit while a branch of it forked, populated
				// another 958 MiB once the fork resumed it, and the host
				// killed the Sentry, every branch with it.
				if waitingSince.IsZero() {
					waitingSince = now
					log.Warningf("Out of memory, with the processes to kill in paused branches: waiting for them to resume to keep within %s of %d MiB", c.name, c.total>>20)
				}
				// A branch a user paused may stay paused for long.
				poll := memoryKillPollInterval
				if now.Sub(waitingSince) >= memoryKillPatience {
					poll = memoryCheckInterval
				}
				time.Sleep(poll)
				continue
			}
			waitingSince = time.Time{}
			if len(killed) == 0 {
				// Nothing more to kill: the host's limit decides.
				log.Warningf("Out of memory, with no process to kill: leaving %s of %d MiB to the host", c.name, c.total>>20)
				l.mu.Lock()
				l.gaveUp = true
				l.mu.Unlock()
				l.mf.SetCommitLimit(0)
				return
			}
			victims = killed
			r = memoryReclaim{killed: true, killedAt: now, least: c.used, progressAt: now}
		}
		time.Sleep(memoryKillPollInterval)
	}
}

// releasePlatformCaches has the family's platform release what it keeps for
// reuse (see platform.CacheReleaser), as Linux frees its caches before it
// kills a process, and returns true if it kept anything.
func (l *memoryLimiter) releasePlatformCaches() bool {
	for _, k := range l.kernelList() {
		if c, ok := k.Platform.(platform.CacheReleaser); ok {
			return c.ReleaseCaches()
		}
	}
	return false
}

// kernelList returns the family's Kernels.
func (l *memoryLimiter) kernelList() []*Kernel {
	l.mu.Lock()
	defer l.mu.Unlock()
	kernels := make([]*Kernel, 0, len(l.kernels))
	for k := range l.kernels {
		kernels = append(kernels, k)
	}
	return kernels
}

// releaseDiscarded frees the pages that the family's processes discarded and
// that nothing holds, in each of its Kernels (see Kernel.releaseDiscarded),
// and returns how many bytes it freed.
func (l *memoryLimiter) releaseDiscarded() uint64 {
	var freed uint64
	for _, k := range l.kernelList() {
		freed += k.releaseDiscarded()
	}
	if freed != 0 {
		log.Infof("Out of memory: freed %d MiB of pages that the family's processes discarded", freed>>20)
	}
	return freed
}

// endTimeWaits ends the TIME-WAIT state of the TCP connections in the network
// stacks of the family's Kernels (see Kernel.endTimeWaits), and returns how
// many it ended. Their endpoints are then dead in the Sentry's heap, which
// reclaim returns to the host next (see memoryReclaim.freeHeap).
//
// Linux keeps a connection in TIME-WAIT, for 60 s, as a socket of 280 bytes,
// freeing the rest of a closed socket's 2.4 KiB, and keeps at most
// tcp_max_tw_buckets of them, 262,144, in a network namespace, beyond which a
// connection closes without one. Netstack keeps the connection's whole
// endpoint, about 4.5 KiB, which the family's cgroup holds: a process that
// opened and closed TCP connections over loopback, of which Linux had it make
// 400,000 in 19 s within a cgroup of 256 MiB, was killed before it had made
// 40,000 in a family limited to 256 MiB.
func (l *memoryLimiter) endTimeWaits() int {
	ended := 0
	for _, k := range l.kernelList() {
		ended += k.endTimeWaits()
	}
	if ended != 0 {
		log.Infof("Out of memory: ended the TIME-WAIT state of %d TCP connections", ended)
	}
	return ended
}

// startReclaim returns the processes that a reclaim starting at now waits
// for, and its state: those the limiter killed last and what it knew of the
// memory being freed, while they may still free memory. The family may have
// been within its limit for a moment since it killed them, as what its cgroup
// holds goes down and up while the host swaps the Sentry's own memory out and
// in, but their memory is still to be freed, and Linux's out-of-memory killer
// kills no other process while its victim exits. The reclaim may return the
// Sentry's free heap memory to the host again, as what is dead in it may have
// grown since.
func (l *memoryLimiter) startReclaim(now time.Time) ([]*ThreadGroup, memoryReclaim) {
	l.mu.Lock()
	victims, r := l.victims, l.reclaimed
	l.mu.Unlock()
	if len(victims) == 0 || (allExited(victims) && now.Sub(r.killedAt) >= memoryKillPatience) {
		return nil, memoryReclaim{least: math.MaxUint64}
	}
	r.heapFreed = false
	return victims, r
}

// memoryReclaim is what reclaim knows of the memory being freed since it last
// killed.
type memoryReclaim struct {
	// killed is true once reclaim has killed, and killedAt is when it last
	// did.
	killed   bool
	killedAt time.Time

	// least is the least the family has held since reclaim last killed, and
	// progressAt is when what it held last shrank by memoryProgress.
	least      uint64
	progressAt time.Time

	// settledAt, unless zero, is when nothing freed memory any more.
	settledAt time.Time

	// cachesReleasedAt, unless zero, is when the platform last released
	// what it kept for reuse; see releaseCaches.
	cachesReleasedAt time.Time

	// heapFreed is true once reclaim has returned the Sentry's free heap
	// memory to the host since it last killed; see freeHeap.
	heapFreed bool

	// ioReleased is true once reclaim has let the tasks whose I/O waits for
	// memory allocate past the limit since it last killed; see
	// releaseIOWaiters.
	ioReleased bool
}

// releaseCaches has the family's platform release what it keeps for reuse,
// with release, and returns true if it kept anything, or if it last did less
// than memoryKillGrace ago: the host frees that memory as the platform's
// processes exit, which reclaim waits for before it kills, as it waits for
// its victims' memory (see stalled). systrap kills the stubs it kept, and
// then reaps them one at a time.
func (r *memoryReclaim) releaseCaches(now time.Time, release func() bool) bool {
	if release() {
		r.cachesReleasedAt = now
		return true
	}
	return !r.cachesReleasedAt.IsZero() && now.Sub(r.cachesReleasedAt) < memoryKillGrace
}

// freeHeap returns the Sentry's free heap memory to the host, with what a
// collection finds dead, unless reclaim has since it last killed, and returns
// true if reclaim should check the family again before it kills: it did, or
// it is to once a call made for another family, or before this one last
// killed, is memoryKillGrace old. It first calls endTimeWaits, which ends the
// TIME-WAIT state of the family's TCP connections, whose endpoints are then
// dead too.
//
// Linux frees the memory of a kernel object as the object is freed: a
// process's sockets count against its cgroup no more once it exits. The
// Sentry's objects count until the Go runtime collects them, and their memory
// returns to the host only once the runtime holds more than twice what is
// live: a process that made 90,000 UDP sockets in a family limited to 256 MiB
// was killed, and the limiter, which found the family still over its limit
// 250 ms after the process exited, killed init, as it did after processes
// that made 60,000 TCP sockets, 10,000 TCP connections or 150,000 memfds.
//
// A collection takes longer the more the Sentry holds live, and the runtime
// collects on its own as it allocates: the calls, which the Sentry's families
// share as they share its heap, are memoryKillGrace apart at least.
func (r *memoryReclaim) freeHeap(now time.Time, endTimeWaits func() int) bool {
	if r.heapFreed {
		return false
	}
	sentryHeapFrees.mu.Lock()
	defer sentryHeapFrees.mu.Unlock()
	if now.Sub(sentryHeapFrees.last) < memoryKillGrace {
		return true
	}
	r.heapFreed = true
	endTimeWaits()
	freeSentryHeap()
	sentryHeapFrees.last = time.Now()
	return true
}

// stalled returns true if reclaim should kill, with the family holding used at
// now: if nothing will bring it back within its limit. exited is true if the
// processes reclaim killed last have exited, and waste is true if the
// MemoryFile has yet to release memory freed.
func (r *memoryReclaim) stalled(now time.Time, used uint64, exited, waste bool) bool {
	if used+memoryProgress <= r.least {
		r.least, r.progressAt = used, now
	}
	if !exited || waste {
		// Memory is being freed: the killed processes' as they exit, and
		// what was freed as the MemoryFile releases it, which Linux would
		// have freed at once.
		r.settledAt = time.Time{}
		return now.Sub(r.progressAt) >= memoryKillPatience
	}
	if !r.killed {
		return true
	}
	if r.settledAt.IsZero() {
		r.settledAt = now
	}
	// Give what the cgroup holds time to show the memory freed.
	since := r.progressAt
	if r.settledAt.After(since) {
		since = r.settledAt
	}
	return now.Sub(since) >= memoryKillGrace
}

func allExited(tgs []*ThreadGroup) bool {
	for _, tg := range tgs {
		exited := false
		tg.WithTaskSetRLock(func() { exited = tg.liveTasks == 0 })
		if !exited {
			return false
		}
	}
	return true
}

// kill kills the process Linux's out-of-memory killer would, out of memory
// within the limit c found the family over: the one with the most memory
// resident, as its oom_score_adj weighs it, of those it may kill, in Kernels
// that are not paused, and every other process sharing its memory. It
// reports the kill as Linux does, in the kernel log and memory.events (see
// Kernel.reportOOMKill). It returns the processes killed, and whether a
// paused Kernel holds a process it may kill.
func (l *memoryLimiter) kill(c memoryCheck) (killed []*ThreadGroup, paused bool) {
	total := c.total
	kernels := l.kernelList()
	type candidate struct {
		k      *Kernel
		tg     *ThreadGroup
		leader *Task
		mm     *mm.MemoryManager
		adj    int32
	}
	var candidates []candidate
	for _, k := range kernels {
		// A paused branch's processes would free nothing until it resumed.
		kPaused := k.IsPaused()
		k.tasks.mu.RLock()
		for tg := range k.tasks.Root.tgids {
			leader := tg.leader
			if leader == nil || tg.liveTasks == 0 {
				continue
			}
			tg.signalHandlers.mu.Lock()
			exiting := tg.exiting
			tg.signalHandlers.mu.Unlock()
			if exiting {
				continue
			}
			leader.mu.Lock()
			m := leader.image.MemoryManager
			leader.mu.Unlock()
			if m == nil {
				continue
			}
			adj := tg.oomScoreAdj.Load()
			if kPaused {
				paused = paused || adj != oomScoreAdjMin
				continue
			}
			candidates = append(candidates, candidate{k: k, tg: tg, leader: leader, mm: m, adj: adj})
		}
		k.tasks.mu.RUnlock()
	}
	var victim *candidate
	var victimRSS uint64
	victimPoints := int64(math.MinInt64)
	for i := range candidates {
		c := &candidates[i]
		if c.adj == oomScoreAdjMin {
			continue
		}
		rss := c.mm.ResidentSetSize()
		if points := int64(rss) + int64(c.adj)*int64(total/1000); points > victimPoints {
			victim, victimRSS, victimPoints = c, rss, points
		}
	}
	if victim == nil {
		return nil, paused
	}
	victim.k.reportOOMKill(victim.tg, victim.leader, victim.mm, !c.shared)
	for i := range candidates {
		if c := &candidates[i]; c.mm == victim.mm {
			c.tg.oomKilled.Store(true)
			c.tg.SendSignal(SignalInfoPriv(linux.SIGKILL))
			killed = append(killed, c.tg)
		}
	}
	log.Warningf("Out of memory: killed process %d with %d MiB resident, and %d others sharing its memory, to keep within %s of %d MiB", victim.tg.ID(), victimRSS>>20, len(killed)-1, c.name, total>>20)
	return killed, paused
}
