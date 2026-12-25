# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "ttcvolume",
    srcs = [
        "base.go",
        "gc.go",
        "host_ops_darwin.go",
        "inode_sync.go",
        "host_ops_linux.go",
        "metadata.go",
        "remote.go",
        "repository.go",
        "snapshot.go",
    ],
    visibility = ["//visibility:public"],
    deps = [
        "//pkg/hostarch",
        "//pkg/hostthread",
        "//pkg/sparsefile",
        "//pkg/ttcsnapshot",
        "@org_golang_x_sync//errgroup:go_default_library",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)

go_test(
    name = "ttcvolume_test",
    # It takes half a minute or more, and a minute beside other tests.
    size = "medium",
    srcs = [
        "adopt_test.go",
        "inode_sync_test.go",
        "metadata_cold_test.go",
        "metadata_delete_test.go",
        "punch_hole_test.go",
        "remote_test.go",
        "repository_test.go",
        "snapshot_test.go",
        "sync_test.go",
    ],
    library = ":ttcvolume",
    deps = ["//pkg/hostarch"],
)
