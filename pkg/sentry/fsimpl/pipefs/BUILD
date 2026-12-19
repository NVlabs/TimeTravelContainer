load("//tools:defs.bzl", "go_library", "go_test")

package(default_applicable_licenses = ["//:license"])

licenses(["notice"])

go_library(
    name = "pipefs",
    srcs = ["pipefs.go"],
    importpath = "gvisor.dev/gvisor/pkg/sentry/fsimpl/pipefs",
    visibility = ["//pkg/sentry:internal"],
    deps = [
        "//pkg/abi/linux",
        "//pkg/context",
        "//pkg/errors/linuxerr",
        "//pkg/fspath",
        "//pkg/hostarch",
        "//pkg/sentry/fsimpl/kernfs",
        "//pkg/sentry/kernel/auth",
        "//pkg/sentry/kernel/pipe",
        "//pkg/sentry/ktime",
        "//pkg/sentry/vfs",
        "//pkg/sync",
    ],
)

go_test(
    name = "pipefs_test",
    size = "small",
    srcs = ["pipe_limit_test.go"],
    deps = [
        ":pipefs",
        "//pkg/sentry/fsimpl/testutil",
        "//pkg/sentry/kernel/pipe",
        "//pkg/sentry/vfs",
        "//pkg/usermem",
    ],
)
