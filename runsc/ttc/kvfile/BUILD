# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "kvfile",
    srcs = ["kvfile.go"],
    visibility = ["//runsc/ttc:__subpackages__"],
)

go_test(
    name = "kvfile_test",
    size = "small",
    srcs = ["kvfile_test.go"],
    library = ":kvfile",
)
