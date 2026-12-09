// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package semaphore

import (
	"gvisor.dev/gvisor/pkg/state"
)

// How this package's types load from what older builds saved; see
// pkg/state/migrate.go, and runsc/ttcd/schemas for their shapes.
func init() {
	// Builds before SEM_UNDO kept no adjustments: no undo list holds any of a
	// set of theirs.
	state.RegisterMigration(state.Migration{
		Type:   "pkg/sentry/kernel/semaphore.Set",
		Fields: []string{"registry", "obj", "opTime", "changeTime", "sems", "dead"},
		Zero:   []string{"undos"},
	})
}
