# CLAUDE.md

## 编码约定

- 代码注释使用英文。
- 单元测试文件命名：功能测试统一放 `<源文件名>_test.go`（源文件名去掉 `.go`）；并发测试单独放 `<源文件名>_concurrent_test.go`，性能/基准测试单独放 `<源文件名>_benchmark_test.go`；禁止与源文件名无关的命名（如 `handler_test.go`、`xxx_close_test.go`）；纯 helper/mock/TestMain 文件（如 `mock_test.go`、`main_test.go`）例外。
