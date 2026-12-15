// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package gofer

import (
	"encoding/base64"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/lisafs"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// imageACL is the access ACL "u::rw-,u:1001:r--,g::r--,m::r--,o::---" in the
// extended attribute's binary form.
func imageACL() []byte {
	xattr := linux.PosixACLXattr{
		Version: linux.POSIX_ACL_XATTR_VERSION,
		Entries: []linux.PosixACLXattrEntry{
			{Tag: linux.ACL_USER_OBJ, Perm: 6, ID: linux.ACL_UNDEFINED_ID},
			{Tag: linux.ACL_USER, Perm: 4, ID: 1001},
			{Tag: linux.ACL_GROUP_OBJ, Perm: 4, ID: linux.ACL_UNDEFINED_ID},
			{Tag: linux.ACL_MASK, Perm: 4, ID: linux.ACL_UNDEFINED_ID},
			{Tag: linux.ACL_OTHER, Perm: 0, ID: linux.ACL_UNDEFINED_ID},
		},
	}
	buf := make([]byte, xattr.SizeBytes())
	xattr.MarshalBytes(buf)
	return buf
}

func TestParseServedPosixACL(t *testing.T) {
	want, err := vfs.ParsePosixACL(imageACL(), auth.NewRootUserNamespace())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		value []byte
	}{
		{name: "binary", value: imageACL()},
		{name: "base64", value: []byte(base64.RawStdEncoding.EncodeToString(imageACL()))},
	} {
		got, err := parseServedPosixACL(tc.value)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got.String() != want.String() {
			t.Errorf("%s: ACL %s, want %s", tc.name, got, want)
		}
	}
	if _, err := parseServedPosixACL([]byte("not an ACL")); err == nil {
		t.Error("a malformed ACL parsed")
	}
}

func TestStatxSaysWhichFilesHavePosixACLs(t *testing.T) {
	var i inode
	for _, tc := range []struct {
		name string
		stat lisafs.Statx
		want bool
	}{
		{name: "has one", stat: lisafs.Statx{AttributesMask: lisafs.StatxAttrPosixACL, Attributes: lisafs.StatxAttrPosixACL}, want: true},
		{name: "older gofer keeps what was known", stat: lisafs.Statx{}, want: true},
		{name: "has none", stat: lisafs.Statx{AttributesMask: lisafs.StatxAttrPosixACL}},
	} {
		i.updatePosixACLFromStatx(&tc.stat)
		if got := i.posixACL.Load(); got != tc.want {
			t.Errorf("%s: has an ACL = %t, want %t", tc.name, got, tc.want)
		}
	}
}
