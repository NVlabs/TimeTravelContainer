// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package proc

import (
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/usermem"
)

// TestYAMAPtraceScopeWrite checks who may write ptrace_scope, and what: as
// Linux's yama_dointvec_minmax(), a writer with CAP_SYS_PTRACE in the root
// user namespace, a level from 0 to 3, and once 3, only 3.
func TestYAMAPtraceScopeWrite(t *testing.T) {
	root := auth.NewRootCredentials(auth.NewRootUserNamespace())
	noPtrace := root.Fork()
	noPtrace.EffectiveCaps &^= auth.CapabilitySetOf(linux.CAP_SYS_PTRACE)
	childNS, err := root.NewChildUserNamespace()
	if err != nil {
		t.Fatalf("NewChildUserNamespace: %v", err)
	}
	// All capabilities, in the child user namespace only.
	inChild := root.ForkIntoUserNamespace(childNS)

	level := atomicbitops.FromInt32(linux.YAMA_SCOPE_RELATIONAL)
	s := &yamaPtraceScope{level: &level}
	for _, tc := range []struct {
		name  string
		creds *auth.Credentials
		value string
		err   error
		want  int32
	}{
		{"without CAP_SYS_PTRACE", noPtrace, "0", linuxerr.EPERM, linux.YAMA_SCOPE_RELATIONAL},
		{"from a child user namespace", inChild, "0", linuxerr.EPERM, linux.YAMA_SCOPE_RELATIONAL},
		{"disabled", root, "0", nil, linux.YAMA_SCOPE_DISABLED},
		{"below the levels", root, "-1", linuxerr.EINVAL, linux.YAMA_SCOPE_DISABLED},
		{"above the levels", root, "4", linuxerr.EINVAL, linux.YAMA_SCOPE_DISABLED},
		{"capability", root, "2\n", nil, linux.YAMA_SCOPE_CAPABILITY},
		{"relational", root, "1", nil, linux.YAMA_SCOPE_RELATIONAL},
		{"no attach", root, "3", nil, linux.YAMA_SCOPE_NO_ATTACH},
		{"no attach stays", root, "1", linuxerr.EINVAL, linux.YAMA_SCOPE_NO_ATTACH},
		{"no attach again", root, "3", nil, linux.YAMA_SCOPE_NO_ATTACH},
	} {
		ctx := auth.ContextWithCredentials(contexttest.Context(t), tc.creds)
		if _, err := s.Write(ctx, nil, usermem.BytesIOSequence([]byte(tc.value)), 0); err != tc.err {
			t.Errorf("%s: writing %q: got error %v, want %v", tc.name, tc.value, err, tc.err)
		}
		if got := level.Load(); got != tc.want {
			t.Errorf("%s: level after writing %q: got %d, want %d", tc.name, tc.value, got, tc.want)
		}
	}
}
