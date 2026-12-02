load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "client",
    srcs = [
        "cache.go",
        "client.go",
        "lifecycle.go",
    ],
    visibility = ["//visibility:public"],
    deps = [
        "//pkg/abi/linux",
        "//pkg/state/statefile",
        "//runsc/config",
        "//runsc/container",
        "//runsc/sandbox",
        "//runsc/specutils",
        "@com_github_opencontainers_runtime_spec//specs-go:go_default_library",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)

go_test(
    name = "client_test",
    size = "small",
    srcs = [
        "client_test.go",
    ],
    embed = [":client"],
    deps = [
        "//pkg/abi/linux",
        "//runsc/config",
        "//runsc/container",
        "//runsc/sandbox",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)
