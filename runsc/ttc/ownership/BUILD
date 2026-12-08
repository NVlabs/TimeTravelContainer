# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "ownership",
    srcs = [
        "decode.go",
        "manifest.go",
    ],
    visibility = ["//runsc:__subpackages__"],
)

go_test(
    name = "ownership_test",
    size = "small",
    srcs = [
        "decode_test.go",
        "manifest_test.go",
    ],
    library = ":ownership",
)
