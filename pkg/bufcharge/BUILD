load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "bufcharge",
    srcs = ["bufcharge.go"],
    visibility = ["//:sandbox"],
)

go_test(
    name = "bufcharge_test",
    size = "small",
    srcs = ["bufcharge_test.go"],
    library = ":bufcharge",
)
