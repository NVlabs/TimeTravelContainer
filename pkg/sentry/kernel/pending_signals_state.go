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
	"context"

	"gvisor.dev/gvisor/pkg/abi/linux"
)

// +stateify savable
type savedPendingSignal struct {
	si    *linux.SignalInfo
	timer *IntervalTimer

	// uc and infoLost are pendingSignal's.
	uc       *UserCounters
	infoLost bool
}

// saveSignals is invoked by stateify.
func (p *pendingSignals) saveSignals() []savedPendingSignal {
	var pending []savedPendingSignal
	if p.signals == nil {
		return pending
	}
	for _, q := range p.signals {
		for ps := q.pendingSignalList.Front(); ps != nil; ps = ps.Next() {
			pending = append(pending, savedPendingSignal{
				si:       ps.SignalInfo,
				timer:    ps.timer,
				uc:       ps.uc,
				infoLost: ps.infoLost,
			})
		}
	}
	return pending
}

// loadSignals is invoked by stateify.
func (p *pendingSignals) loadSignals(_ context.Context, pending []savedPendingSignal) {
	// The signals were queued, so they are restored without limits, and
	// still counted where they were: UserCounters.sigPending is saved too.
	for _, sps := range pending {
		p.push(&pendingSignal{
			SignalInfo: sps.si,
			timer:      sps.timer,
			uc:         sps.uc,
			infoLost:   sps.infoLost,
		})
	}
}
