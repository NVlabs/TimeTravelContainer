# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "copyhelper",
    srcs = [
        "helper.go",
        "kernelfs_linux.go",
        "kernelfs_other.go",
    ],
    visibility = [
        "//runsc/ttc/client:__pkg__",
        "//runsc/ttc/cmd:__pkg__",
        "//runsc/ttc/copyguest/cmd:__pkg__",
    ],
    deps = [
        "//pkg/sparsefile",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)

go_test(
    name = "copyhelper_test",
    size = "small",
    srcs = [
        "helper_test.go",
        "kernelfs_linux_test.go",
    ],
    library = ":copyhelper",
)
