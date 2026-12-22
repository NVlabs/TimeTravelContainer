# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

load("//tools:defs.bzl", "go_library", "go_test", "proto_library")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "arch",
    srcs = [
        "aligned.go",
        "arch.go",
        "arch_aarch64.go",
        "arch_amd64.go",
        "arch_arm64.go",
        "arch_state_x86.go",
        "arch_x86.go",
        "arch_x86_impl.go",
        "auxv.go",
        "signal_amd64.go",
        "signal_arm64.go",
        "stack.go",
        "stack_unsafe.go",
        "syscalls_amd64.go",
        "syscalls_arm64.go",
    ],
    imports = ["gvisor.dev/gvisor/pkg/sentry/arch/fpu"],
    marshal = True,
    visibility = ["//:sandbox"],
    deps = [
        ":registers_go_proto",
        "//pkg/abi/linux",
        "//pkg/context",
        "//pkg/cpuid",
        "//pkg/errors/linuxerr",
        "//pkg/hostarch",
        "//pkg/log",
        "//pkg/marshal",
        "//pkg/marshal/primitive",
        "//pkg/rand",
        "//pkg/sentry/arch/fpu",
        "//pkg/sentry/limits",
        "//pkg/usermem",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)

go_test(
    name = "syscalls_test",
    size = "small",
    srcs = ["syscalls_test.go"],
    library = ":arch",
)

go_test(
    name = "arch_test",
    size = "small",
    srcs = [
        "fpstate_amd64_test.go",
        "fullrestore_amd64_test.go",
        "signal_arm64_test.go",
        "signal_fault_amd64_test.go",
        "xstate_layout_amd64_test.go",
    ],
    library = ":arch",
    deps = [
        "//pkg/abi/linux",
        "//pkg/cpuid",
        "//pkg/hostarch",
        "//pkg/sentry/arch/fpu",
        "//pkg/state",
        "//pkg/usermem",
    ],
)

proto_library(
    name = "registers",
    srcs = ["registers.proto"],
    visibility = ["//visibility:public"],
)
