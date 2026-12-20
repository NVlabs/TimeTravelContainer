// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package limits

import (
	"context"
)

// saveData is invoked by stateify.
func (l *LimitSet) saveData() map[LimitType]Limit {
	data := make(map[LimitType]Limit)
	for t := LimitType(0); t < numLimitTypes; t++ {
		if l.isSet&(1<<t) != 0 {
			data[t] = l.data[t]
		}
	}
	return data
}

// loadData is invoked by stateify.
func (l *LimitSet) loadData(_ context.Context, data map[LimitType]Limit) {
	for t, v := range data {
		// A type this build does not know can come only from a newer
		// one, and this one could not enforce it.
		if t >= 0 && t < numLimitTypes {
			l.data[t] = v
			l.isSet |= 1 << t
		}
	}
}
