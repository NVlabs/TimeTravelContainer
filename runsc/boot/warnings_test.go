// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package boot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/runsc/specutils"
)

func TestWarningContainerName(t *testing.T) {
	named := &specs.Spec{Annotations: map[string]string{specutils.ContainerdContainerNameAnnotation: "web"}}
	restored := &specs.Spec{Annotations: map[string]string{
		specutils.ContainerdContainerNameAnnotation: "web",
		specutils.AnnotationTTCName:                 "web2",
	}}
	for _, test := range []struct {
		name string
		spec *specs.Spec
		want string
	}{
		{"named", named, "web"},
		{"restored under a name of its own", restored, "web2"},
		{"unnamed", &specs.Spec{}, "ttc-bootstrap-0123"},
		{"no spec", nil, "ttc-bootstrap-0123"},
	} {
		if got := warningContainerName(test.spec, "ttc-bootstrap-0123"); got != test.want {
			t.Errorf("%s: warningContainerName() = %q, want %q", test.name, got, test.want)
		}
	}
}

func TestInitWarningLogAppendsALineEach(t *testing.T) {
	defer func(old func(string)) { kernel.SelfHashedExecutableWarning = old }(kernel.SelfHashedExecutableWarning)
	kernel.SelfHashedExecutableWarning = nil
	initWarningLog(0, "web")
	if kernel.SelfHashedExecutableWarning != nil {
		t.Fatal("a warning log was set up without its file descriptor")
	}

	path := filepath.Join(t.TempDir(), "ttcd.log")
	if err := os.WriteFile(path, []byte("ttcd listening\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Dup(int(f.Fd()))
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	initWarningLog(fd, "web")
	kernel.SelfHashedExecutableWarning("/usr/bin/clickhouse")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	if len(lines) != 2 || lines[0] != "ttcd listening" ||
		!strings.HasPrefix(lines[1], "ttcd: warning: container web: /usr/bin/clickhouse checks a hash of its own code (ELF section .clickhouse.hash)") ||
		!strings.Contains(lines[1], "skip_binary_checksum_checks") || !strings.Contains(lines[1], "--no-syscall-patching") {
		t.Errorf("log = %q", got)
	}
}
