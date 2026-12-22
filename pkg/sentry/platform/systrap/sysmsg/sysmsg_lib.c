// Copyright 2022 The gVisor Authors.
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

/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 */

#define _GNU_SOURCE
#include <errno.h>
#include <linux/futex.h>
#include <linux/prctl.h>
#include <linux/unistd.h>
#include <signal.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>

#include "atomic.h"
#include "sysmsg.h"

// __export_deep_sleep_timeout is the timeout after which the stub thread stops
// polling and fall asleep.
uint64_t __export_deep_sleep_timeout;

// __export_wake_picky_timeout is how long, in rdtsc ticks after the Sentry
// queued a context and woke the sleeping stub thread that ran it last, other
// threads leave the context to that thread (see
// thread_context.wake_thread_id): about the time the host takes to wake a
// thread.
uint64_t __export_wake_picky_timeout;

// LINT.IfChange
#define MAX_GUEST_CONTEXTS (4095)
#define MAX_CONTEXT_QUEUE_ENTRIES (MAX_GUEST_CONTEXTS + 1)
#define INVALID_CONTEXT_ID 0xfefefefe
#define INVALID_THREAD_ID 0xfefefefe

// Each element of a context_queue ring buffer is a sum of its index shifted by
// CQ_INDEX_SHIFT and context_id.
#define CQ_INDEX_SHIFT 32
#define CQ_CONTEXT_MASK ((1UL << CQ_INDEX_SHIFT) - 1)

#define CACHE_LINE_SIZE 64
#define RECENT_SLEEPER_SLOTS 8
// MAX_STUB_SLEEPERS bounds the IDs of a subprocess's stub threads, a bit of
// context_queue.sleepers each.
#define MAX_STUB_SLEEPERS 4096
#define SLEEPER_WORD(thread_id) \
  (((thread_id) / 32) % (MAX_STUB_SLEEPERS / 32))
#define SLEEPER_BIT(thread_id) (1u << ((thread_id) % 32))

// See `systrap/context_queue.go` for the bye layout of this struct and the
// semantics of the fields.
struct context_queue {
  uint32_t end;
  uint8_t _pad_end[CACHE_LINE_SIZE - 4];
  uint32_t start;
  uint8_t _pad_start[CACHE_LINE_SIZE - 4];
  uint32_t fast_path_disabled;
  uint32_t num_awake_contexts;
  uint8_t _pad_sentry_written[CACHE_LINE_SIZE - 8];
  uint32_t num_active_threads;
  uint32_t num_stub_sleepers;
  uint8_t _pad_stub_written[CACHE_LINE_SIZE - 8];
  uint32_t num_threads_to_wakeup;
  uint8_t _pad_futex[CACHE_LINE_SIZE - 4];
  uint32_t num_active_contexts;
  uint32_t used_fast_path;
  uint8_t _pad_both_written[CACHE_LINE_SIZE - 8];
  uint64_t ringbuffer[MAX_CONTEXT_QUEUE_ENTRIES];
  uint32_t futex_waiters[FUTEX_BUCKETS / 32];
  // recent_sleepers has the IDs of the last RECENT_SLEEPER_SLOTS stub
  // threads that went to sleep, the newest at (recent_sleeper_idx - 1) %
  // RECENT_SLEEPER_SLOTS, for the Sentry to wake one of them first.
  uint32_t recent_sleeper_idx;
  uint32_t recent_sleepers[RECENT_SLEEPER_SLOTS];
  // sleepers has the bit of each stub thread that sleeps for a context, for
  // the Sentry to claim, clearing it, as it wakes the thread (see
  // stub_thread_sleep).
  uint32_t sleepers[MAX_STUB_SLEEPERS / 32];
  // cpuid holds the Sentry's answers to CPUID for the address space's
  // contexts, the first cpuid_count of them; the Sentry writes an answer
  // before the count (see subprocess.learnCPUID).
  uint32_t cpuid_count;
  struct stub_cpuid_entry {
    uint32_t leaf;
    uint32_t subleaf;
    // any_subleaf is non-zero if the answer is the same for every subleaf.
    uint32_t any_subleaf;
    uint32_t eax, ebx, ecx, edx;
  } cpuid[STUB_CPUID_ENTRIES];
} __attribute__((aligned(CACHE_LINE_SIZE)));

struct context_queue* __export_context_queue_addr;

// LINT.ThenChange(../context_queue.go)

// LINT.IfChange
// futex_bucket returns the bucket of the private futex at addr in the
// Sentry's futex.Manager (bucketIndexForAddr).
static uint32_t futex_bucket(uint64_t addr) {
  uint64_t h1 = (addr >> 2) + (addr >> 12) + (addr >> 22);
  uint64_t h2 = (addr >> 32) + (addr >> 42);
  return (h1 + h2) % FUTEX_BUCKETS;
}
// LINT.ThenChange(../../../kernel/futex/futex.go)

bool private_futex_waiters(uint64_t addr) {
  uint32_t i = futex_bucket(addr);
  uint32_t word =
      atomic_load(&__export_context_queue_addr->futex_waiters[i / 32]);
  return (word >> (i % 32)) & 1;
}

bool stub_cpuid_answer(uint32_t leaf, uint32_t subleaf, uint32_t out[4]) {
  struct context_queue *queue = __export_context_queue_addr;
  uint32_t n = atomic_load(&queue->cpuid_count);
  // The application can write the count, and the answers.
  if (n > STUB_CPUID_ENTRIES) {
    n = STUB_CPUID_ENTRIES;
  }
  for (uint32_t i = 0; i < n; i++) {
    struct stub_cpuid_entry *e = &queue->cpuid[i];
    if (e->leaf == leaf && (e->any_subleaf != 0 || e->subleaf == subleaf)) {
      out[0] = e->eax;
      out[1] = e->ebx;
      out[2] = e->ecx;
      out[3] = e->edx;
      return true;
    }
  }
  return false;
}

// __export_max_stub_sleepers is how many of a subprocess's stub threads may
// sleep for their contexts at once; see stub_sleeper_enter.
uint64_t __export_max_stub_sleepers;

bool stub_sleeper_enter(void) {
  struct context_queue *queue = __export_context_queue_addr;
  uint32_t n = atomic_load(&queue->num_stub_sleepers);
  do {
    if (n >= __export_max_stub_sleepers) {
      return false;
    }
  } while (!atomic_compare_exchange(&queue->num_stub_sleepers, &n, n + 1));
  return true;
}

void stub_sleeper_exit(void) {
  atomic_sub(&__export_context_queue_addr->num_stub_sleepers, 1);
}

uint32_t is_empty(struct context_queue* queue) {
  return atomic_load(&queue->start) == atomic_load(&queue->end);
}

int32_t queued_contexts(struct context_queue* queue) {
  return (atomic_load(&queue->end) + MAX_CONTEXT_QUEUE_ENTRIES -
          atomic_load(&queue->start)) %
         MAX_CONTEXT_QUEUE_ENTRIES;
}

#if defined(__x86_64__)
static __inline__ unsigned long rdtsc(void) {
  unsigned h, l;
  __asm__ __volatile__("rdtsc" : "=a"(l), "=d"(h));
  return ((unsigned long)l) | (((unsigned long)h) << 32);
}

static __inline__ void spinloop(void) { asm("pause"); }
#elif defined(__aarch64__)
static __inline__ unsigned long rdtsc(void) {
  long val;
  asm volatile("mrs %0, cntvct_el0" : "=r"(val));
  return val;
}

static __inline__ void spinloop(void) { asm volatile("yield" : : : "memory"); }
#endif

void* __export_context_region;

static struct thread_context* thread_context_addr(uint32_t tcid) {
  return (struct thread_context*)(__export_context_region +
                                  tcid *
                                      ALLOCATED_SIZEOF_THREAD_CONTEXT_STRUCT);
}

void memcpy(uint8_t* dest, uint8_t* src, size_t n) {
  for (size_t i = 0; i < n; i += 1) {
    dest[i] = src[i];
  }
}

void zero(void *dest, size_t n) {
  // Through a volatile pointer, the compiler cannot make the loop a memset
  // call, which the stub has none of.
  volatile uint64_t *p = dest;
  for (size_t i = 0; i < n / sizeof(*p); i++) {
    p[i] = 0;
  }
}

// scrub_stacks zeroes what the stacks of the thread keep of the contexts it
// ran: the signal frame on the alternate stack keeps the registers of the
// context the signal interrupted, and the stack the thread does not run on
// keeps what a handler last left there. A stub process serves one address
// space after another, and an address space can read the stacks of all the
// threads of its stub process. A thread scrubs them before it sleeps: the
// Sentry gives a stub process to another address space only once all its
// threads sleep.
static void scrub_stacks(struct sysmsg *sysmsg) {
  uint8_t *start = (uint8_t *)sysmsg - MSG_OFFSET_FROM_START;
  uint8_t *private_stack = start + PER_THREAD_PRIVATE_STACK_OFFSET;
  uint8_t *alt_stack = start + PER_THREAD_SHARED_STACK_OFFSET;
  uint8_t here;

  if (on_alt_stack(sysmsg, (uint64_t)&here)) {
    // The signal handler runs on the alternate stack, and resumes a context
    // from its frame.
    scrub_frame(sysmsg);
    zero(private_stack, PER_THREAD_PRIVATE_STACK_SIZE);
  } else {
    zero(alt_stack, (uint8_t *)sysmsg - alt_stack);
    atomic_store(&sysmsg->frame_scrubbed, 1);
  }
  // The stack and instruction pointers of the last fast syscall, and the
  // name of the last context, are rewritten before they are used again.
  sysmsg->app_stack = 0;
  sysmsg->ret_addr = 0;
  for (size_t i = 0; i < sizeof(sysmsg->thread_name); i++) {
    ((volatile char *)sysmsg->thread_name)[i] = 0;
  }
}

// update_thread_name makes host process monitors identify an executing
// systrap worker by the guest context it currently runs. Linux task names are
// limited to 15 visible bytes; thread_context.thread_name is always NUL
// terminated by the Sentry.
static void update_thread_name(struct sysmsg *sysmsg,
                               struct thread_context *ctx) {
  bool changed = false;
  for (size_t i = 0; i < sizeof(ctx->thread_name); i++) {
    if (sysmsg->thread_name[i] != ctx->thread_name[i]) {
      changed = true;
      break;
    }
  }
  if (!changed) {
    return;
  }
  long ret = __syscall(__NR_prctl, PR_SET_NAME, (long)ctx->thread_name, 0, 0, 0,
                       0);
  if (ret != 0) {
    panic(STUB_ERROR_ARCH_PRCTL, ret);
  }
  memcpy((uint8_t *)sysmsg->thread_name, (uint8_t *)ctx->thread_name,
         sizeof(ctx->thread_name));
}

// update_placement confines this stub thread to the host CPUs the context may
// run on, unless the placement it confined itself to last was the context's.
// The mask is in memory the application can write, so it can move only
// itself, and only among the CPUs the sandbox may use.
static void update_placement(struct sysmsg *sysmsg,
                             struct thread_context *ctx) {
  uint32_t id = atomic_load(&ctx->placement_id);
  if (id == 0 || id == sysmsg->placement_id) {
    return;
  }
  // A mask of no CPU the thread may use fails, and the context runs where the
  // thread is; the Sentry never asks for one.
  __syscall(__NR_sched_setaffinity, 0, sizeof(ctx->cpu_mask),
            (long)ctx->cpu_mask, 0, 0, 0);
  sysmsg->placement_id = id;
}

// The spinning queue is a queue of spinning threads. It solves the
// fragmentation problem. The idea is to minimize the number of threads
// processing requests. We can't control how system threads are scheduled, so
// can't distribute requests efficiently. The spinning queue emulates virtual
// threads sorted by their spinning time.
//
// This queue is lock-less to be sure that any thread scheduled out
// from CPU doesn't block others.
//
// The size of the queue must be a divisor of 2^32, because queue indexes are
// calculated as modules of uint32 values.
#define SPINNING_QUEUE_SIZE 256

// MAX_RE_ENQUEUE defines the amount of time a given entry in the spinning queue
// needs to reach timeout in order to be removed. Re-enqueuing a timeout is done
// in order to mitigate rdtsc inaccuracies.
#define MAX_RE_ENQUEUE 2

struct spinning_queue {
  uint32_t len;
  uint32_t start;
  uint32_t end;
  uint64_t start_times[SPINNING_QUEUE_SIZE];
  uint8_t num_times_re_enqueued[SPINNING_QUEUE_SIZE];
};

struct spinning_queue* __export_spinning_queue_addr;

// spinning_queue_push adds a new thread to the queue. It returns false if the
// queue is full, or if re_enqueue_times has reached MAX_RE_ENQUEUE.
static bool spinning_queue_push(uint8_t re_enqueue_times)
    __attribute__((warn_unused_result));
static bool spinning_queue_push(uint8_t re_enqueue_times) {
  struct spinning_queue* queue = __export_spinning_queue_addr;
  uint32_t idx, end, len;

  BUILD_BUG_ON(sizeof(struct spinning_queue) > SPINNING_QUEUE_MEM_SIZE);
  if (re_enqueue_times >= MAX_RE_ENQUEUE) {
    return false;
  }

  len = atomic_add(&queue->len, 1);
  if (len > SPINNING_QUEUE_SIZE) {
    atomic_sub(&queue->len, 1);
    return false;
  }
  end = atomic_add(&queue->end, 1);

  idx = end - 1;
  atomic_store(&queue->num_times_re_enqueued[idx % SPINNING_QUEUE_SIZE],
               re_enqueue_times);
  atomic_store(&queue->start_times[idx % SPINNING_QUEUE_SIZE], rdtsc());
  return true;
}

// spinning_queue_pop() removes one thread from a queue that has been spinning
// the shortest time.
// However it doesn't take into account the spinning re-enqueue.
static void spinning_queue_pop() {
  struct spinning_queue* queue = __export_spinning_queue_addr;

  atomic_sub(&queue->end, 1);
  atomic_sub(&queue->len, 1);
}

// spinning_queue_remove_first removes one thread from a queue that has been
// spinning longer than others and longer than a specified timeout.
//
// If `timeout` is zero, it always removes one element and never returns false.
//
// Returns true if one thread has been removed from the queue.
static bool spinning_queue_remove_first(uint64_t timeout)
    __attribute__((warn_unused_result));
static bool spinning_queue_remove_first(uint64_t timeout) {
  struct spinning_queue* queue = __export_spinning_queue_addr;
  uint64_t ts;
  uint8_t re_enqueue = 0;

  while (1) {
    uint32_t idx, qidx;

    idx = atomic_load(&queue->start);
    qidx = idx % SPINNING_QUEUE_SIZE;
    ts = atomic_load(&queue->start_times[qidx]);

    if (ts == 0) continue;
    if (rdtsc() - ts < timeout) return false;
    if (idx != atomic_load(&queue->start)) continue;  // Lose the race.

    re_enqueue = atomic_load(&queue->num_times_re_enqueued[qidx]);
    if (atomic_compare_exchange(&queue->start_times[qidx], &ts, 0)) {
      atomic_add(&queue->start, 1);
      break;
    }
  }

  atomic_sub(&queue->len, 1);
  if (timeout == 0) return true;
  return !spinning_queue_push(re_enqueue + 1);
}

// PICKY_TICKS is how long, in rdtsc ticks, a spinning stub thread leaves a
// context with another placement than its own for a thread that has it: one
// that takes it must move to the context's CPUs first, which costs more than
// the wait (a few microseconds at a few GHz).
#define PICKY_TICKS 10000

// queue_get_context takes the next context from the queue. If picky is true,
// it leaves one with a placement other than the thread's, and one the Sentry
// woke another thread for.
struct thread_context* queue_get_context(struct sysmsg* sysmsg, bool picky) {
  struct context_queue* queue = __export_context_queue_addr;

  // Indexes should not jump when start or end are overflowed.
  BUILD_BUG_ON(UINT32_MAX % MAX_CONTEXT_QUEUE_ENTRIES !=
               MAX_CONTEXT_QUEUE_ENTRIES - 1);

  while (!is_empty(queue)) {
    uint64_t idx = atomic_load(&queue->start);
    uint32_t next = idx % MAX_CONTEXT_QUEUE_ENTRIES;
    uint64_t v = atomic_load(&queue->ringbuffer[next]);

    // We need to check the index to be sure that a ring buffer hasn't been
    // recycled.
    if ((v >> CQ_INDEX_SHIFT) != idx) continue;
    if (picky && (v & CQ_CONTEXT_MASK) <= MAX_GUEST_CONTEXTS) {
      struct thread_context* c = thread_context_addr(v & CQ_CONTEXT_MASK);
      uint32_t placement_id = atomic_load(&c->placement_id);
      if (placement_id != 0 && placement_id != sysmsg->placement_id) {
        return NULL;
      }
      uint32_t wake_thread_id = atomic_load(&c->wake_thread_id);
      if (wake_thread_id != INVALID_THREAD_ID &&
          wake_thread_id != sysmsg->thread_id &&
          rdtsc() - atomic_load(&c->wake_time) < __export_wake_picky_timeout) {
        return NULL;
      }
    }
    if (!atomic_compare_exchange(&queue->ringbuffer[next], &v,
                                 INVALID_CONTEXT_ID)) {
      continue;
    }

    uint32_t context_id = v & CQ_CONTEXT_MASK;
    if (context_id == INVALID_CONTEXT_ID) continue;

    atomic_add(&queue->start, 1);
    if (context_id > MAX_GUEST_CONTEXTS) {
      panic(STUB_ERROR_BAD_CONTEXT_ID, context_id);
    }
    struct thread_context* ctx = thread_context_addr(context_id);
    sysmsg->context = ctx;
    atomic_store(&ctx->thread_id, sysmsg->thread_id);
    atomic_store(&ctx->acked_time, rdtsc());
    return ctx;
  }
  return NULL;
}

// take_handoff returns the context the Sentry handed the thread, if any (see
// sysmsg.handoff), and closes the handoff.
static struct thread_context* take_handoff(struct sysmsg* sysmsg) {
  uint32_t h = atomic_load(&sysmsg->handoff);
  if (h < HANDOFF_CONTEXT) return NULL;
  atomic_store(&sysmsg->handoff, HANDOFF_CLOSED);
  uint32_t context_id = h - HANDOFF_CONTEXT;
  if (context_id > MAX_GUEST_CONTEXTS) {
    panic(STUB_ERROR_BAD_CONTEXT_ID, context_id);
  }
  struct thread_context* ctx = thread_context_addr(context_id);
  sysmsg->context = ctx;
  atomic_store(&ctx->thread_id, sysmsg->thread_id);
  atomic_store(&ctx->acked_time, rdtsc());
  return ctx;
}

// close_handoff stops the Sentry from handing the thread a context, and drops
// the count of active contexts that a held handoff keeps. It returns false if
// the Sentry handed it one first, which take_handoff takes.
static bool close_handoff(struct sysmsg* sysmsg) {
  uint32_t h = atomic_load(&sysmsg->handoff);
  while (h == HANDOFF_OPEN || h == HANDOFF_HELD) {
    uint32_t was = h;
    if (atomic_compare_exchange(&sysmsg->handoff, &h, HANDOFF_CLOSED)) {
      if (was == HANDOFF_HELD) {
        atomic_sub(&__export_context_queue_addr->num_active_contexts, 1);
      }
      return true;
    }
  }
  return h < HANDOFF_CONTEXT;
}

// A thread's linger deficit grows by one with each linger that finds no
// context and shrinks by LINGER_GAIN with each that finds one. The thread
// lingers while the deficit is below LINGER_DEFICIT_LIMIT, so for as long as
// more than one in LINGER_GAIN + 1 of its lingers find a context; and
// otherwise at every LINGER_PROBE-th chance only, to learn whether they
// would again.
#define LINGER_GAIN 4
#define LINGER_DEFICIT_LIMIT 8
#define LINGER_PROBE 16

// may_linger returns whether a thread that finds itself spare lingers.
static bool may_linger(struct sysmsg* sysmsg) {
  if (sysmsg->linger_deficit < LINGER_DEFICIT_LIMIT) return true;
  return ++sysmsg->linger_chances % LINGER_PROBE == 0;
}

// linger_ended records whether the thread found a context as it lingered.
static void linger_ended(struct sysmsg* sysmsg, bool found) {
  uint32_t deficit = sysmsg->linger_deficit;
  if (found) {
    sysmsg->linger_deficit = deficit > LINGER_GAIN ? deficit - LINGER_GAIN : 0;
  } else if (deficit < LINGER_DEFICIT_LIMIT) {
    sysmsg->linger_deficit = deficit + 1;
  }
}

// A thread lingers for __export_deep_sleep_timeout at first, and then adapts
// its linger to how soon contexts come back once it is spare, as KVM adapts
// how long a vCPU polls before it halts. A thread that slept for want of a
// context and took one within LINGER_MAX_FACTOR times
// __export_deep_sleep_timeout of finding itself spare, which a longer linger
// would have found, doubles its linger, up to that; one that took a context
// later halves it, down to __export_deep_sleep_timeout. A linger that finds
// a context leaves it as it is. Where the Sentry takes longer than
// __export_deep_sleep_timeout to bring a context back, as with many
// processes that pass messages, the threads then linger long enough to find
// their contexts rather than sleep, which spares the Sentry the wakes and
// the contexts their latency.
#define LINGER_MAX_FACTOR 5

// linger_ticks returns how long the thread lingers.
static uint64_t linger_ticks(struct sysmsg* sysmsg) {
  uint64_t linger = sysmsg->linger;
  return linger > __export_deep_sleep_timeout ? linger
                                              : __export_deep_sleep_timeout;
}

// linger_learn adapts the thread's linger to a context it took waited ticks
// after it found itself spare and then slept.
static void linger_learn(struct sysmsg* sysmsg, uint64_t waited) {
  uint64_t base = __export_deep_sleep_timeout;
  uint64_t longest = base * LINGER_MAX_FACTOR;
  uint64_t linger = linger_ticks(sysmsg);
  if (waited <= longest) {
    linger = linger * 2 < longest ? linger * 2 : longest;
  } else {
    linger = linger / 2 > base ? linger / 2 : base;
  }
  sysmsg->linger = linger;
}

// get_context_fast sets nr_active_threads_p only if it deactivates the thread,
// and spare_since_p to when the thread found itself spare if it deactivates
// after that.
//
// A thread is spare once its subprocess has fewer awake contexts than active
// threads, as when the context it ran blocks in the Sentry; a spare thread
// deactivates, to sleep until the Sentry wakes it for a context. But a context
// that blocks for a few microseconds, as one side of a pipe, futex or eventfd
// that two processes pass a message through does, comes back before the host
// wakes a thread for it, which takes 4 to 30 microseconds: so a spare thread
// lingers, spinning for a context up to its linger (see LINGER_MAX_FACTOR)
// before it deactivates. A linger that finds no context only costs CPU time,
// which on a busy host the threads that have contexts to run want: a thread
// whose lingers seldom find one stops lingering (see LINGER_GAIN).
static struct thread_context* get_context_fast(struct sysmsg* sysmsg,
                                               struct context_queue* queue,
                                               uint32_t* nr_active_threads_p,
                                               uint64_t* spare_since_p) {
  uint32_t nr_active_threads, nr_awake_contexts;
  struct thread_context* ctx;
  // linger is whether the thread lingers (1) or not (0) since it first found
  // itself spare, at linger_start, and -1 until then.
  int linger = -1;
  uint64_t linger_start = 0;
  uint64_t linger_for = linger_ticks(sysmsg);
  // The spinning queue lets a thread spin twice its timeout (see
  // MAX_RE_ENQUEUE): no shorter than it lingers.
  uint64_t spin_timeout = linger_for / 2 > __export_deep_sleep_timeout
                              ? linger_for / 2
                              : __export_deep_sleep_timeout;
  // The thread joins the spinning queue once it has spun for a quarter of
  // its timeout: most contexts come back sooner, from a short system call,
  // and the queue's words, and the context queue's, are written by every
  // thread of the subprocess, and read by every one that spins. A thread
  // that writes them at each switch takes their cache lines from the others
  // as often, which at a few threads of one process costs more than the
  // system calls do.
  uint64_t join_after = spin_timeout / 4;
  bool queued = false;

  // The Sentry swaps the word back to zero once a recording period, and
  // the thread writes it only then.
  if (atomic_load(&queue->used_fast_path) == 0) {
    atomic_store(&queue->used_fast_path, 1);
  }

  // The Sentry may hand this thread a context while it spins; it closes the
  // handoff before it takes a context of the queue or stops spinning. The
  // handoff may be open since switch_context, and hold a context already.
  uint32_t closed = HANDOFF_CLOSED;
  atomic_compare_exchange(&sysmsg->handoff, &closed, HANDOFF_OPEN);
  uint64_t spin_start = rdtsc();
  while (1) {
    ctx = take_handoff(sysmsg);
    if (ctx) goto found;

    if (!is_empty(queue)) {
      if (!close_handoff(sysmsg)) continue;
      ctx = queue_get_context(sysmsg, rdtsc() - spin_start < PICKY_TICKS);
      if (ctx) goto found;
      atomic_store(&sysmsg->handoff, HANDOFF_OPEN);
    }

    if (atomic_load(&queue->fast_path_disabled) != 0) {
      if (!close_handoff(sysmsg)) continue;
      break;
    }

    nr_active_threads = atomic_load(&queue->num_active_threads);
    nr_awake_contexts = atomic_load(&queue->num_awake_contexts);

    if (nr_awake_contexts < nr_active_threads) {
      if (linger < 0) {
        linger = may_linger(sysmsg);
        linger_start = rdtsc();
      }
      if (!linger || rdtsc() - linger_start > linger_for) {
        if (!close_handoff(sysmsg)) continue;
        if (atomic_compare_exchange(&queue->num_active_threads,
                                    &nr_active_threads,
                                    nr_active_threads - 1)) {
          nr_active_threads -= 1;
          *nr_active_threads_p = nr_active_threads;
          *spare_since_p = linger_start;
          if (linger > 0) linger_ended(sysmsg, false);
          break;
        }
        atomic_store(&sysmsg->handoff, HANDOFF_OPEN);
      }
    }

    // A thread that cannot join the queue, or that the queue times out,
    // stops spinning.
    bool stop = false;
    if (queued) {
      stop = spinning_queue_remove_first(spin_timeout);
      queued = !stop;
    } else if (rdtsc() - spin_start >= join_after) {
      queued = spinning_queue_push(0);
      stop = !queued;
    }
    if (stop) {
      // This thread no longer counts as spinning; a context handed to it
      // in the meantime is still its to run.
      if (!close_handoff(sysmsg)) {
        ctx = take_handoff(sysmsg);
        goto found;
      }
      if (linger >= 0) *spare_since_p = linger_start;
      if (linger > 0) linger_ended(sysmsg, false);
      break;
    }
    spinloop();
  }
  if (queued && !spinning_queue_remove_first(0)) {
    panic(STUB_ERROR_SPINNING_QUEUE_DECREF, 0);
  }
  return NULL;

found:
  if (queued) spinning_queue_pop();
  if (linger > 0) linger_ended(sysmsg, true);
  return ctx;
}

#define NR_IF_THREAD_IS_ACTIVE (~0)

// fast_path_enabled_hint returns whether a thread that finds no context it
// wants will spin for one, and so may leave one for a thread that wants it.
static bool fast_path_enabled_hint(struct context_queue *queue) {
  return atomic_load(&queue->fast_path_disabled) == 0;
}

static bool try_to_dec_threads_to_wakeup(struct context_queue* queue) {
  while (1) {
    uint32_t nr = atomic_load(&queue->num_threads_to_wakeup);
    if (nr == 0) {
      return false;
    }
    if (atomic_compare_exchange(&queue->num_threads_to_wakeup, &nr, nr - 1)) {
      return true;
    };
  }
}

// stub_thread_sleep sleeps until the Sentry wakes the thread for a context, or
// returns at once if the Sentry asked for a thread to wake up already.
//
// The thread sleeps on a futex of its own, sysmsg.wake_seq, and sets its bit
// in context_queue.sleepers. The Sentry, to wake a thread, adds to
// num_threads_to_wakeup, claims a thread by clearing its bit, increments the
// thread's wake_seq, and wakes its futex: a wake costs the Sentry no scan of
// the threads asleep, and the sleeps and wakes of a subprocess's threads take
// no lock in common.
//
// No wake is lost. The Sentry claims a thread after the thread set its bit,
// which it did after it read wake_seq: the futex wait of a claimed thread
// returns at once if the Sentry incremented wake_seq first. And a thread sets
// its bit before it reads num_threads_to_wakeup, which the Sentry adds to
// before it looks for a bit: either the Sentry finds the thread's bit, or the
// thread finds the Sentry's request and does not sleep.
static void stub_thread_sleep(struct sysmsg *sysmsg,
                              struct context_queue *queue) {
  uint32_t thread_id = sysmsg->thread_id;
  uint32_t *word = &queue->sleepers[SLEEPER_WORD(thread_id)];
  uint32_t seq = atomic_load(&sysmsg->wake_seq);

  uint32_t slot = atomic_add(&queue->recent_sleeper_idx, 1) - 1;
  atomic_store(&queue->recent_sleepers[slot % RECENT_SLEEPER_SLOTS],
               thread_id);
  atomic_or(word, SLEEPER_BIT(thread_id));
  if (atomic_load(&queue->num_threads_to_wakeup) == 0) {
    sys_futex(&sysmsg->wake_seq, FUTEX_WAIT, seq, NULL, NULL, 0);
  }
  // The thread may have woken for a request it found itself, or spuriously:
  // a Sentry that claims it now wakes it to no avail.
  atomic_and(word, ~SLEEPER_BIT(thread_id));
}

void init_new_thread() {
  struct context_queue* queue = __export_context_queue_addr;

  atomic_add(&queue->num_active_threads, 1);
  try_to_dec_threads_to_wakeup(queue);
}

// get_context retrieves a context that is ready to be restored to the user.
// This populates sysmsg->thread_context_id.
struct thread_context* get_context(struct sysmsg* sysmsg) {
  struct context_queue* queue = __export_context_queue_addr;
  uint32_t nr_active_threads;

  struct thread_context* ctx;
  for (;;) {
    // Change sysmsg thread state just to indicate thread is not asleep.
    atomic_store(&sysmsg->state, THREAD_STATE_PREP);
    // switch_context opened the handoff, and the Sentry may have handed the
    // context back already. The thread closes the handoff before it takes a
    // context of the queue.
    ctx = take_handoff(sysmsg);
    if (ctx) return ctx;
    if (!is_empty(queue)) {
      if (!close_handoff(sysmsg)) return take_handoff(sysmsg);
      ctx = queue_get_context(sysmsg, fast_path_enabled_hint(queue));
      if (ctx) return ctx;
    }

    bool fast_path_enabled = atomic_load(&queue->fast_path_disabled) == 0;

    nr_active_threads = NR_IF_THREAD_IS_ACTIVE;
    // spare_since is when the thread found itself spare before it
    // deactivated, or 0.
    uint64_t spare_since = 0;
    if (fast_path_enabled) {
      ctx = get_context_fast(sysmsg, queue, &nr_active_threads, &spare_since);
      if (ctx) return ctx;
    }
    // A thread closes the handoff before it sleeps. get_context_fast closes
    // it before it deactivates the thread; a thread that did not spin, as
    // the fast path went off, may have it open since switch_context.
    if (!close_handoff(sysmsg)) return take_handoff(sysmsg);
    if (nr_active_threads == NR_IF_THREAD_IS_ACTIVE) {
      nr_active_threads = atomic_sub(&queue->num_active_threads, 1);
    }

    // A thread scrubs its stacks before it says it sleeps.
    scrub_stacks(sysmsg);
    atomic_store(&sysmsg->state, THREAD_STATE_ASLEEP);
    uint32_t nr_active_contexts = atomic_load(&queue->num_active_contexts);
    // We have to make another attempt to get a context here to prevent TOCTTOU
    // races with waitOnState and kickSysmsgThread. There are two assumptions:
    // * If the queue isn't empty, one or more threads have to be active.
    // * A new thread isn't kicked, if the number of active threads are not less
    //   than a number of active contexts.
    if (nr_active_threads < nr_active_contexts) {
      ctx = queue_get_context(sysmsg, false);
      if (ctx) {
        if (spare_since != 0) linger_learn(sysmsg, rdtsc() - spare_since);
        atomic_store(&sysmsg->state, THREAD_STATE_PREP);
        atomic_add(&queue->num_active_threads, 1);
        return ctx;
      }
    }

    while (1) {
      if (!try_to_dec_threads_to_wakeup(queue)) {
        // The Sentry can wake this thread rather than any, for a context it
        // ran last (see thread_context.wake_thread_id).
        stub_thread_sleep(sysmsg, queue);
        continue;
      }
      // Mark this thread as being active only if it can get a context.
      ctx = queue_get_context(sysmsg, false);
      if (ctx) {
        if (spare_since != 0) linger_learn(sysmsg, rdtsc() - spare_since);
        atomic_store(&sysmsg->state, THREAD_STATE_PREP);
        atomic_add(&queue->num_active_threads, 1);
        return ctx;
      }
    }
  }
}

// switch_context signals the sentry that the old context is ready to be worked
// on and retrieves a new context to switch to.
struct thread_context* switch_context(struct sysmsg* sysmsg,
                                      struct thread_context* ctx,
                                      enum context_state new_context_state) {
  struct context_queue* queue = __export_context_queue_addr;

  if (ctx) {
    if (atomic_load(&ctx->placement_id) != 0) {
      atomic_store(&ctx->host_cpu, read_host_cpu());
    }
    // The thread spins for a context next, if the fast path is on, and the
    // Sentry hands it this one back if it finds the handoff open. The handoff
    // opens before the Sentry can see the context: a Sentry that polls for
    // it handles a short system call in less time than the thread takes to
    // reach its spin, and found the handoff closed, and left the context to
    // the queue, for any thread to take. It opens held, keeping the
    // context's count of active contexts for the context handed back.
    bool hold = fast_path_enabled_hint(queue);
    if (!hold) {
      atomic_sub(&queue->num_active_contexts, 1);
    }
    atomic_store(&ctx->last_thread_id, sysmsg->thread_id);
    if (hold) {
      atomic_store(&sysmsg->handoff, HANDOFF_HELD);
    }
    atomic_store(&ctx->state_changed_time, rdtsc());
    atomic_store(&ctx->state, new_context_state);
    atomic_store(&ctx->thread_id, INVALID_THREAD_ID);
    if (atomic_load(&ctx->sentry_fast_path) == 0) {
      int ret = sys_futex(&ctx->state, FUTEX_WAKE, 1, NULL, NULL, 0);
      if (ret < 0) {
        panic(STUB_ERROR_FUTEX, ret);
      }
    }
  }

  struct thread_context *next = get_context(sysmsg);
  if (next) {
    update_thread_name(sysmsg, next);
    update_placement(sysmsg, next);
  }
  return next;
}

void verify_offsets() {
  BUILD_BUG_ON(offsetof_sysmsg_self != offsetof(struct sysmsg, self));
  BUILD_BUG_ON(offsetof_sysmsg_ret_addr != offsetof(struct sysmsg, ret_addr));
  BUILD_BUG_ON(offsetof_sysmsg_syshandler !=
               offsetof(struct sysmsg, syshandler));
  BUILD_BUG_ON(offsetof_sysmsg_syshandler_stack !=
               offsetof(struct sysmsg, syshandler_stack));
  BUILD_BUG_ON(offsetof_sysmsg_app_stack != offsetof(struct sysmsg, app_stack));
  BUILD_BUG_ON(offsetof_sysmsg_interrupt != offsetof(struct sysmsg, interrupt));
  BUILD_BUG_ON(offsetof_sysmsg_state != offsetof(struct sysmsg, state));
  BUILD_BUG_ON(offsetof_sysmsg_context != offsetof(struct sysmsg, context));

  BUILD_BUG_ON(offsetof_thread_context_fpstate !=
               offsetof(struct thread_context, fpstate));
  BUILD_BUG_ON(offsetof_thread_context_fpstate_changed !=
               offsetof(struct thread_context, fpstate_changed));
  BUILD_BUG_ON(offsetof_thread_context_ptregs !=
               offsetof(struct thread_context, ptregs));

  BUILD_BUG_ON(kTHREAD_STATE_NONE != THREAD_STATE_NONE);

  BUILD_BUG_ON(sizeof(struct thread_context) >
               ALLOCATED_SIZEOF_THREAD_CONTEXT_STRUCT);

  // struct context_queue must stay byte-identical to the Go `contextQueue`.
  BUILD_BUG_ON(offsetof(struct context_queue, end) != 0 * CACHE_LINE_SIZE);
  BUILD_BUG_ON(offsetof(struct context_queue, start) != 1 * CACHE_LINE_SIZE);
  BUILD_BUG_ON(offsetof(struct context_queue, fast_path_disabled) !=
               2 * CACHE_LINE_SIZE);
  BUILD_BUG_ON(offsetof(struct context_queue, num_awake_contexts) !=
               2 * CACHE_LINE_SIZE + 4);
  BUILD_BUG_ON(offsetof(struct context_queue, num_active_threads) !=
               3 * CACHE_LINE_SIZE);
  BUILD_BUG_ON(offsetof(struct context_queue, num_stub_sleepers) !=
               3 * CACHE_LINE_SIZE + 4);
  BUILD_BUG_ON(offsetof(struct context_queue, num_threads_to_wakeup) !=
               4 * CACHE_LINE_SIZE);
  BUILD_BUG_ON(offsetof(struct context_queue, num_active_contexts) !=
               5 * CACHE_LINE_SIZE);
  BUILD_BUG_ON(offsetof(struct context_queue, used_fast_path) !=
               5 * CACHE_LINE_SIZE + 4);
  BUILD_BUG_ON(offsetof(struct context_queue, ringbuffer) !=
               6 * CACHE_LINE_SIZE);
  BUILD_BUG_ON(offsetof(struct context_queue, futex_waiters) !=
               6 * CACHE_LINE_SIZE +
                   MAX_CONTEXT_QUEUE_ENTRIES * sizeof(uint64_t));
  BUILD_BUG_ON(offsetof(struct context_queue, recent_sleeper_idx) !=
               6 * CACHE_LINE_SIZE +
                   MAX_CONTEXT_QUEUE_ENTRIES * sizeof(uint64_t) +
                   FUTEX_BUCKETS / 8);
  BUILD_BUG_ON(offsetof(struct context_queue, recent_sleepers) !=
               6 * CACHE_LINE_SIZE +
                   MAX_CONTEXT_QUEUE_ENTRIES * sizeof(uint64_t) +
                   FUTEX_BUCKETS / 8 + 4);
  BUILD_BUG_ON(offsetof(struct context_queue, sleepers) !=
               6 * CACHE_LINE_SIZE +
                   MAX_CONTEXT_QUEUE_ENTRIES * sizeof(uint64_t) +
                   FUTEX_BUCKETS / 8 + 4 + RECENT_SLEEPER_SLOTS * 4);
}
