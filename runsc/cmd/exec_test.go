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

package cmd

import (
	"errors"
	"os"
	"strconv"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/sentry/control/controlapi"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/runsc/specutils"
)

func TestUser(t *testing.T) {
	testCases := []struct {
		input   string
		want    user
		wantErr error
	}{
		{input: "0", want: user{kuid: 0, kuidSet: true, kgid: 0, kgidSet: false}},
		{input: "7", want: user{kuid: 7, kuidSet: true, kgid: 0, kgidSet: false}},
		{input: "49:343", want: user{kuid: 49, kuidSet: true, kgid: 343, kgidSet: true}},
		{input: "0:2401", want: user{kuid: 0, kuidSet: true, kgid: 2401, kgidSet: true}},
		{input: "4294967294:4294967294", want: user{kuid: 4294967294, kuidSet: true, kgid: 4294967294, kgidSet: true}},
		{input: "-1", wantErr: strconv.ErrSyntax},
		{input: "0:-1", wantErr: strconv.ErrSyntax},
		{input: "4294967296", wantErr: strconv.ErrRange},
		{input: "0:4294967296", wantErr: strconv.ErrRange},
		{input: "", wantErr: strconv.ErrSyntax},
		{input: "foo", wantErr: strconv.ErrSyntax},
		{input: ":123", wantErr: strconv.ErrSyntax},
		{input: "1:2:3", wantErr: strconv.ErrSyntax},
	}

	for _, tc := range testCases {
		var u user
		err := u.Set(tc.input)
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("user.Set(%q): got error %v, want %v", tc.input, err, tc.wantErr)
		} else if err == nil && u != tc.want {
			t.Errorf("user.Set(%s): got %+v, but wanted %+v", tc.input, u, tc.want)
		}
	}
}

func TestClosesInternalConsoleStdin(t *testing.T) {
	for _, tc := range []struct {
		ex   Exec
		want bool
	}{
		{ex: Exec{detach: true}, want: true},
		{ex: Exec{detach: true, internalConsoleStdin: true}},
		{ex: Exec{detach: true, internalConsoleTerminal: true}},
		{ex: Exec{}},
		{ex: Exec{internalConsoleStdin: true}},
	} {
		if got := tc.ex.closesInternalConsoleStdin(); got != tc.want {
			t.Errorf("detach %t, stdin %t, terminal %t: closes input %t, want %t", tc.ex.detach, tc.ex.internalConsoleStdin, tc.ex.internalConsoleTerminal, got, tc.want)
		}
	}
}

// TestExecBaseProcess checks that an exec starts from the container's process
// without the TERM that a TTC container's terminal gave it, as Docker's does,
// and with a TERM that its image or run gave it.
func TestExecBaseProcess(t *testing.T) {
	env := []string{"PATH=/bin", "HOSTNAME=demo", "TERM=xterm", "A=1"}
	for _, test := range []struct {
		name       string
		annotation string
		want       []string
	}{
		{name: "terminal's TERM", annotation: `["PATH","HOSTNAME","TERM"]`, want: []string{"PATH=/bin", "HOSTNAME=demo", "A=1"}},
		{name: "image's TERM", annotation: `["PATH","HOSTNAME"]`, want: env},
		{name: "no annotation", want: env},
		{name: "invalid annotation", annotation: `TERM`, want: env},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := &specs.Spec{Process: &specs.Process{Args: []string{"sh"}, Cwd: "/work", Env: append([]string(nil), env...)}}
			if test.annotation != "" {
				spec.Annotations = map[string]string{specutils.AnnotationTTCDaemonEnv: test.annotation}
			}
			got := execBaseProcess(spec)
			if !cmp.Equal(got.Env, test.want) {
				t.Errorf("env=%q, want %q", got.Env, test.want)
			}
			if got.Cwd != "/work" || !cmp.Equal(got.Args, []string{"sh"}) {
				t.Errorf("process=%+v, want the container's", got)
			}
			if !cmp.Equal(spec.Process.Env, env) {
				t.Errorf("the container's environment changed to %q", spec.Process.Env)
			}
		})
	}
}

// TestExecEnv checks that an exec's --env NAME=VALUE sets NAME and NAME alone
// unsets it, as Docker's exec -e does with a variable that its client has
// not set.
func TestExecEnv(t *testing.T) {
	env := []string{"A=1", "AB=7", "B=2", "PATH=/bin"}
	got, err := execEnv(env, []string{"A", "B=3", "C=4", "PATH", "A=5", "D"})
	if err != nil {
		t.Fatalf("execEnv: %v", err)
	}
	if want := []string{"AB=7", "B=2", "B=3", "C=4", "A=5"}; !cmp.Equal(got, want) {
		t.Errorf("execEnv = %q, want %q", got, want)
	}
	if want := []string{"A=1", "AB=7", "B=2", "PATH=/bin"}; !cmp.Equal(env, want) {
		t.Errorf("execEnv changed the container's environment to %q", env)
	}
	for _, bad := range []string{"", "=x"} {
		if got, err := execEnv(env, []string{bad}); err == nil {
			t.Errorf("execEnv(%q) = %q, want an error", bad, got)
		}
	}
}

func TestCLIArgs(t *testing.T) {
	testCases := []struct {
		name     string
		ex       Exec
		spec     specs.Process
		argv     []string
		expected controlapi.ExecArgs
		wantErr  error
	}{
		{
			name: "spec used by default",
			ex:   Exec{},
			spec: specs.Process{
				User:         specs.User{UID: 2, GID: 2, AdditionalGids: []uint32{1, 2, 3}},
				Capabilities: &specs.LinuxCapabilities{Bounding: []string{"CAP_DAC_OVERRIDE"}, Inheritable: []string{"CAP_DAC_OVERRIDE"}},
				Cwd:          "/foo/bar",
				Env:          []string{"FOO=bar"},
			},
			argv: []string{"ls", "/"},
			expected: controlapi.ExecArgs{
				Argv:             []string{"ls", "/"},
				Envv:             []string{"FOO=bar"},
				WorkingDirectory: "/foo/bar",
				KUID:             2,
				KGID:             2,
				ExtraKGIDs:       []auth.KGID{1, 2, 3},
				Capabilities: &auth.TaskCapabilities{
					BoundingCaps:    auth.CapabilitySetOf(linux.CAP_DAC_OVERRIDE),
					InheritableCaps: auth.CapabilitySetOf(linux.CAP_DAC_OVERRIDE),
				},
				SupportTTYs: true,
			},
		},
		{
			name: "spec overridden by CLI",
			ex: Exec{
				cwd:        "/baz",
				user:       user{kuid: 4, kuidSet: true, kgid: 4, kgidSet: true},
				extraKGIDs: []string{"4", "5", "6", "4294967294"},
				caps:       []string{"CAP_DAC_READ_SEARCH"},
				env:        []string{"BAZ=new", "XYZ=xyz,BAZ=new"},
			},
			spec: specs.Process{
				User:         specs.User{UID: 2, GID: 2, AdditionalGids: []uint32{1, 2, 3}},
				Capabilities: &specs.LinuxCapabilities{Bounding: []string{"CAP_DAC_OVERRIDE"}, Inheritable: []string{"CAP_DAC_OVERRIDE"}},
				Cwd:          "/foo/bar",
				Env:          []string{"FOO=bar"},
			},
			argv: []string{"ls", "/"},
			expected: controlapi.ExecArgs{
				Argv:             []string{"ls", "/"},
				Envv:             []string{"FOO=bar", "BAZ=new", "XYZ=xyz,BAZ=new"},
				WorkingDirectory: "/baz",
				KUID:             4,
				KGID:             4,
				ExtraKGIDs:       []auth.KGID{1, 2, 3, 4, 5, 6, 4294967294},
				Capabilities: &auth.TaskCapabilities{
					BoundingCaps:    auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_OVERRIDE, linux.CAP_DAC_READ_SEARCH}),
					EffectiveCaps:   auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_READ_SEARCH}),
					PermittedCaps:   auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_READ_SEARCH}),
					InheritableCaps: auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_OVERRIDE}),
					AmbientCaps:     auth.CapabilitySetOf(linux.CAP_DAC_READ_SEARCH),
				},
				SupportTTYs: true,
			},
		},
		{
			name: "root spec overridden with non-root user",
			ex: Exec{
				user: user{kuid: 1000, kuidSet: true},
			},
			spec: specs.Process{
				User: specs.User{UID: 0, GID: 0},
				Capabilities: &specs.LinuxCapabilities{
					Bounding:  []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
					Effective: []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
					Permitted: []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
				},
				Cwd: "/",
			},
			argv: []string{"id"},
			expected: controlapi.ExecArgs{
				Argv:             []string{"id"},
				WorkingDirectory: "/",
				KUID:             1000,
				KGID:             0,
				ExtraKGIDs:       []auth.KGID{},
				Capabilities: &auth.TaskCapabilities{
					BoundingCaps: auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_OVERRIDE, linux.CAP_SETUID}),
				},
				SupportTTYs: true,
			},
		},
		{
			name: "root spec overridden with explicitly capable non-root user",
			ex: Exec{
				user: user{kuid: 1000, kuidSet: true},
				caps: []string{"CAP_SETUID"},
			},
			spec: specs.Process{
				User: specs.User{UID: 0, GID: 0},
				Capabilities: &specs.LinuxCapabilities{
					Bounding:  []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
					Effective: []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
					Permitted: []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
				},
				Cwd: "/",
			},
			argv: []string{"id"},
			expected: controlapi.ExecArgs{
				Argv:             []string{"id"},
				WorkingDirectory: "/",
				KUID:             1000,
				KGID:             0,
				ExtraKGIDs:       []auth.KGID{},
				Capabilities: &auth.TaskCapabilities{
					BoundingCaps:  auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_OVERRIDE, linux.CAP_SETUID}),
					EffectiveCaps: auth.CapabilitySetOf(linux.CAP_SETUID),
					PermittedCaps: auth.CapabilitySetOf(linux.CAP_SETUID),
				},
				SupportTTYs: true,
			},
		},
		{
			name: "non-root spec overridden with root user",
			ex: Exec{
				user: user{kuid: 0, kuidSet: true},
			},
			spec: specs.Process{
				User: specs.User{UID: 1000, GID: 1000},
				Capabilities: &specs.LinuxCapabilities{
					Bounding: []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
				},
				Cwd: "/",
			},
			argv: []string{"id"},
			expected: controlapi.ExecArgs{
				Argv:             []string{"id"},
				WorkingDirectory: "/",
				KUID:             0,
				KGID:             1000,
				ExtraKGIDs:       []auth.KGID{},
				Capabilities: &auth.TaskCapabilities{
					BoundingCaps:  auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_OVERRIDE, linux.CAP_SETUID}),
					EffectiveCaps: auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_OVERRIDE, linux.CAP_SETUID}),
					PermittedCaps: auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_OVERRIDE, linux.CAP_SETUID}),
				},
				SupportTTYs: true,
			},
		},
		{
			// docker exec -u 1234:5678 in a root container.
			name: "resolved user replaces the container's",
			ex: Exec{
				resolvedUser: &specutils.ExecUser{UID: 1234, GID: 5678, AdditionalGIDs: []uint32{5678}},
				extraKGIDs:   []string{"9"},
			},
			spec: specs.Process{
				User: specs.User{UID: 0, GID: 0, AdditionalGids: []uint32{0, 1, 10}},
				Capabilities: &specs.LinuxCapabilities{
					Bounding:  []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
					Effective: []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
					Permitted: []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
				},
				Cwd: "/",
			},
			argv: []string{"id"},
			expected: controlapi.ExecArgs{
				Argv:             []string{"id"},
				WorkingDirectory: "/",
				KUID:             1234,
				KGID:             5678,
				ExtraKGIDs:       []auth.KGID{5678, 9},
				Capabilities: &auth.TaskCapabilities{
					BoundingCaps: auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_OVERRIDE, linux.CAP_SETUID}),
				},
				SupportTTYs: true,
			},
		},
		{
			// docker exec -u root in a non-root container.
			name: "resolved root user in a non-root container",
			ex: Exec{
				resolvedUser: &specutils.ExecUser{UID: 0, GID: 0, AdditionalGIDs: []uint32{0, 1}},
			},
			spec: specs.Process{
				User: specs.User{UID: 1000, GID: 1000, AdditionalGids: []uint32{1000, 20}},
				Capabilities: &specs.LinuxCapabilities{
					Bounding: []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
				},
				Cwd: "/",
			},
			argv: []string{"id"},
			expected: controlapi.ExecArgs{
				Argv:             []string{"id"},
				WorkingDirectory: "/",
				KUID:             0,
				KGID:             0,
				ExtraKGIDs:       []auth.KGID{0, 1},
				Capabilities: &auth.TaskCapabilities{
					BoundingCaps:  auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_OVERRIDE, linux.CAP_SETUID}),
					EffectiveCaps: auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_OVERRIDE, linux.CAP_SETUID}),
					PermittedCaps: auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_OVERRIDE, linux.CAP_SETUID}),
				},
				SupportTTYs: true,
			},
		},
		{
			name:    "negative supplementary GID",
			ex:      Exec{extraKGIDs: []string{"-1"}},
			wantErr: strconv.ErrSyntax,
		},
		{
			name:    "supplementary GID exceeds uint32",
			ex:      Exec{extraKGIDs: []string{"4294967296"}},
			wantErr: strconv.ErrRange,
		},
		{
			name:    "relative working directory",
			ex:      Exec{cwd: "tmp"},
			spec:    specs.Process{Cwd: "/"},
			wantErr: errRelativeWorkingDirectory,
		},
		{
			name: "bare env name unsets the container's variable",
			ex:   Exec{env: []string{"FOO", "BAR=1"}},
			spec: specs.Process{
				Capabilities: &specs.LinuxCapabilities{Bounding: []string{"CAP_DAC_OVERRIDE"}},
				Cwd:          "/",
				Env:          []string{"FOO=bar", "PATH=/bin"},
			},
			argv: []string{"env"},
			expected: controlapi.ExecArgs{
				Argv:             []string{"env"},
				Envv:             []string{"PATH=/bin", "BAR=1"},
				WorkingDirectory: "/",
				ExtraKGIDs:       []auth.KGID{},
				Capabilities: &auth.TaskCapabilities{
					BoundingCaps: auth.CapabilitySetOf(linux.CAP_DAC_OVERRIDE),
				},
				SupportTTYs: true,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e, err := tc.ex.argsFromCLI(&tc.spec, tc.argv, true)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("argsFromCLI(%+v): got error %v, want %v", tc.ex, err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if diff := cmp.Diff(*e, tc.expected, cmpopts.IgnoreUnexported(os.File{})); diff != "" {
				t.Errorf("argsFromCLI(%+v): diff (+want -got):\n%s", tc.ex, diff)
			}
		})
	}
}

func TestJSONArgs(t *testing.T) {
	testCases := []struct {
		name     string
		ex       Exec
		spec     specs.Process
		p        specs.Process
		expected controlapi.ExecArgs
	}{
		{
			name: "flags overridden by process file",
			ex: Exec{
				cwd:         "/baz/quux",
				user:        user{kuid: 1, kgid: 1},
				extraKGIDs:  []string{"4", "5", "6"},
				caps:        []string{"CAP_SETGID"},
				processPath: "/bin/foo",
			},
			spec: specs.Process{
				Capabilities: &specs.LinuxCapabilities{Bounding: []string{"CAP_DAC_READ_SEARCH"}},
			},
			p: specs.Process{
				User: specs.User{UID: 0, GID: 0, AdditionalGids: []uint32{1, 2, 3}},
				Args: []string{"ls", "/"},
				Cwd:  "/foo/bar",
				Capabilities: &specs.LinuxCapabilities{
					Bounding:    []string{"CAP_DAC_OVERRIDE"},
					Effective:   []string{"CAP_DAC_OVERRIDE"},
					Inheritable: []string{"CAP_DAC_OVERRIDE"},
					Permitted:   []string{"CAP_DAC_OVERRIDE"},
				},
			},
			expected: controlapi.ExecArgs{
				Argv:             []string{"ls", "/"},
				WorkingDirectory: "/foo/bar",
				KUID:             0,
				KGID:             0,
				ExtraKGIDs:       []auth.KGID{1, 2, 3},
				Capabilities: &auth.TaskCapabilities{
					BoundingCaps:    auth.CapabilitySetOf(linux.CAP_DAC_OVERRIDE),
					EffectiveCaps:   auth.CapabilitySetOf(linux.CAP_DAC_OVERRIDE),
					InheritableCaps: auth.CapabilitySetOf(linux.CAP_DAC_OVERRIDE),
					PermittedCaps:   auth.CapabilitySetOf(linux.CAP_DAC_OVERRIDE),
				},
				SupportTTYs: true,
			},
		},
		{
			name: "capabilities fallback to spec",
			ex:   Exec{},
			spec: specs.Process{
				Capabilities: &specs.LinuxCapabilities{
					Bounding: []string{"CAP_DAC_READ_SEARCH"}},
			},
			p: specs.Process{
				User: specs.User{UID: 0, GID: 0},
				Args: []string{"ls", "/"},
				Cwd:  "/foo/bar",
				// Does not specify capabilities.
			},
			expected: controlapi.ExecArgs{
				Argv:             []string{"ls", "/"},
				WorkingDirectory: "/foo/bar",
				KUID:             0,
				KGID:             0,
				ExtraKGIDs:       []auth.KGID{},
				Capabilities: &auth.TaskCapabilities{
					BoundingCaps: auth.CapabilitySetOf(linux.CAP_DAC_READ_SEARCH),
				},
				SupportTTYs: true,
			},
		},
		{
			name: "capabilities fallback clears root privileges for non-root process",
			ex:   Exec{},
			spec: specs.Process{
				User: specs.User{UID: 0, GID: 0},
				Capabilities: &specs.LinuxCapabilities{
					Bounding:  []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
					Effective: []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
					Permitted: []string{"CAP_DAC_OVERRIDE", "CAP_SETUID"},
				},
			},
			p: specs.Process{
				User: specs.User{UID: 1000, GID: 1000},
				Args: []string{"id"},
				Cwd:  "/",
			},
			expected: controlapi.ExecArgs{
				Argv:             []string{"id"},
				WorkingDirectory: "/",
				KUID:             1000,
				KGID:             1000,
				ExtraKGIDs:       []auth.KGID{},
				Capabilities: &auth.TaskCapabilities{
					BoundingCaps: auth.CapabilitySetOfMany([]linux.Capability{linux.CAP_DAC_OVERRIDE, linux.CAP_SETUID}),
				},
				SupportTTYs: true,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e, err := argsFromProcess(&tc.spec, &tc.p, true)
			if err != nil {
				t.Errorf("argsFromProcess(%+v): got error: %+v", tc.p, err)
				return
			}
			if diff := cmp.Diff(*e, tc.expected, cmpopts.IgnoreUnexported(os.File{})); diff != "" {
				t.Errorf("argsFromProcess(%+v): diff (+want -got):\n%s", tc.p, diff)
			}
		})
	}
}
