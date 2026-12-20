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

//go:build amd64 || 386
// +build amd64 386

package arch

import (
	"context"

	"gvisor.dev/gvisor/pkg/sentry/arch/fpu"
)

// saveFpStateLayout is invoked by stateify.
func (s *State) saveFpStateLayout() fpu.XstateLayout {
	if s.fpStateLayout == nil {
		return fpu.HostXstateLayout()
	}
	return *s.fpStateLayout
}

// loadFpStateLayout is invoked by stateify.
func (s *State) loadFpStateLayout(_ context.Context, layout fpu.XstateLayout) {
	s.fpStateLayout = &layout
}

// afterLoadFPState is invoked by afterLoad.
func (s *State) afterLoadFPState() {
	var saved fpu.XstateLayout
	if s.fpStateLayout != nil {
		saved = *s.fpStateLayout
	}
	s.fpState.AfterLoadFrom(saved)
	s.fpStateLayout = fpu.SharedHostXstateLayout()
}
