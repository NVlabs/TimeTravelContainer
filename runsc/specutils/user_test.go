// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package specutils

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

// accountFiles serves a container's account files to ResolveExecUser and
// counts the readers it has not closed.
type accountFiles struct {
	files map[string]string
	open  int
}

type accountReader struct {
	io.Reader
	files *accountFiles
}

func (r *accountReader) Close() error {
	r.files.open--
	return nil
}

func (a *accountFiles) Open(name string) (io.ReadCloser, error) {
	contents, ok := a.files[name]
	if !ok {
		return nil, nil
	}
	a.open++
	return &accountReader{Reader: strings.NewReader(contents), files: a}, nil
}

func TestResolveExecUser(t *testing.T) {
	const (
		passwd = "root:x:0:0:root:/root:/bin/sh\n" +
			"app:x:123:456::/home/app:/bin/sh\n" +
			"nobody:x:65534:65534:nobody:/:/sbin/nologin\n"
		group = "root:x:0:root\n" +
			"bin:x:1:root,bin\n" +
			"app:x:456:\n" +
			"extra:x:789:app\n" +
			"more:x:790:other,app\n" +
			"added:x:1011:\n" +
			"nogroup:x:65534:\n"
	)
	for _, tc := range []struct {
		name     string
		user     string
		groupAdd []string
		missing  bool
		want     ExecUser
	}{
		{
			name: "name",
			user: "app",
			want: ExecUser{UID: 123, GID: 456, AdditionalGIDs: []uint32{456, 789, 790}},
		},
		{
			name: "UID of an entry",
			user: "123",
			want: ExecUser{UID: 123, GID: 456, AdditionalGIDs: []uint32{456, 789, 790}},
		},
		{
			name: "root, a member of its own group",
			user: "root",
			want: ExecUser{UID: 0, GID: 0, AdditionalGIDs: []uint32{0, 1}},
		},
		{
			name: "no user is root",
			want: ExecUser{UID: 0, GID: 0, AdditionalGIDs: []uint32{0, 1}},
		},
		{
			name: "UID without an entry",
			user: "1234",
			want: ExecUser{UID: 1234, GID: 0, AdditionalGIDs: []uint32{0}},
		},
		{
			name: "UID and GID without entries",
			user: "1234:5678",
			want: ExecUser{UID: 1234, GID: 5678, AdditionalGIDs: []uint32{5678}},
		},
		{
			name: "name and group name",
			user: "app:extra",
			want: ExecUser{UID: 123, GID: 789, AdditionalGIDs: []uint32{789}},
		},
		{
			name: "nobody",
			user: "nobody",
			want: ExecUser{UID: 65534, GID: 65534, AdditionalGIDs: []uint32{65534}},
		},
		{
			name:     "added groups",
			user:     "app",
			groupAdd: []string{"added", "2000", "456", "extra"},
			want:     ExecUser{UID: 123, GID: 456, AdditionalGIDs: []uint32{456, 789, 790, 1011, 2000}},
		},
		{
			name:    "UIDs without files",
			user:    "1234:5678",
			missing: true,
			want:    ExecUser{UID: 1234, GID: 5678, AdditionalGIDs: []uint32{5678}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := &accountFiles{files: map[string]string{"/etc/passwd": passwd, "/etc/group": group}}
			if tc.missing {
				files.files = nil
			}
			got, err := ResolveExecUser(tc.user, tc.groupAdd, files.Open)
			if err != nil {
				t.Fatalf("ResolveExecUser(%q, %q): %v", tc.user, tc.groupAdd, err)
			}
			if got.UID != tc.want.UID || got.GID != tc.want.GID || !slices.Equal(got.AdditionalGIDs, tc.want.AdditionalGIDs) {
				t.Errorf("ResolveExecUser(%q, %q) = %+v, want %+v", tc.user, tc.groupAdd, got, tc.want)
			}
			if files.open != 0 {
				t.Errorf("ResolveExecUser left %d account files open", files.open)
			}
		})
	}

	for _, tc := range []struct {
		name     string
		user     string
		groupAdd []string
		missing  bool
		want     string
	}{
		{name: "unknown name", user: "nosuchuser", want: `resolving user "nosuchuser": unable to find user nosuchuser: no matching entries in passwd file`},
		{name: "unknown group", user: "app:nosuchgroup", want: "unable to find group nosuchgroup"},
		{name: "unknown added group", user: "app", groupAdd: []string{"nosuchgroup"}, want: `resolving additional group "nosuchgroup"`},
		{name: "name without files", user: "app", missing: true, want: "unable to find user app"},
		{name: "overflowing UID", user: "2147483648", want: `numeric user ID "2147483648" must be in range`},
		{name: "overflowing GID", user: "1:2147483648", want: `numeric group ID "2147483648" must be in range`},
		{name: "overflowing added GID", groupAdd: []string{"2147483648"}, want: `numeric additional group ID "2147483648" must be in range`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := &accountFiles{files: map[string]string{"/etc/passwd": passwd, "/etc/group": group}}
			if tc.missing {
				files.files = nil
			}
			got, err := ResolveExecUser(tc.user, tc.groupAdd, files.Open)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ResolveExecUser(%q, %q) = (%+v, %v), want an error containing %q", tc.user, tc.groupAdd, got, err, tc.want)
			}
			if files.open != 0 {
				t.Errorf("ResolveExecUser left %d account files open", files.open)
			}
		})
	}

	// An error opening a file is the resolution's.
	failure := errors.New("filling the file failed")
	if _, err := ResolveExecUser("app", nil, func(string) (io.ReadCloser, error) { return nil, failure }); !errors.Is(err, failure) {
		t.Errorf("ResolveExecUser with a failing open: %v, want %v", err, failure)
	}
}
