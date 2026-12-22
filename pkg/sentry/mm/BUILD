# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

load("//pkg/sync/locking:locking.bzl", "declare_mutex", "declare_rwmutex")
load("//tools:defs.bzl", "go_library", "go_test")
load("//tools/go_generics:defs.bzl", "go_template_instance")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

declare_mutex(
    name = "aio_context_mutex",
    out = "aio_context_mutex.go",
    package = "mm",
    prefix = "aioContext",
)

declare_mutex(
    name = "aio_manager_mutex",
    out = "aio_manager_mutex.go",
    package = "mm",
    prefix = "aioManager",
)

declare_rwmutex(
    name = "mapping_mutex",
    out = "mapping_mutex.go",
    package = "mm",
    prefix = "mapping",
)

declare_rwmutex(
    name = "decommit_mutex",
    out = "decommit_mutex.go",
    package = "mm",
    prefix = "decommit",
)

declare_rwmutex(
    name = "discarded_mutex",
    out = "discarded_mutex.go",
    package = "mm",
    prefix = "discarded",
)

declare_rwmutex(
    name = "active_mutex",
    out = "active_mutex.go",
    nested_lock_names = ["forked"],
    package = "mm",
    prefix = "active",
)

declare_mutex(
    name = "metadata_mutex",
    out = "metadata_mutex.go",
    package = "mm",
    prefix = "metadata",
)

go_template_instance(
    name = "vma_set",
    out = "vma_set.go",
    consts = {
        "minDegree": "8",
        "trackGaps": "1",
    },
    imports = {
        "hostarch": "gvisor.dev/gvisor/pkg/hostarch",
    },
    package = "mm",
    prefix = "vma",
    template = "//pkg/segment:generic_set",
    types = {
        "Key": "hostarch.Addr",
        "Range": "hostarch.AddrRange",
        "Value": "vma",
        "Functions": "vmaSetFunctions",
    },
)

go_template_instance(
    name = "pma_set",
    out = "pma_set.go",
    consts = {
        "minDegree": "8",
    },
    imports = {
        "hostarch": "gvisor.dev/gvisor/pkg/hostarch",
    },
    package = "mm",
    prefix = "pma",
    template = "//pkg/segment:generic_set",
    types = {
        "Key": "hostarch.Addr",
        "Range": "hostarch.AddrRange",
        "Value": "pma",
        "Functions": "pmaSetFunctions",
    },
)

go_template_instance(
    name = "discarded_set",
    out = "discarded_set.go",
    consts = {
        "minDegree": "8",
    },
    imports = {
        "hostarch": "gvisor.dev/gvisor/pkg/hostarch",
    },
    package = "mm",
    prefix = "discarded",
    template = "//pkg/segment:generic_set",
    types = {
        "Key": "hostarch.Addr",
        "Range": "hostarch.AddrRange",
        "Value": "discardedInfo",
        "Functions": "discardedSetFunctions",
    },
)

go_template_instance(
    name = "io_list",
    out = "io_list.go",
    package = "mm",
    prefix = "io",
    template = "//pkg/ilist:generic_list",
    types = {
        "Element": "*ioResult",
        "Linker": "*ioResult",
    },
)

go_template_instance(
    name = "aio_mappable_refs",
    out = "aio_mappable_refs.go",
    package = "mm",
    prefix = "aioMappable",
    template = "//pkg/refs:refs_template",
    types = {
        "T": "aioMappable",
    },
)

go_template_instance(
    name = "special_mappable_refs",
    out = "special_mappable_refs.go",
    package = "mm",
    prefix = "SpecialMappable",
    template = "//pkg/refs:refs_template",
    types = {
        "T": "SpecialMappable",
    },
)

go_library(
    name = "mm",
    srcs = [
        "active_mutex.go",
        "address_space.go",
        "aio_context.go",
        "aio_context_mutex.go",
        "aio_context_state.go",
        "aio_manager_mutex.go",
        "aio_mappable_refs.go",
        "collapse.go",
        "debug.go",
        "decommit_mutex.go",
        "discarded.go",
        "discarded_mutex.go",
        "discarded_set.go",
        "fold.go",
        "home.go",
        "io.go",
        "io_limit.go",
        "io_list.go",
        "lifecycle.go",
        "mapping_mutex.go",
        "metadata.go",
        "metadata_mutex.go",
        "mm.go",
        "numa.go",
        "pma.go",
        "pma_set.go",
        "procfs.go",
        "save_restore.go",
        "shm.go",
        "special_mappable.go",
        "special_mappable_refs.go",
        "state_migrations.go",
        "syscalls.go",
        "vma.go",
        "vma_set.go",
    ],
    imports = [
        "gvisor.dev/gvisor/pkg/sentry/checkpoint",
    ],
    visibility = ["//pkg/sentry:internal"],
    deps = [
        "//pkg/abi/linux",
        "//pkg/atomicbitops",
        "//pkg/context",
        "//pkg/errors/linuxerr",
        "//pkg/hostarch",
        "//pkg/log",
        "//pkg/rand",
        "//pkg/refs",
        "//pkg/safecopy",
        "//pkg/safemem",
        "//pkg/sentry/arch",
        "//pkg/sentry/checkpoint",
        "//pkg/sentry/kernel/auth",
        "//pkg/sentry/kernel/futex",
        "//pkg/sentry/kernel/shm",
        "//pkg/sentry/limits",
        "//pkg/sentry/memmap",
        "//pkg/sentry/pgalloc",
        "//pkg/sentry/platform",
        "//pkg/state",
        "//pkg/sentry/usage",
        "//pkg/sentry/vfs",
        "//pkg/sync",
        "//pkg/sync/locking",
        "//pkg/usermem",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)

go_test(
    name = "mm_test",
    size = "small",
    srcs = [
        "anon_alloc_test.go",
        "decommit_test.go",
        "densify_test.go",
        "discarded_linux_test.go",
        "exhaustible_darwin_test.go",
        "exhaustible_linux_test.go",
        "fold_test.go",
        "home_test.go",
        "io_limit_test.go",
        "io_remote_test.go",
        "io_zero_test.go",
        "limited_test.go",
        "mm_test.go",
        "stack_alloc_test.go",
    ],
    embed = [":mm"],
    deps = [
        "//pkg/context",
        "//pkg/errors",
        "//pkg/errors/linuxerr",
        "//pkg/hostarch",
        "//pkg/memutil",
        "//pkg/safemem",
        "//pkg/sentry/arch",
        "//pkg/sentry/contexttest",
        "//pkg/sentry/limits",
        "//pkg/sentry/memmap",
        "//pkg/sentry/pgalloc",
        "//pkg/sentry/platform",
        "//pkg/sentry/state/stateio",
        "//pkg/sentry/usage",
        "//pkg/usermem",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)
