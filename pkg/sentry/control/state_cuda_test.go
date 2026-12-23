// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"testing"

	"gvisor.dev/gvisor/pkg/sentry/kernel"
)

// TestCheckpointCudaForForkKeepsPendingCheckpoint checks that a Kernel whose
// earlier checkpoint its resume has not yet restored, as a paused source's
// after a fork, keeps it: the processes that it checkpointed stay the ones
// that its resume restores, and cuda-checkpoint does not run again.
func TestCheckpointCudaForForkKeepsPendingCheckpoint(t *testing.T) {
	const path = "/usr/lib/ttc-nvidia/cuda-checkpoint"
	// A Kernel with no tasks, whose processes a second checkpoint could not
	// look for.
	k := &kernel.Kernel{}
	procs := []*kernel.ThreadGroup{{}, {}}
	k.AddStateToCheckpoint(cudaCheckpointPathKey, path)
	k.AddStateToCheckpoint(cudaCheckpointSequentialKey, false)
	k.AddStateToCheckpoint(cudaProcsKey, procs)
	if err := CheckpointCudaForFork(k, path); err != nil {
		t.Fatalf("CheckpointCudaForFork: %v", err)
	}
	got, _ := k.PopCheckpointState(cudaProcsKey).([]*kernel.ThreadGroup)
	if len(got) != len(procs) || got[0] != procs[0] || got[1] != procs[1] {
		t.Errorf("the processes for the resume to restore are %v, want %v", got, procs)
	}
	if got := k.PopCheckpointState(cudaCheckpointPathKey); got != path {
		t.Errorf("the checkpoint's cuda-checkpoint is %v, want %q", got, path)
	}
}
