// Copyright 2018 The gVisor Authors.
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

// Package waiter provides the implementation of a wait queue, where waiters can
// be enqueued to be notified when an event of interest happens.
//
// Becoming readable and/or writable are examples of events. Waiters are
// expected to use a pattern similar to this to make a blocking function out of
// a non-blocking one:
//
//	func (o *object) blockingRead(...) error {
//		err := o.nonBlockingRead(...)
//		if err != ErrAgain {
//			// Completed with no need to wait!
//			return err
//		}
//
//		e := createOrGetWaiterEntry(...)
//		o.EventRegister(&e, waiter.EventIn)
//		defer o.EventUnregister(&e)
//
//		// We need to try to read again after registration because the
//		// object may have become readable between the last attempt to
//		// read and read registration.
//		err = o.nonBlockingRead(...)
//		for err == ErrAgain {
//			wait()
//			err = o.nonBlockingRead(...)
//		}
//
//		return err
//	}
//
// Another goroutine needs to notify waiters when events happen. For example:
//
//	func (o *object) Write(...) ... {
//		// Do write work.
//		[...]
//
//		if oldDataAvailableSize == 0 && dataAvailableSize > 0 {
//			// If no data was available and now some data is
//			// available, the object became readable, so notify
//			// potential waiters about this.
//			o.Notify(waiter.EventIn)
//		}
//	}
package waiter

import (
	"context"

	"gvisor.dev/gvisor/pkg/state"
	"gvisor.dev/gvisor/pkg/sync"
)

// EventMask represents io events as used in the poll() syscall.
type EventMask uint64

// Events that waiters can wait on. The meaning is the same as those in the
// poll() syscall.
const (
	EventIn       EventMask = 0x01   // POLLIN
	EventPri      EventMask = 0x02   // POLLPRI
	EventOut      EventMask = 0x04   // POLLOUT
	EventErr      EventMask = 0x08   // POLLERR
	EventHUp      EventMask = 0x10   // POLLHUP
	EventRdNorm   EventMask = 0x0040 // POLLRDNORM
	EventWrNorm   EventMask = 0x0100 // POLLWRNORM
	EventInternal EventMask = 0x1000
	EventRdHUp    EventMask = 0x2000 // POLLRDHUP

	AllEvents      EventMask = 0x1f | EventRdNorm | EventWrNorm | EventRdHUp
	ReadableEvents EventMask = EventIn | EventRdNorm
	WritableEvents EventMask = EventOut | EventWrNorm
)

// EventMaskFromLinux returns an EventMask representing the supported events
// from the Linux events e, which is in the format used by poll(2).
func EventMaskFromLinux(e uint32) EventMask {
	// Our flag definitions are currently identical to Linux.
	return EventMask(e) & AllEvents
}

// ToLinux returns e in the format used by Linux poll(2).
func (e EventMask) ToLinux() uint32 {
	// Our flag definitions are currently identical to Linux.
	return uint32(e)
}

// Waitable contains the methods that need to be implemented by waitable
// objects.
type Waitable interface {
	// Readiness returns what the object is currently ready for. If it's
	// not ready for a desired purpose, the caller may use EventRegister and
	// EventUnregister to get notifications once the object becomes ready.
	//
	// Implementations should allow for events like EventHUp and EventErr
	// to be returned regardless of whether they are in the input EventMask.
	Readiness(mask EventMask) EventMask

	// EventRegister registers the given waiter entry to receive
	// notifications when an event occurs that makes the object ready for
	// at least one of the events in mask.
	EventRegister(e *Entry) error

	// EventUnregister unregisters a waiter entry previously registered with
	// EventRegister().
	EventUnregister(e *Entry)
}

// EventListener provides a notify callback.
type EventListener interface {
	// NotifyEvent is the function to be called when the waiter entry is
	// notified. It is responsible for doing whatever is needed to wake up
	// the waiter.
	//
	// The callback is supposed to perform minimal work, and cannot call
	// any method on the queue itself because it will be locked while the
	// callback is running.
	//
	// The mask indicates the events that occurred and that the entry is
	// interested in.
	NotifyEvent(mask EventMask)
}

// Entry represents a waiter that can be add to the a wait queue. It can
// only be in one queue at a time, and is added "intrusively" to the queue with
// no extra memory allocations.
//
// +stateify savable
type Entry struct {
	waiterEntry `state:"nosave"`

	// eventListener receives the notification.
	eventListener EventListener

	// mask is initialized before registration. While queued, SetQueuedMask
	// updates it under the owning queue's mu. Calls to Mask or NotifyEvent
	// must not race with mask updates. The queue is not stored in Entry, so
	// its lock cannot be named by a field annotation.
	mask EventMask

	// exclusive is true for the entry of a task that waits to take what a
	// notification announces (NewExclusiveChannelEntry), as Linux's
	// exclusive waits: a notification wakes the first exclusive entry it
	// matches that is not woken already, not every one of them, unless it
	// carries EventHUp or EventErr. The task must pass a wakeup on when it
	// stops waiting with the object still ready (PassOn). Only blocked tasks'
	// entries are exclusive, and none is registered while the kernel is
	// saved.
	exclusive bool `state:"nosave"`

	// queue is the Queue the entry was last registered with, for PassOn.
	// Only the entry's owner registers it, and reads queue after.
	queue *Queue `state:"nosave"`
}

// Init initializes the Entry.
//
// This must only be called when unregistered.
func (e *Entry) Init(eventListener EventListener, mask EventMask) {
	e.eventListener = eventListener
	e.mask = mask
	e.exclusive = false
}

// SetQueuedMask changes the entry mask.
//
// Preconditions: The Entry must be registered to the given Queue.
//
// +checklocksexclude:q.mu
func (e *Entry) SetQueuedMask(q *Queue, mask EventMask) {
	q.mu.Lock()
	e.mask = mask
	q.mu.Unlock()
}

// Mask returns the entry mask.
func (e *Entry) Mask() EventMask {
	return e.mask
}

// NotifyEvent notifies the event listener.
//
// Mask should be the full set of active events.
func (e *Entry) NotifyEvent(mask EventMask) {
	if m := mask & e.mask; m != 0 {
		e.eventListener.NotifyEvent(m)
	}
}

// ChannelNotifier is a simple channel-based notification.
type ChannelNotifier chan struct{}

// NotifyEvent implements waiter.EventListener.NotifyEvent.
func (c ChannelNotifier) NotifyEvent(EventMask) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// NewChannelEntry initializes a new Entry that does a non-blocking write to a
// struct{} channel when the callback is called. It returns the new Entry
// instance and the channel being used.
func NewChannelEntry(mask EventMask) (e Entry, ch chan struct{}) {
	ch = make(chan struct{}, 1)
	e.Init(ChannelNotifier(ch), mask)
	return e, ch
}

// exclusiveChannelNotifier is the listener of an exclusive entry.
type exclusiveChannelNotifier chan struct{}

// NotifyEvent implements waiter.EventListener.NotifyEvent.
func (c exclusiveChannelNotifier) NotifyEvent(EventMask) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// tryNotify wakes the waiter unless a wakeup is already pending for it, and
// returns whether it did.
func (c exclusiveChannelNotifier) tryNotify() bool {
	select {
	case c <- struct{}{}:
		return true
	default:
		return false
	}
}

// NewExclusiveChannelEntry is NewChannelEntry for an exclusive entry, that of
// a task that waits to take what a notification announces, as one of several
// tasks blocked reading a pipe or accepting on a socket may be: of those, a
// notification wakes one, as Linux wakes one, rather than every one. After
// unregistering the entry, the task must call PassOn if the object is still
// ready, for what it left to wake another.
func NewExclusiveChannelEntry(mask EventMask) (e Entry, ch chan struct{}) {
	ch = make(chan struct{}, 1)
	e.Init(exclusiveChannelNotifier(ch), mask)
	e.exclusive = true
	return e, ch
}

// PassOn notifies the waiters of the queue that exclusive entry e was last
// registered with of the events ready, to be called after unregistering e
// with the object still ready for them: the wakeup that e's task left
// untaken, or what it left of what it took, then wakes another exclusive
// waiter, as a Linux task leaving an exclusive wait passes it on.
func (e *Entry) PassOn(ready EventMask) {
	if e.exclusive && e.queue != nil && ready != 0 {
		e.queue.Notify(ready)
	}
}

// Exclusive returns whether e is an exclusive entry.
func (e *Entry) Exclusive() bool {
	return e.exclusive
}

// transientChannelNotifier is a host-runtime notification channel that must
// not enter serialized Sentry state. Callers must arrange to keep the source
// registration alive and to recreate any corresponding restored runtime
// resource.
type transientChannelNotifier chan struct{}

func (transientChannelNotifier) transientWaiterListener() {}

func (c transientChannelNotifier) NotifyEvent(EventMask) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// NewTransientChannelEntry initializes an Entry for host-runtime glue that is
// intentionally omitted from state snapshots. Guest and Sentry waiters must
// use NewChannelEntry so an unexpected live registration remains fail-closed.
func NewTransientChannelEntry(mask EventMask) (e Entry, ch chan struct{}) {
	ch = make(chan struct{}, 1)
	e.Init(transientChannelNotifier(ch), mask)
	return e, ch
}

type functionNotifier func(EventMask)

// NotifyEvent implements waiter.EventListener.NotifyEvent.
func (f functionNotifier) NotifyEvent(mask EventMask) {
	f(mask)
}

// NewFunctionEntry initializes a new Entry that calls the given function.
func NewFunctionEntry(mask EventMask, fn func(EventMask)) (e Entry) {
	e.Init(functionNotifier(fn), mask)
	return e
}

// NoopListener is an EventListener that does nothing.
//
// +stateify savable
type NoopListener struct{}

// NotifyEvent implements EventListener.NotifyEvent.
func (NoopListener) NotifyEvent(mask EventMask) {}

// Queue represents the wait queue where waiters can be added and
// notifiers can notify them when events happen.
//
// The zero value for waiter.Queue is an empty queue ready for use.
//
// +stateify type
type Queue struct {
	// +checklocks:mu
	list waiterList   `state:"nosave"`
	mu   sync.RWMutex `state:"nosave"`

	// stateEntries reserves the state field used by StateSave and StateLoad.
	// It is never populated on a live Queue: StateSave snapshots under mu so
	// runtime registrations may continue without becoming part of the clone.
	stateEntries []*Entry
}

type transientWaiterListener interface {
	transientWaiterListener()
}

// StateSave snapshots persistent Sentry object-graph listeners and omits only
// listeners explicitly marked as host-runtime state. It is unsafe to infer
// transience from the listener's implementation: Sentry also uses channels for
// blocking guest operations.
func (q *Queue) StateSave(s state.Sink) {
	q.mu.RLock()
	entries := make([]*Entry, 0)
	for e := q.list.Front(); e != nil; e = e.Next() {
		if _, transient := e.eventListener.(transientWaiterListener); !transient {
			entries = append(entries, e)
		}
	}
	q.mu.RUnlock()
	s.Save(0, &entries)
}

// StateLoad restores the persistent queue topology from StateSave's snapshot.
func (q *Queue) StateLoad(_ context.Context, s state.Source) {
	var entries []*Entry
	// Do not make the Queue's owner wait for the entries to complete. An
	// Entry's listener commonly points back to that owner (for example, a
	// hostinet Socket), so LoadWait would create a dependency cycle. All object
	// storage and fields have been decoded before AfterLoad callbacks begin;
	// rebuilding the intrusive links only requires the Entry pointers, not the
	// completion of their listeners' AfterLoad callbacks.
	s.Load(0, &entries)
	s.AfterLoad(func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		q.list = waiterList{}
		for _, e := range entries {
			e.waiterEntry = waiterEntry{}
			q.list.PushBack(e)
		}
		q.stateEntries = nil
	})
}

// EventRegister adds a waiter to the wait queue.
//
// +checklocksexclude:q.mu
func (q *Queue) EventRegister(e *Entry) {
	e.queue = q
	q.mu.Lock()
	q.list.PushBack(e)
	q.mu.Unlock()
}

// EventUnregister removes the given waiter entry from the wait queue.
//
// +checklocksexclude:q.mu
func (q *Queue) EventUnregister(e *Entry) {
	q.mu.Lock()
	q.list.Remove(e)
	q.mu.Unlock()
}

// Notify notifies all waiters in the queue whose masks have at least one bit
// in common with the notification mask, but of the exclusive ones only the
// first for each event that is not woken already, unless mask has EventHUp or
// EventErr, which wake all, as Linux's wake_up_all for them.
//
// Callbacks run with q.mu read-locked and must not call methods that acquire
// the same mutex. checklocks cannot convey that owner through EventListener.
//
// +checklocksexclude:q.mu
func (q *Queue) Notify(mask EventMask) {
	all := mask&(EventHUp|EventErr) != 0
	// The events an exclusive waiter was woken for: a pipe's readers and
	// writers wait in one queue, and one of each is woken.
	var woken EventMask
	q.mu.RLock()
	for e := q.list.Front(); e != nil; e = e.Next() {
		m := mask & e.mask
		if m == 0 {
			continue
		}
		if e.exclusive && !all {
			if m&^woken != 0 && e.eventListener.(exclusiveChannelNotifier).tryNotify() {
				woken |= m
			}
			continue
		}
		e.eventListener.NotifyEvent(m) // Skip intermediate call.
	}
	q.mu.RUnlock()
}

// Events returns the set of events being waited on. It is the union of the
// masks of all registered entries.
//
// +checklocksexclude:q.mu
func (q *Queue) Events() EventMask {
	q.mu.RLock()
	defer q.mu.RUnlock()
	ret := EventMask(0)
	for e := q.list.Front(); e != nil; e = e.Next() {
		ret |= e.mask
	}
	return ret
}

// IsEmpty returns if the wait queue is empty or not.
//
// +checklocksexclude:q.mu
func (q *Queue) IsEmpty() bool {
	q.mu.RLock()
	defer q.mu.RUnlock()
	return q.list.Front() == nil
}

// NeverReady implements the Waitable interface but is never ready. Otherwise,
// this is exactly the same as AlwaysReady.
type NeverReady struct {
}

// Readiness always returns 0 because this object is never ready.
func (*NeverReady) Readiness(EventMask) EventMask {
	return 0
}

// EventRegister doesn't do anything because this object doesn't need to issue
// notifications because its readiness never changes.
func (*NeverReady) EventRegister(*Entry) error {
	return nil
}

// EventUnregister doesn't do anything because this object doesn't need to issue
// notifications because its readiness never changes.
func (*NeverReady) EventUnregister(*Entry) {
}
