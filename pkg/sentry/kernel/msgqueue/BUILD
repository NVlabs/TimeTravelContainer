load("//tools:defs.bzl", "go_library", "go_test")
load("//tools/go_generics:defs.bzl", "go_template_instance")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_template_instance(
    name = "message_list",
    out = "message_list.go",
    package = "msgqueue",
    prefix = "msg",
    template = "//pkg/ilist:generic_list",
    types = {
        "Element": "*Message",
        "Linker": "*Message",
    },
)

go_library(
    name = "msgqueue",
    srcs = [
        "message_list.go",
        "msgqueue.go",
    ],
    importpath = "gvisor.dev/gvisor/pkg/sentry/kernel/msgqueue",
    visibility = ["//pkg/sentry:internal"],
    deps = [
        "//pkg/abi/linux",
        "//pkg/bufcharge",
        "//pkg/context",
        "//pkg/errors/linuxerr",
        "//pkg/sentry/kernel/auth",
        "//pkg/sentry/kernel/ipc",
        "//pkg/sentry/ktime",
        "//pkg/sentry/pgalloc",
        "//pkg/sentry/vfs",
        "//pkg/sync",
        "//pkg/waiter",
    ],
)

go_test(
    name = "msgqueue_test",
    size = "small",
    srcs = ["msgqueue_limit_test.go"],
    library = ":msgqueue",
    deps = [
        "//pkg/abi/linux",
        "//pkg/sentry/contexttest",
        "//pkg/sentry/kernel/auth",
        "//pkg/sentry/pgalloc",
    ],
)
