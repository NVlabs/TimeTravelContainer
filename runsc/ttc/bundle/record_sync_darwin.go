// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package bundle

import "os"

// syncData makes what was written to f durable: as f.Sync does, for darwin
// has no fdatasync.
func syncData(f *os.File) error {
	return f.Sync()
}
