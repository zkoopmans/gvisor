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

go_test(
    name = "benchmark_test",
    size = "large",
    srcs = [
        "bench_test.go",
        "density_bench_test.go",
    ],
    args = [
        "-test.bench=.",
        "-test.run=^$$",
        "-test.benchtime=30x",
        "-test.v",
        "--test_platforms=systrap",
    ],
    data = [
        "//:release",
    ],
    tags = [
        "manual",
        "notap",
    ],
    deps = [
        ":client",
        "//pkg/log",
        "//pkg/test/testutil",
        "//runsc/config",
        "//runsc/container",
        "//runsc/flag",
        "//runsc/specutils",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)
