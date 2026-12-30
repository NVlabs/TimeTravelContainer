# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "filetree",
    srcs = [
        "filetree.go",
        "host_darwin.go",
        "host_linux.go",
    ],
    visibility = ["//runsc:__subpackages__"],
    deps = [
        "//pkg/sparsefile",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)

go_test(
    name = "filetree_test",
    size = "small",
    srcs = ["filetree_test.go"],
    library = ":filetree",
    deps = [
        "//pkg/sparsefile",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)
