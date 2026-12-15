// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package boot

import (
	"fmt"
	"os"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/loader"
	"gvisor.dev/gvisor/runsc/specutils"
)

// initWarningLog has the sandbox of the named container append to fd, if it
// is positive, the warnings that the container's user should see, a line
// each, as ttcd writes its own: those of the executables that keep a hash of
// their own code (see kernel.SelfHashedExecutableWarning). 0 means none, as
// for the user log.
func initWarningLog(fd int, container string) {
	if fd <= 0 {
		return
	}
	warnings := os.NewFile(uintptr(fd), "warning log")
	kernel.SelfHashedExecutableWarning = func(name string) {
		// One write, which O_APPEND keeps whole beside ttcd's own lines.
		fmt.Fprintf(warnings, "ttcd: warning: container %s: %s checks a hash of its own code (ELF section %s), which systrap's syscall patches change, and may refuse to start: set skip_binary_checksum_checks in its configuration, or run the container with --no-syscall-patching\n", container, name, loader.SelfHashSection)
	}
}

// warningContainerName returns the name of the container of spec, as its
// user knows it, or id if it has none. Every sandbox of a TTC family,
// including one that starts a branch beside its peers under an ID of its
// own, has the family's name, and a restored family has its own.
func warningContainerName(spec *specs.Spec, id string) string {
	if spec != nil {
		if name := specutils.TTCContainerName(spec); name != "" {
			return name
		}
	}
	return id
}
