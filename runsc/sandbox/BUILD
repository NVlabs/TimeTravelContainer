# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

load("//tools:defs.bzl", "go_library", "go_test", "select_system")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "sandbox",
    force_add_state_pkg = True,
    srcs = [
        "cpulimits.go",
        "gfx.go",
        "memory_cgroups.go",
        "network.go",
        "network_darwin.go",
        "network_unsafe.go",
        "no_xdp.go",
        "process_state.go",
        "sandbox.go",
        "sandbox_host_darwin.go",
        "sandbox_host_linux.go",
        "xdp.go",
    ],
    visibility = [
        "//runsc:__subpackages__",
        "//test:__subpackages__",
    ],
    deps = [
        "//pkg/abi/linux",
        "//pkg/atomicbitops",
        "//pkg/cleanup",
        "//pkg/control/api",
        "//pkg/control/client",
        "//pkg/control/server",
        "//pkg/coverage",
        "//pkg/fd",
        "//pkg/hostos",
        "//pkg/log",
        "//pkg/metric:metric_go_proto",
        "//pkg/pinring",
        "//pkg/prometheus",
        "//pkg/sentry/control/controlapi",
        "//pkg/sentry/devices/nvproxy/nvconf",
        "//pkg/sentry/fscheckpoint",
        "//pkg/sentry/kernel",
        "//pkg/sentry/pgalloc",
        "//pkg/sentry/platform/platformdesc",
        "//pkg/sentry/seccheck",
        "//pkg/sentry/state/checkpointfiles",
        "//pkg/state/statefile",
        "//pkg/sync",
        "//pkg/tcpip",
        "//pkg/urpc",
        "//runsc/boot",
        "//runsc/boot/procfs",
        "//runsc/boot/sentryapi",
        "//runsc/cgroup",
        "//runsc/config",
        "//runsc/console",
        "//runsc/donation",
        "//runsc/gvisorbinaries",
        "//runsc/hostsettings",
        "//runsc/profile",
        "//runsc/processutil",
        "//runsc/specutils",
        "//runsc/starttime",
        "@com_github_moby_sys_capability//:go_default_library",
        "@com_github_opencontainers_runtime_spec//specs-go:go_default_library",
        "@com_github_vishvananda_netlink//:go_default_library",
        "@org_golang_x_sys//unix:go_default_library",
    ] + select_system(linux = [
        "//pkg/xdp",
        "//runsc/sandbox/bpf",
        "//tools/xdp/cmd",
        "@com_github_cilium_ebpf//:go_default_library",
        "@com_github_cilium_ebpf//link:go_default_library",
    ]),
)

go_test(
    name = "sandbox_test",
    size = "small",
    srcs = [
        "memory_cgroups_test.go",
        "metrics_test.go",
        "network_test.go",
        "process_state_test.go",
        "sandbox_test.go",
    ],
    embed = [":sandbox"],
    deps = [
        "//pkg/control/server",
        "//pkg/prometheus",
        "//pkg/sentry/control/controlapi",
        "//runsc/boot",
        "//runsc/boot/sentryapi",
        "//runsc/cgroup",
        "//runsc/config",
        "//runsc/specutils",
        "@com_github_opencontainers_runtime_spec//specs-go:go_default_library",
        "@com_github_vishvananda_netlink//:go_default_library",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)

# branches_test.go is a package of its own (see its containerManager), which
# nogo cannot check beside the sandbox package's tests.
go_test(
    name = "branches_test",
    size = "small",
    srcs = ["branches_test.go"],
    deps = [
        ":sandbox",
        "//pkg/control/server",
        "//pkg/sentry/control/controlapi",
        "//runsc/boot",
    ],
)
