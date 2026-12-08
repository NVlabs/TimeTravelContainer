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

package kernel

import (
	"math"
	"runtime"
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/limits"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/sync"
)

const (
	// maxFD is the maximum FD to try to create in the map.
	//
	// This number of open files has been seen in the wild.
	maxFD = 2 * 1024
)

// testFD is a read-only FileDescriptionImpl representing a regular file.
type testFD struct {
	vfsfd vfs.FileDescription
	vfs.FileDescriptionDefaultImpl
	vfs.DentryMetadataFileDescriptionImpl
	vfs.NoLockFD
}

// Release implements FileDescriptionImpl.Release.
func (fd *testFD) Release(context.Context) {}

func newTestFD(ctx context.Context, vfsObj *vfs.VirtualFilesystem) *vfs.FileDescription {
	vd := vfsObj.NewAnonVirtualDentry("testFD")
	defer vd.DecRef(ctx)
	var fd testFD
	fd.vfsfd.Init(&fd, 0 /* flags */, auth.CredentialsFromContext(ctx), vd.Mount(), vd.Dentry(), &vfs.FileDescriptionOptions{})
	return &fd.vfsfd
}

func runTest(t testing.TB, fn func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, limitSet *limits.LimitSet)) {
	t.Helper() // Don't show in stacks.

	// Create the limits and context.
	limitSet := limits.NewLimitSet()
	limitSet.Set(limits.NumberOfFiles, limits.Limit{maxFD, maxFD}, true)
	ctx := contexttest.WithLimitSet(contexttest.Context(t), limitSet)

	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		t.Fatalf("VFS init: %v", err)
	}

	fd := newTestFD(ctx, vfsObj)
	defer fd.DecRef(ctx)

	// Create the table.
	fdTable := new(FDTable)
	fdTable.k = &Kernel{}
	fdTable.k.MaxFDLimit.Store(MaxFdLimit)
	fdTable.init()

	// Run the test.
	fn(ctx, fdTable, fd, limitSet)
}

// TestFDTableMany allocates maxFD FDs, i.e. maxes out the FDTable, until there
// is no room, then makes sure that NewFDAt works and also that if we remove
// one and add one that works too.
func TestFDTableMany(t *testing.T) {
	runTest(t, func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, _ *limits.LimitSet) {
		for i := 0; i < maxFD; i++ {
			if _, err := fdTable.NewFDs(ctx, 0, []*vfs.FileDescription{fd}, FDFlags{}); err != nil {
				t.Fatalf("Allocated %v FDs but wanted to allocate %v", i, maxFD)
			}
		}

		if _, err := fdTable.NewFDs(ctx, 0, []*vfs.FileDescription{fd}, FDFlags{}); err == nil {
			t.Fatalf("fdTable.NewFDs(0, r) in full map: got nil, wanted error")
		}

		if df, err := fdTable.NewFDAt(ctx, 1, fd, FDFlags{}); err != nil {
			t.Fatalf("fdTable.NewFDAt(1, r, FDFlags{}): got %v, wanted nil", err)
		} else if df != nil {
			t.Fatalf("fdTable.NewFDAt(1, r, FDFlags{}) displaced FD")
		}

		i := int32(2)
		fdTable.Remove(ctx, i)
		if fds, err := fdTable.NewFDs(ctx, 0, []*vfs.FileDescription{fd}, FDFlags{}); err != nil || fds[0] != i {
			t.Fatalf("Allocated %v FDs but wanted to allocate %v: %v", i, maxFD, err)
		}
	})
}

// Removing an FD that is not open leaves the table as it was, however large
// the FD: tmux's close(0x7fffffff) used to grow it to 32 MiB.
func TestFDTableRemoveOfUnopenedFDDoesNotGrow(t *testing.T) {
	runTest(t, func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, _ *limits.LimitSet) {
		if _, err := fdTable.NewFDs(ctx, 0, []*vfs.FileDescription{fd}, FDFlags{}); err != nil {
			t.Fatal(err)
		}
		before := fdTable.CurrentMaxFDs()
		for _, unopened := range []int32{1, fdsPerBucket + 1, MaxFdLimit - 1, math.MaxInt32} {
			if file := fdTable.Remove(ctx, unopened); file != nil {
				t.Fatalf("Remove(%d) of an unopened FD returned a file", unopened)
			}
			if after := fdTable.CurrentMaxFDs(); after != before {
				t.Fatalf("Remove(%d) of an unopened FD grew the table from %d to %d FDs", unopened, before, after)
			}
		}
		if slice := *fdTable.slice.Load(); len(slice) > 0 && slice[0].Load() == nil {
			t.Fatal("the bucket of the open FD disappeared")
		}
		if file := fdTable.Remove(ctx, 0); file == nil {
			t.Fatal("Remove(0) did not return the open file")
		} else {
			file.DecRef(ctx)
		}
	})
}

// A table starts with room for a bucket of descriptors and grows for more. Once
// its last reference is dropped, as when a process exits, long before it is
// reaped, it holds no storage for descriptors: every zombie and every process
// of a fork kept 12 KiB.
func TestFDTableStorage(t *testing.T) {
	runTest(t, func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, limitSet *limits.LimitSet) {
		if got := fdTable.fdBitmap.Size(); got != fdsPerBucket {
			t.Errorf("a new table's bitmap has %d bits; want %d", got, fdsPerBucket)
		}
		if _, err := fdTable.NewFDs(ctx, 0, []*vfs.FileDescription{fd, fd, fd}, FDFlags{}); err != nil {
			t.Fatal(err)
		}
		if fds, err := fdTable.NewFDs(ctx, 1500, []*vfs.FileDescription{fd}, FDFlags{}); err != nil || fds[0] != 1500 {
			t.Fatalf("NewFDs(1500) = %v, %v; want 1500", fds, err)
		}
		if got := fdTable.GetLastFd(); got != 1500 {
			t.Errorf("GetLastFd() = %d; want 1500", got)
		}
		if fds, err := fdTable.NewFDs(ctx, 0, []*vfs.FileDescription{fd}, FDFlags{}); err != nil || fds[0] != 3 {
			t.Errorf("NewFDs(0) = %v, %v; want 3", fds, err)
		}
		fdTable.DecRef(ctx)
		if n := len(*fdTable.slice.Load()); n != 0 {
			t.Errorf("a released table holds %d buckets", n)
		}
		if got := fdTable.fdBitmap.Size(); got != 0 {
			t.Errorf("a released table's bitmap has %d bits", got)
		}
		if got := fdTable.GetFDs(ctx); len(got) != 0 {
			t.Errorf("a released table holds descriptors %v", got)
		}
		if got := fdTable.GetLastFd(); got != 0 {
			t.Errorf("GetLastFd() of a released table = %d; want 0", got)
		}
	})
}

func TestFDTableOverLimit(t *testing.T) {
	runTest(t, func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, _ *limits.LimitSet) {
		if _, err := fdTable.NewFDs(ctx, maxFD, []*vfs.FileDescription{fd}, FDFlags{}); err == nil {
			t.Fatalf("fdTable.NewFDs(maxFD, f): got nil, wanted error")
		}

		if _, err := fdTable.NewFDs(ctx, maxFD-2, []*vfs.FileDescription{fd, fd, fd}, FDFlags{}); err == nil {
			t.Fatalf("fdTable.NewFDs(maxFD-2, {f,f,f}): got nil, wanted error")
		}

		if fds, err := fdTable.NewFDs(ctx, maxFD-3, []*vfs.FileDescription{fd, fd, fd}, FDFlags{}); err != nil {
			t.Fatalf("fdTable.NewFDs(maxFD-3, {f,f,f}): got %v, wanted nil", err)
		} else {
			for _, fd := range fds {
				fdTable.Remove(ctx, fd)
			}
		}

		if fds, err := fdTable.NewFDs(ctx, maxFD-1, []*vfs.FileDescription{fd}, FDFlags{}); err != nil || fds[0] != maxFD-1 {
			t.Fatalf("fdTable.NewFDAt(1, r, FDFlags{}): got %v, wanted nil", err)
		}

		if fds, err := fdTable.NewFDs(ctx, 0, []*vfs.FileDescription{fd}, FDFlags{}); err != nil {
			t.Fatalf("Adding an FD to a resized map: got %v, want nil", err)
		} else if len(fds) != 1 || fds[0] != 0 {
			t.Fatalf("Added an FD to a resized map: got %v, want {1}", fds)
		}
	})
}

// TestFDTable does a set of simple tests to make sure simple adds, removes,
// GetRefs, and DecRefs work. The ordering is just weird enough that a
// table-driven approach seemed clumsy.
func TestFDTable(t *testing.T) {
	runTest(t, func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, limitSet *limits.LimitSet) {
		// Cap the limit at one.
		limitSet.Set(limits.NumberOfFiles, limits.Limit{1, maxFD}, true)

		if _, err := fdTable.NewFDs(ctx, 0, []*vfs.FileDescription{fd}, FDFlags{}); err != nil {
			t.Fatalf("Adding an FD to an empty 1-size map: got %v, want nil", err)
		}

		if _, err := fdTable.NewFDs(ctx, 0, []*vfs.FileDescription{fd}, FDFlags{}); err == nil {
			t.Fatalf("Adding an FD to a filled 1-size map: got nil, wanted an error")
		}

		// Remove the previous limit.
		limitSet.Set(limits.NumberOfFiles, limits.Limit{maxFD, maxFD}, true)

		if fds, err := fdTable.NewFDs(ctx, 0, []*vfs.FileDescription{fd}, FDFlags{}); err != nil {
			t.Fatalf("Adding an FD to a resized map: got %v, want nil", err)
		} else if len(fds) != 1 || fds[0] != 1 {
			t.Fatalf("Added an FD to a resized map: got %v, want {1}", fds)
		}

		if df, err := fdTable.NewFDAt(ctx, 1, fd, FDFlags{}); err != nil {
			t.Fatalf("Replacing FD 1 via fdTable.NewFDAt(1, r, FDFlags{}): got %v, wanted nil", err)
		} else if df != nil {
			t.Fatalf("fdTable.NewFDAt(1, r, FDFlags{}) displaced FD")
		}

		if _, err := fdTable.NewFDAt(ctx, maxFD+1, fd, FDFlags{}); err == nil {
			t.Fatalf("Using an FD that was too large via fdTable.NewFDAt(%v, r, FDFlags{}): got nil, wanted an error", maxFD+1)
		}

		if ref, _ := fdTable.Get(1); ref == nil {
			t.Fatalf("fdTable.Get(1): got nil, wanted %v", fd)
		}

		if ref, _ := fdTable.Get(2); ref != nil {
			t.Fatalf("fdTable.Get(2): got a %v, wanted nil", ref)
		}

		ref := fdTable.Remove(ctx, 1)
		if ref == nil {
			t.Fatalf("fdTable.Remove(1) for an existing FD: failed, want success")
		}
		ref.DecRef(ctx)

		if ref := fdTable.Remove(ctx, 1); ref != nil {
			t.Fatalf("r.Remove(1) for a removed FD: got success, want failure")
		}
	})
}

func TestFDTableRemoveDoesNotGrow(t *testing.T) {
	for _, test := range []struct {
		name     string
		openFD   int32 // -1 leaves the table empty.
		removeFD int32
	}{
		{"empty", -1, 0},
		{"empty_large_fd", -1, math.MaxInt32},
		{"missing_bucket", fdsPerBucket, 0},
		{"missing_entry", fdsPerBucket, fdsPerBucket + 1},
		{"past_table", fdsPerBucket, 2 * fdsPerBucket},
		{"large_fd", fdsPerBucket, math.MaxInt32},
	} {
		t.Run(test.name, func(t *testing.T) {
			runTest(t, func(ctx context.Context, fdTable *FDTable, file *vfs.FileDescription, _ *limits.LimitSet) {
				defer fdTable.DecRef(ctx)
				if test.openFD >= 0 {
					if _, err := fdTable.NewFDAt(ctx, test.openFD, file, FDFlags{}); err != nil {
						t.Fatalf("NewFDAt(%d): %v", test.openFD, err)
					}
				}

				maxFDs := fdTable.CurrentMaxFDs()
				// get reports whether the entry is backed by an allocated bucket.
				_, _, hadBucket := fdTable.get(test.removeFD)
				if removed := fdTable.Remove(ctx, test.removeFD); removed != nil {
					removed.DecRef(ctx)
					t.Fatalf("Remove(%d) returned a file for an absent FD", test.removeFD)
				}
				if got := fdTable.CurrentMaxFDs(); got != maxFDs {
					t.Errorf("Remove(%d) grew table capacity from %d to %d", test.removeFD, maxFDs, got)
				}
				if _, _, hasBucket := fdTable.get(test.removeFD); hasBucket != hadBucket {
					t.Errorf("Remove(%d) allocated a bucket", test.removeFD)
				}
				if test.openFD >= 0 && !fdTable.Exists(test.openFD) {
					t.Errorf("Remove(%d) removed unrelated FD %d", test.removeFD, test.openFD)
				}
			})
		})
	}
}

func TestDescriptorFlags(t *testing.T) {
	runTest(t, func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, _ *limits.LimitSet) {
		if df, err := fdTable.NewFDAt(ctx, 2, fd, FDFlags{CloseOnExec: true}); err != nil {
			t.Fatalf("fdTable.NewFDAt(2, r, FDFlags{}): got %v, wanted nil", err)
		} else if df != nil {
			t.Fatalf("fdTable.NewFDAt(2, r, FDFlags{}) displaced FD")
		}

		newFile, flags := fdTable.Get(2)
		if newFile == nil {
			t.Fatalf("fdTable.Get(2): got a %v, wanted nil", newFile)
		}

		if !flags.CloseOnExec {
			t.Fatalf("new File flags %v don't match original %d\n", flags, 0)
		}
	})
}

func BenchmarkFDLookupAndDecRef(b *testing.B) {
	b.StopTimer() // Setup.

	runTest(b, func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, _ *limits.LimitSet) {
		fds, err := fdTable.NewFDs(ctx, 0, []*vfs.FileDescription{fd, fd, fd, fd, fd}, FDFlags{})
		if err != nil {
			b.Fatalf("fdTable.NewFDs: got %v, wanted nil", err)
		}

		b.StartTimer() // Benchmark.
		for i := 0; i < b.N; i++ {
			tf, _ := fdTable.Get(fds[i%len(fds)])
			tf.DecRef(ctx)
		}
	})
}

func BenchmarkNewFDAt(b *testing.B) {
	const maxLimit = 1 << 31
	b.StopTimer() // Setup.

	runTest(b, func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, limitSet *limits.LimitSet) {
		// Remove the previous limit.
		limitSet.Set(limits.NumberOfFiles, limits.Limit{maxLimit, maxLimit}, true)

		b.StartTimer() // Benchmark.
		for i := 0; i < b.N; i++ {
			_, err := fdTable.NewFDAt(ctx, int32(i%maxLimit), fd, FDFlags{})
			if err != nil {
				b.Fatalf("fdTable.NewFDAt: got %v, wanted nil", err)
			}
		}
	})
}

func BenchmarkFork(b *testing.B) {
	b.StopTimer() // Setup.

	runTest(b, func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, limitSet *limits.LimitSet) {
		for i := 0; i < maxFD; i++ {
			_, err := fdTable.NewFDAt(ctx, int32(i), fd, FDFlags{})
			if err != nil {
				b.Fatalf("fdTable.NewFDs: got %v, wanted nil", err)
			}
		}

		b.StartTimer() // Benchmark.
		for i := 0; i < b.N; i++ {
			t := fdTable.Fork(ctx, maxFD)
			t.DecRef(ctx)
		}
	})
}

// Fork and RemoveIf take no references of their own on a table's files: a
// file keeps one for each table that holds it.
func TestFDTableForkAndRemoveIfReferences(t *testing.T) {
	runTest(t, func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, _ *limits.LimitSet) {
		const n = 100
		base := fd.ReadRefs()
		for i := 0; i < n; i++ {
			if _, err := fdTable.NewFDAt(ctx, int32(i), fd, FDFlags{CloseOnExec: i%2 == 0}); err != nil {
				t.Fatalf("fdTable.NewFDAt(%d): %v", i, err)
			}
		}
		if got, want := fd.ReadRefs(), base+n; got != want {
			t.Fatalf("references with the table: got %d, want %d", got, want)
		}
		forked := fdTable.Fork(ctx, MaxFdLimit)
		if got, want := fd.ReadRefs(), base+2*n; got != want {
			t.Fatalf("references with the table and its fork: got %d, want %d", got, want)
		}
		// Close the fork's close-on-exec files, as exec does.
		forked.RemoveIf(ctx, func(_ *vfs.FileDescription, flags FDFlags) bool {
			return flags.CloseOnExec
		})
		if got, want := fd.ReadRefs(), base+n+n/2; got != want {
			t.Fatalf("references after the fork's exec: got %d, want %d", got, want)
		}
		for i := 0; i < n; i++ {
			file, flags := forked.Get(int32(i))
			if kept := file != nil; kept != (i%2 == 1) {
				t.Errorf("fork's FD %d kept: %t, its flags %+v", i, kept, flags)
			}
			if file != nil {
				file.DecRef(ctx)
			}
		}
		forked.DecRef(ctx)
		if got, want := fd.ReadRefs(), base+n; got != want {
			t.Fatalf("references after the fork's release: got %d, want %d", got, want)
		}
		fdTable.RemoveIf(ctx, func(*vfs.FileDescription, FDFlags) bool { return true })
		if got := fd.ReadRefs(); got != base {
			t.Fatalf("references after the table's removal of all: got %d, want %d", got, base)
		}
	})
}

// BenchmarkForkExecExit forks, from several goroutines at once, tables of
// many files that they share, as processes forked from one parent fork
// processes that exec and exit: each forks its own table, closes its
// close-on-exec files, and releases it.
func BenchmarkForkExecExit(b *testing.B) {
	runTest(b, func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, _ *limits.LimitSet) {
		for i := 0; i < maxFD; i++ {
			if _, err := fdTable.NewFDAt(ctx, int32(i), fd, FDFlags{}); err != nil {
				b.Fatalf("fdTable.NewFDAt(%d): %v", i, err)
			}
		}
		closeOnExec := func(_ *vfs.FileDescription, flags FDFlags) bool {
			return flags.CloseOnExec
		}
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			own := fdTable.Fork(ctx, maxFD)
			defer own.DecRef(ctx)
			for pb.Next() {
				forked := own.Fork(ctx, maxFD)
				forked.RemoveIf(ctx, closeOnExec)
				forked.DecRef(ctx)
			}
		})
	})
}

func BenchmarkCreateWithMaxFD(b *testing.B) {
	const maxLimit = 1 << 31
	runTest(b, func(ctx context.Context, _ *FDTable, fd *vfs.FileDescription, limitSet *limits.LimitSet) {
		// Remove the previous limit.
		limitSet.Set(limits.NumberOfFiles, limits.Limit{maxLimit, maxLimit}, true)

		for i := 0; i < b.N; i++ {
			fdTable := new(FDTable)
			fdTable.init()
			_, err := fdTable.NewFDAt(ctx, maxLimit-1, fd, FDFlags{})
			if err != nil {
				b.Fatalf("fdTable.NewFDs: got %v, wanted nil", err)
			}
			fdTable.DecRef(ctx)
		}
	})
}

func BenchmarkFDLookupAndDecRefConcurrent(b *testing.B) {
	b.StopTimer() // Setup.

	runTest(b, func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, _ *limits.LimitSet) {
		fds, err := fdTable.NewFDs(ctx, 0, []*vfs.FileDescription{fd, fd, fd, fd, fd}, FDFlags{})
		if err != nil {
			b.Fatalf("fdTable.NewFDs: got %v, wanted nil", err)
		}

		concurrency := runtime.GOMAXPROCS(0)
		if concurrency < 4 {
			concurrency = 4
		}
		each := b.N / concurrency

		b.StartTimer() // Benchmark.
		var wg sync.WaitGroup
		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < each; i++ {
					tf, _ := fdTable.Get(fds[i%len(fds)])
					tf.DecRef(ctx)
				}
			}()
		}
		wg.Wait()
	})
}

func TestSetFlagsForRange(t *testing.T) {
	type testCase struct {
		name    string
		startFd int32
		endFd   int32
		wantErr bool
	}
	testCases := []testCase{
		{"negative ranges", -100, -10, true},
		{"inverted positive ranges", 100, 10, true},
		{"good range", maxFD / 4, maxFD / 2, false},
	}

	for _, test := range testCases {
		runTest(t, func(ctx context.Context, fdTable *FDTable, fd *vfs.FileDescription, _ *limits.LimitSet) {
			for i := 0; i < maxFD; i++ {
				if _, err := fdTable.NewFDs(ctx, 0, []*vfs.FileDescription{fd}, FDFlags{}); err != nil {
					t.Fatalf("testCase: %v\nfdTable.NewFDs(_, 0, %+v, FDFlags{}): %d, want: nil", test, []*vfs.FileDescription{fd}, err)
				}
			}

			newFlags := FDFlags{CloseOnExec: true}
			if err := fdTable.SetFlagsForRange(ctx, test.startFd, test.endFd, newFlags); (err == nil) == test.wantErr {
				t.Fatalf("testCase: %v\nfdTable.SetFlagsForRange(_, %d, %d, %v): %v, waf: %t", test, test.startFd, test.endFd, newFlags, err, test.wantErr)
			}

			if test.wantErr {
				return
			}

			testRangeFlags := func(start int32, end int32, expected FDFlags) {
				for i := start; i <= end; i++ {
					file, flags := fdTable.Get(i)
					if file == nil || flags != expected {
						t.Fatalf("testCase: %v\nfdTable.Get(%d): (%v, %v), wanted (non-nil, %v)", test, i, file, flags, expected)
					}
				}
			}
			testRangeFlags(0, test.startFd-1, FDFlags{})
			testRangeFlags(test.startFd, test.endFd, newFlags)
			testRangeFlags(test.endFd+1, maxFD-1, FDFlags{})
		})
	}
}
