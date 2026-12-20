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

package limits

import (
	"bytes"
	"context"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/state"
)

func TestSet(t *testing.T) {
	testCases := []struct {
		limit       Limit
		privileged  bool
		expectedErr error
	}{
		{limit: Limit{Cur: 50, Max: 50}, privileged: false, expectedErr: nil},
		{limit: Limit{Cur: 20, Max: 50}, privileged: false, expectedErr: nil},
		{limit: Limit{Cur: 20, Max: 60}, privileged: false, expectedErr: unix.EPERM},
		{limit: Limit{Cur: 60, Max: 50}, privileged: false, expectedErr: unix.EINVAL},
		{limit: Limit{Cur: 11, Max: 10}, privileged: false, expectedErr: unix.EINVAL},
		{limit: Limit{Cur: 20, Max: 60}, privileged: true, expectedErr: nil},
	}

	ls := NewLimitSet()
	for _, tc := range testCases {
		if _, err := ls.Set(1, tc.limit, tc.privileged); err != tc.expectedErr {
			t.Fatalf("Tried to set Limit to %+v and privilege %t: got %v, wanted %v", tc.limit, tc.privileged, err, tc.expectedErr)
		}
	}

}

// TestLimitsSetAndUnset checks that a LimitSet tells a limit that is set,
// even to zero, from one that is not, which is infinite and which Set does
// not check, and that a copy is independent of its original.
func TestLimitsSetAndUnset(t *testing.T) {
	ls := NewLimitSet()
	infinite := Limit{Cur: Infinity, Max: Infinity}
	for _, lt := range AllLimitTypes {
		if got := ls.Get(lt); got != infinite {
			t.Fatalf("Get(%v) of a new set = %+v, want %+v", lt, got, infinite)
		}
	}
	ls.SetUnchecked(Core, Limit{})
	if got := ls.Get(Core); got != (Limit{}) {
		t.Errorf("Get(Core) after setting it to zero = %+v, want zero", got)
	}
	// A set limit is checked: the current value cannot exceed the maximum.
	if _, err := ls.Set(Core, Limit{Cur: 2, Max: 1}, true); err != unix.EINVAL {
		t.Errorf("Set(Core) above its maximum: got %v, want EINVAL", err)
	}
	// One that is not set is not.
	old, err := ls.Set(Rttime, Limit{Cur: 2, Max: 1}, false)
	if err != nil || old != (Limit{}) {
		t.Errorf("Set(Rttime) never set before = %+v, %v, want zero, nil", old, err)
	}

	cp := ls.GetCopy()
	cp.SetUnchecked(Core, Limit{Cur: 5, Max: 5})
	cp.SetUnchecked(Stack, Limit{Cur: 8, Max: 9})
	if got := ls.Get(Core); got != (Limit{}) {
		t.Errorf("Get(Core) of the original after changing the copy = %+v, want zero", got)
	}
	if got := ls.Get(Stack); got != infinite {
		t.Errorf("Get(Stack) of the original after setting it in the copy = %+v, want %+v", got, infinite)
	}
	if got := cp.Get(Rttime); got != (Limit{Cur: 2, Max: 1}) {
		t.Errorf("Get(Rttime) of the copy = %+v, want what the original had", got)
	}
}

// TestLimitsSaveLoad checks that a LimitSet saves as the map of the limits that
// are set, as it did when it was one, and loads back the same limits.
func TestLimitsSaveLoad(t *testing.T) {
	ls := NewLimitSet()
	ls.SetUnchecked(CPU, Limit{Cur: 1, Max: 2})
	ls.SetUnchecked(Core, Limit{})
	ls.SetUnchecked(Rttime, Limit{Cur: Infinity, Max: Infinity})
	want := map[LimitType]Limit{CPU: {Cur: 1, Max: 2}, Core: {}, Rttime: {Cur: Infinity, Max: Infinity}}
	saved := ls.saveData()
	if len(saved) != len(want) {
		t.Fatalf("saveData() = %v, want %v", saved, want)
	}
	for lt, v := range want {
		if got, ok := saved[lt]; !ok || got != v {
			t.Errorf("saveData()[%v] = %+v, %t, want %+v", lt, got, ok, v)
		}
	}

	var image bytes.Buffer
	if _, err := state.Save(context.Background(), &image, ls); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	loaded := NewLimitSet()
	if _, err := state.Load(context.Background(), bytes.NewReader(image.Bytes()), loaded); err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	for _, lt := range AllLimitTypes {
		if got, want := loaded.Get(lt), ls.Get(lt); got != want {
			t.Errorf("Get(%v) after a save and load = %+v, want %+v", lt, got, want)
		}
	}
	// Core is still set, so Set still checks it.
	if _, err := loaded.Set(Core, Limit{Cur: 0, Max: 1}, false); err != unix.EPERM {
		t.Errorf("unprivileged Set(Core) above its maximum after a load: got %v, want EPERM", err)
	}
}
