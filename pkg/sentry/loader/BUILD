load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "loader",
    srcs = [
        "elf.go",
        "interpreter.go",
        "loader.go",
        "selfhash.go",
        "vdso.go",
        "vdso_state.go",
    ],
    importpath = "gvisor.dev/gvisor/pkg/sentry/loader",
    marshal = True,
    marshal_debug = True,
    visibility = ["//pkg/sentry:internal"],
    deps = [
        "//pkg/abi",
        "//pkg/abi/linux",
        "//pkg/abi/linux/errno",
        "//pkg/context",
        "//pkg/cpuid",
        "//pkg/errors/linuxerr",
        "//pkg/fspath",
        "//pkg/hostarch",
        "//pkg/log",
        "//pkg/rand",
        "//pkg/safemem",
        "//pkg/sentry/arch",
        "//pkg/sentry/kernel/auth",
        "//pkg/sentry/limits",
        "//pkg/sentry/loader/vdsodata",
        "//pkg/sentry/memmap",
        "//pkg/sentry/mm",
        "//pkg/sentry/pgalloc",
        "//pkg/sentry/uniqueid",
        "//pkg/sentry/usage",
        "//pkg/sentry/vfs",
        "//pkg/syserr",
        "//pkg/timing",
        "//pkg/usermem",
    ],
)

go_test(
    name = "loader_test",
    size = "small",
    srcs = [
        "elf_header_test.go",
        "selfhash_test.go",
    ],
    embed = [":loader"],
    deps = [
        "//pkg/context",
        "//pkg/errors/linuxerr",
        "//pkg/usermem",
    ],
)
