// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package user

import (
	"io"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// OpenAccountsFile opens path, an account file such as /etc/passwd or
// /etc/group of the container whose mount namespace is mns, for reading with
// ctx's credentials, as Docker opens it to resolve a user: its symbolic links
// resolve within mns's root. It returns nil, as for a missing file, if path
// names no regular file or the file cannot be opened.
func OpenAccountsFile(ctx context.Context, mns *vfs.MountNamespace, path string) io.ReadCloser {
	root := mns.Root(ctx)
	defer root.DecRef(ctx)
	// O_NONBLOCK: a FIFO there must not hold the open until a writer comes.
	fd, err := root.Mount().Filesystem().VirtualFilesystem().OpenAt(ctx, auth.CredentialsFromContext(ctx), &vfs.PathOperation{
		Root:               root,
		Start:              root,
		Path:               fspath.Parse(path),
		FollowFinalSymlink: true,
	}, &vfs.OpenOptions{Flags: linux.O_RDONLY | linux.O_NONBLOCK})
	if err != nil {
		return nil
	}
	stat, err := fd.Stat(ctx, vfs.StatOptions{Mask: linux.STATX_TYPE})
	if err != nil || stat.Mask&linux.STATX_TYPE == 0 || stat.Mode&linux.FileTypeMask != linux.ModeRegular {
		fd.DecRef(ctx)
		return nil
	}
	return &accountsFile{fileReader{ctx: ctx, fd: fd}}
}

// accountsFile is an account file that OpenAccountsFile opened.
type accountsFile struct {
	fileReader
}

// Close implements io.Closer.Close.
func (f *accountsFile) Close() error {
	f.fd.DecRef(f.ctx)
	return nil
}
